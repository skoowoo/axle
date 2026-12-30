package workspace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

// --- Controller Port & Config ---

// ShellController is the optional live-shell control surface used by axle.Harness
// to apply permission-mode write/network posture without depending on AgshExec.
type ShellController interface {
	SetAllowWrite(allow bool)
	SetNetworkMode(mode agsh.NetworkMode)
	EnvironmentInfo() agsh.EnvironmentInfo
}

// AgshConfig configures Axle's pure shell execution adapter backed by agsh.
// Policy rules, permission modes, and approval workflows belong in package
// permission and are plugged in via Shell.Hooks or BuildHooks.
type AgshConfig struct {
	Shell          agsh.Config                         // pre-compiled agsh runtime config
	BuildHooks     func(aud agsh.AuditSink) agsh.Hooks // optional hook factory receiving the composed non-owning AuditSink
	DefaultTimeout time.Duration
	ShellOptions
}

// ShellOptions configures runtime execution knobs of the built-in agsh shell
// adapter (custom pure-Go builtins, environment, output limits, and audit sinks).
// Permission rules, presets, and approval workflows belong in package permission.
type ShellOptions struct {
	Builtins    *agsh.BuiltinRegistry // optional pure-Go in-process commands exposed inside bash scripts
	BaseEnv     []string
	OutputLimit int
	ArtifactDir string
	AuditLog    string         // optional JSONL audit file path (opened and closed by AgshExec if Shell.Audit is nil)
	Audit       agsh.AuditSink // optional programmatic AuditSink composed with Shell.Audit/AuditLog
}

// --- AgshExec ---

// AgshExec is a thin workspace.Exec adapter over agsh.Shell with zero shadow
// state and zero knowledge of permission modes or approval workflows.
type AgshExec struct {
	baseCfg          agsh.Config
	defaultTimeout   time.Duration
	ownedAudit       io.Closer
	ownedArtifactDir string

	mu    sync.Mutex
	shell *agsh.Shell
}

var (
	_ Exec                   = (*AgshExec)(nil)
	_ ExecToolDescriber      = (*AgshExec)(nil)
	_ ExecReadOnlyClassifier = (*AgshExec)(nil)
	_ ShellController        = (*AgshExec)(nil)
	_ io.Closer              = (*AgshExec)(nil)
)

// NewAgshExec constructs a concurrent-safe AgshExec and eagerly initializes its
// backing *agsh.Shell from cfg.
func NewAgshExec(cfg AgshConfig) (*AgshExec, error) {
	rtCfg := cfg.Shell

	cwd := strings.TrimSpace(rtCfg.Dir)
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("agsh exec: getwd: %w", err)
		}
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return nil, fmt.Errorf("agsh exec: abs cwd: %w", err)
	}
	rtCfg.Dir = filepath.Clean(absCwd)

	timeout := rtCfg.Timeout
	if timeout <= 0 {
		timeout = cfg.DefaultTimeout
	}
	if timeout < 0 {
		timeout = 0
	} else if timeout == 0 {
		timeout = 2 * time.Minute
	}
	rtCfg.Timeout = 0 // per-call timeout is enforced via context in Run

	outCfg := rtCfg.Output
	if outCfg.MaxBytes <= 0 {
		if cfg.OutputLimit > 0 {
			outCfg.MaxBytes = cfg.OutputLimit
		} else {
			outCfg.MaxBytes = defaultExecOutputLimit
		}
	}
	if strings.TrimSpace(outCfg.ArtifactDir) == "" && strings.TrimSpace(cfg.ArtifactDir) != "" {
		outCfg.ArtifactDir = strings.TrimSpace(cfg.ArtifactDir)
	}
	var ownedArtDir string
	if strings.TrimSpace(outCfg.ArtifactDir) == "" && outCfg.MaxBytes > 0 {
		ownedArtDir = ephemeralArtifactDirPath()
		outCfg.ArtifactDir = ownedArtDir
	}
	if !outCfg.Sanitize {
		outCfg.Sanitize = true
	}
	rtCfg.Output = outCfg

	var ownedAudit io.Closer
	fileSink := rtCfg.Audit
	if fileSink != nil {
		ownedAudit = fileSink
	} else if strings.TrimSpace(cfg.AuditLog) != "" {
		s, err := agsh.OpenAuditFile(cfg.AuditLog)
		if err != nil {
			return nil, fmt.Errorf("agsh exec: open audit log: %w", err)
		}
		fileSink = s
		ownedAudit = s
	}
	var borrowed agsh.AuditSink
	if sink := composeAuditSinks(fileSink, cfg.Audit); sink != nil {
		borrowed = borrowedAuditSink{sink}
	}
	rtCfg.Audit = borrowed

	if cfg.Builtins != nil {
		rtCfg.Builtins = cfg.Builtins
	}
	if len(cfg.BaseEnv) > 0 {
		rtCfg.Env.Base = append([]string(nil), cfg.BaseEnv...)
	}
	if cfg.BuildHooks != nil {
		rtCfg.Hooks = cfg.BuildHooks(borrowed)
	}

	sh, err := agsh.New(rtCfg)
	if err != nil {
		if ownedAudit != nil {
			_ = ownedAudit.Close()
		}
		return nil, err
	}

	return &AgshExec{
		baseCfg:          rtCfg,
		defaultTimeout:   timeout,
		ownedAudit:       ownedAudit,
		ownedArtifactDir: ownedArtDir,
		shell:            sh,
	}, nil
}

// Run executes req.Command via agsh and translates the structured result to ExecResult.
func (a *AgshExec) Run(ctx context.Context, req ExecRequest) (ExecResult, error) {
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = a.defaultTimeout
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	dir := strings.TrimSpace(req.Cwd)
	if dir == "" {
		dir = a.baseCfg.Dir
	}
	if absDir, aerr := filepath.Abs(dir); aerr == nil {
		dir = filepath.Clean(absDir)
	}

	sh := a.liveShell()
	if sh == nil {
		return ExecResult{}, fmt.Errorf("agsh exec: shell is closed")
	}

	if (strings.TrimSpace(req.Cwd) != "" && dir != a.baseCfg.Dir) || len(req.Env) > 0 {
		overrideCfg := a.baseCfg
		overrideCfg.Dir = dir
		overrideCfg.ReadOnly = !sh.AllowWrite()
		overrideCfg.Sandbox.Network = sh.NetworkMode()
		overrideCfg.Timeout = timeout
		if len(req.Env) > 0 {
			merged := make(map[string]string, len(overrideCfg.Env.Set)+len(req.Env))
			for k, v := range overrideCfg.Env.Set {
				merged[k] = v
			}
			for _, kv := range req.Env {
				if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
					merged[k] = v
				}
			}
			overrideCfg.Env.Set = merged
		}
		tmpSh, err := agsh.New(overrideCfg)
		if err != nil {
			return ExecResult{}, err
		}
		defer tmpSh.Close()
		sh = tmpSh
	}

	res := sh.Run(runCtx, req.Command)

	stderrText := res.Stderr.Text
	if res.Denied && res.DenyReason != "" {
		if stderrText != "" && !strings.HasSuffix(stderrText, "\n") {
			stderrText += "\n"
		}
		stderrText += res.DenyReason
	}

	artPath := res.Stdout.ArtifactPath
	if artPath == "" {
		artPath = res.Stderr.ArtifactPath
	}
	out := ExecResult{
		Stdout:       res.Stdout.Text,
		Stderr:       stderrText,
		ExitCode:     res.ExitCode,
		TimedOut:     res.TimedOut,
		Truncated:    res.Stdout.Truncated || res.Stderr.Truncated,
		ArtifactPath: artPath,
	}
	if len(res.BackgroundJobs) > 0 {
		out.BackgroundJobs = make([]BackgroundJob, len(res.BackgroundJobs))
		for i, j := range res.BackgroundJobs {
			out.BackgroundJobs[i] = BackgroundJob{
				Job:     j.Job,
				PID:     j.PID,
				Command: j.Command,
			}
		}
	}

	if res.TimedOut {
		out.Timeout = timeout
		if out.ExitCode == 0 {
			out.ExitCode = 124
		}
		return out, context.DeadlineExceeded
	}
	if se, ok := runtime.AsSuspendError(res.Err); ok {
		return out, se
	}
	if ctx.Err() != nil && res.Err != nil {
		if out.ExitCode == 0 {
			out.ExitCode = -1
		}
		return out, ctx.Err()
	}
	return out, nil
}

// Close releases background processes, owned artifact directories, and any
// executor-owned audit file sink. Safe to call multiple times.
func (a *AgshExec) Close() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	sh := a.shell
	a.shell = nil
	ownedAudit := a.ownedAudit
	a.ownedAudit = nil
	artDir := a.ownedArtifactDir
	a.ownedArtifactDir = ""
	a.mu.Unlock()

	var firstErr error
	if sh != nil {
		firstErr = sh.Close()
	}
	if artDir != "" {
		if err := os.RemoveAll(artDir); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if ownedAudit != nil {
		if err := ownedAudit.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// SetAllowWrite updates whether shell & OS sandbox writes are permitted.
func (a *AgshExec) SetAllowWrite(allow bool) {
	if sh := a.liveShell(); sh != nil {
		sh.SetAllowWrite(allow)
	}
}

// SetNetworkMode updates the OS sandbox network posture on the live shell.
func (a *AgshExec) SetNetworkMode(mode agsh.NetworkMode) {
	if sh := a.liveShell(); sh != nil {
		sh.SetNetworkMode(mode)
	}
}

// EnvironmentInfo delegates directly to the backing agsh.Shell.
func (a *AgshExec) EnvironmentInfo() agsh.EnvironmentInfo {
	sh := a.liveShell()
	if sh == nil {
		return agsh.EnvironmentInfo{}
	}
	info := sh.EnvironmentInfo()
	info.DefaultTimeout = a.defaultTimeout
	return info
}

// ToolDescription implements ExecToolDescriber.
func (a *AgshExec) ToolDescription() string {
	return a.EnvironmentInfo().FormatToolDescription()
}

// IsReadOnlyCommand implements ExecReadOnlyClassifier so BashTool can dispatch
// pure read-only shell commands concurrently while keeping mutations sequential.
func (a *AgshExec) IsReadOnlyCommand(command string) bool {
	if sh := a.liveShell(); sh != nil {
		return sh.IsReadOnlyScript(command)
	}
	return false
}

// PathGuard returns the shared agsh.PathGuard bound to this executor.
func (a *AgshExec) PathGuard() *agsh.PathGuard {
	if sh := a.liveShell(); sh != nil {
		return sh.PathGuard()
	}
	return a.baseCfg.PathGuard
}

// ArtifactDir returns the active output artifact directory, or "" if disabled.
func (a *AgshExec) ArtifactDir() string {
	if a == nil {
		return ""
	}
	return a.baseCfg.Output.ArtifactDir
}

// --- Internal Helpers ---

func (a *AgshExec) liveShell() *agsh.Shell {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	sh := a.shell
	a.mu.Unlock()
	return sh
}

func composeAuditSinks(fileSink, custom agsh.AuditSink) agsh.AuditSink {
	if fileSink == nil && custom == nil {
		return nil
	}
	return agsh.MultiAuditSink(fileSink, custom)
}

type borrowedAuditSink struct{ agsh.AuditSink }

func (borrowedAuditSink) Close() error { return nil }

func ephemeralArtifactDirPath() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return filepath.Join(os.TempDir(), "axle-agsh-out-"+hex.EncodeToString(b[:]))
}
