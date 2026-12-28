//go:build darwin

package app

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jorben/tacet/internal/platform"
	"github.com/jorben/tacet/internal/testenv"
)

// TestNativeFormatsRunWithZeroPythonSpawns verifies that lightweight formats
// (txt, md, log, csv, json, jsonl) execute preflight, extractDetect, export,
// and validate entirely in-process via nativefmt with zero Python subprocesses.
func TestNativeFormatsRunWithZeroPythonSpawns(t *testing.T) {
	r, py := root(t)
	dir := t.TempDir()
	spawnLog := filepath.Join(dir, "spawns.log")
	wrapper := filepath.Join(dir, "counting-python")
	script := "#!" + py + " -I\n" +
		"import os, sys\n" +
		"with open(" + strconv.Quote(spawnLog) + ", 'a') as f:\n" +
		"    f.write(' '.join(sys.argv[1:]) + '\\n')\n" +
		"os.execv(" + strconv.Quote(py) + ", [" + strconv.Quote(py) + "] + sys.argv[1:])\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	ws, in, out := filepath.Join(t.TempDir(), "ws"), t.TempDir(), t.TempDir()
	e := openEngineWith(t, ws, &memKey{}, true, func(o *Options) {
		o.Python = wrapper
		o.Plugins = []Builtin{
			builtin(t, r, "format-text", "tacet_format_text", "txt", "md", "log"),
			builtin(t, r, "format-csv", "tacet_format_csv", "csv"),
			builtin(t, r, "format-json", "tacet_format_json", "json", "jsonl"),
		}
	})
	defer e.Close()

	samples := map[string]string{
		"a.txt":   "请联系 13812345678 邮箱 a@corp.cn\n",
		"b.md":    "# 标题\n联系电话：13900139000\n",
		"c.log":   "2026-01-01 INFO user phone=13700137000\n",
		"d.csv":   "name,phone\nAlice,13600136000\n",
		"e.json":  `{"phone":"13500135000","email":"e@corp.cn"}` + "\n",
		"f.jsonl": "{\"phone\":\"13400134000\"}\n{\"phone\":\"13300133000\"}\n",
	}
	var paths []string
	for name, content := range samples {
		p := filepath.Join(in, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}

	ctx := t.Context()
	st, err := e.Import(ctx, ImportRequest{Kind: "batch", Files: paths, OutputDir: out, Preset: PresetID})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.Start(ctx, StartRequest{Batch: st.ID, Preset: PresetID, Authorize: true}); err != nil {
		t.Fatal(err)
	}
	st, err = e.Wait(ctx, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Delivered != len(samples) || st.ExitCode != 0 {
		t.Fatalf("expected all %d native files delivered, got %+v", len(samples), st)
	}
	for _, f := range st.Files {
		raw, err := os.ReadFile(filepath.Join(out, f.Output))
		if err != nil {
			t.Fatalf("read output %s: %v", f.Output, err)
		}
		if strings.Contains(string(raw), "13812345678") ||
			strings.Contains(string(raw), "13900139000") ||
			strings.Contains(string(raw), "13700137000") ||
			strings.Contains(string(raw), "13600136000") ||
			strings.Contains(string(raw), "13500135000") ||
			strings.Contains(string(raw), "13400134000") {
			t.Fatalf("output %s still contains unredacted phone: %q", f.Output, string(raw))
		}
	}
	if spawns := starts(t, spawnLog); len(spawns) != 0 {
		t.Fatalf("expected 0 Python spawns for lightweight formats, got %d: %q", len(spawns), spawns)
	}
	if stats := e.formatPool.Stats(); stats.Misses != 0 || stats.Hits != 0 {
		t.Fatalf("expected formatPool unused for native formats, got %+v", stats)
	}
}

// TestPDFPreviewUsesPooledWorkerAndPrefetchesNextPage verifies that PDF stages
// and PagePreview reuse a pooled sandboxed format-pdf worker via ResourceProxy,
// prefetch page+1 asynchronously into the 96 MiB cache, and reap cleanly on Close.
func TestPDFPreviewUsesPooledWorkerAndPrefetchesNextPage(t *testing.T) {
	r, py := root(t)
	ws, in, out := filepath.Join(t.TempDir(), "ws"), t.TempDir(), t.TempDir()
	pdf := filepath.Join(in, "two_pages.pdf")
	if o, err := exec.Command(py, "-X", "utf8", "-c", pdfFixture, filepath.Join(r, "python", "tests"), pdf).CombinedOutput(); err != nil {
		testenv.Missing(t, "pdf fixture: %v %s", err, o)
	}

	e := openEngine(t, ws, &memKey{}, true)
	ctx := t.Context()
	st, err := e.Import(ctx, ImportRequest{Kind: "batch", Files: []string{pdf}, OutputDir: out, Preset: PresetID})
	if err != nil {
		e.Close()
		t.Fatal(err)
	}
	if err = e.Start(ctx, StartRequest{Batch: st.ID, Preset: PresetID}); err != nil {
		e.Close()
		t.Fatal(err)
	}
	st, err = e.Wait(ctx, st.ID)
	if err != nil || len(st.Files) != 1 || (st.Files[0].State != "awaiting_review" && st.Files[0].State != "ready_to_publish") {
		e.Close()
		t.Fatalf("expected PDF awaiting_review/ready_to_publish, got %+v %v", st, err)
	}

	// Render page 1: must reuse the pooled format-pdf worker and schedule async prefetch of page 2.
	pp1, err := e.PagePreview(ctx, st.Files[0].ID, 1, 100)
	if err != nil {
		e.Close()
		t.Fatalf("PagePreview page 1: %v", err)
	}
	if pp1.Page != 1 || pp1.Pages < 2 {
		e.Close()
		t.Fatalf("expected multi-page PDF, got %+v", pp1)
	}
	if png, ok := e.PreviewImage(pp1.Image); !ok || len(png) == 0 {
		e.Close()
		t.Fatal("missing page 1 PNG in preview cache")
	}

	// Wait until background prefetch populates page 2 in e.pv.images.
	eventually(t, "page 2 prefetched into cache", func() bool {
		e.pv.mu.Lock()
		defer e.pv.mu.Unlock()
		for _, c := range e.pv.images {
			if c.page.Job == st.Files[0].ID && c.page.Page == 2 {
				return true
			}
		}
		return false
	})

	// format-pdf worker must have been reused (hits >= 2 across preflight/extract/page1/page2).
	beforeP2 := e.formatPool.Stats()
	if beforeP2.Hits < 2 {
		e.Close()
		t.Fatalf("expected pooled format-pdf worker reuse (hits>=2), got %+v", beforeP2)
	}

	// Requesting page 2 must hit the prefetched cache without touching formatPool!
	pp2, err := e.PagePreview(ctx, st.Files[0].ID, 2, 100)
	if err != nil || pp2.Page != 2 {
		e.Close()
		t.Fatalf("PagePreview page 2: %+v %v", pp2, err)
	}
	afterP2 := e.formatPool.Stats()
	if afterP2.Hits != beforeP2.Hits || afterP2.Misses != beforeP2.Misses {
		e.Close()
		t.Fatalf("expected page 2 served from prefetch cache without worker acquire: before=%+v after=%+v", beforeP2, afterP2)
	}

	// Close must shut down pools, stop prefetch, and leave zero worker processes.
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if stats := e.formatPool.Stats(); stats.Total != 0 || stats.Active != 0 || stats.Idle != 0 {
		t.Fatalf("formatPool not empty after Close: %+v", stats)
	}
	if n, err := platform.ReapMarkedPrefix(e.markerPrefix()); err != nil || n != 0 {
		t.Fatalf("worker processes leaked after Close: n=%d err=%v", n, err)
	}
}

// TestProjectionStatusAndFilesPaginationParity verifies that Status and Files
// driven by query.Projection match exact BatchStatus/FileStatus semantics and
// offset pagination without off-by-one errors.
func TestProjectionStatusAndFilesPaginationParity(t *testing.T) {
	ws, in, out := filepath.Join(t.TempDir(), "ws"), t.TempDir(), t.TempDir()
	e := openEngine(t, ws, &memKey{}, true)
	defer e.Close()

	var paths []string
	for i := 0; i < 5; i++ {
		p := filepath.Join(in, fmt.Sprintf("f%d.txt", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("文件%d 电话 1380000000%d\n", i, i)), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	ctx := t.Context()
	st, err := e.Import(ctx, ImportRequest{Kind: "batch", Files: paths, OutputDir: out, Preset: PresetID})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.Start(ctx, StartRequest{Batch: st.ID, Preset: PresetID, Authorize: true}); err != nil {
		t.Fatal(err)
	}
	if _, err = e.Wait(ctx, st.ID); err != nil {
		t.Fatal(err)
	}

	limited, err := e.Status(ctx, st.ID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if limited.Total != 5 || !limited.Truncated || len(limited.Files) != 2 || limited.Delivered != 5 || limited.Phase != "all_delivered" || limited.ExitCode != 0 {
		t.Fatalf("unexpected truncated Status: %+v", limited)
	}
	if limited.Counts["completed_per_policy"] != 5 {
		t.Fatalf("unexpected Status.Counts: %+v", limited.Counts)
	}

	var gotNames []string
	for off := 0; off < 5; off += 2 {
		page, err := e.Files(ctx, st.ID, off, 2)
		if err != nil {
			t.Fatalf("Files offset %d: %v", off, err)
		}
		for _, f := range page {
			gotNames = append(gotNames, f.Name)
		}
	}
	wantNames := []string{"f0001", "f0002", "f0003", "f0004", "f0005"}
	if strings.Join(gotNames, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("Files pagination got %v, want %v", gotNames, wantNames)
	}
}
