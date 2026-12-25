package env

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
	DefaultCwd        string
	ExtraWritableDirs []string
	Mode              agsh.Mode   // defaults to ModeSafe when ModeSet is false and ReadOnly is false
	ModeSet           bool        // true when Mode was explicitly configured
	ReadOnly          bool        // convenience shorthand for ModeReadOnly
	Rules             []agsh.Rule // optional explicit command prefix rules
	Approver          agsh.Approver
	RestrictReads     bool
	Sandbox         string // "auto" (default) | "strict" | "seatbelt" | "landlock" | "off"
	Network         string // "" (auto: "none" when ReadOnly else "all") | "none" | "localhost" | "all"
	ScrubEnv        bool
	PassEnv         []string
	BaseEnv           []string
	DefaultTimeout    time.Duration
	OutputLimit       int
	ArtifactDir       string
	AuditLog          string
	Stateful          bool
}

// AgshExec is axle's built-in env.Exec powered by the independent agsh
// shell engine (mvdan.cc/sh/v3/interp + post-expansion runtime policy +
// Approver + PathGuard + OS sandbox + ANSI sanitization & output budgeting).
type AgshExec struct {
	cfg       AgshConfig
	cwd       string
	pol       agsh.PolicyEngine
	pathGuard *agsh.PathGuard
	osSandbox agsh.Sandbox
	netMode   agsh.NetworkMode
	approver  agsh.Approver
	auditSink agsh.AuditSink
	outCfg    agsh.OutputConfig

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

	pg := agsh.NewPathGuard(agsh.PathGuardConfig{
		Root:          absCwd,
		RestrictReads: cfg.RestrictReads,
		WritableExtra: cfg.ExtraWritableDirs,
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

	var (
		sh  *agsh.Shell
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
		env = a.cfg.BaseEnv
	}

	return agsh.New(agsh.Config{
		Dir:      dir,
		Policy:   a.pol,
		Approver: a.approver,
		Env: agsh.EnvConfig{
			Base:          env,
			DenySensitive: a.cfg.ScrubEnv,
			Allow:         a.cfg.PassEnv,
		},
		Sandbox: agsh.SandboxConfig{
			Backend: a.osSandbox,
			Network: a.netMode,
		},
		Audit:   a.auditSink,
		Output:  a.outCfg,
		Timeout: timeout,
	})
}
