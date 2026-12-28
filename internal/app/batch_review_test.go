//go:build darwin

package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBatchGroupKeyAndSampleHelpers(t *testing.T) {
	if _, _, err := parseBatchGroupKey(""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty key: %v", err)
	}
	if _, _, err := parseBatchGroupKey("phone:not-hex"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad hex with cat: %v", err)
	}
	if _, _, err := parseBatchGroupKey(":deadbeef"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty cat: %v", err)
	}
	if _, _, err := parseBatchGroupKey("not-hex"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad raw hex: %v", err)
	}
	cat, mac, err := parseBatchGroupKey("phone:DEADBEEF")
	if err != nil || cat != "phone" || mac != "deadbeef" {
		t.Fatalf("cat=%q mac=%q err=%v", cat, mac, err)
	}
	cat, mac, err = parseBatchGroupKey("DEADBEEF")
	if err != nil || cat != "" || mac != "deadbeef" {
		t.Fatalf("raw cat=%q mac=%q err=%v", cat, mac, err)
	}

	long := strings.Repeat("星", maxGroupSampleRunes+10)
	got := formatGroupSample("  " + long + "\n\t  ")
	if !strings.HasSuffix(got, "…") || len([]rune(got)) != maxGroupSampleRunes+1 {
		t.Fatalf("bounded sample: %q (runes=%d)", got, len([]rune(got)))
	}
	if s := formatGroupSample("a\n\t  b"); s != "a b" {
		t.Fatalf("whitespace collapse: %q", s)
	}
}

func TestBatchGroupsAndDecideBatchGroupSkipsClosedFiles(t *testing.T) {
	ws, in, out := filepath.Join(t.TempDir(), "ws"), t.TempDir(), t.TempDir()
	e := openEngine(t, ws, &memKey{}, true)
	defer e.Close()

	// a.txt & b.txt include a suspect ID checksum (110101199003074518) so they pause in awaiting_review,
	// while c.txt has only valid phone findings so it runs straight to completed (DECISIONS_CLOSED).
	fileData := map[string]string{
		"a.txt": "联系人 13812345678 再次 13812345678 疑似证件 110101199003074518\n",
		"b.txt": "电话 13812345678 疑似证件 110101199003074518\n",
		"c.txt": "纯电话 13812345678\n",
	}
	var paths []string
	for _, n := range []string{"a.txt", "b.txt", "c.txt"} {
		p := filepath.Join(in, n)
		if err := os.WriteFile(p, []byte(fileData[n]), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}

	ctx := t.Context()
	st, err := e.Import(ctx, ImportRequest{Kind: "batch", Files: paths, OutputDir: out})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(ctx, StartRequest{Batch: st.ID, Authorize: true}); err != nil {
		t.Fatal(err)
	}
	st, err = e.Wait(ctx, st.ID)
	if err != nil {
		t.Fatal(err)
	}

	var reviewJobs []string
	var closedJob string
	for _, f := range st.Files {
		switch f.State {
		case "awaiting_review":
			reviewJobs = append(reviewJobs, f.ID)
		case "completed":
			closedJob = f.ID
		}
	}
	if len(reviewJobs) != 2 || closedJob == "" {
		t.Fatalf("expected 2 awaiting_review and 1 completed file, got: %+v", st.Files)
	}

	// BatchGroups aggregates only active/reviewable files (excludes completed c.txt).
	groups, err := e.BatchGroups(ctx, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	var phoneGroup *BatchValueGroup
	for i := range groups {
		if groups[i].Category == "phone" && groups[i].Sample == "13812345678" {
			phoneGroup = &groups[i]
			break
		}
	}
	if phoneGroup == nil {
		t.Fatalf("missing phone group in %+v", groups)
	}
	if phoneGroup.Count != 3 || phoneGroup.Files != 2 || phoneGroup.Pending != 3 || phoneGroup.Decision != "redact" || len(phoneGroup.JobIDs) != 2 {
		t.Fatalf("unexpected phone group: %+v", phoneGroup)
	}
	for _, id := range phoneGroup.JobIDs {
		if id == closedJob {
			t.Fatalf("completed job %s must not appear in active BatchGroups: %+v", closedJob, phoneGroup.JobIDs)
		}
	}

	// DecideBatchGroup(keep=true): updates the 2 eligible files (3 findings) and cleanly skips completed c.txt.
	res, err := e.DecideBatchGroup(ctx, st.ID, phoneGroup.Key, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied != 2 || res.AppliedFindings != 3 || res.Skipped != 1 {
		t.Fatalf("DecideBatchGroup(keep=true) = %+v, want {Applied:2 AppliedFindings:3 Skipped:1}", res)
	}
	if _, err := e.Wait(ctx, st.ID); err != nil {
		t.Fatal(err)
	}

	// Groups now show keep with 0 pending.
	groups, err = e.BatchGroups(ctx, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	phoneGroup = nil
	for i := range groups {
		if groups[i].Category == "phone" && groups[i].Sample == "13812345678" {
			phoneGroup = &groups[i]
			break
		}
	}
	if phoneGroup == nil || phoneGroup.Decision != "keep" || phoneGroup.Pending != 0 {
		t.Fatalf("expected keep/pending=0 after bulk keep, got: %+v", phoneGroup)
	}

	// Change one phone finding in the first review job back to redact -> group becomes "mixed".
	fs, err := e.Findings(ctx, reviewJobs[0], 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var onePhone int64
	for _, f := range fs {
		if f.Category == "phone" {
			onePhone = f.ID
			break
		}
	}
	if onePhone == 0 {
		t.Fatalf("no phone finding in %s: %+v", reviewJobs[0], fs)
	}
	if err := e.DecideFinding(ctx, reviewJobs[0], onePhone, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Wait(ctx, st.ID); err != nil {
		t.Fatal(err)
	}
	groups, err = e.BatchGroups(ctx, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	phoneGroup = nil
	for i := range groups {
		if groups[i].Category == "phone" && groups[i].Sample == "13812345678" {
			phoneGroup = &groups[i]
			break
		}
	}
	if phoneGroup == nil || phoneGroup.Decision != "mixed" {
		t.Fatalf("expected mixed decision, got: %+v", phoneGroup)
	}

	// Bulk redact restores all eligible occurrences to redact and still skips closed c.txt.
	res, err = e.DecideBatchGroup(ctx, st.ID, phoneGroup.Key, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied != 2 || res.AppliedFindings != 3 || res.Skipped != 1 {
		t.Fatalf("DecideBatchGroup(keep=false) = %+v", res)
	}
	if _, err := e.Wait(ctx, st.ID); err != nil {
		t.Fatal(err)
	}
	groups, err = e.BatchGroups(ctx, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	phoneGroup = nil
	for i := range groups {
		if groups[i].Category == "phone" && groups[i].Sample == "13812345678" {
			phoneGroup = &groups[i]
			break
		}
	}
	if phoneGroup == nil || phoneGroup.Decision != "redact" || phoneGroup.Pending != 0 {
		t.Fatalf("expected redact/pending=0 after bulk redact, got: %+v", phoneGroup)
	}

	// Error cases.
	if _, err := e.BatchGroups(ctx, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty batch: %v", err)
	}
	if _, err := e.BatchGroups(ctx, "b9999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing batch: %v", err)
	}
	if _, err := e.DecideBatchGroup(ctx, "b9999", phoneGroup.Key, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing batch decide: %v", err)
	}
	if _, err := e.DecideBatchGroup(ctx, st.ID, "invalid-key", true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid key decide: %v", err)
	}
}
