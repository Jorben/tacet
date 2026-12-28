package app

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"unicode"

	"github.com/jorben/tacet/internal/extract"
	"github.com/jorben/tacet/internal/findings"
	"github.com/jorben/tacet/internal/jobs"
	"github.com/jorben/tacet/internal/publish"
	"github.com/jorben/tacet/internal/review"
	"github.com/jorben/tacet/internal/store"
)

const (
	maxBatchGroups      = 200
	maxGroupSampleRunes = 64
)

type batchGroupSampleRef struct {
	job   string
	body  string
	start int
	end   int
}

type batchGroupAccum struct {
	key       string
	category  string
	count     int
	pending   int
	hasKeep   bool
	hasRedact bool
	jobs      map[string]bool
	rep       *batchGroupSampleRef
}

// BatchGroups aggregates visible findings across active/reviewable files in a
// batch by (category, HMAC group key), returning bounded preview samples for
// the user's own screen. Files whose decisions are already closed or that do
// not produce output (skipped, unprocessable, cancelled) are excluded.
func (e *Engine) BatchGroups(ctx context.Context, batch string) ([]BatchValueGroup, error) {
	if batch == "" {
		return nil, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	groups := map[string]*batchGroupAccum{}
	err := e.ws.Commit(ctx, func(tx store.Tx) error {
		if _, err := getRun(tx, batch); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		var members []jobs.Job
		for after := -1; ; {
			page, err := e.jobs.Members(tx, batch, after, 200)
			if err != nil {
				return err
			}
			if len(page) == 0 {
				break
			}
			members, after = append(members, page...), page[len(page)-1].Ordinal
		}
		for _, j := range members {
			if !isReviewableBatchJob(tx, j) {
				continue
			}
			var fs []findings.Finding
			for afterID := int64(0); ; {
				page, err := e.fr.Page(tx, findings.Filter{Job: j.ID}, afterID, findings.MaxPage)
				if err != nil {
					return err
				}
				if len(page) == 0 {
					break
				}
				fs, afterID = append(fs, page...), page[len(page)-1].ID
			}
			if len(fs) == 0 {
				continue
			}
			eff, err := review.Effective(tx, fs)
			if err != nil {
				return err
			}
			attempt, hasUnits, err := e.units.Sealed(tx, j.ID)
			if err != nil {
				return err
			}
			unitCache := map[string]extract.Unit{}
			for _, f := range fs {
				if f.Group == "" {
					continue
				}
				gk := f.Category + ":" + f.Group
				acc := groups[gk]
				if acc == nil {
					acc = &batchGroupAccum{
						key:      gk,
						category: f.Category,
						jobs:     map[string]bool{},
					}
					groups[gk] = acc
				}
				acc.count++
				acc.jobs[j.ID] = true
				if d, ok := eff[f.ID]; ok {
					if d.Keep {
						acc.hasKeep = true
					} else {
						acc.hasRedact = true
					}
				} else {
					acc.pending++
					acc.hasRedact = true
				}
				if acc.rep == nil && hasUnits {
					u, ok := unitCache[f.Unit]
					if !ok {
						if loaded, found, uerr := e.units.ByID(tx, attempt, f.Unit); uerr == nil && found {
							u, ok = loaded, true
							unitCache[f.Unit] = loaded
						}
					}
					if ok && u.Body != "" {
						acc.rep = &batchGroupSampleRef{
							job:   j.ID,
							body:  u.Body,
							start: f.Start,
							end:   f.End,
						}
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Order deterministically before loading bounded samples so we only decrypt
	// representative bodies for the returned top groups.
	ordered := make([]*batchGroupAccum, 0, len(groups))
	for _, g := range groups {
		ordered = append(ordered, g)
	}
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if a.count != b.count {
			return a.count > b.count
		}
		if len(a.jobs) != len(b.jobs) {
			return len(a.jobs) > len(b.jobs)
		}
		if a.category != b.category {
			return a.category < b.category
		}
		return a.key < b.key
	})
	if len(ordered) > maxBatchGroups {
		ordered = ordered[:maxBatchGroups]
	}

	bodiesByJob := map[string]extract.FileBodies{}
	bodyTextCache := map[[2]string]string{}
	loadSample := func(ref *batchGroupSampleRef) string {
		if ref == nil {
			return ""
		}
		cacheKey := [2]string{ref.job, ref.body}
		text, ok := bodyTextCache[cacheKey]
		if !ok {
			fb, hasFB := bodiesByJob[ref.job]
			if !hasFB {
				loaded, err := e.bodies(ref.job)
				if err != nil {
					return ""
				}
				fb = loaded
				bodiesByJob[ref.job] = fb
			}
			loadedText, err := fb.Get(ref.body)
			if err != nil {
				return ""
			}
			text = loadedText
			bodyTextCache[cacheKey] = text
		}
		runes := []rune(text)
		if ref.start < 0 || ref.end <= ref.start || ref.end > len(runes) {
			return ""
		}
		return formatGroupSample(string(runes[ref.start:ref.end]))
	}

	out := make([]BatchValueGroup, 0, len(ordered))
	for _, g := range ordered {
		jobIDs := make([]string, 0, len(g.jobs))
		for id := range g.jobs {
			jobIDs = append(jobIDs, id)
		}
		sort.Strings(jobIDs)
		decision := "redact"
		switch {
		case g.hasKeep && g.hasRedact:
			decision = "mixed"
		case g.hasKeep:
			decision = "keep"
		}
		out = append(out, BatchValueGroup{
			Key:      g.key,
			Category: g.category,
			Sample:   loadSample(g.rep),
			Count:    g.count,
			Files:    len(jobIDs),
			Pending:  g.pending,
			Decision: decision,
			JobIDs:   jobIDs,
		})
	}
	return out, nil
}

// DecideBatchGroup applies a keep/redact decision to all findings matching
// groupKey across eligible files in batch. Each file is updated atomically via
// DecideFindings/changeDecisions; files whose decisions are already closed
// (publishing, completed, partial, or paused publish) are skipped cleanly and
// counted in SkippedFiles instead of aborting the batch operation.
func (e *Engine) DecideBatchGroup(ctx context.Context, batch, groupKey string, keep bool) (BatchGroupDecisionResult, error) {
	if batch == "" {
		return BatchGroupDecisionResult{}, ErrInvalid
	}
	category, hmacHex, err := parseBatchGroupKey(groupKey)
	if err != nil {
		return BatchGroupDecisionResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return BatchGroupDecisionResult{}, err
	}

	type jobTarget struct {
		job string
		ids []int64
	}
	var targets []jobTarget
	err = e.ws.Commit(ctx, func(tx store.Tx) error {
		if _, err := getRun(tx, batch); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		var members []jobs.Job
		for after := -1; ; {
			page, err := e.jobs.Members(tx, batch, after, 200)
			if err != nil {
				return err
			}
			if len(page) == 0 {
				break
			}
			members, after = append(members, page...), page[len(page)-1].Ordinal
		}
		var cats []string
		if category != "" {
			cats = []string{category}
		}
		for _, j := range members {
			switch j.Position.State {
			case jobs.Skipped, jobs.Unprocessable, jobs.Cancelled, jobs.Cancelling:
				continue
			}
			var ids []int64
			for afterID := int64(0); ; {
				page, err := e.fr.Page(tx, findings.Filter{Job: j.ID, Categories: cats, Group: hmacHex}, afterID, findings.MaxPage)
				if err != nil {
					return err
				}
				if len(page) == 0 {
					break
				}
				for _, f := range page {
					ids = append(ids, f.ID)
				}
				afterID = page[len(page)-1].ID
			}
			if len(ids) > 0 {
				targets = append(targets, jobTarget{job: j.ID, ids: ids})
			}
		}
		return nil
	})
	if err != nil {
		return BatchGroupDecisionResult{}, err
	}

	var res BatchGroupDecisionResult
	for _, target := range targets {
		ds := make([]FindingDecision, len(target.ids))
		for i, id := range target.ids {
			ds[i] = FindingDecision{ID: id, Keep: keep}
		}
		err := e.DecideFindings(ctx, target.job, ds)
		if errors.Is(err, ErrDecisionsClosed) {
			res.Skipped++
			continue
		}
		if err != nil {
			return res, err
		}
		res.Applied++
		res.AppliedFindings += len(ds)
	}
	return res, nil
}

func isReviewableBatchJob(tx store.Tx, j jobs.Job) bool {
	if j.Position.State.Terminal() || j.Position.State == jobs.Publishing || j.Position.State == jobs.Cancelling {
		return false
	}
	begun, err := publish.Begun(tx, j.ID)
	if err != nil || begun {
		return false
	}
	return true
}

// parseBatchGroupKey accepts either "<category>:<hex-hmac>" (the key emitted by
// BatchGroups) or a raw "<hex-hmac>" group key.
func parseBatchGroupKey(raw string) (category, hmacHex string, err error) {
	if raw == "" {
		return "", "", ErrInvalid
	}
	if cat, mac, ok := strings.Cut(raw, ":"); ok {
		if cat == "" || mac == "" {
			return "", "", ErrInvalid
		}
		decoded, derr := hex.DecodeString(mac)
		if derr != nil || len(decoded) == 0 {
			return "", "", ErrInvalid
		}
		return cat, strings.ToLower(mac), nil
	}
	decoded, derr := hex.DecodeString(raw)
	if derr != nil || len(decoded) == 0 {
		return "", "", ErrInvalid
	}
	return "", strings.ToLower(raw), nil
}

func formatGroupSample(s string) string {
	var b strings.Builder
	b.Grow(min(len(s), maxGroupSampleRunes*3))
	runes := 0
	prevSpace := false
	truncated := false
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			if !prevSpace {
				if runes >= maxGroupSampleRunes {
					truncated = true
					break
				}
				b.WriteByte(' ')
				runes++
				prevSpace = true
			}
			continue
		}
		if runes >= maxGroupSampleRunes {
			truncated = true
			break
		}
		b.WriteRune(r)
		runes++
		prevSpace = false
	}
	out := strings.TrimSpace(b.String())
	if truncated {
		out += "…"
	}
	return out
}
