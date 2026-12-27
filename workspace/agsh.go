package workspace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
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

// AgshConfig configures the agsh shell execution engine inside axle.
type AgshConfig struct {
	// FileConfig, when non-nil, compiles a declarative agsh JSON policy (command, path,
	// env, sandbox, output, audit) as the single source of truth for execution boundaries.
	FileConfig        *agsh.FileConfig
	DefaultCwd        string
	ExtraReadableDirs []string
	ExtraWritableDirs []string
	Mode              agsh.Mode       // defaults to ModeAsk when ModeSet is false and ReadOnly is false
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

// DefaultAgshFileConfig returns axle's default 8/10 autonomous workspace security baseline
// (permission.ModeStandard) shared by Headless, TUI, and ACP when no .axle/agsh.json or
// ~/.config/axle/agsh.json exists:
//   - Allows workspace reads/writes, scripts (python/node/sh), network tools (curl/wget),
//     custom binaries, and single-file rm under OS sandbox + PathGuard containment.
//   - Keeps OS sandbox RestrictReads=false so standard toolchains (go, cargo, node, python,
//     git) work frictionlessly while kernel-enforcing workspace write containment and
//     sensitive-path read denies (~/.ssh, ~/.aws, ~/.config/axle, Keychains, etc.).
//   - Hard-denies privilege escalation, system destruction, catastrophic recursive rm targets,
//     writes outside workspace, .axle/agsh.json, .git/hooks, .git/config, and host credentials.
//   - Marks destructive operations (rm -r/-rf, git reset --hard, git restore ., git clean -f,
//     git push --force, etc.) and external publishing (git push, npm/docker/cargo publish) as Ask
//     so interactive clients confirm them and Headless fails closed.
func DefaultAgshFileConfig() agsh.FileConfig {
	fc, _ := permission.FileConfig(permission.ModeStandard)
	return fc
}

// SubAgentAgshFileConfig returns the autonomous, zero-approval agsh policy for
// isolated sub-agents:
//   - Upgrades all Ask rules and AskCategories (destructive commands, git push,
//     package publishing) into hard Deny so sub-agents never prompt for approval.
//   - Confines writes strictly to the sub-agent's ephemeral temporary workspace.
//   - Confines reads (RestrictReads: true) to the temporary workspace plus any
//     explicitly attached read-only host paths, while continuing to deny sensitive paths.
//   - Disables outbound network access by default ("none"); callers may override
//     Sandbox.Network when a sub-agent explicitly needs network access.
func SubAgentAgshFileConfig(allowReadPaths ...string) agsh.FileConfig {
	fc := DefaultAgshFileConfig()
	fc.Command.DenyCategories = append(fc.Command.DenyCategories, fc.Command.AskCategories...)
	fc.Command.AskCategories = nil
	fc.Command.Deny = append(fc.Command.Deny, fc.Command.Ask...)
	fc.Command.Ask = nil
	fc.Path.RestrictReads = true
	if len(allowReadPaths) > 0 {
		fc.Path.AllowRead = append([]string(nil), allowReadPaths...)
	}
	fc.Path.DenyWrite = append(fc.Path.DenyWrite, fc.Path.AskWrite...)
	fc.Path.AskWrite = nil
	fc.Sandbox.Network = "none"
	fc.Sandbox.DenyTempWrite = true
	return fc
}

// DescribeAgshMode is a host/UI helper returning the user-facing restriction level
// label for a compiled agsh mode and optional FileConfig: readonly, supervised,
// standard, permissive, allowlist, or bypass.
func DescribeAgshMode(mode agsh.Mode, fc *agsh.FileConfig) string {
	switch mode {
	case agsh.ModeReadOnly:
		return string(permission.ModeReadOnly)
	case agsh.ModeAsk:
		return string(permission.ModeSupervised)
	case agsh.ModeBypass:
		if fc != nil {
			if hasAgshAskGuardrails(*fc) {
				return string(permission.ModeStandard)
			}
			if hasAgshGuardrails(*fc) {
				return string(permission.ModePermissive)
			}
		}
		return "bypass"
	default:
		return mode.String()
	}
}

// DescribeAgshFileConfig is a host/UI helper returning the user-facing policy label
// for a declarative FileConfig.
func DescribeAgshFileConfig(fc agsh.FileConfig) string {
	mode := agsh.ModeAsk
	if raw := strings.TrimSpace(fc.Mode); raw != "" {
		if parsed, ok := agsh.ParseMode(raw); ok {
			mode = parsed
		} else {
			return raw
		}
	}
	return DescribeAgshMode(mode, &fc)
}

func hasAgshAskGuardrails(fc agsh.FileConfig) bool {
	return len(fc.Command.Ask) > 0 ||
		len(fc.Command.AskCategories) > 0 ||
		len(fc.Path.AskRead) > 0 ||
		len(fc.Path.AskWrite) > 0
}

func hasAgshGuardrails(fc agsh.FileConfig) bool {
	return fc.Command.DenyCatastrophicRM ||
		len(fc.Command.Deny) > 0 ||
		len(fc.Command.DenyCategories) > 0 ||
		fc.Path.DenySensitivePaths ||
		len(fc.Path.DenyWrite) > 0 ||
		len(fc.Path.DenyRead) > 0 ||
		hasAgshAskGuardrails(fc)
}

// AgshExec is axle's built-in env.Exec powered by the independent agsh
// shell engine (mvdan.cc/sh/v3/interp + post-expansion runtime policy +
// Approver + PathGuard + OS sandbox + ANSI sanitization & output budgeting).
type AgshExec struct {
	cfg              AgshConfig
	cwd              string
	mode             agsh.Mode
	pol              agsh.PolicyEngine
	pathGuard        *agsh.PathGuard
	osSandbox        agsh.Sandbox
	baseNetMode      agsh.NetworkMode
	netMode          atomic.Uint32
	denyTempWrite    bool
	denyCacheWrite   bool
	envCfg           agsh.EnvConfig
	approver         agsh.Approver
	auditSink        agsh.AuditSink
	outCfg           agsh.OutputConfig
	ownedArtifactDir string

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

	mode := agsh.ModeAsk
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
		ReadableExtra: cfg.ExtraReadableDirs,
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
	artDir := strings.TrimSpace(cfg.ArtifactDir)
	var ownedArtDir string
	if artDir == "" && limit > 0 {
		ownedArtDir = ephemeralArtifactDirPath()
		artDir = ownedArtDir
		pg.AllowRead(ownedArtDir)
	}
	outCfg := agsh.OutputConfig{
		MaxBytes:    limit,
		ArtifactDir: artDir,
		Sanitize:    true,
	}

	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = 2 * time.Minute
	}

	exec := &AgshExec{
		cfg:         cfg,
		cwd:         absCwd,
		mode:        mode,
		pol:         pol,
		pathGuard:   pg,
		osSandbox:   sb,
		baseNetMode: netMode,
		envCfg: agsh.EnvConfig{
			DenySensitive: cfg.ScrubEnv,
			Allow:         cfg.PassEnv,
		},
		approver:         cfg.Approver,
		auditSink:        sink,
		outCfg:           outCfg,
		ownedArtifactDir: ownedArtDir,
	}
	if mode == agsh.ModeReadOnly && strings.TrimSpace(cfg.Network) == "" {
		exec.baseNetMode = agsh.NetworkAll
	}
	exec.netMode.Store(uint32(netMode))
	return exec, nil
}

func newAgshExecFromFileConfig(cfg AgshConfig, absCwd string) (*AgshExec, error) {
	rtCfg, eng, err := cfg.FileConfig.BuildConfig(absCwd, "")
	if err != nil {
		return nil, fmt.Errorf("agsh exec: %w", err)
	}
	if len(cfg.ExtraReadableDirs) > 0 {
		eng.AllowRead(cfg.ExtraReadableDirs...)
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

	baseNet := rtCfg.Sandbox.Network
	if eng.Mode() == agsh.ModeReadOnly && baseNet == agsh.NetworkNone {
		baseNet = agsh.NetworkAll
	}
	exec := &AgshExec{
		cfg:              cfg,
		cwd:              rtCfg.Dir,
		mode:             eng.Mode(),
		pol:              eng,
		pathGuard:        eng.PathGuard(),
		osSandbox:        rtCfg.Sandbox.Backend,
		baseNetMode:      baseNet,
		denyTempWrite:    rtCfg.Sandbox.DenyTempWrite,
		denyCacheWrite:   rtCfg.Sandbox.DenyCacheWrite,
		envCfg:           rtCfg.Env,
		approver:         cfg.Approver,
		auditSink:        rtCfg.Audit,
		outCfg:           outCfg,
		ownedArtifactDir: ownedArtDir,
	}
	exec.netMode.Store(uint32(rtCfg.Sandbox.Network))
	return exec, nil
}

// ApplyMode updates the live agsh engine and OS sandbox network posture to match
// one of axle's four restriction levels while preserving custom rules and PathGuard.
func (a *AgshExec) ApplyMode(mode permission.Mode) error {
	if a == nil {
		return nil
	}
	if err := permission.ApplyModeToEngine(a.Engine(), mode); err != nil {
		return err
	}
	nextNet := a.baseNetMode
	if mode == permission.ModeReadOnly {
		nextNet = agsh.NetworkNone
	}
	a.netMode.Store(uint32(nextNet))
	a.statefulMu.Lock()
	sh := a.statefulSh
	a.statefulMu.Unlock()
	if sh != nil {
		sh.SetNetworkMode(nextNet)
	}
	return nil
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
		return agsh.ModeAsk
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

// ArtifactDir returns the directory where oversized command outputs spill (empty if disabled).
func (a *AgshExec) ArtifactDir() string {
	if a == nil {
		return ""
	}
	return a.outCfg.ArtifactDir
}

// IsReadOnlyCommand reports whether command is pure read-only and shell-state-preserving
// under the current agsh policy, making it safe for concurrent execution.
func (a *AgshExec) IsReadOnlyCommand(command string) bool {
	if a == nil || strings.TrimSpace(command) == "" {
		return false
	}
	a.statefulMu.Lock()
	sh := a.statefulSh
	a.statefulMu.Unlock()
	if sh != nil {
		return sh.IsReadOnlyScript(command)
	}
	return agsh.IsReadOnlyScript(a.pol, command, a.cwd)
}

// ToolDescription returns a compact, factual description of the backing agsh
// shell runtime for direct use in BashTool.Spec().Description.
func (a *AgshExec) ToolDescription() string {
	if a == nil {
		return ""
	}
	info := agsh.EnvironmentInfo{
		Shell:             "agsh",
		Dialect:           "POSIX/Bash subset (mvdan.cc/sh/v3)",
		Stateful:          a.cfg.Stateful,
		Sandbox:           a.SandboxCapabilities(),
		Network:           agsh.NetworkMode(a.netMode.Load()).String(),
		AllowTempWrite:    !a.denyTempWrite,
		AllowCacheWrite:   !a.denyCacheWrite,
		ScrubSensitiveEnv: a.envCfg.DenySensitive,
		DefaultTimeout:    a.cfg.DefaultTimeout,
		OutputMaxBytes:    a.outCfg.MaxBytes,
		ArtifactSpill:     strings.TrimSpace(a.outCfg.ArtifactDir) != "",
	}
	if a.pathGuard != nil {
		info.RestrictReads = a.pathGuard.RestrictReads()
		info.SensitiveProtected = len(a.pathGuard.DeniedReadPaths()) > 0
	}
	return info.FormatToolDescription()
}

// Close stops any persistent shell (and its background jobs), removes any
// executor-owned ephemeral artifact spill directory, and flushes the audit sink.
func (a *AgshExec) Close() error {
	if a == nil {
		return nil
	}
	a.statefulMu.Lock()
	sh := a.statefulSh
	a.statefulSh = nil
	sink := a.auditSink
	a.auditSink = nil
	artDir := a.ownedArtifactDir
	a.ownedArtifactDir = ""
	a.statefulMu.Unlock()
	var firstErr error
	if sh != nil {
		firstErr = sh.Close()
	}
	if artDir != "" {
		if err := os.RemoveAll(artDir); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if sink != nil {
		if err := sink.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func ephemeralArtifactDirPath() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return filepath.Join(os.TempDir(), "axle-agsh-out-"+hex.EncodeToString(b[:]))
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
			a.statefulSh, err = a.newShell(a.cwd, nil, 0)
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
	if useStateful && res.Cwd != "" {
		cleanCwd := filepath.Clean(res.Cwd)
		if cleanCwd != a.cwd && cleanCwd != realRoot(a.cwd) {
			out.Cwd = cleanCwd
		}
	}

	if res.TimedOut {
		out.Timeout = timeout
		if out.ExitCode == 0 {
			out.ExitCode = 124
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
		Dir:           dir,
		Policy:        a.pol,
		Approver:      a.approver,
		BatchApproval: a.approver != nil,
		Env:           envCfg,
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

// borrowedAuditSink delegates Log calls to the AgshExec-owned AuditSink while
// keeping Close a no-op so ephemeral or persistent Shell.Close never closes
// the shared sink prematurely or twice.
type borrowedAuditSink struct {
	agsh.AuditSink
}

func (borrowedAuditSink) Close() error { return nil }

func (a *AgshExec) policyMode() agsh.Mode {
	if m, ok := a.pol.(interface{ Mode() agsh.Mode }); ok {
		return m.Mode()
	}
	return a.mode
}

// BridgeAgshApprover is an assembly helper forwarding agsh post-expansion and batch
// pre-flight approval requests to axle's runtime.Approver (honoring per-run
// RunInput.Approver overrides and Resume-approved calls via ctx), attaching structured
// policy metadata in ToolCall.Meta so downstream UIs never have to re-parse display strings.
func BridgeAgshApprover(fallback runtime.Approver) agsh.Approver {
	return agsh.ApproverFunc(func(ctx context.Context, req agsh.ApprovalRequest) (bool, error) {
		if runtime.IsApprovedCall(ctx) {
			return true, nil
		}
		app := fallback
		if runAp, ok := runtime.RunApproverFromContext(ctx); ok {
			app = runAp
		}
		if app == nil {
			return false, nil
		}
		dangerous := req.Decision.Category == agsh.CategoryDestructive
		meta := map[string]any{
			"agsh_structured": true,
			"dangerous":       dangerous,
		}
		var display string
		switch req.Kind {
		case "batch":
			display = req.Script
			if len(req.SubItems) > 0 {
				meta["batch_items"] = req.SubItems
			}
			if !dangerous && len(req.Scopes) > 0 {
				keys := make([]string, len(req.Scopes))
				for i, s := range req.Scopes {
					keys[i] = "bash:" + s
				}
				meta["scope_keys"] = keys
				if len(req.Scopes) == 1 {
					meta["scope_key"] = keys[0]
					meta["scope_label"] = req.Scopes[0]
				}
			}
		case "file":
			display = fmt.Sprintf("> %s", req.Path)
		default:
			display = formatArgvForDisplay(req.Argv)
			if !dangerous && req.Decision.Scope != "" {
				key := "bash:" + req.Decision.Scope
				meta["scope_key"] = key
				meta["scope_label"] = req.Decision.Scope
				meta["scope_keys"] = []string{key}
			}
		}
		payload, _ := json.Marshal(struct {
			Command string `json:"command"`
		}{Command: display})
		reason := req.Decision.Reason
		if reason == "" {
			reason = "shell operation requires approval"
		}
		ok, err := app.Approve(ctx, runtime.ToolCall{
			Name:  "bash",
			Input: payload,
			Meta:  meta,
		}, reason)
		if err != nil {
			if rej, isRej := runtime.AsUserRejectionError(err); isRej {
				return false, &agsh.RejectionError{Reason: rej.Reason}
			}
			return false, err
		}
		return ok, nil
	})
}

func formatArgvForDisplay(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	parts := make([]string, len(argv))
	for i, a := range argv {
		if a == "" || strings.ContainsAny(a, " \t\n\"'$`|&;<>()\\") {
			parts[i] = fmt.Sprintf("%q", a)
		} else {
			parts[i] = a
		}
	}
	return strings.Join(parts, " ")
}
