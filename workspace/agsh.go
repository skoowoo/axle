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
	"sync/atomic"
	"time"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

// AgshHooks bundles execution hooks injected into agsh (for example by
// permission.NewShellHooks) without coupling workspace to package permission.
type AgshHooks struct {
	BeforeRun  func(ctx context.Context, script, cwd string) (context.Context, error)
	BeforeExec func(ctx context.Context, ev agsh.ExecEvent) error
	BeforeFile func(ctx context.Context, ev agsh.FileEvent) error
}

// AgshConfig configures Axle's pure shell execution adapter backed by agsh.
// Policy rules, permission modes, and approval workflows belong in package
// permission and are injected via Shell and Hooks (or SetHooks after construction).
type AgshConfig struct {
	Shell          agsh.Config           // pre-compiled agsh runtime config (Dir, PathGuard, Classifier, Sandbox, Env, Output, Audit, Timeout, ReadOnly)
	Hooks          AgshHooks             // optional static execution hooks
	Builtins       *agsh.BuiltinRegistry // optional pure-Go in-process commands exposed inside bash scripts
	BaseEnv        []string
	DefaultTimeout time.Duration
	OutputLimit    int
	ArtifactDir    string
	AuditLog       string         // optional JSONL audit file path (opened and closed by AgshExec if Shell.Audit is nil)
	Audit          agsh.AuditSink // optional programmatic AuditSink composed with Shell.Audit/AuditLog
}

// AgshExec is axle's built-in workspace.Exec powered by the independent agsh
// shell kernel. It holds zero knowledge of permission modes or approval policies.
type AgshExec struct {
	cfg              AgshConfig
	cwd              string
	pathGuard        *agsh.PathGuard
	classifier       *agsh.Classifier
	osSandbox        agsh.Sandbox
	netMode          atomic.Uint32
	allowWrite       atomic.Bool
	denyTempWrite    bool
	denyCacheWrite   bool
	envCfg           agsh.EnvConfig
	builtins         *agsh.BuiltinRegistry
	hooks            AgshHooks
	auditSink        agsh.AuditSink
	ownedAudit       io.Closer
	outCfg           agsh.OutputConfig
	ownedArtifactDir string

	shellMu sync.Mutex
	shell   *agsh.Shell
}

// NewAgshExec constructs a concurrent-safe AgshExec from a pre-compiled agsh.Config.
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
	absCwd = filepath.Clean(absCwd)

	timeout := rtCfg.Timeout
	if timeout <= 0 {
		timeout = cfg.DefaultTimeout
	}
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	cfg.DefaultTimeout = timeout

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
		if rtCfg.PathGuard != nil {
			rtCfg.PathGuard.AllowRead(ownedArtDir)
		}
	}
	if !outCfg.Sanitize {
		outCfg.Sanitize = true
	}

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
	sink := composeAuditSinks(fileSink, cfg.Audit)

	cls := rtCfg.Classifier
	if cls == nil {
		cls = agsh.DefaultClassifier()
	}

	exec := &AgshExec{
		cfg:              cfg,
		cwd:              absCwd,
		pathGuard:        rtCfg.PathGuard,
		classifier:       cls,
		osSandbox:        rtCfg.Sandbox.Backend,
		denyTempWrite:    rtCfg.Sandbox.DenyTempWrite,
		denyCacheWrite:   rtCfg.Sandbox.DenyCacheWrite,
		envCfg:           rtCfg.Env,
		builtins:         cfg.Builtins,
		hooks:            cfg.Hooks,
		auditSink:        sink,
		ownedAudit:       ownedAudit,
		outCfg:           outCfg,
		ownedArtifactDir: ownedArtDir,
	}
	exec.allowWrite.Store(!rtCfg.ReadOnly)
	exec.netMode.Store(uint32(rtCfg.Sandbox.Network))
	return exec, nil
}

// SetAllowWrite updates whether shell mutations are permitted on the live executor.
func (a *AgshExec) SetAllowWrite(allow bool) {
	if a == nil {
		return
	}
	a.allowWrite.Store(allow)
	a.shellMu.Lock()
	sh := a.shell
	a.shellMu.Unlock()
	if sh != nil {
		sh.SetAllowWrite(allow)
	}
}

// SetNetworkMode updates the OS sandbox network posture on the live executor.
func (a *AgshExec) SetNetworkMode(mode agsh.NetworkMode) {
	if a == nil {
		return
	}
	a.netMode.Store(uint32(mode))
	a.shellMu.Lock()
	sh := a.shell
	a.shellMu.Unlock()
	if sh != nil {
		sh.SetNetworkMode(mode)
	}
}

// AuditSink returns a non-owning handle to the effective composed AuditSink
// (or nil when audit logging is disabled) so external hooks can log into the
// same audit stream without taking ownership of Close().
func (a *AgshExec) AuditSink() agsh.AuditSink {
	if a == nil {
		return nil
	}
	a.shellMu.Lock()
	sink := a.auditSink
	a.shellMu.Unlock()
	if sink == nil {
		return nil
	}
	return borrowedAuditSink{sink}
}

// SetHooks attaches or replaces the execution hooks used by shells created by a.
// Call before the first Run; if a managed shell is already active it is closed
// so the next Run picks up the updated hooks cleanly.
func (a *AgshExec) SetHooks(hooks AgshHooks) {
	if a == nil {
		return
	}
	a.shellMu.Lock()
	a.hooks = hooks
	old := a.shell
	a.shell = nil
	a.shellMu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

// PathGuard returns the shared agsh.PathGuard bound to this executor.
func (a *AgshExec) PathGuard() *agsh.PathGuard {
	if a == nil {
		return nil
	}
	return a.pathGuard
}

// ArtifactDir returns the active output artifact directory (including any ephemeral
// temp directory created by AgshExec), or "" if output spilling is disabled.
func (a *AgshExec) ArtifactDir() string {
	if a == nil {
		return ""
	}
	return a.outCfg.ArtifactDir
}

// EnvironmentInfo returns a factual snapshot of this executor's active runtime,
// sandbox posture, and output budget.
func (a *AgshExec) EnvironmentInfo() agsh.EnvironmentInfo {
	if a == nil {
		return agsh.EnvironmentInfo{}
	}
	sbCaps := (agsh.NoopSandbox{}).Capabilities()
	if a.osSandbox != nil {
		sbCaps = a.osSandbox.Capabilities()
	}
	info := agsh.EnvironmentInfo{
		Shell:             "agsh",
		Dialect:           "POSIX/Bash subset (mvdan.cc/sh/v3)",
		Stateful:          false,
		ReadOnly:          !a.allowWrite.Load(),
		Sandbox:           sbCaps,
		Network:           agsh.NetworkMode(a.netMode.Load()).String(),
		DefaultRead:       "allow",
		AllowTempWrite:    !a.denyTempWrite,
		AllowCacheWrite:   !a.denyCacheWrite,
		ScrubSensitiveEnv: a.envCfg.DenySensitive,
		DefaultTimeout:    a.cfg.DefaultTimeout,
		OutputMaxBytes:    a.outCfg.MaxBytes,
		ArtifactSpill:     strings.TrimSpace(a.outCfg.ArtifactDir) != "",
	}
	if a.pathGuard != nil {
		info.DefaultRead = a.pathGuard.DefaultRead().String()
		info.SensitiveProtected = len(a.pathGuard.DeniedReadPaths()) > 0
	}
	if a.builtins != nil {
		info.Builtins = a.builtins.Names()
	}
	return info
}

// ToolDescription implements ExecToolDescriber.
func (a *AgshExec) ToolDescription() string {
	return a.EnvironmentInfo().FormatToolDescription()
}

// IsReadOnlyCommand implements ExecReadOnlyClassifier so BashTool can dispatch
// pure read-only shell commands concurrently while keeping mutations sequential.
func (a *AgshExec) IsReadOnlyCommand(command string) bool {
	if a == nil {
		return false
	}
	return agsh.IsReadOnlyScript(a.classifier, command)
}

// Close releases background processes, owned artifact directories, and any
// executor-owned audit file sink. Safe to call multiple times.
func (a *AgshExec) Close() error {
	if a == nil {
		return nil
	}
	a.shellMu.Lock()
	sh := a.shell
	a.shell = nil
	ownedAudit := a.ownedAudit
	a.ownedAudit = nil
	a.auditSink = nil
	artDir := a.ownedArtifactDir
	a.ownedArtifactDir = ""
	a.shellMu.Unlock()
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

// Run executes req.Command via agsh and translates the structured result to ExecResult.
func (a *AgshExec) Run(ctx context.Context, req ExecRequest) (ExecResult, error) {
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = a.cfg.DefaultTimeout
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	dir := strings.TrimSpace(req.Cwd)
	if dir == "" {
		dir = a.cwd
	}
	if absDir, aerr := filepath.Abs(dir); aerr == nil {
		dir = filepath.Clean(absDir)
	}

	useManaged := (strings.TrimSpace(req.Cwd) == "" || dir == a.cwd) && len(req.Env) == 0

	var (
		sh  *agsh.Shell
		err error
	)
	if useManaged {
		a.shellMu.Lock()
		if a.shell == nil {
			a.shell, err = a.newShell(a.cwd, nil, 0)
		}
		sh = a.shell
		a.shellMu.Unlock()
		if err != nil {
			return ExecResult{}, err
		}
	} else {
		sh, err = a.newShell(dir, req.Env, timeout)
		if err != nil {
			return ExecResult{}, err
		}
		defer sh.Close()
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

func (a *AgshExec) newShell(dir string, extraEnv []string, timeout time.Duration) (*agsh.Shell, error) {
	envCfg := a.envCfg
	if len(a.cfg.BaseEnv) > 0 {
		envCfg.Base = append([]string(nil), a.cfg.BaseEnv...)
	}
	if len(extraEnv) > 0 {
		merged := make(map[string]string, len(envCfg.Set)+len(extraEnv))
		for k, v := range envCfg.Set {
			merged[k] = v
		}
		for _, kv := range extraEnv {
			if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
				merged[k] = v
			}
		}
		envCfg.Set = merged
	}

	var sink agsh.AuditSink
	if a.auditSink != nil {
		sink = borrowedAuditSink{a.auditSink}
	}

	return agsh.New(agsh.Config{
		Dir:        dir,
		PathGuard:  a.pathGuard,
		Classifier: a.classifier,
		ReadOnly:   !a.allowWrite.Load(),
		BeforeRun:  a.hooks.BeforeRun,
		BeforeExec: a.hooks.BeforeExec,
		BeforeFile: a.hooks.BeforeFile,
		Env:        envCfg,
		Builtins:   a.builtins,
		Sandbox: agsh.SandboxConfig{
			Backend:        a.osSandbox,
			Network:        agsh.NetworkMode(a.netMode.Load()),
			DenyTempWrite:  a.denyTempWrite,
			DenyCacheWrite: a.denyCacheWrite,
		},
		Audit:   sink,
		Output:  a.outCfg,
		Timeout: timeout,
	})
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
