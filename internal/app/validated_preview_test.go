//go:build darwin

package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jorben/tacet/internal/export"
	"github.com/jorben/tacet/internal/store"
)

func TestOutputPreviewReadsValidatedOutputAndNeverLeaksPaths(t *testing.T) {
	ws, in, out := filepath.Join(t.TempDir(), "ws"), t.TempDir(), t.TempDir()
	e := openEngine(t, ws, &memKey{}, true)
	defer e.Close()

	srcPath := filepath.Join(in, "secret-source-name.txt")
	if err := os.WriteFile(srcPath, []byte("联系人 13812345678\n邮箱 alice@example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	st, err := e.Import(ctx, ImportRequest{Kind: "quick", Files: []string{srcPath}, OutputDir: out})
	if err != nil {
		t.Fatal(err)
	}
	jobID := st.Files[0].ID

	// Not completed yet -> refused.
	if _, err := e.OutputPreview(ctx, jobID); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("preview before completion = %v, want ErrNotAllowed", err)
	}

	// Start without publish grant -> ready_to_publish must also be refused until completed.
	if err := e.Start(ctx, StartRequest{Batch: st.ID, Authorize: false}); err != nil {
		t.Fatal(err)
	}
	st, err = e.Wait(ctx, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Files[0].State != "ready_to_publish" {
		t.Fatalf("expected ready_to_publish, got %+v", st.Files[0])
	}
	if _, err := e.OutputPreview(ctx, jobID); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("preview while ready_to_publish = %v, want ErrNotAllowed", err)
	}

	// Authorize publish and wait for completion.
	if err := e.Publish(ctx, st.ID, false, ""); err != nil {
		t.Fatal(err)
	}
	st, err = e.Wait(ctx, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Files[0].State != "completed" {
		t.Fatalf("expected completed, got %+v", st.Files[0])
	}

	pv, err := e.OutputPreview(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if !pv.Previewable || pv.Truncated || pv.Format != "txt" || pv.Job != jobID {
		t.Fatalf("unexpected preview metadata: %+v", pv)
	}
	if !strings.HasPrefix(pv.Digest, "sha256:") || pv.Bytes <= 0 || pv.OutputName != st.Files[0].Output {
		t.Fatalf("unexpected digest/name/bytes: %+v (file=%+v)", pv, st.Files[0])
	}
	if strings.Contains(pv.Text, "13812345678") || strings.Contains(pv.Text, "alice@example.com") {
		t.Fatalf("validated preview leaked original secrets: %q", pv.Text)
	}
	// Must match the exact delivered output file on disk.
	deliveredBytes, err := os.ReadFile(filepath.Join(out, pv.OutputName))
	if err != nil {
		t.Fatal(err)
	}
	if pv.Text != string(deliveredBytes) {
		t.Fatalf("preview text %q != delivered output %q", pv.Text, string(deliveredBytes))
	}
	// Must never expose filesystem paths.
	raw, _ := json.Marshal(pv)
	if strings.Contains(string(raw), in) || strings.Contains(string(raw), out) || strings.Contains(string(raw), ws) || strings.Contains(string(raw), "secret-source-name") {
		t.Fatalf("OutputPreview leaked filesystem path: %s", string(raw))
	}

	// After CleanFile purges the job's workspace data, OutputPreview refuses cleanly instead of reading arbitrary disk files.
	if err := e.CleanFile(ctx, jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.OutputPreview(ctx, jobID); !errors.Is(err, ErrNotReady) {
		t.Fatalf("preview after CleanFile = %v, want ErrNotReady", err)
	}

	// Reject empty and arbitrary/path-like job IDs.
	if _, err := e.OutputPreview(ctx, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty job: %v", err)
	}
	if _, err := e.OutputPreview(ctx, "../../etc/passwd"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("path traversal job: %v", err)
	}
}

func TestOutputPreviewTruncatesLargeUTF8Cleanly(t *testing.T) {
	ws, in, out := filepath.Join(t.TempDir(), "ws"), t.TempDir(), t.TempDir()
	e := openEngine(t, ws, &memKey{}, true)
	defer e.Close()

	// Build a UTF-8 file slightly over 512 KiB using 3-byte Chinese characters in ~4 KiB paragraphs
	// so truncation hits mid-rune if naive while keeping unit count modest.
	para := strings.Repeat("安全正文内容", 200) + "\n"
	content := "联系人电话 13812345678。\n" + strings.Repeat(para, (MaxOutputPreviewBytes/len(para))+5)
	srcPath := filepath.Join(in, "large.txt")
	if err := os.WriteFile(srcPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	st, err := e.Import(ctx, ImportRequest{Kind: "quick", Files: []string{srcPath}, OutputDir: out})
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
	if st.Files[0].State != "completed" {
		t.Fatalf("expected completed, got %+v", st.Files[0])
	}

	pv, err := e.OutputPreview(ctx, st.Files[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if !pv.Previewable || !pv.Truncated {
		t.Fatalf("expected Previewable=true Truncated=true: bytes=%d truncated=%v", pv.Bytes, pv.Truncated)
	}
	if len(pv.Text) > MaxOutputPreviewBytes || len(pv.Text) < MaxOutputPreviewBytes-4 {
		t.Fatalf("unexpected truncated length %d (limit %d)", len(pv.Text), MaxOutputPreviewBytes)
	}
	if !utf8.ValidString(pv.Text) {
		t.Fatal("truncated preview is not valid UTF-8")
	}
	if strings.Contains(pv.Text, "13812345678") {
		t.Fatal("truncated preview leaked phone number")
	}

	// Remove the workspace candidate registration so OutputPreview exercises the fallback delivery path
	// for a >512 KiB file, verifying full-file SHA-256 digest checks both before and after tampering past 512 KiB.
	jobID := st.Files[0].ID
	if err := e.ws.Commit(ctx, func(tx store.Tx) error { return (export.Repository{}).Purge(tx, jobID) }); err != nil {
		t.Fatal(err)
	}
	pvFallback, err := e.OutputPreview(ctx, jobID)
	if err != nil {
		t.Fatalf("intact >512 KiB fallback delivery failed: %v", err)
	}
	if !pvFallback.Previewable || !pvFallback.Truncated || pvFallback.Text != pv.Text {
		t.Fatalf("fallback preview mismatch: truncated=%v previewable=%v", pvFallback.Truncated, pvFallback.Previewable)
	}

	deliveredPath := filepath.Join(out, pv.OutputName)
	data, err := os.ReadFile(deliveredPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) <= MaxOutputPreviewBytes {
		t.Fatalf("expected delivered file > %d bytes, got %d", MaxOutputPreviewBytes, len(data))
	}
	// Flip the final byte (well past the 512 KiB preview window).
	data[len(data)-1] ^= 0x01
	if err := os.WriteFile(deliveredPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.OutputPreview(ctx, jobID); err == nil || err.Error() != "OUTPUT_DIGEST_MISMATCH" {
		t.Fatalf("tampered >512 KiB fallback delivery = %v, want OUTPUT_DIGEST_MISMATCH", err)
	}
}

func TestIsTextPreviewFormat(t *testing.T) {
	for _, ext := range []string{"txt", "md", "log", "csv", "json", "jsonl", "TXT"} {
		if !isTextPreviewFormat(ext) {
			t.Errorf("expected %q previewable", ext)
		}
	}
	for _, ext := range []string{"docx", "pdf", "xlsx", "png", ""} {
		if isTextPreviewFormat(ext) {
			t.Errorf("expected %q not previewable", ext)
		}
	}
}
