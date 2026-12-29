//go:build darwin

package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const sandboxExecPath = "/usr/bin/sandbox-exec"

// SandboxSupported reports whether macOS Seatbelt enforcement is available on
// this host.
func SandboxSupported() bool {
	info, err := os.Stat(sandboxExecPath)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

// SandboxStatus returns a truthful summary of the OS sandbox capabilities
// enforced on macOS for diagnostics and the local security dashboard.
func SandboxStatus() string {
	if !SandboxSupported() {
		return "darwin-seatbelt: unavailable (/usr/bin/sandbox-exec missing)"
	}
	return "darwin-seatbelt: enforced (deny-default fs, write-allowlist, network-deny, no-fork)"
}

// ApplySandbox wraps cmd with macOS Seatbelt (/usr/bin/sandbox-exec -p <profile> -- ...)
// enforcing policy. It preserves cmd.Path as argv[0] of the target process (so
// Python venvs still locate pyvenv.cfg), preserves cmd.Env (including any
// platform.Mark generation tag), and preserves inherited cmd.ExtraFiles.
//
// Once /usr/bin/sandbox-exec applies the profile and execs the target binary,
// the process image is the non-Apple target executable (e.g. managed Python),
// so platform.ReapMarked can read its environment via kern.procargs2.
func ApplySandbox(cmd *exec.Cmd, policy SandboxPolicy) error {
	if err := validateSandbox(cmd, policy); err != nil {
		return err
	}
	if !SandboxSupported() {
		return ErrSandboxUnavailable
	}
	origPath := filepath.Clean(cmd.Path)
	if origPath == sandboxExecPath {
		return ErrSandboxPolicy
	}

	profile, err := buildSeatbeltProfile(origPath, policy)
	if err != nil {
		return err
	}

	var origArgs []string
	if len(cmd.Args) > 1 {
		origArgs = append([]string(nil), cmd.Args[1:]...)
	}
	wrapped := make([]string, 0, 5+len(origArgs))
	wrapped = append(wrapped, sandboxExecPath, "-p", profile, "--", cmd.Path)
	wrapped = append(wrapped, origArgs...)

	cmd.Path = sandboxExecPath
	cmd.Args = wrapped
	return nil
}

// systemReadSubpaths are the minimal macOS read-only system locations needed
// by dyld, libc, and CPython native extensions. User directories ($HOME,
// Desktop, Documents, workspace storage) are never included.
var systemReadSubpaths = []string{
	"/usr/lib",
	"/usr/share",
	"/System/Library",
	"/System/Cryptexes",
	"/System/Volumes/Preboot/Cryptexes",
	"/Library/Apple",
	"/private/var/db/dyld",
	"/private/var/db/timezone",
}

var systemMapExecSubpaths = []string{
	"/usr/lib",
	"/System/Library",
	"/System/Cryptexes",
	"/System/Volumes/Preboot/Cryptexes",
	"/Library/Apple",
}

var systemReadLiterals = []string{
	"/",
	"/dev/null",
	"/dev/zero",
	"/dev/urandom",
	"/dev/random",
}

var systemMetadataSubpaths = []string{
	"/usr",
	"/System",
	"/Library",
	"/dev",
}

// acceleratorMachServices are the minimal macOS XPC/Mach services required by
// on-device CoreML, Metal shader compilation, and Apple Neural Engine workers
// when SandboxPolicy.AllowAccelerator is true.
var acceleratorMachServices = []string{
	"com.apple.MTLCompilerService",
	"com.apple.appleneuralengine",
	"com.apple.aned",
	"com.apple.aneuserd",
	"com.apple.ANECompilerService",
}

// acceleratorIOKitUserClients are the minimal macOS IOKit user client classes
// required to open Apple Silicon / Metal GPU and Apple Neural Engine compute
// devices when SandboxPolicy.AllowAccelerator is true.
var acceleratorIOKitUserClients = []string{
	"AGXCommandQueue",
	"AGXDevice",
	"AGXDeviceUserClient",
	"AGXSharedUserClient",
	"H11ANEInDirectPathClient",
	"H1xANELoadBalancerDirectPathClient",
	"IOAccelContext",
	"IOAccelContext2",
	"IOAccelDevice",
	"IOAccelDevice2",
	"IOAccelSharedUserClient",
	"IOAccelSharedUserClient2",
	"IOAccelSubmitter2",
	"IOSurfaceRootUserClient",
}

func buildSeatbeltProfile(targetPath string, policy SandboxPolicy) (string, error) {
	resolvedTarget := resolveExistingPath(targetPath)
	if !validSandboxPath(resolvedTarget) {
		return "", ErrSandboxPolicy
	}

	execLiterals := newPathSet()
	execLiterals.add(targetPath)
	execLiterals.add(resolvedTarget)

	// macOS Framework builds of Python (e.g. Homebrew or python.org) install a
	// stub launcher at Python.framework/Versions/<ver>/bin/python* that
	// immediately re-execs (posix_spawn with POSIX_SPAWN_SETEXEC, no fork) the
	// sibling Resources/Python.app/Contents/MacOS/Python executable. Allow only
	// that exact framework bundle executable literal when present.
	var frameworkBundleExecs []string
	if bundleExec := pythonFrameworkBundleExecutable(resolvedTarget); bundleExec != "" {
		resolvedBundle := resolveExistingPath(bundleExec)
		if validSandboxPath(resolvedBundle) {
			execLiterals.add(bundleExec)
			execLiterals.add(resolvedBundle)
			frameworkBundleExecs = append(frameworkBundleExecs, bundleExec, resolvedBundle)
		}
	}

	readSubpaths := newPathSet()
	readLiterals := newPathSet()
	mapExecSubpaths := newPathSet()
	mapExecLiterals := newPathSet()
	writeSubpaths := newPathSet()
	writeLiterals := newPathSet()
	metaLiterals := newPathSet()
	metaSubpaths := newPathSet()

	for _, p := range systemReadSubpaths {
		readSubpaths.add(p)
	}
	for _, p := range systemMapExecSubpaths {
		mapExecSubpaths.add(p)
	}
	for _, p := range systemReadLiterals {
		readLiterals.add(p)
	}
	for _, p := range systemMetadataSubpaths {
		metaSubpaths.add(p)
	}

	// Allow reading, mapping, and exec-ing the exact target executable literal
	// (never its parent directory unless explicitly listed in ReadPaths).
	for _, p := range append([]string{targetPath, resolvedTarget}, frameworkBundleExecs...) {
		readLiterals.add(p)
		mapExecLiterals.add(p)
		addAncestors(metaLiterals, p)
	}

	addPath := func(raw string, subpaths, literals *pathSet, allowMapExec bool) error {
		clean := filepath.Clean(raw)
		resolved := resolveExistingPath(clean)
		if !validSandboxPath(resolved) {
			return ErrSandboxPolicy
		}
		for _, candidate := range []string{clean, resolved} {
			addAncestors(metaLiterals, candidate)
			if isExistingNonDir(candidate) {
				literals.add(candidate)
				metaLiterals.add(candidate)
				if allowMapExec {
					mapExecLiterals.add(candidate)
				}
			} else {
				subpaths.add(candidate)
				metaSubpaths.add(candidate)
				if allowMapExec {
					mapExecSubpaths.add(candidate)
				}
			}
		}
		return nil
	}

	for _, p := range policy.ReadPaths {
		if err := addPath(p, readSubpaths, readLiterals, true); err != nil {
			return "", err
		}
	}
	for _, p := range policy.WritePaths {
		// WritePaths grants read+write, never file-map-executable (W^X).
		if err := addPath(p, writeSubpaths, writeLiterals, false); err != nil {
			return "", err
		}
		if err := addPath(p, readSubpaths, readLiterals, false); err != nil {
			return "", err
		}
	}

	// /dev/null is writable so processes can discard diagnostics cleanly.
	writeLiterals.add("/dev/null")

	var b strings.Builder
	b.WriteString("(version 1)\n")
	b.WriteString("(deny default)\n")
	b.WriteString("(allow signal (target self))\n")
	b.WriteString("(allow sysctl-read)\n")

	writeRule(&b, "process-exec", nil, execLiterals.sorted())
	writeRule(&b, "file-map-executable", mapExecSubpaths.sorted(), mapExecLiterals.sorted())
	writeRule(&b, "file-read-metadata", metaSubpaths.sorted(), metaLiterals.sorted())
	writeRule(&b, "file-read*", readSubpaths.sorted(), readLiterals.sorted())
	writeRule(&b, "file-write*", writeSubpaths.sorted(), writeLiterals.sorted())

	if policy.AllowAccelerator {
		writeNamedRule(&b, "mach-lookup", "global-name", acceleratorMachServices)
		b.WriteString("(allow iokit-get-properties)\n")
		writeNamedRule(&b, "iokit-open", "iokit-user-client-class", acceleratorIOKitUserClients)
	}

	if policy.DenyNetwork {
		b.WriteString("(deny network*)\n")
	} else {
		b.WriteString("(allow network*)\n")
	}

	return b.String(), nil
}

func writeNamedRule(b *strings.Builder, op, predicate string, values []string) {
	if len(values) == 0 {
		return
	}
	b.WriteString("(allow ")
	b.WriteString(op)
	for _, v := range values {
		b.WriteString("\n  (")
		b.WriteString(predicate)
		b.WriteByte(' ')
		b.WriteString(sbplQuote(v))
		b.WriteByte(')')
	}
	b.WriteString(")\n")
}

func writeRule(b *strings.Builder, op string, subpaths, literals []string) {
	if len(subpaths) == 0 && len(literals) == 0 {
		return
	}
	b.WriteString("(allow ")
	b.WriteString(op)
	for _, p := range literals {
		b.WriteString("\n  (literal ")
		b.WriteString(sbplQuote(p))
		b.WriteString(")")
	}
	for _, p := range subpaths {
		b.WriteString("\n  (subpath ")
		b.WriteString(sbplQuote(p))
		b.WriteString(")")
	}
	b.WriteString(")\n")
}

// sbplQuote formats s as a Seatbelt (TinyScheme) double-quoted string literal.
func sbplQuote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteByte(s[i])
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

func isExistingNonDir(p string) bool {
	info, err := os.Lstat(p)
	if err != nil {
		return false
	}
	// Symlinks to directories should use subpath rules; only regular non-symlink files use literal.
	if info.Mode()&os.ModeSymlink != 0 {
		targetInfo, err := os.Stat(p)
		return err == nil && !targetInfo.IsDir()
	}
	return !info.IsDir()
}

// pythonFrameworkBundleExecutable returns the sibling
// Resources/Python.app/Contents/MacOS/Python executable when resolvedTarget is
// a macOS Python.framework launcher binary (Python.framework/Versions/<ver>/bin/*).
func pythonFrameworkBundleExecutable(resolvedTarget string) string {
	binDir := filepath.Dir(resolvedTarget)
	if filepath.Base(binDir) != "bin" {
		return ""
	}
	verDir := filepath.Dir(binDir)
	versionsDir := filepath.Dir(verDir)
	if filepath.Base(versionsDir) != "Versions" {
		return ""
	}
	fwDir := filepath.Dir(versionsDir)
	if filepath.Base(fwDir) != "Python.framework" {
		return ""
	}
	candidate := filepath.Join(verDir, "Resources", "Python.app", "Contents", "MacOS", "Python")
	if !isExistingNonDir(candidate) {
		return ""
	}
	return candidate
}

// addAncestors adds every strict ancestor directory of p (up to "/") so path
// resolution (stat/lstat along the path prefix) succeeds without granting
// directory listing or read access to sibling entries.
func addAncestors(set *pathSet, p string) {
	cur := filepath.Dir(filepath.Clean(p))
	for {
		set.add(cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
}

type pathSet struct {
	items map[string]struct{}
}

func newPathSet() *pathSet { return &pathSet{items: map[string]struct{}{}} }

func (s *pathSet) add(p string) {
	if p != "" {
		s.items[p] = struct{}{}
	}
}

func (s *pathSet) sorted() []string {
	if len(s.items) == 0 {
		return nil
	}
	out := make([]string, 0, len(s.items))
	for p := range s.items {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
