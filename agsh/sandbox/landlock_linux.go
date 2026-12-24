//go:build linux

package sandbox

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Linux Landlock ABI constants (linux/landlock.h).
const (
	landlockCreateRulesetVersion = 1 << 0
	landlockRulePathBeneath      = 1

	// ABI v1 FS rights
	landlockFSExecute    uint64 = 1 << 0
	landlockFSWriteFile  uint64 = 1 << 1
	landlockFSReadFile   uint64 = 1 << 2
	landlockFSReadDir    uint64 = 1 << 3
	landlockFSRemoveDir  uint64 = 1 << 4
	landlockFSRemoveFile uint64 = 1 << 5
	landlockFSMakeChar   uint64 = 1 << 6
	landlockFSMakeDir    uint64 = 1 << 7
	landlockFSMakeReg    uint64 = 1 << 8
	landlockFSMakeSock   uint64 = 1 << 9
	landlockFSMakeFifo   uint64 = 1 << 10
	landlockFSMakeBlock  uint64 = 1 << 11
	landlockFSMakeSym    uint64 = 1 << 12
	// ABI v2
	landlockFSRefer uint64 = 1 << 13
	// ABI v3
	landlockFSTruncate uint64 = 1 << 14

	// ABI v4 TCP network rights (Linux 6.7+)
	landlockNetBindTCP    uint64 = 1 << 0
	landlockNetConnectTCP uint64 = 1 << 1

	landlockFSReadOnly        = landlockFSExecute | landlockFSReadFile | landlockFSReadDir
	landlockFSAllV1    uint64 = (1 << 13) - 1
)

var (
	landlockProbeOnce sync.Once
	landlockCaps      Capabilities
	landlockABI       int
)

// Landlock isolates child processes on Linux 5.13+ using the Landlock LSM via a
// self-exec trampoline that installs the ruleset before execve.
type Landlock struct {
	TrampolinePath string
}

// NewLandlock returns a Linux Landlock sandbox backend.
func NewLandlock() Sandbox {
	return Landlock{}
}

// Auto selects Landlock on Linux if the host kernel supports it, otherwise Noop.
func Auto() Sandbox {
	sb := Landlock{}
	caps := sb.Capabilities()
	if caps.Available && caps.Enforcing {
		return sb
	}
	return Noop{reason: caps.Detail}
}

func probeLandlockABI() (int, error) {
	r1, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, landlockCreateRulesetVersion)
	if errno != 0 {
		return 0, errno
	}
	return int(r1), nil
}

// Capabilities queries the running Linux kernel for Landlock LSM ABI support.
func (Landlock) Capabilities() Capabilities {
	landlockProbeOnce.Do(func() {
		abi, err := probeLandlockABI()
		landlockABI = abi
		base := Capabilities{
			Name: "landlock",
			OS:   runtime.GOOS,
			Arch: runtime.GOARCH,
		}
		if err != nil || abi <= 0 {
			base.Detail = fmt.Sprintf("kernel Landlock LSM unavailable (%v)", err)
			landlockCaps = base
			return
		}
		base.Available = true
		base.Enforcing = true
		base.FSReadLimit = true
		base.FSWriteLimit = true
		base.NetworkLimit = abi >= 4
		if abi >= 4 {
			base.Detail = fmt.Sprintf("available (Landlock ABI v%d, FS + TCP net)", abi)
		} else {
			base.Detail = fmt.Sprintf("available (Landlock ABI v%d, FS only; TCP net requires ABI v4 / Linux 6.7+)", abi)
		}
		landlockCaps = base
	})
	return landlockCaps
}

// WrapCommand wraps cmd with the self-exec Landlock trampoline.
func (l Landlock) WrapCommand(ctx context.Context, cmd *exec.Cmd, profile Profile) (*exec.Cmd, error) {
	caps := l.Capabilities()
	if !caps.Available || !caps.Enforcing {
		return nil, fmt.Errorf("landlock sandbox unavailable: %s", caps.Detail)
	}

	exe := l.TrampolinePath
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve agsh executable for landlock trampoline: %w", err)
		}
	}

	spec := BuildLandlockSpec(profile)
	encoded, err := EncodeLandlockSpec(spec)
	if err != nil {
		return nil, err
	}

	targetPath := cmd.Path
	if targetPath == "" && len(cmd.Args) > 0 {
		targetPath = cmd.Args[0]
	}

	// <exe> __agsh_landlock_exec <encoded-spec> -- <targetPath> <argv0> <argv1...>
	wrappedArgs := make([]string, 0, 5+len(cmd.Args))
	wrappedArgs = append(wrappedArgs, TrampolineArg, encoded, "--", targetPath)
	if len(cmd.Args) > 0 {
		wrappedArgs = append(wrappedArgs, cmd.Args...)
	} else {
		wrappedArgs = append(wrappedArgs, targetPath)
	}

	wrapped := exec.CommandContext(ctx, exe, wrappedArgs...)
	wrapped.Dir = cmd.Dir
	wrapped.Env = cmd.Env
	wrapped.Stdin = cmd.Stdin
	wrapped.Stdout = cmd.Stdout
	wrapped.Stderr = cmd.Stderr
	wrapped.SysProcAttr = cmd.SysProcAttr
	wrapped.Cancel = cmd.Cancel
	wrapped.WaitDelay = cmd.WaitDelay
	return wrapped, nil
}

// MaybeRunTrampoline must be called at the very start of main(). If the binary
// was re-executed as a Landlock trampoline, it installs the Landlock ruleset
// into the current process and calls syscall.Exec to replace itself with the
// target command (never returning on success).
func MaybeRunTrampoline() {
	if len(os.Args) < 6 || os.Args[1] != TrampolineArg || os.Args[3] != "--" {
		return
	}
	spec, err := DecodeLandlockSpec(os.Args[2])
	if err != nil {
		fmt.Fprintf(os.Stderr, "agsh landlock: decode spec: %v\n", err)
		os.Exit(126)
	}
	targetPath := os.Args[4]
	targetArgv := os.Args[5:]

	if err := applyLandlock(spec); err != nil {
		fmt.Fprintf(os.Stderr, "agsh landlock: apply ruleset: %v\n", err)
		os.Exit(126)
	}

	if err := syscall.Exec(targetPath, targetArgv, os.Environ()); err != nil {
		fmt.Fprintf(os.Stderr, "agsh landlock: exec %s: %v\n", targetPath, err)
		os.Exit(126)
	}
}

func applyLandlock(spec LandlockSpec) error {
	abi, err := probeLandlockABI()
	if err != nil || abi <= 0 {
		return fmt.Errorf("landlock unsupported: %w", err)
	}

	handledFS := landlockFSAllV1
	if abi >= 2 {
		handledFS |= landlockFSRefer
	}
	if abi >= 3 {
		handledFS |= landlockFSTruncate
	}

	var handledNet uint64
	if abi >= 4 && spec.Network == NetworkNone {
		handledNet = landlockNetBindTCP | landlockNetConnectTCP
	}

	// Build struct landlock_ruleset_attr (8 bytes for ABI < 4, 16 bytes for ABI >= 4).
	var attr [16]byte
	binary.LittleEndian.PutUint64(attr[0:8], handledFS)
	attrSize := uintptr(8)
	if abi >= 4 && handledNet != 0 {
		binary.LittleEndian.PutUint64(attr[8:16], handledNet)
		attrSize = 16
	}

	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr[0])), attrSize, 0)
	if errno != 0 {
		return fmt.Errorf("landlock_create_ruleset: %w", errno)
	}
	rulesetFD := int(fd)
	defer unix.Close(rulesetFD)

	readAccess := landlockFSReadOnly & handledFS
	writeAccess := handledFS

	for _, p := range spec.ReadPaths {
		_ = addLandlockPathRule(rulesetFD, p, readAccess)
	}
	for _, p := range spec.WritePaths {
		_ = addLandlockPathRule(rulesetFD, p, writeAccess)
	}

	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("prctl(PR_SET_NO_NEW_PRIVS): %w", err)
	}

	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(rulesetFD), 0, 0); errno != 0 {
		return fmt.Errorf("landlock_restrict_self: %w", errno)
	}
	return nil
}

// addLandlockPathRule adds a LANDLOCK_RULE_PATH_BENEATH rule using the exact
// 12-byte packed layout required by the Linux kernel ABI.
func addLandlockPathRule(rulesetFD int, path string, access uint64) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)

	// File descriptors that are regular files/devices cannot carry directory-only rights.
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err == nil && (st.Mode&unix.S_IFMT) != unix.S_IFDIR {
		access &^= landlockFSReadDir | landlockFSRemoveDir | landlockFSRemoveFile |
			landlockFSMakeChar | landlockFSMakeDir | landlockFSMakeReg |
			landlockFSMakeSock | landlockFSMakeFifo | landlockFSMakeBlock |
			landlockFSMakeSym | landlockFSRefer
	}
	if access == 0 {
		return nil
	}

	var packed [12]byte
	binary.LittleEndian.PutUint64(packed[0:8], access)
	binary.LittleEndian.PutUint32(packed[8:12], uint32(int32(fd)))

	_, _, errno := unix.Syscall6(
		unix.SYS_LANDLOCK_ADD_RULE,
		uintptr(rulesetFD),
		landlockRulePathBeneath,
		uintptr(unsafe.Pointer(&packed[0])),
		0, 0, 0,
	)
	if errno != 0 {
		return errno
	}
	return nil
}
