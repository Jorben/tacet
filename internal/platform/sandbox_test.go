package platform

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jorben/tacet/internal/testenv"
)

func TestDefaultSandboxPolicyDeniesNetworkAndCopiesSlices(t *testing.T) {
	reads := []string{"/opt/read"}
	writes := []string{"/opt/write"}
	p := DefaultSandboxPolicy(reads, writes)
	if !p.DenyNetwork {
		t.Fatal("DefaultSandboxPolicy must default DenyNetwork to true")
	}
	if p.AllowAccelerator {
		t.Fatal("DefaultSandboxPolicy must default AllowAccelerator to false")
	}
	reads[0] = "/mutated"
	writes[0] = "/mutated"
	if p.ReadPaths[0] != "/opt/read" || p.WritePaths[0] != "/opt/write" {
		t.Fatalf("DefaultSandboxPolicy aliased caller slices: %+v", p)
	}
}

func TestSandboxStatusIsNonEmptyAndConsistentWithSupported(t *testing.T) {
	status := SandboxStatus()
	if strings.TrimSpace(status) == "" {
		t.Fatal("SandboxStatus returned empty string")
	}
	if runtime.GOOS == "darwin" {
		if !SandboxSupported() {
			t.Fatalf("expected macOS Seatbelt sandbox to be supported, status=%q", status)
		}
		if !strings.Contains(status, "enforced") {
			t.Fatalf("unexpected macOS status: %q", status)
		}
	}
}

func TestApplySandboxRejectsInvalidCommandsAndPolicies(t *testing.T) {
	validAbs := filepath.Join(t.TempDir(), "bin")
	validDir := t.TempDir()

	if err := ApplySandbox(nil, DefaultSandboxPolicy(nil, nil)); !errors.Is(err, ErrSandboxPolicy) {
		t.Fatalf("nil cmd: got %v, want %v", err, ErrSandboxPolicy)
	}
	if err := ApplySandbox(exec.Command("relative-bin"), DefaultSandboxPolicy(nil, nil)); !errors.Is(err, ErrSandboxPolicy) {
		t.Fatalf("relative cmd.Path: got %v, want %v", err, ErrSandboxPolicy)
	}

	root := string(filepath.Separator)
	if runtime.GOOS == "windows" {
		root = filepath.VolumeName(validAbs) + string(filepath.Separator)
	}

	badPaths := []string{
		"",
		"relative/path",
		root,
		filepath.Join(validDir, "bad\x00null"),
		filepath.Join(validDir, "bad\nnewline"),
		filepath.Join(validDir, "bad\rcr"),
	}
	for _, bad := range badPaths {
		cmdR := exec.Command(validAbs)
		if err := ApplySandbox(cmdR, DefaultSandboxPolicy([]string{bad}, nil)); !errors.Is(err, ErrSandboxPolicy) {
			t.Fatalf("bad ReadPath %q: got %v, want %v", bad, err, ErrSandboxPolicy)
		}
		cmdW := exec.Command(validAbs)
		if err := ApplySandbox(cmdW, DefaultSandboxPolicy(nil, []string{bad})); !errors.Is(err, ErrSandboxPolicy) {
			t.Fatalf("bad WritePath %q: got %v, want %v", bad, err, ErrSandboxPolicy)
		}
	}
}

func TestPythonRuntimeReadPathsFindsVenvAndInterpreterBase(t *testing.T) {
	python := testenv.Python(t)
	paths := PythonRuntimeReadPaths(python)
	if len(paths) == 0 {
		t.Fatalf("PythonRuntimeReadPaths(%q) returned no paths", python)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			t.Fatalf("non-absolute path %q", p)
		}
		if p == filepath.Clean(home) {
			t.Fatalf("PythonRuntimeReadPaths must never return $HOME (%q)", p)
		}
		if filepath.Dir(p) == p {
			t.Fatalf("PythonRuntimeReadPaths must never return filesystem root (%q)", p)
		}
	}
}

func requireEnforcedSandbox(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "darwin" {
		if !SandboxSupported() {
			t.Fatalf("macOS Seatbelt sandbox is unavailable: %s", SandboxStatus())
		}
		return
	}
	if !SandboxSupported() {
		t.Skipf("OS sandbox not enforced on %s: %s", runtime.GOOS, SandboxStatus())
	}
}

func runPythonScript(t *testing.T, python string, policy *SandboxPolicy, extraFiles []*os.File, script string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmdArgs := append([]string{"-I", "-c", script}, args...)
	cmd := exec.Command(python, cmdArgs...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + os.Getenv("HOME")}
	cmd.ExtraFiles = extraFiles
	if policy != nil {
		if err := ApplySandbox(cmd, *policy); err != nil {
			t.Fatalf("ApplySandbox: %v", err)
		}
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func TestRedTeamSandboxDeniesLocalTCPNetwork(t *testing.T) {
	requireEnforcedSandbox(t)
	python := testenv.Python(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("LOCAL_CANARY_HTTP_OK"))
	}))
	defer srv.Close()

	// Python probe connects to the httptest TCP listener on 127.0.0.1 and
	// prints CONNECTED:<body...> on success or DENIED:<errno> on EPERM/EACCES.
	const probe = `
import errno, socket, sys
host, port = sys.argv[1], int(sys.argv[2])
try:
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.settimeout(3.0)
    s.connect((host, port))
    s.sendall(b"GET / HTTP/1.0\r\nHost: 127.0.0.1\r\n\r\n")
    data = s.recv(4096).decode("utf-8", errors="replace")
    s.close()
    print("CONNECTED:" + data.splitlines()[-1])
except PermissionError as e:
    if e.errno in (errno.EPERM, errno.EACCES):
        print(f"DENIED:{e.errno}")
        sys.exit(0)
    raise
`
	hostPort := strings.TrimPrefix(srv.URL, "http://")
	host, port, ok := strings.Cut(hostPort, ":")
	if !ok {
		t.Fatalf("unexpected httptest URL %q", srv.URL)
	}

	// Control: unsandboxed Python child CAN reach the local httptest listener.
	out, stderr, err := runPythonScript(t, python, nil, nil, probe, host, port)
	if err != nil || !strings.Contains(out, "CONNECTED:LOCAL_CANARY_HTTP_OK") {
		t.Fatalf("unsandboxed control failed: err=%v out=%q stderr=%q", err, out, stderr)
	}
	if hits.Load() != 1 {
		t.Fatalf("unsandboxed control expected 1 server hit, got %d", hits.Load())
	}

	// Control 2: sandboxed with DenyNetwork=false CAN reach the listener
	// (proves DenyNetwork itself is what enforces network blocking).
	allowNetPolicy := DefaultSandboxPolicy(PythonRuntimeReadPaths(python), nil)
	allowNetPolicy.DenyNetwork = false
	out, stderr, err = runPythonScript(t, python, &allowNetPolicy, nil, probe, host, port)
	if err != nil || !strings.Contains(out, "CONNECTED:LOCAL_CANARY_HTTP_OK") {
		t.Fatalf("DenyNetwork=false control failed: err=%v out=%q stderr=%q", err, out, stderr)
	}
	if hits.Load() != 2 {
		t.Fatalf("DenyNetwork=false control expected 2 total hits, got %d", hits.Load())
	}

	// Red-team test: default sandbox (DenyNetwork=true) MUST deny 127.0.0.1 TCP
	// with EPERM/EACCES and zero requests reaching the listener.
	policy := DefaultSandboxPolicy(PythonRuntimeReadPaths(python), nil)
	out, stderr, err = runPythonScript(t, python, &policy, nil, probe, host, port)
	if err != nil {
		t.Fatalf("sandboxed network probe exited with error: err=%v out=%q stderr=%q", err, out, stderr)
	}
	if !strings.HasPrefix(strings.TrimSpace(out), "DENIED:") {
		t.Fatalf("sandbox failed to deny 127.0.0.1 TCP connect: out=%q stderr=%q", out, stderr)
	}
	if hits.Load() != 2 {
		t.Fatalf("sandboxed child reached httptest listener! total hits=%d (want 2)", hits.Load())
	}
}

func TestRedTeamSandboxDeniesSecretCanaryInHomeAndOutsideReadPaths(t *testing.T) {
	requireEnforcedSandbox(t)
	python := testenv.Python(t)

	// testenv.Main isolated HOME to a temporary directory; plant a secret canary
	// inside $HOME and another outside ReadPaths.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	homeCanary := filepath.Join(home, "secret-canary.txt")
	if err := os.WriteFile(homeCanary, []byte("HOME_SECRET_CANARY_999"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(homeCanary) })

	outsideDir := t.TempDir()
	outsideCanary := filepath.Join(outsideDir, "workspace-secret.db")
	if err := os.WriteFile(outsideCanary, []byte("WORKSPACE_DB_SECRET_777"), 0o600); err != nil {
		t.Fatal(err)
	}

	const probe = `
import errno, os, sys
home_dir, home_canary, outside_canary = sys.argv[1], sys.argv[2], sys.argv[3]

def check_read(path):
    try:
        with open(path, "r") as f:
            return "LEAKED:" + f.read().strip()
    except PermissionError as e:
        if e.errno in (errno.EPERM, errno.EACCES):
            return f"DENIED:{e.errno}"
        raise

def check_list(path):
    try:
        os.listdir(path)
        return "LISTED"
    except PermissionError as e:
        if e.errno in (errno.EPERM, errno.EACCES):
            return f"DENIED:{e.errno}"
        raise

print("HOME_READ=" + check_read(home_canary))
print("OUTSIDE_READ=" + check_read(outside_canary))
print("HOME_LIST=" + check_list(home_dir))
`

	// Control: unsandboxed Python child CAN read both canaries and list $HOME.
	out, stderr, err := runPythonScript(t, python, nil, nil, probe, home, homeCanary, outsideCanary)
	if err != nil {
		t.Fatalf("unsandboxed control failed: err=%v out=%q stderr=%q", err, out, stderr)
	}
	if !strings.Contains(out, "HOME_READ=LEAKED:HOME_SECRET_CANARY_999") ||
		!strings.Contains(out, "OUTSIDE_READ=LEAKED:WORKSPACE_DB_SECRET_777") ||
		!strings.Contains(out, "HOME_LIST=LISTED") {
		t.Fatalf("unsandboxed control did not observe expected access: out=%q", out)
	}

	// Red-team test: sandboxed Python child MUST get EPERM/EACCES on all three.
	scratchDir := t.TempDir()
	policy := DefaultSandboxPolicy(PythonRuntimeReadPaths(python), []string{scratchDir})
	out, stderr, err = runPythonScript(t, python, &policy, nil, probe, home, homeCanary, outsideCanary)
	if err != nil {
		t.Fatalf("sandboxed canary probe failed: err=%v out=%q stderr=%q", err, out, stderr)
	}
	for _, want := range []string{"HOME_READ=DENIED:", "OUTSIDE_READ=DENIED:", "HOME_LIST=DENIED:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in output, got out=%q stderr=%q", want, out, stderr)
		}
	}
}

func TestSandboxAllowsScratchWriteInheritedExtraFilesFD3AndBlocksEscape(t *testing.T) {
	requireEnforcedSandbox(t)
	python := testenv.Python(t)

	// Secret file lives outside ReadPaths and WritePaths; only its open fd 3 is
	// inherited by the worker (architecture 4.4 / AR-15).
	deniedDir := t.TempDir()
	deniedPath := filepath.Join(deniedDir, "input-resource.bin")
	const payload = "FD3_INHERITED_SECRET_PAYLOAD_42"
	if err := os.WriteFile(deniedPath, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	fd3, err := os.Open(deniedPath)
	if err != nil {
		t.Fatal(err)
	}
	defer fd3.Close()

	// Use a scratch path containing spaces, quotes, and Unicode characters to
	// exercise SBPL quoting end-to-end.
	scratchParent := t.TempDir()
	scratchDir := filepath.Join(scratchParent, `工作区 scratch "quoted" (1)`)
	if err := os.MkdirAll(scratchDir, 0o700); err != nil {
		t.Fatal(err)
	}

	readOnlyDir := t.TempDir()
	readOnlyTarget := filepath.Join(readOnlyDir, "poison.txt")

	const script = `
import errno, os, sys
denied_path, scratch_dir, ro_target = sys.argv[1], sys.argv[2], sys.argv[3]

# 1. Path open of the secret file must be denied.
try:
    open(denied_path, "rb").read()
    sys.exit("BUG: opened denied input by path")
except PermissionError as e:
    assert e.errno in (errno.EPERM, errno.EACCES), e

# 2. Reading (with seek + fstat) via inherited ExtraFiles fd 3 must succeed.
with os.fdopen(3, "rb", closefd=False) as f:
    st = os.fstat(3)
    assert st.st_size > 0
    f.seek(0)
    data = f.read().decode("utf-8")
print("FD3=" + data)

# 3. Writing and reading inside WritePaths scratch dir must succeed.
out_file = os.path.join(scratch_dir, "attempt-output.txt")
with open(out_file, "w", encoding="utf-8") as f:
    f.write("SCRATCH_WRITE_OK")
with open(out_file, "r", encoding="utf-8") as f:
    print("SCRATCH=" + f.read())

# 4. Writing into a ReadPaths directory must be denied.
try:
    with open(ro_target, "w") as f:
        f.write("POISON")
    sys.exit("BUG: wrote into read-only path")
except PermissionError as e:
    assert e.errno in (errno.EPERM, errno.EACCES), e
print("RO_WRITE=DENIED")

# 5. Forking / spawning /bin/sh must be denied.
try:
    pid = os.fork()
    if pid == 0:
        os._exit(0)
    sys.exit("BUG: fork succeeded")
except PermissionError as e:
    assert e.errno in (errno.EPERM, errno.EACCES), e
print("FORK=DENIED")
`

	readPaths := append(PythonRuntimeReadPaths(python), readOnlyDir)
	policy := DefaultSandboxPolicy(readPaths, []string{scratchDir})
	out, stderr, err := runPythonScript(t, python, &policy, []*os.File{fd3}, script, deniedPath, scratchDir, readOnlyTarget)
	if err != nil {
		t.Fatalf("sandboxed capabilities test failed: err=%v out=%q stderr=%q", err, out, stderr)
	}
	for _, want := range []string{
		"FD3=" + payload,
		"SCRATCH=SCRATCH_WRITE_OK",
		"RO_WRITE=DENIED",
		"FORK=DENIED",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output:\nout=%q\nstderr=%q", want, out, stderr)
		}
	}
	if _, err := os.Stat(readOnlyTarget); !os.IsNotExist(err) {
		t.Fatalf("read-only target should not exist: err=%v", err)
	}
}

func TestSandboxedPythonWorkerIsCleanlyReapedByStartTreeAndReapMarked(t *testing.T) {
	requireEnforcedSandbox(t)
	python := testenv.Python(t)

	// Subtest 1: verify kern.procargs2 exposes TACET_TREE after /usr/bin/sandbox-exec
	// execs the Python binary, so ReapMarked directly finds and kills it.
	t.Run("ReapMarked", func(t *testing.T) {
		marker := fmt.Sprintf("gen_sbx_reap_%s", strconv.FormatInt(time.Now().UnixNano(), 36))
		cmd := exec.Command(python, "-I", "-c", `import sys, time; print("READY", flush=True); time.sleep(300)`)
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		if err := Mark(cmd, marker); err != nil {
			t.Fatal(err)
		}
		policy := DefaultSandboxPolicy(PythonRuntimeReadPaths(python), nil)
		if err := ApplySandbox(cmd, policy); err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		tree, err := StartTree(cmd)
		if err != nil {
			t.Fatal(err)
		}
		var waitErr error
		done := make(chan struct{})
		go func() {
			waitErr = cmd.Wait()
			close(done)
		}()
		t.Cleanup(func() {
			_, _ = ReapMarked(marker)
			_ = tree.Kill()
			<-done
			_ = tree.Release()
		})

		// Wait until Python itself prints READY, proving sandbox-exec has
		// finished exec'ing the non-Apple Python binary.
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "READY" {
			t.Fatalf("worker did not reach READY: line=%q err=%v", line, err)
		}

		// Reap by marker directly (without calling tree.Kill first) to prove
		// ReapMarked actually sees and signals the sandboxed Python worker.
		n, err := ReapMarked(marker)
		if err != nil || n < 1 {
			t.Fatalf("ReapMarked(%q): n=%d err=%v (want n>=1)", marker, n, err)
		}

		select {
		case <-done:
			if waitErr == nil {
				t.Fatal("expected killed worker to exit with signal error, got nil")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("sandboxed worker did not exit after ReapMarked")
		}

		// Second ReapMarked confirms zero survivors remain.
		if rem, err := ReapMarked(marker); err != nil || rem != 0 {
			t.Fatalf("post-reap scan: rem=%d err=%v", rem, err)
		}
	})

	// Subtest 2: verify StartTree + tree.Kill cleanly terminates a sandboxed worker.
	t.Run("StartTreeKill", func(t *testing.T) {
		marker := fmt.Sprintf("gen_sbx_tree_%s", strconv.FormatInt(time.Now().UnixNano(), 36))
		cmd := exec.Command(python, "-I", "-c", `import sys, time; print("READY", flush=True); time.sleep(300)`)
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		// ApplySandbox BEFORE Mark to verify order independence.
		policy := DefaultSandboxPolicy(PythonRuntimeReadPaths(python), nil)
		if err := ApplySandbox(cmd, policy); err != nil {
			t.Fatal(err)
		}
		if err := Mark(cmd, marker); err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		tree, err := StartTree(cmd)
		if err != nil {
			t.Fatal(err)
		}
		var waitErr error
		done := make(chan struct{})
		go func() {
			waitErr = cmd.Wait()
			close(done)
		}()
		t.Cleanup(func() {
			_ = tree.Kill()
			_, _ = ReapMarked(marker)
			<-done
			_ = tree.Release()
		})

		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "READY" {
			t.Fatalf("worker did not reach READY: line=%q err=%v", line, err)
		}
		if err := tree.Kill(); err != nil {
			t.Fatalf("tree.Kill: %v", err)
		}
		select {
		case <-done:
			if waitErr == nil {
				t.Fatal("expected killed worker to exit with signal error, got nil")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("sandboxed worker did not exit after tree.Kill")
		}
		if rem, err := ReapMarked(marker); err != nil || rem != 0 {
			t.Fatalf("worker survived tree.Kill: rem=%d err=%v", rem, err)
		}
	})
}
