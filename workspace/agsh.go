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
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

// AgshConfig configures Axle's shell execution engine (agsh) and its unified
// permission.Engine.
//
// All fields normalize cleanly onto a single permission.FileConfig before
// compiling — no fields are ever silently discarded.
type AgshConfig struct {
	// FileConfig, when non-nil, provides the base declarative policy & shell config.
	// When nil, starts from permission.Preset(Mode) (default: ModeStandard, or ModeReadOnly if ReadOnly is true).
	FileConfig        *permission.FileConfig
	Mode              permission.Mode // preset used when FileConfig is nil, or layered onto FileConfig when both are set
	ReadOnly          bool            // convenience shorthand for ModeReadOnly
	DefaultCwd        string
	ExtraReadableDirs []string
	ExtraWritableDirs []string
	Rules             []permission.Rule     // optional explicit command permission rules (Allow/Ask/Deny)
	PathRules         []permission.PathRule // optional explicit path permission rules (Allow/Ask/Deny)
	Builtins          *agsh.BuiltinRegistry // optional pure-Go in-process commands exposed inside bash scripts
	Approver          runtime.Approver      // Axle's unified Approver (called directly on PermissionAsk)
	RestrictReads     bool
	Sandbox           string       // "auto" (default) | "strict" | "seatbelt" | "landlock" | "off"
	SandboxBackend    agsh.Sandbox // optional custom OS sandbox backend (takes precedence over Sandbox)
	Network           string       // "" (auto: "none" when ReadOnly else "all") | "none" | "localhost" | "all"
	ScrubEnv          bool
	PassEnv           []string
	BaseEnv           []string
	DefaultTimeout    time.Duration
	OutputLimit       int
	ArtifactDir       string
	AuditLog          string         // optional JSONL audit file path (opened and closed by AgshExec)
	Audit             agsh.AuditSink // optional programmatic AuditSink (composed with AuditLog when both are set)
}

// AgshExec is axle's built-in workspace.Exec powered by the independent agsh
// shell kernel + Axle's unified permission.Engine hooks.
type AgshExec struct {
	cfg              AgshConfig
	cwd              string
	pol              *permission.Engine
	osSandbox        agsh.Sandbox
	baseNetMode      agsh.NetworkMode
	netMode          atomic.Uint32
	allowWrite       atomic.Bool
	denyTempWrite    bool
	denyCacheWrite   bool
	envCfg           agsh.EnvConfig
	builtins         *agsh.BuiltinRegistry
	approver         runtime.Approver
	auditSink        agsh.AuditSink
	ownedAudit       io.Closer
	outCfg           agsh.OutputConfig
	ownedArtifactDir string

	shellMu sync.Mutex
	shell   *agsh.Shell
}

// NewAgshExec validates cfg, compiles the single permission.Engine + PathGuard +
// OS sandbox config once, and returns a concurrent-safe AgshExec.
func NewAgshExec(cfg AgshConfig) (*AgshExec, error) {
	cwd := strings.TrimSpace(cfg.DefaultCwd)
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

	// 1. Resolve base FileConfig cleanly from explicit FileConfig or Mode preset.
	var fc permission.FileConfig
	if cfg.FileConfig != nil {
		fc = *cfg.FileConfig
	} else {
		mode := cfg.Mode
		if cfg.ReadOnly {
			mode = permission.ModeReadOnly
		} else if mode == "" {
			mode = permission.ModeStandard
		}
		preset, ok := permission.Preset(mode)
		if !ok {
			return nil, fmt.Errorf("agsh exec: unknown permission mode %q", mode)
		}
		fc = preset
	}

	// 2. Apply explicit programmatic AgshConfig overrides on top of fc.
	if cfg.ReadOnly {
		fc.Command.Default = string(runtime.PermissionDeny)
		fc.Path.DefaultWrite = string(runtime.PermissionDeny)
		fc.Command.AllowCategories = appendIfMissing(fc.Command.AllowCategories, "readonly")
	}
	if cfg.RestrictReads {
		fc.Path.RestrictReads = true
	}
	if sb := strings.TrimSpace(cfg.Sandbox); sb != "" {
		fc.Sandbox.Backend = sb
	}
	if net := strings.TrimSpace(cfg.Network); net != "" {
		fc.Sandbox.Network = net
	}
	if cfg.ScrubEnv {
		fc.Env.DenySensitive = true
	}
	if len(cfg.PassEnv) > 0 {
		fc.Env.Allow = append(append([]string(nil), fc.Env.Allow...), cfg.PassEnv...)
	}

	// 3. Build single unified permission.Engine and shell runtime config.
	eng, err := fc.BuildEngine(absCwd)
	if err != nil {
		return nil, fmt.Errorf("agsh exec: %w", err)
	}
	if len(cfg.ExtraReadableDirs) > 0 {
		eng.AllowRead(cfg.ExtraReadableDirs...)
	}
	if len(cfg.ExtraWritableDirs) > 0 {
		eng.AllowWrite(cfg.ExtraWritableDirs...)
	}
	// Always protect workspace-local policy file and git hooks/config against self-modification.
	eng.AddPathRule(
		permission.PathRule{
			Name:   "deny:write:.axle/agsh.json",
			Action: runtime.PermissionDeny,
			Op:     agsh.FileWrite,
			Path:   ".axle/agsh.json",
			Reason: "modifying .axle/agsh.json is denied",
		},
		permission.PathRule{
			Name:   "deny:write:.git/hooks",
			Action: runtime.PermissionDeny,
			Op:     agsh.FileWrite,
			Path:   ".git/hooks",
			Reason: "writing to .git/hooks is denied",
		},
		permission.PathRule{
			Name:   "deny:write:.git/config",
			Action: runtime.PermissionDeny,
			Op:     agsh.FileWrite,
			Path:   ".git/config",
			Reason: "writing to .git/config is denied",
		},
	)
	if len(cfg.Rules) > 0 {
		eng.AddRule(cfg.Rules...)
	}
	if len(cfg.PathRules) > 0 {
		eng.AddPathRule(cfg.PathRules...)
	}

	rtCfg, err := fc.BuildShellConfig(absCwd, eng)
	if err != nil {
		return nil, fmt.Errorf("agsh exec: %w", err)
	}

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
		eng.AllowRead(ownedArtDir)
	}
	if !outCfg.Sanitize {
		outCfg.Sanitize = true
	}

	sb := rtCfg.Sandbox.Backend
	if cfg.SandboxBackend != nil {
		sb = cfg.SandboxBackend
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

	baseNet := rtCfg.Sandbox.Network
	if eng.IsReadOnly() && baseNet == agsh.NetworkNone {
		baseNet = agsh.NetworkAll
	}
	exec := &AgshExec{
		cfg:              cfg,
		cwd:              rtCfg.Dir,
		pol:              eng,
		osSandbox:        sb,
		baseNetMode:      baseNet,
		denyTempWrite:    rtCfg.Sandbox.DenyTempWrite,
		denyCacheWrite:   rtCfg.Sandbox.DenyCacheWrite,
		envCfg:           rtCfg.Env,
		builtins:         cfg.Builtins,
		approver:         cfg.Approver,
		auditSink:        sink,
		ownedAudit:       ownedAudit,
		outCfg:           outCfg,
		ownedArtifactDir: ownedArtDir,
	}
	exec.allowWrite.Store(!eng.IsReadOnly())
	exec.netMode.Store(uint32(rtCfg.Sandbox.Network))
	// When both FileConfig and an explicit Mode are supplied, layer Mode onto the
	// compiled Engine and sandbox posture while preserving custom FileConfig rules.
	if cfg.FileConfig != nil && cfg.Mode != "" {
		if err := exec.ApplyMode(cfg.Mode); err != nil {
			_ = exec.Close()
			return nil, fmt.Errorf("agsh exec: %w", err)
		}
	}
	return exec, nil
}

// ApplyMode updates the live permission.Engine, shell AllowWrite posture, and
// OS sandbox network posture to match one of Axle's four presets while
// preserving custom rules, session approvals, and PathGuard boundaries.
func (a *AgshExec) ApplyMode(mode permission.Mode) error {
	if a == nil {
		return nil
	}
	if err := a.pol.ApplyMode(mode); err != nil {
		return err
	}
	allowWrite := mode != permission.ModeReadOnly
	a.allowWrite.Store(allowWrite)
	if pg := a.PathGuard(); pg != nil {
		pg.SetTempWriteAllowed(allowWrite && !a.denyTempWrite)
	}
	nextNet := a.baseNetMode
	if !allowWrite {
		nextNet = agsh.NetworkNone
	}
	a.netMode.Store(uint32(nextNet))
	a.shellMu.Lock()
	sh := a.shell
	a.shellMu.Unlock()
	if sh != nil {
		sh.SetAllowWrite(allowWrite)
		sh.SetNetworkMode(nextNet)
	}
	return nil
}

// Policy returns the underlying live *permission.Engine.
func (a *AgshExec) Policy() *permission.Engine {
	if a == nil {
		return nil
	}
	return a.pol
}

// PathGuard returns the shared agsh.PathGuard compiled for this executor.
func (a *AgshExec) PathGuard() *agsh.PathGuard {
	if a == nil || a.pol == nil {
		return nil
	}
	return a.pol.PathGuard()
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
		AllowTempWrite:    !a.denyTempWrite,
		AllowCacheWrite:   !a.denyCacheWrite,
		ScrubSensitiveEnv: a.envCfg.DenySensitive,
		DefaultTimeout:    a.cfg.DefaultTimeout,
		OutputMaxBytes:    a.outCfg.MaxBytes,
		ArtifactSpill:     strings.TrimSpace(a.outCfg.ArtifactDir) != "",
	}
	if pg := a.PathGuard(); pg != nil {
		info.RestrictReads = pg.RestrictReads()
		info.SensitiveProtected = len(pg.DeniedReadPaths()) > 0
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
	if a == nil || a.pol == nil {
		return false
	}
	return agsh.IsReadOnlyScript(a.pol.Classifier(), command)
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

	hooks := permission.NewShellHooks(a.pol, a.approver, sink)

	return agsh.New(agsh.Config{
		Dir:        dir,
		PathGuard:  a.PathGuard(),
		Classifier: a.pol.Classifier(),
		ReadOnly:   !a.allowWrite.Load(),
		BeforeRun:  hooks.BeforeRun,
		BeforeExec: hooks.BeforeExec,
		BeforeFile: hooks.BeforeFile,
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

func appendIfMissing(list []string, item string) []string {
	for _, x := range list {
		if strings.EqualFold(x, item) {
			return list
		}
	}
	return append(append([]string(nil), list...), item)
}
