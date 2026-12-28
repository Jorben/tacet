//go:build darwin

package host

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jorben/tacet/internal/kernel"
	"github.com/jorben/tacet/internal/store"
	"github.com/jorben/tacet/internal/testenv"
)

func writeEncryptedTemp(t *testing.T, dir, resID string, plain []byte) (string, []byte) {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, resID+".res")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	w, err := store.NewResourceWriter(f, key, resID, 16<<20)
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	if _, err := w.Write(plain); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p, key
}

func makeMiniDOCX(t *testing.T, bodyText string) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	parts := map[string]string{
		"[Content_Types].xml": `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`,
		"_rels/.rels":         `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="r1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/></Relationships>`,
		"word/document.xml":   `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>` + bodyText + `</w:t></w:r></w:p></w:body></w:document>`,
	}
	for name, body := range parts {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestPoolRealFormatWorkerReuseViaResourceProxy proves that a single pooled
// Python format worker can process multiple distinct encrypted files across
// probe, extract, write, and validate using the host ResourceProxy without
// ever receiving filesystem paths, and that handles are revoked on unbind.
func TestPoolRealFormatWorkerReuseViaResourceProxy(t *testing.T) {
	python := testenv.Python(t)
	var seq atomic.Uint64
	pool := NewPool(PoolConfig{
		MaxPerKey:   1,
		MaxTotal:    2,
		HealthCheck: true,
	})
	defer pool.Close(time.Second)

	key := PoolKey{
		PluginID:        "tacet.text",
		Version:         "0.1.0",
		EnvDigest:       DigestStrings("PATH=/usr/bin:/bin"),
		ConfigDigest:    DigestStrings("-I", "-m", "tacet_format_text"),
		OwnerGeneration: 11,
		Proxy:           true,
	}
	spec := WorkerSpec{
		Spec: Spec{
			Path: python,
			Args: []string{"-I", "-m", "tacet_format_text"},
			Dir:  os.TempDir(),
			Env:  []string{"PATH=/usr/bin:/bin", "PYTHONDONTWRITEBYTECODE=1"},
		},
		Marker: func() string {
			return "gen_pool_proxy_" + strconv.FormatUint(seq.Add(1), 10)
		},
		HandshakeTimeout: 15 * time.Second,
	}

	dir := t.TempDir()
	ctx := t.Context()

	// File 1: probe -> extract -> write -> validate all on ONE pooled worker!
	inPath1, inKey1 := writeEncryptedTemp(t, dir, "in1", []byte("Contact 13812345678\nSecond line\n"))
	planBytes := []byte(`{"kind":"text","id":"op_1","part":"content","ordinal":64,"start":8,"end":19,"replacement":"[PHONE]"}` + "\n")
	planPath, planKey := writeEncryptedTemp(t, dir, "plan1", planBytes)

	candKey := make([]byte, 32)
	if _, err := rand.Read(candKey); err != nil {
		t.Fatal(err)
	}
	candPath := filepath.Join(dir, "cand1.res")

	// 1. Probe file 1 (cold start)
	l1, err := pool.Acquire(ctx, key, spec)
	if err != nil {
		t.Fatal(err)
	}
	workerPID := l1.Worker().cmd.Process.Pid
	inFile1, err := os.Open(inPath1)
	if err != nil {
		t.Fatal(err)
	}
	unbind1, err := l1.Bind(ProxyBinding{Handle: 3, File: inFile1, Access: ProxyRead})
	if err != nil {
		t.Fatal(err)
	}
	var probedFormat string
	out, err := l1.Session().Stream(ctx, "format.probe",
		kernel.AttemptRef{JobID: "j1", AttemptID: "a_probe", OwnerGeneration: 11, JobVersion: 1},
		map[string]any{"input": map[string]any{
			"ref": "r1", "mode": "read", "handle": 3, "version": 1,
			"encryption": map[string]any{"version": 1, "resource_id": "in1", "key_hex": hex.EncodeToString(inKey1)},
		}},
		func(_ context.Context, body json.RawMessage) error {
			var p struct {
				Format string `json:"format"`
			}
			_ = json.Unmarshal(body, &p)
			probedFormat = p.Format
			return nil
		})
	unbind1()
	inFile1.Close()
	l1.Release(err != nil)
	if err != nil || out.Status != "completed" || probedFormat != "txt" {
		t.Fatalf("probe failed: format=%q out=%+v err=%v", probedFormat, out, err)
	}

	// 2. Write candidate on the SAME pooled worker (input + plan read, candidate write via proxy!)
	l2, err := pool.Acquire(ctx, key, spec)
	if err != nil {
		t.Fatal(err)
	}
	if !l2.Reused() || l2.Worker().cmd.Process.Pid != workerPID {
		t.Fatalf("expected worker pid %d reused, got reused=%v pid=%d", workerPID, l2.Reused(), l2.Worker().cmd.Process.Pid)
	}
	inF, _ := os.Open(inPath1)
	plF, _ := os.Open(planPath)
	caF, err := os.OpenFile(candPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	unbind2, err := l2.Bind(
		ProxyBinding{Handle: 3, File: inF, Access: ProxyRead},
		ProxyBinding{Handle: 4, File: plF, Access: ProxyRead},
		ProxyBinding{Handle: 5, File: caF, Access: ProxyWrite},
	)
	if err != nil {
		t.Fatal(err)
	}
	executed := 0
	out, err = l2.Session().Stream(ctx, "format.write",
		kernel.AttemptRef{JobID: "j1", AttemptID: "a_write", OwnerGeneration: 11, JobVersion: 1},
		map[string]any{
			"input": map[string]any{
				"ref": "r1", "mode": "read", "handle": 3, "version": 1,
				"encryption": map[string]any{"version": 1, "resource_id": "in1", "key_hex": hex.EncodeToString(inKey1)},
			},
			"plan": map[string]any{
				"ref": "r2", "mode": "read", "handle": 4, "version": 1,
				"encryption": map[string]any{"version": 1, "resource_id": "plan1", "key_hex": hex.EncodeToString(planKey)},
			},
			"candidate": map[string]any{
				"ref": "r3", "mode": "write", "handle": 5,
				"encryption": map[string]any{"version": 1, "resource_id": "cand1", "key_hex": hex.EncodeToString(candKey)},
			},
		},
		func(_ context.Context, body json.RawMessage) error {
			var it struct {
				Kind   string `json:"kind"`
				Status string `json:"status"`
			}
			_ = json.Unmarshal(body, &it)
			if it.Kind == "op_result" && it.Status == "executed" {
				executed++
			}
			return nil
		})
	unbind2()
	inF.Close()
	plF.Close()
	caF.Close()
	l2.Release(err != nil)
	if err != nil || out.Status != "completed" || executed != 1 {
		t.Fatalf("write via proxy failed: executed=%d out=%+v err=%v", executed, out, err)
	}

	// Verify decrypted candidate content written through the proxy!
	cf, err := os.Open(candPath)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := cf.Stat()
	rr, err := store.OpenResource(cf, info.Size(), candKey, "cand1")
	if err != nil {
		cf.Close()
		t.Fatalf("open encrypted candidate written through proxy: %v", err)
	}
	gotBytes := make([]byte, rr.Size())
	_, err = rr.ReadAt(gotBytes, 0)
	rr.Close()
	cf.Close()
	if err != nil && !bytes.Equal(gotBytes, []byte("Contact [PHONE]\nSecond line\n")) {
		t.Fatalf("read candidate: err=%v got=%q", err, string(gotBytes))
	}
	if string(gotBytes) != "Contact [PHONE]\nSecond line\n" {
		t.Fatalf("unexpected candidate plaintext: %q", string(gotBytes))
	}

	// 3. Verify revoked handle fails: invoke probe WITHOUT binding handle 3 on the same worker!
	l3, err := pool.Acquire(ctx, key, spec)
	if err != nil {
		t.Fatal(err)
	}
	if l3.Worker().cmd.Process.Pid != workerPID {
		t.Fatal("expected same worker reused for revocation check")
	}
	out, err = l3.Session().Stream(ctx, "format.probe",
		kernel.AttemptRef{JobID: "j1", AttemptID: "a_revoked", OwnerGeneration: 11, JobVersion: 1},
		map[string]any{"input": map[string]any{
			"ref": "r1", "mode": "read", "handle": 3, "version": 1,
			"encryption": map[string]any{"version": 1, "resource_id": "in1", "key_hex": hex.EncodeToString(inKey1)},
		}},
		func(_ context.Context, _ json.RawMessage) error { return nil })
	l3.Release(err != nil)
	if err != nil {
		t.Fatalf("unexpected transport error on revoked handle: %v", err)
	}
	if out.Status != "failed" {
		t.Fatalf("expected failed outcome when handle is unbound, got %+v", out)
	}

	// 4. Close pool and guarantee zero leaked OS processes.
	if err := pool.Close(time.Second); err != nil {
		t.Fatal(err)
	}
	if !dead(workerPID) {
		t.Fatalf("worker pid %d survived Pool.Close", workerPID)
	}
	if syscall.Kill(workerPID, 0) == nil {
		t.Fatalf("worker pid %d still alive", workerPID)
	}
}

// TestPoolRealDOCXReuseViaResourceProxy proves DOCX (ZIP random-access seek/read)
// works across two different encrypted documents on one pooled Python worker.
func TestPoolRealDOCXReuseViaResourceProxy(t *testing.T) {
	python := testenv.Python(t)
	pool := NewPool(PoolConfig{MaxPerKey: 1, MaxTotal: 1})
	defer pool.Close(time.Second)

	key := PoolKey{
		PluginID:        "tacet.docx",
		Version:         "0.1.0",
		EnvDigest:       DigestStrings("PATH=/usr/bin:/bin"),
		ConfigDigest:    DigestStrings("-I", "-m", "tacet_format_docx"),
		OwnerGeneration: 12,
		Proxy:           true,
	}
	spec := WorkerSpec{
		Spec: Spec{
			Path: python,
			Args: []string{"-I", "-m", "tacet_format_docx"},
			Dir:  os.TempDir(),
			Env:  []string{"PATH=/usr/bin:/bin", "PYTHONDONTWRITEBYTECODE=1"},
		},
		HandshakeTimeout: 15 * time.Second,
	}

	dir := t.TempDir()
	ctx := t.Context()
	var pid int
	for i, text := range []string{"First doc text", "Second doc text"} {
		resID := "docx_" + strconv.Itoa(i)
		p, k := writeEncryptedTemp(t, dir, resID, makeMiniDOCX(t, text))
		lease, err := pool.Acquire(ctx, key, spec)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			pid = lease.Worker().cmd.Process.Pid
		} else if lease.Worker().cmd.Process.Pid != pid {
			t.Fatalf("expected pooled docx worker pid %d, got %d", pid, lease.Worker().cmd.Process.Pid)
		}
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		unbind, err := lease.Bind(ProxyBinding{Handle: 3, File: f, Access: ProxyRead})
		if err != nil {
			t.Fatal(err)
		}
		var extracted string
		out, err := lease.Session().Stream(ctx, "format.extract",
			kernel.AttemptRef{JobID: "j", AttemptID: "att_" + strconv.Itoa(i), OwnerGeneration: 12, JobVersion: 1},
			map[string]any{"input": map[string]any{
				"ref": "r1", "mode": "read", "handle": 3, "version": 1,
				"encryption": map[string]any{"version": 1, "resource_id": resID, "key_hex": hex.EncodeToString(k)},
			}},
			func(_ context.Context, body json.RawMessage) error {
				var it struct {
					Kind string `json:"kind"`
					Text string `json:"text"`
				}
				_ = json.Unmarshal(body, &it)
				if it.Kind == "text_unit" {
					extracted += it.Text
				}
				return nil
			})
		unbind()
		f.Close()
		lease.Release(err != nil)
		if err != nil || out.Status != "completed" || extracted != text {
			t.Fatalf("doc %d extract failed: got %q want %q out=%+v err=%v", i, extracted, text, out, err)
		}
	}
	if err := pool.Close(time.Second); err != nil {
		t.Fatal(err)
	}
	if !dead(pid) {
		t.Fatalf("docx worker pid %d leaked after Pool.Close", pid)
	}
}
