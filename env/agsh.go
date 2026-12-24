package env

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	agshaudit "github.com/skoowoo/agsh/audit"
	agshoutput "github.com/skoowoo/agsh/output"
	agshpolicy "github.com/skoowoo/agsh/policy"
	agshrt "github.com/skoowoo/agsh/runtime"
	agshsandbox "github.com/skoowoo/agsh/sandbox"
)

// AgshConfig configures the agsh shell execution engine inside axle.
type AgshConfig struct {
	DefaultCwd             string
	ExtraWritableDirs      []string
	Mode                   agshpolicy.Mode   // defaults to ModeSafe when ModeSet is false and ReadOnly is false
	ModeSet                bool              // true when Mode was explicitly configured
	ReadOnly               bool              // convenience shorthand for ModeReadOnly
	Rules                  []agshpolicy.Rule // optional explicit command prefix rules
	Approver               agshrt.Approver   // handles runtime policy.Ask verdicts (defaults to DenyApprover)
	RestrictReads          bool
	Sandbox                string // "auto" (default) | "strict" | "seatbelt" | "landlock" | "off"
	Network                string // "" (auto: "none" when ReadOnly else "all") | "none" | "localhost" | "all"
	DisableProtectGitHooks bool
	ScrubEnv               bool
	PassEnv                []string
	BaseEnv                []string
	DefaultTimeout         time.Duration
	OutputLimit            int
	ArtifactDir            string
	AuditLog               string
	Stateful               bool
}

// AgshExec is axle's built-in env.Exec powered by the independent agsh
// shell engine (mvdan.cc/sh/v3/interp + post-expansion runtime policy +
// Approver + PathGuard + OS sandbox + ANSI sanitization & output budgeting).
type AgshExec struct {
	cfg       AgshConfig
	cwd       string
	pol       agshpolicy.Engine
	pathGuard *agshpolicy.PathGuard
	osSandbox agshsandbox.Sandbox
	netMode   agshsandbox.NetworkMode
	approver  agshrt.Approver
	auditSink agshaudit.Sink
	outCfg    agshoutput.BudgetConfig

	statefulMu sync.Mutex
	statefulSh *agshrt.Shell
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

	sbName := strings.TrimSpace(cfg.Sandbox)
	if sbName == "" {
		sbName = "auto"
	}
	sb, err := agshsandbox.Resolve(sbName)
	if err != nil {
		return nil, fmt.Errorf("agsh exec: %w", err)
	}

	mode := agshpolicy.ModeSafe
	if cfg.ReadOnly {
		mode = agshpolicy.ModeReadOnly
	} else if cfg.ModeSet {
		mode = cfg.Mode
	}

	var netMode agshsandbox.NetworkMode
	if strings.TrimSpace(cfg.Network) != "" {
		nm, ok := agshsandbox.ParseNetworkMode(cfg.Network)
		if !ok {
			return nil, fmt.Errorf("agsh exec: invalid network mode %q", cfg.Network)
		}
		netMode = nm
	} else if mode == agshpolicy.ModeReadOnly {
		netMode = agshsandbox.NetworkNone
	} else {
		netMode = agshsandbox.NetworkAll
	}

	pg := agshpolicy.NewPathGuard(agshpolicy.PathGuardConfig{
		Root:          absCwd,
		RestrictReads: cfg.RestrictReads,
		WritableExtra: cfg.ExtraWritableDirs,
	})

	pol := agshpolicy.NewEngine(agshpolicy.Config{
		Mode:      mode,
		Rules:     cfg.Rules,
		PathGuard: pg,
	})

	var sink agshaudit.Sink = agshaudit.NopSink{}
	if strings.TrimSpace(cfg.AuditLog) != "" {
		s, err := agshaudit.OpenJSONLFile(cfg.AuditLog)
		if err != nil {
			return nil, fmt.Errorf("agsh exec: open audit log: %w", err)
		}
		sink = s
	}

	limit := cfg.OutputLimit
	if limit <= 0 {
		limit = defaultExecOutputLimit
	}
	head := limit / 2
	tail := limit - head
	outCfg := agshoutput.BudgetConfig{
		HeadBytes:   head,
		TailBytes:   tail,
		ArtifactDir: cfg.ArtifactDir,
		SpillToFile: true,
		Sanitize:    true,
	}

	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = 2 * time.Minute
	}

	return &AgshExec{
		cfg:       cfg,
		cwd:       absCwd,
		pol:       pol,
		pathGuard: pg,
		osSandbox: sb,
		netMode:   netMode,
		approver:  cfg.Approver,
		auditSink: sink,
		outCfg:    outCfg,
	}, nil
}

// SandboxCapabilities reports the resolved OS sandbox capabilities backing this executor.
func (a *AgshExec) SandboxCapabilities() agshsandbox.Capabilities {
	if a == nil || a.osSandbox == nil {
		return agshsandbox.Noop{}.Capabilities()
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

	var (
		sh  *agshrt.Shell
		err error
	)
	if a.cfg.Stateful && strings.TrimSpace(req.Cwd) == "" && len(req.Env) == 0 {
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
		dir := strings.TrimSpace(req.Cwd)
		if dir == "" {
			dir = a.cwd
		}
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

func (a *AgshExec) newShell(dir string, extraEnv []string, timeout time.Duration) (*agshrt.Shell, error) {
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
		env = a.cfg.BaseEnv
	}

	netMode := a.netMode
	return agshrt.New(agshrt.Config{
		Dir:                    dir,
		Env:                    env,
		Policy:                 a.pol,
		PathGuard:              a.pathGuard,
		Approver:               a.approver,
		Sandbox:                a.osSandbox,
		NetworkMode:            &netMode,
		WritablePaths:          a.cfg.ExtraWritableDirs,
		DisableProtectGitHooks: a.cfg.DisableProtectGitHooks,
		ScrubEnv:               a.cfg.ScrubEnv,
		PassEnv:                a.cfg.PassEnv,
		Audit:                  a.auditSink,
		Output:                 a.outCfg,
		Timeout:                timeout,
	})
}
