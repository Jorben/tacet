//go:build darwin

package host

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jorben/tacet/internal/kernel"
	"github.com/jorben/tacet/internal/platform"
	"github.com/jorben/tacet/internal/testenv"
)

func pythonSandboxPolicy(t *testing.T, python string, scratch string) platform.SandboxPolicy {
	t.Helper()
	reads := platform.PythonRuntimeReadPaths(python)
	root := testenv.Root(t)
	reads = append(reads,
		filepath.Join(root, "python", "sdk"),
		filepath.Join(root, "python", "plugins"),
		filepath.Join(root, "protocol", "schema", "v1"),
	)
	var writes []string
	if scratch != "" {
		writes = append(writes, scratch)
	}
	return platform.DefaultSandboxPolicy(reads, writes)
}

// TestSupervisorSandboxedWorkerDirectAndProxyReapsCleanly proves that host.Start
// and host.Pool enforce platform.SandboxPolicy while preserving ExtraFiles,
// ResourceProxy pipes, JSON-RPC handshake, and platform.Mark/ReapMarked cleanup.
func TestSupervisorSandboxedWorkerDirectAndProxyReapsCleanly(t *testing.T) {
	if !platform.SandboxSupported() {
		t.Skip("OS sandbox not supported on this host")
	}
	python := testenv.Python(t)
	scratch := t.TempDir()
	policy := pythonSandboxPolicy(t, python, scratch)

	// 1. Direct host.Start with Sandbox + Generation + inherited ExtraFiles.
	dir := t.TempDir()
	inPath, inKey := writeEncryptedTemp(t, dir, "sbx_in1", []byte("Sandboxed direct read 13800138000\n"))
	inFile, err := os.Open(inPath)
	if err != nil {
		t.Fatal(err)
	}
	defer inFile.Close()

	gen := "gen_sbx_direct_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	w, err := Start(Spec{
		Path:       python,
		Args:       []string{"-I", "-m", "tacet_format_text"},
		Dir:        scratch,
		Env:        []string{"PATH=/usr/bin:/bin", "PYTHONDONTWRITEBYTECODE=1", "TMPDIR=" + scratch},
		ExtraFiles: []*os.File{inFile},
		Generation: gen,
		Sandbox:    &policy,
	})
	if err != nil {
		t.Fatalf("Start sandboxed worker: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := w.Session.Initialize(ctx, "tacet.text", "0.1.0", 21); err != nil {
		w.Terminate(time.Second)
		t.Fatalf("sandboxed Initialize: %v", err)
	}
	var format string
	out, err := w.Session.Stream(ctx, "format.probe",
		kernel.AttemptRef{JobID: "j1", AttemptID: "a1", OwnerGeneration: 21, JobVersion: 1},
		map[string]any{"input": map[string]any{
			"ref": "r1", "mode": "read", "handle": 3, "version": 1,
			"encryption": map[string]any{"version": 1, "resource_id": "sbx_in1", "key_hex": hex.EncodeToString(inKey)},
		}},
		func(_ context.Context, body json.RawMessage) error {
			var p struct {
				Format string `json:"format"`
			}
			_ = json.Unmarshal(body, &p)
			format = p.Format
			return nil
		})
	if err != nil || out.Status != "completed" || format != "txt" {
		w.Terminate(time.Second)
		t.Fatalf("sandboxed probe failed: format=%q out=%+v err=%v", format, out, err)
	}
	pid := w.cmd.Process.Pid
	if err := w.Terminate(time.Second); err != nil {
		t.Fatalf("Terminate sandboxed worker: %v", err)
	}
	if !dead(pid) {
		t.Fatalf("sandboxed worker pid %d survived Terminate", pid)
	}
	if n, err := platform.ReapMarkedPrefix(gen); err != nil || n != 0 {
		t.Fatalf("sandboxed worker left marked processes: n=%d err=%v", n, err)
	}

	// 2. Pooled sandboxed worker with ResourceProxy + Reuse + Reap.
	var seq atomic.Uint64
	prefix := "gen_sbx_pool_" + strconv.FormatInt(time.Now().UnixNano(), 10) + "_"
	pool := NewPool(PoolConfig{MaxPerKey: 1, MaxTotal: 1, HealthCheck: true})
	defer pool.Close(time.Second)

	key := PoolKey{
		PluginID:        "tacet.docx",
		Version:         "0.1.0",
		EnvDigest:       DigestStrings("PATH=/usr/bin:/bin", "TMPDIR="+scratch),
		ConfigDigest:    DigestStrings("-I", "-m", "tacet_format_docx"),
		OwnerGeneration: 22,
		Proxy:           true,
	}
	wspec := WorkerSpec{
		Spec: Spec{
			Path:    python,
			Args:    []string{"-I", "-m", "tacet_format_docx"},
			Dir:     scratch,
			Env:     []string{"PATH=/usr/bin:/bin", "PYTHONDONTWRITEBYTECODE=1", "TMPDIR=" + scratch},
			Sandbox: &policy,
		},
		Marker:           func() string { return prefix + strconv.FormatUint(seq.Add(1), 10) },
		HandshakeTimeout: 15 * time.Second,
	}

	var poolPID int
	for i, text := range []string{"Sandboxed DOCX one", "Sandboxed DOCX two"} {
		resID := "sbx_docx_" + strconv.Itoa(i)
		p, k := writeEncryptedTemp(t, dir, resID, makeMiniDOCX(t, text))
		lease, err := pool.Acquire(ctx, key, wspec)
		if err != nil {
			t.Fatalf("pool Acquire %d: %v", i, err)
		}
		if i == 0 {
			poolPID = lease.Worker().cmd.Process.Pid
		} else if !lease.Reused() || lease.Worker().cmd.Process.Pid != poolPID {
			lease.Release(true)
			t.Fatalf("expected sandboxed pooled worker pid %d reused, got reused=%v pid=%d", poolPID, lease.Reused(), lease.Worker().cmd.Process.Pid)
		}
		f, err := os.Open(p)
		if err != nil {
			lease.Release(true)
			t.Fatal(err)
		}
		unbind, err := lease.Bind(ProxyBinding{Handle: 3, File: f, Access: ProxyRead})
		if err != nil {
			f.Close()
			lease.Release(true)
			t.Fatal(err)
		}
		var extracted strings.Builder
		out, err := lease.Session().Stream(ctx, "format.extract",
			kernel.AttemptRef{JobID: "j", AttemptID: "sbx_" + strconv.Itoa(i), OwnerGeneration: 22, JobVersion: 1},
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
					extracted.WriteString(it.Text)
				}
				return nil
			})
		unbind()
		f.Close()
		lease.Release(err != nil)
		if err != nil || out.Status != "completed" || extracted.String() != text {
			t.Fatalf("sandboxed pooled docx %d: got %q want %q out=%+v err=%v", i, extracted.String(), text, out, err)
		}
	}

	// Verify marker is visible to ReapMarkedPrefix while the sandboxed worker is alive.
	if err := pool.Close(time.Second); err != nil {
		t.Fatal(err)
	}
	if !dead(poolPID) {
		t.Fatalf("sandboxed pooled worker pid %d survived Pool.Close", poolPID)
	}
	if n, err := platform.ReapMarkedPrefix(prefix); err != nil || n != 0 {
		t.Fatalf("sandboxed pooled worker left marked processes: n=%d err=%v", n, err)
	}
}

// TestSupervisorSandboxBlocksUnauthorizedPathRead confirms host.Start enforces
// the sandbox deny-default filesystem boundary (a canary outside ReadPaths cannot be read).
func TestSupervisorSandboxBlocksUnauthorizedPathRead(t *testing.T) {
	if !platform.SandboxSupported() {
		t.Skip("OS sandbox not supported on this host")
	}
	python := testenv.Python(t)
	scratch := t.TempDir()
	secretDir := t.TempDir()
	canary := filepath.Join(secretDir, "secret.txt")
	if err := os.WriteFile(canary, []byte("TOP_SECRET_CANARY"), 0o600); err != nil {
		t.Fatal(err)
	}
	policy := pythonSandboxPolicy(t, python, scratch)
	script := `import sys
try:
    with open(sys.argv[1], 'r') as f:
        f.read()
    sys.exit(42)
except PermissionError:
    sys.exit(0)
`
	w, err := Start(Spec{
		Path:    python,
		Args:    []string{"-I", "-c", script, canary},
		Dir:     scratch,
		Env:     []string{"PATH=/usr/bin:/bin", "PYTHONDONTWRITEBYTECODE=1"},
		Sandbox: &policy,
	})
	if err != nil {
		t.Fatalf("Start sandboxed probe: %v", err)
	}
	defer w.Terminate(time.Second)
	select {
	case <-w.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("sandboxed probe hung")
	}
	if w.exit != nil {
		t.Fatalf("sandboxed probe did not observe PermissionError (exit=%v)", w.exit)
	}
}
