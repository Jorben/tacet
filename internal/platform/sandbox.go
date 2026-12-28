package platform

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

var (
	// ErrSandboxPolicy is returned when a SandboxPolicy or target exec.Cmd is
	// malformed, missing an absolute path, or tries to grant overly broad paths
	// such as the filesystem root.
	ErrSandboxPolicy = errors.New("SANDBOX_POLICY_INVALID")
	// ErrSandboxUnavailable is returned when the OS sandbox mechanism cannot be
	// enforced on the current host.
	ErrSandboxUnavailable = errors.New("SANDBOX_UNAVAILABLE")
)

// SandboxPolicy declares the OS sandbox boundary for one plugin worker launch
// (architecture 4.4 & 10, AR-15, AR-17, SEC-07).
//
// ReadPaths lists files or directories the worker may read and map executable
// libraries from (such as the Python venv, interpreter base, and plugin code).
// WritePaths lists files or directories the worker may read and write (such as
// the per-attempt scratch directory). Paths in WritePaths are not granted
// executable mapping or process-exec permissions.
//
// DenyNetwork blocks all network sockets (both loopback and outbound). Use
// DefaultSandboxPolicy so this defaults to true; Tacet plugin workers must
// always run with DenyNetwork: true (AR-17).
//
// AllowAccelerator opts in to the minimal local GPU/NPU accelerator IPC
// permissions required by on-device ML runtimes (such as macOS CoreML, Metal,
// and Apple Neural Engine). It defaults to false in DefaultSandboxPolicy and
// must never be enabled for format plugins or CPU-only workers. Enabling it
// never relaxes DenyNetwork, deny-default filesystem isolation, W^X, or
// no-fork.
type SandboxPolicy struct {
	ReadPaths        []string
	WritePaths       []string
	DenyNetwork      bool
	AllowAccelerator bool
}

// DefaultSandboxPolicy returns a SandboxPolicy with network access denied and
// defensive copies of the supplied read and write path lists.
func DefaultSandboxPolicy(readPaths, writePaths []string) SandboxPolicy {
	return SandboxPolicy{
		ReadPaths:   append([]string(nil), readPaths...),
		WritePaths:  append([]string(nil), writePaths...),
		DenyNetwork: true,
	}
}

// PythonRuntimeReadPaths returns the minimal read-only directory prefixes
// required to launch the given Python interpreter (its venv root if pyvenv.cfg
// is present, its pyvenv.cfg home prefix, and its symlink-resolved interpreter
// installation prefix). Callers should pass these in SandboxPolicy.ReadPaths.
func PythonRuntimeReadPaths(interpreter string) []string {
	if interpreter == "" || !filepath.IsAbs(interpreter) {
		return nil
	}
	clean := filepath.Clean(interpreter)
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p == "" || !filepath.IsAbs(p) {
			return
		}
		p = filepath.Clean(p)
		if isBroadPrefix(p) || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}

	binDir := filepath.Dir(clean)
	venvRoot := filepath.Dir(binDir)
	pyvenvCfg := filepath.Join(venvRoot, "pyvenv.cfg")
	if info, err := os.Stat(pyvenvCfg); err == nil && !info.IsDir() {
		add(venvRoot)
		if resolvedVenv, err := filepath.EvalSymlinks(venvRoot); err == nil {
			add(resolvedVenv)
		}
		if homeDir := parsePyvenvHome(pyvenvCfg); homeDir != "" {
			if isBinDirName(filepath.Base(homeDir)) {
				add(filepath.Dir(homeDir))
			} else {
				add(homeDir)
			}
		}
	}

	if target, err := os.Readlink(clean); err == nil {
		if !filepath.IsAbs(target) {
			target = filepath.Join(binDir, target)
		}
		target = filepath.Clean(target)
		if isBinDirName(filepath.Base(filepath.Dir(target))) {
			add(filepath.Dir(filepath.Dir(target)))
		}
	}

	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		resolved = filepath.Clean(resolved)
		if isBinDirName(filepath.Base(filepath.Dir(resolved))) {
			add(filepath.Dir(filepath.Dir(resolved)))
		}
	}

	return out
}

func isBinDirName(name string) bool {
	return strings.EqualFold(name, "bin") || strings.EqualFold(name, "scripts")
}

func parsePyvenvHome(cfgPath string) string {
	f, err := os.Open(cfgPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "home") {
			v = strings.TrimSpace(v)
			if filepath.IsAbs(v) {
				return filepath.Clean(v)
			}
			return ""
		}
	}
	return ""
}

func validateSandbox(cmd *exec.Cmd, policy SandboxPolicy) error {
	if cmd == nil || cmd.Process != nil || cmd.Path == "" {
		return ErrSandboxPolicy
	}
	if !validSandboxPath(cmd.Path) {
		return ErrSandboxPolicy
	}
	for _, p := range policy.ReadPaths {
		if !validSandboxPath(p) {
			return ErrSandboxPolicy
		}
	}
	for _, p := range policy.WritePaths {
		if !validSandboxPath(p) {
			return ErrSandboxPolicy
		}
	}
	return nil
}

func validSandboxPath(p string) bool {
	if p == "" || !filepath.IsAbs(p) {
		return false
	}
	if strings.ContainsAny(p, "\x00\r\n") {
		return false
	}
	clean := filepath.Clean(p)
	// Reject granting the filesystem root (e.g. "/" or "C:\").
	if filepath.Dir(clean) == clean {
		return false
	}
	return true
}

func isBroadPrefix(p string) bool {
	clean := filepath.Clean(p)
	if filepath.Dir(clean) == clean {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if clean == filepath.Clean(home) {
			return true
		}
		if resolvedHome, err := filepath.EvalSymlinks(home); err == nil && clean == filepath.Clean(resolvedHome) {
			return true
		}
	}
	switch clean {
	case "/Users", "/home", "/usr", "/var", "/private", "/private/var", "/tmp", "/private/tmp":
		return true
	}
	return false
}

// resolveExistingPath resolves symlinks on p, or on its longest existing
// ancestor if p does not exist yet (such as a file to be created inside a
// scratch directory).
func resolveExistingPath(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{filepath.Clean(resolved)}, tail...)
			return filepath.Join(parts...)
		}
	}
}
