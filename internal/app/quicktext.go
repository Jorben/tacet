package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/jorben/tacet/internal/config"
	"github.com/jorben/tacet/internal/detect"
	"github.com/jorben/tacet/internal/kernel"
	"github.com/jorben/tacet/internal/plan"
	"github.com/jorben/tacet/internal/policy"
	"github.com/jorben/tacet/internal/snapshot"
	"github.com/jorben/tacet/internal/store"
)

// MaxQuickTextBytes bounds in-memory clipboard text redaction input (256 KiB).
const MaxQuickTextBytes = 256 << 10

// RedactText runs the real Go rules engine and the selected preset's scheme
// actions completely in memory, writing zero files to disk and storing nothing
// in the workspace database.
func (e *Engine) RedactText(ctx context.Context, text, presetID string) (QuickTextResult, error) {
	if !utf8.ValidString(text) || len(text) > MaxQuickTextBytes {
		return QuickTextResult{}, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return QuickTextResult{}, err
	}
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return QuickTextResult{}, ErrClosed
	}

	if presetID == "" {
		presetID = e.defaultPreset(ctx)
	}

	var (
		presetName    string
		ruleSetDigest string
		ruleContent   []byte
		scheme        config.SchemeContent
		enabledCats   []string
		placeholders  map[string]string
	)
	err := e.ws.Commit(ctx, func(tx store.Tx) error {
		pObj, err := e.cfg.Get(tx, presetID)
		if err != nil {
			return mapConfigErr(err)
		}
		if pObj.Kind != config.Preset {
			return ErrInvalid
		}
		presetName = pObj.Name
		var pc config.PresetContent
		if err := json.Unmarshal(pObj.Content, &pc); err != nil {
			return ErrInvalid
		}
		rObj, err := e.cfg.Get(tx, pc.RuleSetID)
		if err != nil {
			return mapConfigErr(err)
		}
		if rObj.Kind != config.RuleSet {
			return ErrInvalid
		}
		sObj, err := e.cfg.Get(tx, pc.SchemeID)
		if err != nil {
			return mapConfigErr(err)
		}
		if sObj.Kind != config.Scheme {
			return ErrInvalid
		}
		if err := json.Unmarshal(sObj.Content, &scheme); err != nil {
			return ErrInvalid
		}
		var rc config.RulesContent
		if err := json.Unmarshal(rObj.Content, &rc); err != nil {
			return ErrInvalid
		}
		ruleContent = append([]byte(nil), rObj.Content...)
		ruleSetDigest = "sha256:" + hexSum(ruleContent)
		if len(pc.ExtraRuleSetIDs) > 0 {
			seen := make(map[string]bool, len(rc.Rules))
			for _, r := range rc.Rules {
				seen[r.ID] = true
			}
			digestParts := [][]byte{[]byte(rObj.Digest)}
			for _, extraID := range pc.ExtraRuleSetIDs {
				eObj, err := e.cfg.Get(tx, extraID)
				if err != nil {
					return mapConfigErr(err)
				}
				if eObj.Kind != config.RuleSet {
					return ErrInvalid
				}
				var more config.RulesContent
				if err := json.Unmarshal(eObj.Content, &more); err != nil {
					return ErrInvalid
				}
				for _, r := range more.Rules {
					if seen[r.ID] {
						return ErrInvalid
					}
					seen[r.ID] = true
				}
				rc.Rules = append(rc.Rules, more.Rules...)
				digestParts = append(digestParts, []byte(eObj.Digest))
			}
			merged, err := json.Marshal(rc)
			if err != nil {
				return ErrInvalid
			}
			ruleContent = merged
			ruleSetDigest = "sha256:" + hexSum(digestParts...)
		}

		catSet := map[string]bool{}
		for c := range scheme.CategoryActions {
			catSet[c] = true
		}
		for _, r := range rc.Enabled() {
			catSet[r.Category] = true
		}
		enabledCats = make([]string, 0, len(catSet))
		for c := range catSet {
			enabledCats = append(enabledCats, c)
		}
		sort.Strings(enabledCats)

		cat, err := e.categoryCatalog(tx)
		if err != nil {
			return err
		}
		placeholders = cat.Placeholders(enabledCats)
		return nil
	})
	if err != nil {
		return QuickTextResult{}, err
	}

	if text == "" {
		return QuickTextResult{
			RedactedText: "",
			Findings:     []QuickTextHit{},
			PresetName:   presetName,
		}, nil
	}

	snapContent := snapshot.Content{
		Detect: snapshot.DetectContent{
			RuleSetDigest: ruleSetDigest,
			RuleContent:   ruleContent,
			RulesOnly:     true,
			Categories:    enabledCats,
		},
		Render: snapshot.RenderContent{
			Placeholders: placeholders,
		},
	}
	det, err := e.detector(snapContent)
	if err != nil {
		return QuickTextResult{}, err
	}
	res, err := det.DetectText(ctx, detect.Unit{
		Span: kernel.Span{UnitID: "quick_text", TextVersion: 1},
		Body: text,
	}, snapshot.DetectFacet{Content: snapContent.Detect})
	if err != nil {
		return QuickTextResult{}, err
	}

	pol := policy.Policy{
		CategoryAction: make(map[string]policy.Action, len(scheme.CategoryActions)),
		AutoMismatch:   true,
	}
	for cat, act := range scheme.CategoryActions {
		pol.CategoryAction[cat] = policy.Action(act)
	}
	cands := make([]policy.Candidate, 0, len(res.Candidates))
	for i, c := range res.Candidates {
		cands = append(cands, policy.Candidate{
			ID:                fmt.Sprintf("qt_%d", i+1),
			Unit:              "quick_text",
			Start:             c.Span.Start,
			End:               c.Span.End,
			Category:          c.Category,
			Source:            c.Source,
			Score:             c.Score,
			ValidatorMismatch: c.ValidatorMismatch,
		})
	}
	resolved := policy.Resolve(policy.Input{Policy: pol, Candidates: cands})
	disps := resolved.Dispositions
	sort.Slice(disps, func(i, j int) bool {
		if disps[i].Start != disps[j].Start {
			return disps[i].Start < disps[j].Start
		}
		return disps[i].End < disps[j].End
	})

	rd := renderer(snapContent)
	runes := []rune(text)
	var out strings.Builder
	out.Grow(len(text))
	hits := make([]QuickTextHit, 0, len(disps))
	cursor := 0
	for _, d := range disps {
		if d.Start < cursor || d.Start < 0 || d.End > len(runes) || d.End <= d.Start {
			continue
		}
		orig := string(runes[d.Start:d.End])
		act := string(d.Action)
		repl := orig
		if d.Action != policy.Keep {
			rendered, rerr := rd.Text(act, d.Category, orig)
			if rerr != nil {
				if errors.Is(rerr, plan.ErrEncode) {
					rendered = rd.Fallback
				} else {
					return QuickTextResult{}, rerr
				}
			}
			repl = rendered
		}
		out.WriteString(string(runes[cursor:d.Start]))
		out.WriteString(repl)
		cursor = d.End

		at := utf16Offsets(text, d.Start, d.End)
		hits = append(hits, QuickTextHit{
			Start:       at[0],
			End:         at[1],
			Category:    d.Category,
			Text:        orig,
			Replacement: repl,
			Action:      act,
		})
	}
	out.WriteString(string(runes[cursor:]))

	return QuickTextResult{
		RedactedText: out.String(),
		Findings:     hits,
		PresetName:   presetName,
	}, nil
}
