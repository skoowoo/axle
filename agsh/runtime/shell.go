package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"

	"github.com/skoowoo/agsh/audit"
	"github.com/skoowoo/agsh/builtin"
	"github.com/skoowoo/agsh/output"
	"github.com/skoowoo/agsh/policy"
	"github.com/skoowoo/agsh/sandbox"
)

// Result is the structured outcome of one Shell.Run invocation.
type Result struct {
	RunID      string          `json:"run_id"`
	ExitCode   int             `json:"exit_code"`
	Cwd        string          `json:"cwd"`
	DurationMs int64           `json:"duration_ms"`
	TimedOut   bool            `json:"timed_out,omitempty"`
	Denied     bool            `json:"denied,omitempty"`
	DenyReason string          `json:"deny_reason,omitempty"`
	Stdout     output.Snapshot `json:"stdout"`
	Stderr     output.Snapshot `json:"stderr"`
	Err        error           `json:"-"`
}

// swapWriter redirects an interp.Runner's fixed stdout/stderr io.Writer to the
// active per-Run BudgetWriter without recreating the Runner.
type swapWriter struct {
	mu sync.RWMutex
	w  io.Writer
}

func (sw *swapWriter) set(w io.Writer) {
	sw.mu.Lock()
	sw.w = w
	sw.mu.Unlock()
}

func (sw *swapWriter) Write(p []byte) (int, error) {
	sw.mu.RLock()
	w := sw.w
	sw.mu.RUnlock()
	if w == nil {
		return len(p), nil
	}
	return w.Write(p)
}

// Shell is a stateful, reusable, policy-enforced POSIX/Bash execution engine.
// Calling Run multiple times on the same Shell preserves working directory,
// exported/shell variables, and functions, while capturing each run's output
// and audit events independently.
type Shell struct {
	mu sync.Mutex

	sessionID string
	runSeq    atomic.Uint64

	runner *interp.Runner

	policy          policy.Engine
	pathGuard       *policy.PathGuard
	approver        Approver
	sandbox         sandbox.Sandbox
	sandboxName     string
	networkMode     sandbox.NetworkMode
	writablePaths   []string
	protectGitHooks bool
	envScrubber     *sandbox.EnvScrubber
	builtins        *builtin.Registry
	audit           audit.Sink

	outCfg       output.BudgetConfig
	streamStdout io.Writer
	streamStderr io.Writer
	timeout      time.Duration
	killGrace    time.Duration

	stdoutSw swapWriter
	stderrSw swapWriter
}

// New constructs a configured Shell ready for one-shot or stateful multi-turn execution.
func New(cfg Config) (*Shell, error) {
	dir := cfg.Dir
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("agsh: resolve working directory: %w", err)
		}
		dir = wd
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("agsh: abs dir: %w", err)
	}
	absDir = filepath.Clean(absDir)

	pg := cfg.PathGuard
	pol := cfg.Policy
	if pol == nil {
		if pg == nil {
			pg = policy.NewPathGuard(policy.PathGuardConfig{Root: absDir})
		}
		pol = policy.NewEngine(policy.Config{
			Mode:      policy.ModeSafe,
			PathGuard: pg,
		})
	} else if pg == nil {
		if eng, ok := pol.(*policy.DefaultEngine); ok {
			pg = eng.PathGuard()
		}
	}

	approver := cfg.Approver
	if approver == nil {
		approver = DenyApprover{}
	}
	sb := cfg.Sandbox
	if sb == nil {
		sb = sandbox.Noop{}
	}
	sbName := sb.Capabilities().Name

	netMode := sandbox.NetworkNone
	if cfg.NetworkMode != nil {
		netMode = *cfg.NetworkMode
	} else if eng, ok := pol.(*policy.DefaultEngine); ok && eng.Mode() == policy.ModeBypass {
		netMode = sandbox.NetworkAll
	}

	var scrubber *sandbox.EnvScrubber
	if cfg.ScrubEnv {
		scrubber = sandbox.NewEnvScrubber(cfg.PassEnv)
	}

	aud := cfg.Audit
	if aud == nil {
		aud = audit.NopSink{}
	}

	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	killGrace := cfg.KillGrace
	if killGrace <= 0 {
		killGrace = DefaultKillGrace
	}

	outCfg := cfg.Output
	if outCfg.HeadBytes == 0 && outCfg.TailBytes == 0 {
		outCfg.HeadBytes = output.DefaultHeadBytes
		outCfg.TailBytes = output.DefaultTailBytes
		outCfg.Sanitize = true
		outCfg.SpillToFile = true
	}

	// When Stdin is nil, interp uses nil (which os/exec maps to os.DevNull)
	// with zero extra pipe or goroutine overhead.
	stdin := cfg.Stdin

	s := &Shell{
		sessionID:       cfg.SessionID,
		policy:          pol,
		pathGuard:       pg,
		approver:        approver,
		sandbox:         sb,
		sandboxName:     sbName,
		networkMode:     netMode,
		writablePaths:   append([]string(nil), cfg.WritablePaths...),
		protectGitHooks: !cfg.DisableProtectGitHooks,
		envScrubber:     scrubber,
		builtins:        cfg.Builtins,
		audit:           aud,
		outCfg:          outCfg,
		streamStdout:    cfg.StreamStdout,
		streamStderr:    cfg.StreamStderr,
		timeout:         timeout,
		killGrace:       killGrace,
	}

	envList := buildEnviron(cfg.Env, !cfg.DisableNonInteractive)
	runner, err := interp.New(
		interp.Dir(absDir),
		interp.Env(expand.ListEnviron(envList...)),
		interp.StdIO(stdin, &s.stdoutSw, &s.stderrSw),
		interp.CallHandler(s.callGuard),
		interp.ExecHandler(s.policyExecMiddleware(s.builtinExecMiddleware(s.execExternal))),
		interp.OpenHandler(s.openGuard),
		interp.ReadDirHandler2(s.readDirGuard),
		interp.StatHandler(s.statGuard),
	)
	if err != nil {
		return nil, fmt.Errorf("agsh: init interpreter: %w", err)
	}
	s.runner = runner
	return s, nil
}

// Run parses and executes script inside the Shell, preserving state across calls.
func (s *Shell) Run(ctx context.Context, script string) Result {
	s.mu.Lock()
	defer s.mu.Unlock()

	runID := "r" + strconv.FormatUint(s.runSeq.Add(1), 10)
	start := time.Now()
	cwdBefore := s.runner.Dir

	res := Result{
		RunID: runID,
		Cwd:   cwdBefore,
	}

	file, parseErr := policy.ParseScript(script)
	if parseErr != nil {
		res.ExitCode = 2
		res.Err = parseErr
		res.Stderr = output.Snapshot{Text: fmt.Sprintf("agsh: syntax error: %v\n", parseErr)}
		res.DurationMs = time.Since(start).Milliseconds()
		return res
	}

	runCtx := withRunMeta(ctx, runMeta{runID: runID})
	var cancel context.CancelFunc
	if s.timeout > 0 {
		if _, hasDeadline := runCtx.Deadline(); !hasDeadline {
			runCtx, cancel = context.WithTimeout(runCtx, s.timeout)
			defer cancel()
		}
	}

	stdoutCfg := s.outCfg
	stdoutCfg.Mirror = s.streamStdout
	stdoutCfg.ArtifactPrefix = "agsh-stdout-"
	stderrCfg := s.outCfg
	stderrCfg.Mirror = s.streamStderr
	stderrCfg.ArtifactPrefix = "agsh-stderr-"

	outW := output.NewBudgetWriter(stdoutCfg)
	errW := output.NewBudgetWriter(stderrCfg)
	s.stdoutSw.set(outW)
	s.stderrSw.set(errW)
	defer func() {
		s.stdoutSw.set(nil)
		s.stderrSw.set(nil)
	}()

	s.logAudit(runCtx, audit.Event{
		Kind:   audit.KindRunStart,
		Cwd:    cwdBefore,
		Script: script,
	})

	runErr := s.runner.Run(runCtx, file)

	res.Cwd = s.runner.Dir
	res.DurationMs = time.Since(start).Milliseconds()
	res.Stdout = outW.Finalize()
	res.Stderr = errW.Finalize()

	if runErr != nil {
		res.Err = runErr
		var polErr *PolicyError
		if errors.As(runErr, &polErr) {
			res.ExitCode = 126
			res.Denied = true
			res.DenyReason = polErr.Error()
		} else if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			res.ExitCode = 124
			res.TimedOut = true
		} else if code, ok := interp.IsExitStatus(runErr); ok {
			res.ExitCode = int(code)
		} else {
			res.ExitCode = 1
		}
	}

	code := res.ExitCode
	s.logAudit(runCtx, audit.Event{
		Kind:       audit.KindRunEnd,
		Cwd:        res.Cwd,
		ExitCode:   &code,
		DurationMs: res.DurationMs,
		Truncated:  res.Stdout.Truncated || res.Stderr.Truncated,
		Artifact:   res.Stdout.ArtifactPath,
		Reason:     res.DenyReason,
	})

	return res
}

// Explain statically analyzes script against the Shell's policy engine without
// executing anything.
func (s *Shell) Explain(script string) policy.Explanation {
	s.mu.Lock()
	cwd := s.runner.Dir
	s.mu.Unlock()
	return policy.Explain(s.policy, script, cwd)
}

// Dir returns the Shell's current working directory.
func (s *Shell) Dir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runner.Dir
}

// Reset restores the underlying interpreter to its initial state.
func (s *Shell) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runner.Reset()
}

// Close flushes and closes the audit sink.
func (s *Shell) Close() error {
	if s.audit != nil {
		return s.audit.Close()
	}
	return nil
}

func (s *Shell) makeBuiltinIO(hc interp.HandlerContext) builtin.IO {
	return builtin.IO{
		Dir:    hc.Dir,
		Stdin:  hc.Stdin,
		Stdout: hc.Stdout,
		Stderr: hc.Stderr,
		Getenv: func(k string) string { return hc.Env.Get(k).String() },
	}
}

func (s *Shell) logAudit(ctx context.Context, e audit.Event) {
	if s.audit == nil {
		return
	}
	if _, isNop := s.audit.(audit.NopSink); isNop {
		return
	}
	e.SessionID = s.sessionID
	e.RunID = getRunID(ctx)
	s.audit.Log(e)
}
