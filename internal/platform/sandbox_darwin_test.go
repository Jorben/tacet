//go:build darwin

package platform

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
