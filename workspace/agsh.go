package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/skoowoo/axle/agsh"
)

// AgshConfig configures the agsh shell execution engine inside axle.
type AgshConfig struct {
	// FileConfig, when non-nil, compiles a declarative agsh JSON policy (command, path,
	// env, sandbox, output, audit) as the single source of truth for execution boundaries.
	FileConfig        *agsh.FileConfig
	DefaultCwd        string
	ExtraWritableDirs []string
	Mode              agsh.Mode       // defaults to ModeSafe when ModeSet is false and ReadOnly is false
	ModeSet           bool            // true when Mode was explicitly configured
	ReadOnly          bool            // convenience shorthand for ModeReadOnly
	Rules             []agsh.Rule     // optional explicit command prefix rules
	PathRules         []agsh.PathRule // optional explicit filesystem path rules (appended after default .git/hooks guard)
	Approver          agsh.Approver
	RestrictReads     bool
	Sandbox           string // "auto" (default) | "strict" | "seatbelt" | "landlock" | "off"
	Network           string // "" (auto: "none" when ReadOnly else "all") | "none" | "localhost" | "all"
	ScrubEnv          bool
	PassEnv           []string
	BaseEnv           []string
	DefaultTimeout    time.Duration
	OutputLimit       int
	ArtifactDir       string
	AuditLog          string
	Stateful          bool
}

// DefaultAgshFileConfig returns axle's unified 8/10 autonomous workspace security baseline
// shared by Headless, TUI, and ACP when no .axle/agsh.json or ~/.config/axle/agsh.json exists:
//   - Allows workspace reads/writes, scripts (python/node/sh), network tools (curl/wget),
//     custom binaries, and single-file rm under OS sandbox + PathGuard containment.
//   - Hard-denies privilege escalation, system destruction, catastrophic recursive rm targets,
//     writes outside workspace, .axle/agsh.json, .git/hooks, .git/config, and host credentials.
//   - Marks destructive operations (rm -r/-rf, git reset --hard, git restore ., git clean -f,
//     git push --force, etc.) and external publishing (git push, npm/docker/cargo publish) as Ask
//     so interactive clients confirm them and Headless fails closed.
func DefaultAgshFileConfig() agsh.FileConfig {
	return agsh.FileConfig{
		Mode: "bypass",
		Command: agsh.CommandFileConfig{
			DenyCatastrophicRM: true,
			Deny: []string{
				"sudo", "su", "doas", "runuser",
				"mkfs*", "fdisk", "parted", "diskutil", "dd",
				"shutdown", "reboot", "halt", "poweroff",
			},
			AskCategories: []string{"destructive"},
			Ask: []string{
				"git push",
				"npm publish",
				"docker push",
				"cargo publish",
			},
		},
		Path: agsh.PathFileConfig{
			Root:               ".",
			DenyWrite:          []string{".axle/agsh.json", ".git/hooks", ".git/config"},
			DenySensitivePaths: true,
		},
		Env: agsh.EnvFileConfig{
			NonInteractive: true,
			DenySensitive:  true,
		},
		Sandbox: agsh.SandboxFileConfig{
			Backend: "auto",
			Network: "all",
		},
	}
}

// DescribeAgshMode returns the user-facing policy label for a compiled agsh mode
// and optional FileConfig. Guarded bypass configs (with explicit deny/ask/path
// guardrails) display as "agsh" so users distinguish guarded autonomy from raw "bypass".
func DescribeAgshMode(mode agsh.Mode, fc *agsh.FileConfig) string {
	if mode == agsh.ModeBypass && fc != nil && hasAgshGuardrails(*fc) {
		return "agsh"
	}
	return mode.String()
}

// DescribeAgshFileConfig returns the user-facing policy label for a declarative FileConfig.
func DescribeAgshFileConfig(fc agsh.FileConfig) string {
	mode := agsh.ModeSafe
	if raw := strings.TrimSpace(fc.Mode); raw != "" {
		if parsed, ok := agsh.ParseMode(raw); ok {
			mode = parsed
		} else {
			return raw
		}
	}
	return DescribeAgshMode(mode, &fc)
}

func hasAgshGuardrails(fc agsh.FileConfig) bool {
	return fc.Command.DenyCatastrophicRM ||
		len(fc.Command.Deny) > 0 ||
		len(fc.Command.Ask) > 0 ||
		len(fc.Command.DenyCategories) > 0 ||
		len(fc.Command.AskCategories) > 0 ||
		fc.Path.DenySensitivePaths ||
		len(fc.Path.DenyWrite) > 0 ||
		len(fc.Path.DenyRead) > 0 ||
		len(fc.Path.AskWrite) > 0
}

// AgshExec is axle's built-in env.Exec powered by the independent agsh
// shell engine (mvdan.cc/sh/v3/interp + post-expansion runtime policy +
// Approver + PathGuard + OS sandbox + ANSI sanitization & output budgeting).
type AgshExec struct {
	cfg            AgshConfig
	cwd            string
	mode           agsh.Mode
	pol            agsh.PolicyEngine
	pathGuard      *agsh.PathGuard
	osSandbox      agsh.Sandbox
	netMode        agsh.NetworkMode
	denyTempWrite  bool
	denyCacheWrite bool
	envCfg         agsh.EnvConfig
	approver       agsh.Approver
	auditSink      agsh.AuditSink
	outCfg         agsh.OutputConfig

	statefulMu sync.Mutex
	statefulSh *agsh.Shell
}

// NewAgshExec validates cfg and pre-compiles policy, PathGuard, and OS sandbox
// probes once so individual Run calls stay fast and concurrent-safe.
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

	if cfg.FileConfig != nil {
		return newAgshExecFromFileConfig(cfg, absCwd)
	}

	sbName := strings.TrimSpace(cfg.Sandbox)
	if sbName == "" {
		sbName = "auto"
	}
	sb, err := agsh.ResolveSandbox(sbName)
	if err != nil {
		return nil, fmt.Errorf("agsh exec: %w", err)
	}

	mode := agsh.ModeSafe
	if cfg.ReadOnly {
		mode = agsh.ModeReadOnly
	} else if cfg.ModeSet {
		mode = cfg.Mode
	}

	var netMode agsh.NetworkMode
	if strings.TrimSpace(cfg.Network) != "" {
		nm, ok := agsh.ParseNetworkMode(cfg.Network)
		if !ok {
			return nil, fmt.Errorf("agsh exec: invalid network mode %q", cfg.Network)
		}
		netMode = nm
	} else if mode == agsh.ModeReadOnly {
		netMode = agsh.NetworkNone
	} else {
		netMode = agsh.NetworkAll
	}

	// Defense-in-depth: block shell write redirections into .git/hooks and .git/config
	// by default (external binaries remain governed by OS sandbox / command policy).
	// Callers can append additional rules via AgshConfig.PathRules.
	pathRules := []agsh.PathRule{
		{
			Name:   "deny:write:.git/hooks",
			Action: agsh.Deny,
			Op:     agsh.FileWrite,
			Path:   ".git/hooks",
			Reason: "writing to .git/hooks is denied",
		},
		{
			Name:   "deny:write:.git/config",
			Action: agsh.Deny,
			Op:     agsh.FileWrite,
			Path:   ".git/config",
			Reason: "writing to .git/config is denied",
		},
	}
	if len(cfg.PathRules) > 0 {
		pathRules = append(pathRules, cfg.PathRules...)
	}
	pg := agsh.NewPathGuard(agsh.PathGuardConfig{
		Root:          absCwd,
		RestrictReads: cfg.RestrictReads,
		WritableExtra: cfg.ExtraWritableDirs,
		Rules:         pathRules,
	})

	pol := agsh.NewEngine(agsh.PolicyConfig{
		Mode:      mode,
		Rules:     cfg.Rules,
		PathGuard: pg,
	})

	var sink agsh.AuditSink
	if strings.TrimSpace(cfg.AuditLog) != "" {
		s, err := agsh.OpenAuditFile(cfg.AuditLog)
		if err != nil {
			return nil, fmt.Errorf("agsh exec: open audit log: %w", err)
		}
		sink = s
	}

	limit := cfg.OutputLimit
	if limit <= 0 {
		limit = defaultExecOutputLimit
	}
	outCfg := agsh.OutputConfig{
		MaxBytes:    limit,
		ArtifactDir: cfg.ArtifactDir,
		Sanitize:    true,
	}

	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = 2 * time.Minute
	}

	return &AgshExec{
		cfg:       cfg,
		cwd:       absCwd,
		mode:      mode,
		pol:       pol,
		pathGuard: pg,
		osSandbox: sb,
		netMode:   netMode,
		envCfg: agsh.EnvConfig{
			DenySensitive: cfg.ScrubEnv,
			Allow:         cfg.PassEnv,
		},
		approver:  cfg.Approver,
		auditSink: sink,
		outCfg:    outCfg,
	}, nil
}

func newAgshExecFromFileConfig(cfg AgshConfig, absCwd string) (*AgshExec, error) {
	rtCfg, eng, err := cfg.FileConfig.BuildConfig(absCwd, "")
	if err != nil {
		return nil, fmt.Errorf("agsh exec: %w", err)
	}
	if len(cfg.ExtraWritableDirs) > 0 {
		eng.AllowWrite(cfg.ExtraWritableDirs...)
	}
	// Always protect workspace-local policy file against self-modification.
	eng.AddPathRule(agsh.PathRule{
		Name:   "deny:write:.axle/agsh.json",
		Action: agsh.Deny,
		Op:     agsh.FileWrite,
		Path:   ".axle/agsh.json",
		Reason: "modifying .axle/agsh.json is denied",
	})
	if len(cfg.Rules) > 0 {
		eng.AddRule(cfg.Rules...)
	}
	if len(cfg.PathRules) > 0 {
		eng.AddPathRule(cfg.PathRules...)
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
	if !outCfg.Sanitize {
		outCfg.Sanitize = true
	}

	return &AgshExec{
		cfg:            cfg,
		cwd:            rtCfg.Dir,
		mode:           eng.Mode(),
		pol:            eng,
		pathGuard:      eng.PathGuard(),
		osSandbox:      rtCfg.Sandbox.Backend,
		netMode:        rtCfg.Sandbox.Network,
		denyTempWrite:  rtCfg.Sandbox.DenyTempWrite,
		denyCacheWrite: rtCfg.Sandbox.DenyCacheWrite,
		envCfg:         rtCfg.Env,
		approver:       cfg.Approver,
		auditSink:      rtCfg.Audit,
		outCfg:         outCfg,
	}, nil
}

// Engine returns the underlying mutable *agsh.DefaultEngine when present.
func (a *AgshExec) Engine() *agsh.DefaultEngine {
	if a == nil {
		return nil
	}
	eng, _ := a.pol.(*agsh.DefaultEngine)
	return eng
}

// Policy returns the underlying compiled agsh PolicyEngine.
func (a *AgshExec) Policy() agsh.PolicyEngine {
	if a == nil {
		return nil
	}
	return a.pol
}

// PolicyMode returns the baseline mode of the underlying agsh PolicyEngine.
func (a *AgshExec) PolicyMode() agsh.Mode {
	if a == nil {
		return agsh.ModeSafe
	}
	return a.policyMode()
}

// PathGuard returns the compiled PathGuard governing filesystem boundaries.
func (a *AgshExec) PathGuard() *agsh.PathGuard {
	if a == nil {
		return nil
	}
	return a.pathGuard
}

// SandboxCapabilities reports the resolved OS sandbox capabilities backing this executor.
func (a *AgshExec) SandboxCapabilities() agsh.Capabilities {
	if a == nil || a.osSandbox == nil {
		return agsh.NoopSandbox{}.Capabilities()
	}
	return a.osSandbox.Capabilities()
}

// Close releases any persistent shell and flushes the audit sink.
func (a *AgshExec) Close() error {
	if a == nil {
		return nil
	}
	a.statefulMu.Lock()
	if a.statefulSh != nil {
		_ = a.statefulSh.Close()
		a.statefulSh = nil
	}
	a.statefulMu.Unlock()
	if a.auditSink != nil {
		return a.auditSink.Close()
	}
	return nil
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

	useStateful := a.cfg.Stateful && strings.TrimSpace(req.Cwd) == "" && len(req.Env) == 0

	var (
		sh  *agsh.Shell
		err error
	)
	if useStateful {
		a.statefulMu.Lock()
		if a.statefulSh == nil {
			a.statefulSh, err = a.newShell(a.cwd, nil, timeout)
		}
		sh = a.statefulSh
		a.statefulMu.Unlock()
		if err != nil {
			return ExecResult{}, err
		}
	} else {
		sh, err = a.newShell(dir, req.Env, timeout)
		if err != nil {
			return ExecResult{}, err
		}
	}

	res := sh.Run(runCtx, req.Command)

	stderrText := res.Stderr.Text
	if res.Denied && res.DenyReason != "" {
		if stderrText != "" && !strings.HasSuffix(stderrText, "\n") {
			stderrText += "\n"
		}
		stderrText += res.DenyReason
	}

	out := ExecResult{
		Stdout:   res.Stdout.Text,
		Stderr:   stderrText,
		ExitCode: res.ExitCode,
	}

	if res.TimedOut {
		if out.ExitCode == 0 {
			out.ExitCode = -1
		}
		return out, context.DeadlineExceeded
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
	var env []string
	switch {
	case len(a.cfg.BaseEnv) > 0 && len(extraEnv) > 0:
		env = make([]string, 0, len(a.cfg.BaseEnv)+len(extraEnv))
		env = append(env, a.cfg.BaseEnv...)
		env = append(env, extraEnv...)
	case len(extraEnv) > 0:
		base := os.Environ()
		env = make([]string, 0, len(base)+len(extraEnv))
		env = append(env, base...)
		env = append(env, extraEnv...)
	case len(a.cfg.BaseEnv) > 0:
		env = append([]string(nil), a.cfg.BaseEnv...)
	}

	envCfg := a.envCfg
	envCfg.Base = env

	return agsh.New(agsh.Config{
		Dir:           dir,
		Policy:        a.pol,
		Approver:      a.approver,
		BatchApproval: a.approver != nil,
		Env:           envCfg,
		Sandbox: agsh.SandboxConfig{
			Backend:        a.osSandbox,
			Network:        a.netMode,
			DenyTempWrite:  a.denyTempWrite,
			DenyCacheWrite: a.denyCacheWrite,
		},
		Audit:   a.auditSink,
		Output:  a.outCfg,
		Timeout: timeout,
	})
}

func (a *AgshExec) policyMode() agsh.Mode {
	if m, ok := a.pol.(interface{ Mode() agsh.Mode }); ok {
		return m.Mode()
	}
	return a.mode
}
