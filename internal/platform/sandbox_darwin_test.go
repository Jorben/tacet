//go:build darwin

package platform

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jorben/tacet/internal/testenv"
)

func TestSBPLQuoteEscapesQuotesAndBackslashes(t *testing.T) {
	got := sbplQuote(`/tmp/a "b"\c (d) 工作区`)
	want := `"/tmp/a \"b\"\\c (d) 工作区"`
	if got != want {
		t.Fatalf("sbplQuote: got %s, want %s", got, want)
	}
}

func TestSeatbeltProfilePreventsSExpressionInjection(t *testing.T) {
	adversarial := filepath.Join(t.TempDir(), `x") (allow network*) (literal "/y`)
	profile, err := buildSeatbeltProfile("/usr/bin/true", DefaultSandboxPolicy([]string{adversarial}, nil))
	if err != nil {
		t.Fatal(err)
	}
	// The injected "(allow network*)" must only appear inside an escaped quoted
	// string, never as an unquoted top-level Seatbelt directive.
	for _, line := range strings.Split(profile, "\n") {
		if strings.TrimSpace(line) == "(allow network*)" {
			t.Fatalf("SBPL injection succeeded:\n%s", profile)
		}
	}
	if !strings.Contains(profile, `\"`) {
		t.Fatalf("expected escaped quotes in profile:\n%s", profile)
	}
	if !strings.Contains(profile, "\n(deny network*)\n") {
		t.Fatalf("expected (deny network*) in profile:\n%s", profile)
	}
}

func TestSeatbeltProfileRejectsSymlinkToFilesystemRoot(t *testing.T) {
	link := filepath.Join(t.TempDir(), "root-link")
	if err := os.Symlink("/", link); err != nil {
		t.Fatal(err)
	}
	if _, err := buildSeatbeltProfile("/usr/bin/true", DefaultSandboxPolicy([]string{link}, nil)); !errors.Is(err, ErrSandboxPolicy) {
		t.Fatalf("symlink to / in ReadPaths: got %v, want %v", err, ErrSandboxPolicy)
	}
	if _, err := buildSeatbeltProfile("/usr/bin/true", DefaultSandboxPolicy(nil, []string{link})); !errors.Is(err, ErrSandboxPolicy) {
		t.Fatalf("symlink to / in WritePaths: got %v, want %v", err, ErrSandboxPolicy)
	}
}

func TestApplySandboxRejectsDoubleWrapOnDarwin(t *testing.T) {
	cmd := exec.Command("/usr/bin/true")
	p := DefaultSandboxPolicy(nil, nil)
	if err := ApplySandbox(cmd, p); err != nil {
		t.Fatalf("first ApplySandbox: %v", err)
	}
	if cmd.Path != sandboxExecPath {
		t.Fatalf("cmd.Path=%q, want %q", cmd.Path, sandboxExecPath)
	}
	if err := ApplySandbox(cmd, p); !errors.Is(err, ErrSandboxPolicy) {
		t.Fatalf("double ApplySandbox: got %v, want %v", err, ErrSandboxPolicy)
	}
}

func TestSeatbeltProfileDoesNotGrantMapExecutableOnWritePaths(t *testing.T) {
	scratch := t.TempDir()
	resolvedScratch := resolveExistingPath(scratch)
	profile, err := buildSeatbeltProfile("/usr/bin/true", DefaultSandboxPolicy(nil, []string{scratch}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(profile, "(deny default)") {
		t.Fatalf("profile missing (deny default):\n%s", profile)
	}
	if !strings.Contains(profile, "(deny network*)") {
		t.Fatalf("profile missing (deny network*):\n%s", profile)
	}
	if strings.Contains(profile, "(allow process-fork") {
		t.Fatalf("profile must not allow process-fork:\n%s", profile)
	}
	// Extract the file-map-executable rule block and confirm scratch is absent.
	idx := strings.Index(profile, "(allow file-map-executable")
	if idx < 0 {
		t.Fatalf("profile missing file-map-executable rule:\n%s", profile)
	}
	rest := profile[idx:]
	end := strings.Index(rest, ")\n")
	if end < 0 {
		t.Fatalf("malformed file-map-executable rule:\n%s", profile)
	}
	mapBlock := rest[:end]
	if strings.Contains(mapBlock, resolvedScratch) || strings.Contains(mapBlock, filepath.Clean(scratch)) {
		t.Fatalf("WritePath must not appear in file-map-executable (W^X violation):\n%s", mapBlock)
	}
}

func TestSeatbeltProfileAcceleratorRulesAreOptInAndPreserveBoundaries(t *testing.T) {
	scratch := t.TempDir()
	resolvedScratch := resolveExistingPath(scratch)

	// Default policy (AllowAccelerator=false) must emit zero mach-lookup / iokit rules.
	defaultProf, err := buildSeatbeltProfile("/usr/bin/true", DefaultSandboxPolicy(nil, []string{scratch}))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"mach-lookup", "iokit-open", "iokit-get-properties", "com.apple.MTLCompilerService"} {
		if strings.Contains(defaultProf, forbidden) {
			t.Fatalf("default profile must not grant %q:\n%s", forbidden, defaultProf)
		}
	}

	// Opt-in AllowAccelerator=true must grant only the allowlisted CoreML/Metal/ANE
	// rules while preserving deny-default, deny network*, W^X, and no-fork.
	accelPolicy := DefaultSandboxPolicy(nil, []string{scratch})
	accelPolicy.AllowAccelerator = true
	accelProf, err := buildSeatbeltProfile("/usr/bin/true", accelPolicy)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"(deny default)",
		"(deny network*)",
		"(allow mach-lookup",
		`(global-name "com.apple.MTLCompilerService")`,
		`(global-name "com.apple.appleneuralengine")`,
		"(allow iokit-get-properties)",
		"(allow iokit-open",
		`(iokit-user-client-class "AGXDeviceUserClient")`,
		`(iokit-user-client-class "H11ANEInDirectPathClient")`,
	} {
		if !strings.Contains(accelProf, want) {
			t.Fatalf("accelerator profile missing %q:\n%s", want, accelProf)
		}
	}
	if strings.Contains(accelProf, "(allow process-fork") {
		t.Fatalf("accelerator profile must not allow process-fork:\n%s", accelProf)
	}
	if strings.Contains(accelProf, "(allow network*") {
		t.Fatalf("accelerator profile must not allow network*:\n%s", accelProf)
	}
	idx := strings.Index(accelProf, "(allow file-map-executable")
	if idx < 0 {
		t.Fatalf("accelerator profile missing file-map-executable:\n%s", accelProf)
	}
	rest := accelProf[idx:]
	end := strings.Index(rest, ")\n")
	if end < 0 {
		t.Fatalf("malformed file-map-executable:\n%s", accelProf)
	}
	if mapBlock := rest[:end]; strings.Contains(mapBlock, resolvedScratch) || strings.Contains(mapBlock, filepath.Clean(scratch)) {
		t.Fatalf("WritePath must not appear in file-map-executable with AllowAccelerator (W^X violation):\n%s", mapBlock)
	}
}

func TestRedTeamAllowAcceleratorStillBlocksNetworkHomeCanaryAndFork(t *testing.T) {
	requireEnforcedSandbox(t)
	python := testenv.Python(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ACCEL_LOCAL_CANARY_OK"))
	}))
	defer srv.Close()

	hostPort := strings.TrimPrefix(srv.URL, "http://")
	host, port, ok := strings.Cut(hostPort, ":")
	if !ok {
		t.Fatalf("unexpected httptest URL %q", srv.URL)
	}

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	homeCanary := filepath.Join(home, "accel-secret-canary.txt")
	if err := os.WriteFile(homeCanary, []byte("ACCEL_HOME_SECRET_42"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(homeCanary) })

	outsideCanary := filepath.Join(t.TempDir(), "workspace-secret.db")
	if err := os.WriteFile(outsideCanary, []byte("ACCEL_OUTSIDE_SECRET_99"), 0o600); err != nil {
		t.Fatal(err)
	}

	const probe = `
import ctypes, errno, os, socket, sys

host, port, home_dir, home_canary, outside_canary = sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4], sys.argv[5]

metal = ctypes.CDLL("/System/Library/Frameworks/Metal.framework/Metal")
metal.MTLCreateSystemDefaultDevice.restype = ctypes.c_void_p
print("METAL=" + ("OK" if metal.MTLCreateSystemDefaultDevice() else "NONE"))

try:
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.settimeout(3.0)
    s.connect((host, port))
    s.sendall(b"GET / HTTP/1.0\r\nHost: 127.0.0.1\r\n\r\n")
    s.recv(4096)
    s.close()
    print("TCP=CONNECTED")
except PermissionError as e:
    assert e.errno in (errno.EPERM, errno.EACCES), e
    print(f"TCP=DENIED:{e.errno}")

for tag, path in (("HOME_READ", home_canary), ("OUTSIDE_READ", outside_canary)):
    try:
        with open(path, "r") as f:
            print(f"{tag}=LEAKED:{f.read().strip()}")
    except PermissionError as e:
        assert e.errno in (errno.EPERM, errno.EACCES), e
        print(f"{tag}=DENIED:{e.errno}")

try:
    os.listdir(home_dir)
    print("HOME_LIST=LISTED")
except PermissionError as e:
    assert e.errno in (errno.EPERM, errno.EACCES), e
    print(f"HOME_LIST=DENIED:{e.errno}")

try:
    pid = os.fork()
    if pid == 0:
        os._exit(0)
    print("FORK=ALLOWED")
except PermissionError as e:
    assert e.errno in (errno.EPERM, errno.EACCES), e
    print(f"FORK=DENIED:{e.errno}")
`

	scratch := t.TempDir()

	// Control 1: unsandboxed child can reach TCP, read canaries, list $HOME, and fork.
	ctrlOut, ctrlErr, err := runPythonScript(t, python, nil, nil, probe, host, port, home, homeCanary, outsideCanary)
	if err != nil {
		t.Fatalf("unsandboxed control failed: err=%v out=%q stderr=%q", err, ctrlOut, ctrlErr)
	}
	for _, want := range []string{
		"TCP=CONNECTED",
		"HOME_READ=LEAKED:ACCEL_HOME_SECRET_42",
		"OUTSIDE_READ=LEAKED:ACCEL_OUTSIDE_SECRET_99",
		"HOME_LIST=LISTED",
		"FORK=ALLOWED",
	} {
		if !strings.Contains(ctrlOut, want) {
			t.Fatalf("unsandboxed control missing %q:\nout=%q\nstderr=%q", want, ctrlOut, ctrlErr)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("unsandboxed control expected 1 TCP hit, got %d", hits.Load())
	}
	hostHasMetal := strings.Contains(ctrlOut, "METAL=OK")

	// Control 2: default sandbox (AllowAccelerator=false) blocks Metal device access.
	defaultPolicy := DefaultSandboxPolicy(PythonRuntimeReadPaths(python), []string{scratch})
	out, stderr, err := runPythonScript(t, python, &defaultPolicy, nil, probe, host, port, home, homeCanary, outsideCanary)
	if err != nil {
		t.Fatalf("default policy probe failed: err=%v out=%q stderr=%q", err, out, stderr)
	}
	if !strings.Contains(out, "METAL=NONE") {
		t.Fatalf("expected default policy (AllowAccelerator=false) to block Metal device, got out=%q stderr=%q", out, stderr)
	}

	// Red-team test: AllowAccelerator=true MUST still block 127.0.0.1 TCP,
	// $HOME canary reads & listing, outside-ReadPaths reads, and fork, while
	// permitting Metal device access on Metal-capable hosts.
	accelPolicy := DefaultSandboxPolicy(PythonRuntimeReadPaths(python), []string{scratch})
	accelPolicy.AllowAccelerator = true
	out, stderr, err = runPythonScript(t, python, &accelPolicy, nil, probe, host, port, home, homeCanary, outsideCanary)
	if err != nil {
		t.Fatalf("AllowAccelerator probe failed: err=%v out=%q stderr=%q", err, out, stderr)
	}
	if hostHasMetal && !strings.Contains(out, "METAL=OK") {
		t.Fatalf("expected AllowAccelerator=true to allow Metal device on Metal-capable host:\nout=%q\nstderr=%q", out, stderr)
	}
	for _, want := range []string{
		"TCP=DENIED:",
		"HOME_READ=DENIED:",
		"OUTSIDE_READ=DENIED:",
		"HOME_LIST=DENIED:",
		"FORK=DENIED:",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("AllowAccelerator weakened boundary, missing %q:\nout=%q\nstderr=%q", want, out, stderr)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("AllowAccelerator child reached local TCP listener! hits=%d (want 1)", hits.Load())
	}
}

func TestSeatbeltProfileAllowsFrameworkPythonBundleExecutable(t *testing.T) {
	root := t.TempDir()
	verDir := filepath.Join(root, "Python.framework", "Versions", "3.13")
	launcher := filepath.Join(verDir, "bin", "python3.13")
	bundleExec := filepath.Join(verDir, "Resources", "Python.app", "Contents", "MacOS", "Python")
	siblingBin := filepath.Join(verDir, "bin", "pip3")

	for _, p := range []string{launcher, bundleExec, siblingBin} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	venvLink := filepath.Join(root, "venv", "bin", "python")
	if err := os.MkdirAll(filepath.Dir(venvLink), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(launcher, venvLink); err != nil {
		t.Fatal(err)
	}

	profile, err := buildSeatbeltProfile(venvLink, DefaultSandboxPolicy([]string{verDir}, nil))
	if err != nil {
		t.Fatalf("buildSeatbeltProfile: %v", err)
	}

	resolvedBundle := resolveExistingPath(bundleExec)
	idx := strings.Index(profile, "(allow process-exec")
	if idx < 0 {
		t.Fatalf("profile missing process-exec rule:\n%s", profile)
	}
	rest := profile[idx:]
	end := strings.Index(rest, "))\n")
	if end < 0 {
		t.Fatalf("malformed process-exec rule:\n%s", profile)
	}
	execBlock := rest[:end+2]
	if !strings.Contains(execBlock, sbplQuote(resolvedBundle)) {
		t.Fatalf("process-exec rule missing macOS Python.framework bundle executable %q:\n%s", resolvedBundle, execBlock)
	}
	if strings.Contains(execBlock, "pip3") {
		t.Fatalf("process-exec rule must not allow sibling binaries in bin/:\n%s", execBlock)
	}
	if strings.Contains(profile, "(allow process-fork") {
		t.Fatalf("profile must not allow process-fork:\n%s", profile)
	}
}
