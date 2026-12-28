//go:build !darwin && !windows

package platform

import "os/exec"

// SandboxSupported reports false outside the MVP platform baseline.
func SandboxSupported() bool { return false }

// SandboxStatus reports that OS sandboxing is unsupported on this platform.
func SandboxStatus() string { return "unsupported" }

// ApplySandbox fails closed outside the MVP platform baseline; it never leaves
// a command unsandboxed silently.
func ApplySandbox(cmd *exec.Cmd, policy SandboxPolicy) error {
	if err := validateSandbox(cmd, policy); err != nil {
		return err
	}
	return ErrSandboxUnavailable
}
