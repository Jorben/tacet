package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/jorben/tacet/internal/export"
	"github.com/jorben/tacet/internal/jobs"
	"github.com/jorben/tacet/internal/kernel"
	"github.com/jorben/tacet/internal/publish"
	"github.com/jorben/tacet/internal/store"
	"github.com/jorben/tacet/internal/validate"
)

// MaxOutputPreviewBytes bounds UTF-8 text returned by OutputPreview (512 KiB).
const MaxOutputPreviewBytes = 512 << 10

func isTextPreviewFormat(format string) bool {
	switch strings.ToLower(format) {
	case "txt", "md", "log", "csv", "json", "jsonl":
		return true
	}
	return false
}

// OutputPreview safely returns a bounded UTF-8 text preview of a completed or
// partial job's own validated output for text-based formats (txt, md, log, csv,
// json, jsonl). Non-text formats return metadata with Previewable=false.
// Arbitrary paths are never accepted or exposed.
func (e *Engine) OutputPreview(ctx context.Context, job string) (OutputPreview, error) {
	if job == "" {
		return OutputPreview{}, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return OutputPreview{}, err
	}
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return OutputPreview{}, ErrClosed
	}

	mu := e.pv.lock(job)
	mu.Lock()
	defer mu.Unlock()

	var (
		m        Member
		j        jobs.Job
		cand     export.Candidate
		hasCand  bool
		val      validate.Result
		hasVal   bool
		delivery publish.Delivery
		hasDel   bool
	)
	err := e.ws.Commit(ctx, func(tx store.Tx) error {
		var err error
		if m, err = getMember(tx, job); err != nil {
			return ErrNotFound
		}
		if j, err = e.jobs.Get(tx, job); err != nil {
			return ErrNotFound
		}
		if j.Position.State != jobs.Completed && j.Position.State != jobs.Partial {
			return ErrNotAllowed
		}
		if cand, _, hasCand, err = (export.Repository{}).Current(tx, job); err != nil {
			return err
		}
		if val, hasVal, err = validate.Latest(tx, job); err != nil {
			return err
		}
		ds, superseded, err := publish.Deliveries(tx, job)
		if err != nil {
			return err
		}
		for i := len(ds) - 1; i >= 0; i-- {
			if !superseded[i] {
				delivery, hasDel = ds[i], true
				break
			}
		}
		return nil
	})
	if err != nil {
		return OutputPreview{}, err
	}
	if (hasVal && val.Conclusion != validate.Passed) || (!hasVal && !hasDel) {
		return OutputPreview{}, ErrNotReady
	}

	outName := outputName(m, j.Position.State == jobs.Partial)
	if hasDel && delivery.Name != "" {
		outName = delivery.Name
	}
	digest := m.Candidate
	if digest == "" && hasDel {
		digest = delivery.Digest
	}
	if digest == "" && hasCand {
		digest = cand.Digest
	}
	totalBytes := cand.Bytes

	if !isTextPreviewFormat(m.Format) {
		return OutputPreview{
			Job:         job,
			OutputName:  outName,
			Format:      m.Format,
			Bytes:       totalBytes,
			Digest:      digest,
			Previewable: false,
		}, nil
	}

	raw, size, err := e.readValidatedOutput(job, j.Version, cand, hasCand, val, hasVal, delivery, hasDel)
	if err != nil {
		return OutputPreview{}, err
	}
	if size > 0 {
		totalBytes = size
	}

	truncated := len(raw) > MaxOutputPreviewBytes
	if truncated {
		raw = raw[:MaxOutputPreviewBytes]
		for len(raw) > 0 && !utf8.Valid(raw) {
			raw = raw[:len(raw)-1]
		}
	}
	if !utf8.Valid(raw) {
		return OutputPreview{
			Job:         job,
			OutputName:  outName,
			Format:      m.Format,
			Bytes:       totalBytes,
			Digest:      digest,
			Previewable: false,
		}, nil
	}
	return OutputPreview{
		Job:         job,
		OutputName:  outName,
		Format:      m.Format,
		Text:        string(raw),
		Truncated:   truncated,
		Bytes:       totalBytes,
		Digest:      digest,
		Previewable: true,
	}, nil
}

func (e *Engine) readValidatedOutput(job string, version uint64, cand export.Candidate, hasCand bool, val validate.Result, hasVal bool, del publish.Delivery, hasDel bool) ([]byte, int64, error) {
	// Primary source: the encrypted validated candidate stored in the workspace.
	if hasCand && hasVal && cand.Resource != "" && cand.Digest == val.Candidate {
		attemptID := "opv_" + randomID()
		a := kernel.AttemptRef{
			JobID:           job,
			AttemptID:       attemptID,
			OwnerGeneration: e.ws.Generation(),
			JobVersion:      version,
		}
		e.pv.mu.Lock()
		e.pv.running[job] = attemptID
		e.pv.mu.Unlock()
		g, err := e.refs.IssueRead(a, cand.Resource)
		if err == nil {
			rd, _, perr := g.Plaintext()
			if perr == nil {
				raw, rerr := io.ReadAll(io.LimitReader(rd, MaxOutputPreviewBytes+1))
				e.refs.Revoke(a)
				e.pv.mu.Lock()
				delete(e.pv.running, job)
				e.pv.mu.Unlock()
				if rerr == nil {
					size := cand.Bytes
					if size == 0 {
						size = int64(len(raw))
					}
					return raw, size, nil
				}
			} else {
				e.refs.Revoke(a)
				e.pv.mu.Lock()
				delete(e.pv.running, job)
				e.pv.mu.Unlock()
			}
		} else {
			e.pv.mu.Lock()
			delete(e.pv.running, job)
			e.pv.mu.Unlock()
		}
	}

	// Fallback: the job's own recorded delivery file if the workspace candidate was purged.
	if hasDel && del.Dir != "" && publish.ValidName(del.Name) && filepath.IsAbs(del.Dir) {
		p := filepath.Join(del.Dir, del.Name)
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			return nil, 0, ErrNotFound
		}
		f, err := os.Open(p)
		if err != nil {
			return nil, 0, ErrNotFound
		}
		defer f.Close()
		raw, err := io.ReadAll(io.LimitReader(f, MaxOutputPreviewBytes+1))
		if err != nil {
			return nil, 0, errors.New("OUTPUT_UNREADABLE")
		}
		if del.Digest != "" {
			h := sha256.New()
			h.Write(raw)
			if len(raw) > MaxOutputPreviewBytes {
				if _, err := io.Copy(h, f); err != nil {
					return nil, 0, errors.New("OUTPUT_UNREADABLE")
				}
			}
			if "sha256:"+hex.EncodeToString(h.Sum(nil)) != del.Digest {
				return nil, 0, errors.New("OUTPUT_DIGEST_MISMATCH")
			}
		}
		return raw, fi.Size(), nil
	}

	return nil, 0, ErrNotFound
}
