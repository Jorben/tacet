//go:build windows

package platform

import (
	"os/exec"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	disableMaxPrivilege = 0x1
	lowIntegritySID     = "S-1-16-4096"

	jobObjectBasicUIRestrictions = 4

	jobObjectUILimitHandles          = 0x00000001
	jobObjectUILimitReadClipboard    = 0x00000002
	jobObjectUILimitWriteClipboard   = 0x00000004
	jobObjectUILimitSystemParameters = 0x00000008
	jobObjectUILimitDisplaySettings  = 0x00000010
	jobObjectUILimitGlobalAtoms      = 0x00000020
	jobObjectUILimitDesktop          = 0x00000040
	jobObjectUILimitExitWindows      = 0x00000080

	jobObjectUILimitAll = jobObjectUILimitHandles |
		jobObjectUILimitReadClipboard |
		jobObjectUILimitWriteClipboard |
		jobObjectUILimitSystemParameters |
		jobObjectUILimitDisplaySettings |
		jobObjectUILimitGlobalAtoms |
		jobObjectUILimitDesktop |
		jobObjectUILimitExitWindows
)

type jobObjectBasicUIRestrictionsInfo struct {
	UIRestrictionsClass uint32
}

var (
	modAdvapi32             = windows.NewLazySystemDLL("advapi32.dll")
	procCreateRestrictedTok = modAdvapi32.NewProc("CreateRestrictedToken")
)

// SandboxSupported reports whether full SandboxPolicy enforcement (including
// network deny and read-path allowlisting) is active on Windows.
//
// Restricted Token + Low Integrity + Job Object UI limits restrict privilege,
// Medium/High-integrity writes, UI/clipboard access, and process-tree escape,
// but do not yet block network sockets or enforce per-path ReadPaths ACLs
// (which require AppContainer verified on a real Windows host; architecture 10).
// Returning false keeps security dashboards and third-party plugin admission
// (SEC-07, FR-45) truthful until AppContainer verification lands.
func SandboxSupported() bool { return false }

// SandboxStatus returns a truthful summary of the OS sandbox capabilities
// currently implemented on Windows.
func SandboxStatus() string {
	return "windows-restricted-token+job: partial (restricted-token, low-integrity, job-ui-limits; network-deny and read-allowlist require AppContainer)"
}

// ApplySandbox attaches a privilege-stripped, Low Integrity restricted primary
// token and non-interactive window creation flags to cmd.
//
// Callers running workers on Windows should also pair this with StartTree and
// ConfigureSandboxJob to enforce Job Object UI and process-tree termination
// limits. Full network-deny and ReadPaths isolation requires AppContainer
// (not yet implemented; see SandboxSupported and SandboxStatus).
func ApplySandbox(cmd *exec.Cmd, policy SandboxPolicy) error {
	if err := validateSandbox(cmd, policy); err != nil {
		return err
	}

	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Token != 0 {
		return ErrSandboxPolicy
	}

	restricted, err := createLowIntegrityRestrictedToken()
	if err != nil {
		return ErrSandboxUnavailable
	}

	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Token = syscall.Token(restricted)
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW

	// Go's os/exec does not close SysProcAttr.Token after Start; register a
	// cleanup on SysProcAttr so the handle is released when the command is
	// collected.
	runtime.AddCleanup(cmd.SysProcAttr, func(tok windows.Token) {
		_ = tok.Close()
	}, restricted)

	return nil
}

// ConfigureSandboxJob applies UI isolation (clipboard, desktop, handles,
// display/system settings, shutdown) and kill-on-close / unhandled-exception
// limits to an existing Windows Job Object handle.
func ConfigureSandboxJob(job windows.Handle) error {
	if job == 0 {
		return ErrSandboxPolicy
	}

	ui := jobObjectBasicUIRestrictionsInfo{
		UIRestrictionsClass: jobObjectUILimitAll,
	}
	if _, err := windows.SetInformationJobObject(
		job,
		jobObjectBasicUIRestrictions,
		uintptr(unsafe.Pointer(&ui)),
		uint32(unsafe.Sizeof(ui)),
	); err != nil {
		return ErrSandboxUnavailable
	}

	ext := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	ext.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE |
		windows.JOB_OBJECT_LIMIT_DIE_ON_UNHANDLED_EXCEPTION
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&ext)),
		uint32(unsafe.Sizeof(ext)),
	); err != nil {
		return ErrSandboxUnavailable
	}
	return nil
}

func createLowIntegrityRestrictedToken() (windows.Token, error) {
	if err := procCreateRestrictedTok.Find(); err != nil {
		return 0, err
	}

	var current windows.Token
	const access = windows.TOKEN_DUPLICATE |
		windows.TOKEN_ASSIGN_PRIMARY |
		windows.TOKEN_QUERY |
		windows.TOKEN_ADJUST_DEFAULT
	if err := windows.OpenProcessToken(windows.CurrentProcess(), access, &current); err != nil {
		return 0, err
	}
	defer current.Close()

	var restricted windows.Token
	r1, _, callErr := procCreateRestrictedTok.Call(
		uintptr(current),
		uintptr(disableMaxPrivilege),
		0, 0, // SidsToDisable
		0, 0, // PrivilegesToDelete
		0, 0, // SidsToRestrict
		uintptr(unsafe.Pointer(&restricted)),
	)
	if r1 == 0 {
		return 0, callErr
	}

	lowSID, err := windows.StringToSid(lowIntegritySID)
	if err != nil {
		_ = restricted.Close()
		return 0, err
	}
	tmlSize := int(unsafe.Sizeof(windows.Tokenmandatorylabel{}))
	totalSize := tmlSize + int(lowSID.Len())
	buf := make([]byte, totalSize)
	tml := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf[0]))
	tml.Label = windows.SIDAndAttributes{
		Sid:        lowSID,
		Attributes: windows.SE_GROUP_INTEGRITY,
	}
	err = windows.SetTokenInformation(
		restricted,
		windows.TokenIntegrityLevel,
		&buf[0],
		uint32(totalSize),
	)
	runtime.KeepAlive(lowSID)
	if err != nil {
		_ = restricted.Close()
		return 0, err
	}
	return restricted, nil
}
