package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"

	"github.com/skoowoo/axle/agsh/audit"
	"github.com/skoowoo/axle/agsh/builtin"
	"github.com/skoowoo/axle/agsh/output"
	"github.com/skoowoo/axle/agsh/policy"
	"github.com/skoowoo/axle/agsh/sandbox"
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
	mu         sync.RWMutex
	subshellMu sync.Mutex

	sessionID string
	runSeq    atomic.Uint64

	runner     *interp.Runner
	stdin      io.Reader
	stdinPr    *os.File
	jobsCtx    context.Context
	stopJobs   context.CancelFunc
	hasBgJobs  atomic.Bool
	hasAliases atomic.Bool

	policy            policy.Engine
	pathGuard         *policy.PathGuard
	approver          Approver
	batchApproval     bool
	sandbox           sandbox.Sandbox
	sandboxName       string
	networkMode       atomic.Uint32
	denyTempWrite     bool
	denyCacheWrite    bool
	scrubSensitiveEnv bool
	envFilter         *sandbox.EnvFilter
	builtins          *builtin.Registry
	audit             audit.Sink

	outCfg       output.BudgetConfig
	streamStdout io.Writer
	streamStderr io.Writer
	timeout      time.Duration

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

	var pg *policy.PathGuard
	pol := cfg.Policy
	if pol == nil {
		pg = policy.NewPathGuard(policy.PathGuardConfig{Root: absDir})
		pol = policy.NewEngine(policy.Config{
			Mode:      policy.ModeAsk,
			PathGuard: pg,
		})
	} else if eng, ok := pol.(*policy.DefaultEngine); ok {
		pg = eng.PathGuard()
	}

	approver := cfg.Approver
	if approver == nil {
		approver = DenyApprover{}
	}
	sb := cfg.Sandbox.Backend
	if sb == nil {
		sb = sandbox.Noop{}
	}
	sbName := sb.Capabilities().Name

	var baseFilter *sandbox.EnvFilter
	if cfg.Env.DenySensitive || len(cfg.Env.Deny) > 0 {
		baseFilter = sandbox.NewEnvFilter(cfg.Env.DenySensitive, cfg.Env.Allow, cfg.Env.Deny)
	}
	var egressFilter *sandbox.EnvFilter
	if len(cfg.Env.Deny) > 0 {
		egressFilter = sandbox.NewEnvFilter(false, cfg.Env.Allow, cfg.Env.Deny)
	}

	aud := cfg.Audit
	if aud == nil {
		aud = audit.NopSink{}
	}

	// When Stdin is nil, interp uses nil (which os/exec maps to os.DevNull)
	// with zero extra pipe or goroutine overhead. When Stdin is a non-file
	// io.Reader, bridge it once into an *os.File pipe so per-Run StdIO updates
	// never spawn additional pipes or goroutines.
	var (
		stdin   io.Reader
		stdinPr *os.File
	)
	switch r := cfg.Stdin.(type) {
	case nil:
	case *os.File:
		stdin = r
	default:
		pr, pw, err := os.Pipe()
		if err != nil {
			return nil, fmt.Errorf("agsh: init stdin pipe: %w", err)
		}
		go func() {
			_, _ = io.Copy(pw, r)
			_ = pw.Close()
		}()
		stdin = pr
		stdinPr = pr
	}

	jobsCtx, stopJobs := context.WithCancel(context.Background())

	s := &Shell{
		sessionID:         cfg.SessionID,
		stdin:             stdin,
		stdinPr:           stdinPr,
		jobsCtx:           jobsCtx,
		stopJobs:          stopJobs,
		policy:            pol,
		pathGuard:         pg,
		approver:          approver,
		batchApproval:     cfg.BatchApproval,
		sandbox:           sb,
		sandboxName:       sbName,
		denyTempWrite:     cfg.Sandbox.DenyTempWrite,
		denyCacheWrite:    cfg.Sandbox.DenyCacheWrite,
		scrubSensitiveEnv: cfg.Env.DenySensitive,
		envFilter:         egressFilter,
		builtins:          cfg.Builtins,
		audit:             aud,
		outCfg:            cfg.Output,
		streamStdout:      cfg.StreamStdout,
		streamStderr:      cfg.StreamStderr,
		timeout:           cfg.Timeout,
	}
	s.networkMode.Store(uint32(cfg.Sandbox.Network))

	envList := buildEnviron(cfg.Env, baseFilter)
	runner, err := interp.New(
		interp.Dir(absDir),
		interp.Env(expand.ListEnviron(envList...)),
		interp.StdIO(stdin, &s.stdoutSw, &s.stderrSw),
		interp.BackgroundContext(jobsCtx),
		interp.CallHandler(s.callGuard),
		interp.ExecHandler(s.policyExecMiddleware(s.builtinExecMiddleware(s.execExternal))),
		interp.OpenHandler(s.openGuard),
		interp.ReadDirHandler2(s.readDirGuard),
		interp.StatHandler(s.statGuard),
	)
	if err != nil {
		stopJobs()
		if stdinPr != nil {
			_ = stdinPr.Close()
		}
		return nil, fmt.Errorf("agsh: init interpreter: %w", err)
	}
	// Lock origStdout/origStderr to &s.stdoutSw/&s.stderrSw once so per-Run
	// StdIO isolation never overwrites the runner's baseline process-substitution writers.
	runner.Reset()
	s.runner = runner
	return s, nil
}

// IsReadOnlyScript reports whether script is pure read-only under the shell's
// current policy and state (no writes, redirections, background jobs, or shell
// state mutations) and can execute concurrently with other read-only scripts.
func (s *Shell) IsReadOnlyScript(script string) bool {
	if strings.TrimSpace(script) == "" {
		return false
	}
	file, err := policy.ParseScript(script)
	if err != nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.hasAliases.Load() || len(s.runner.Funcs) > 0 {
		return false
	}
	return policy.IsReadOnlyFile(s.policy, file, s.runner.Dir)
}

// Run parses and executes script inside the Shell, preserving state across calls.
// Pure read-only scripts execute concurrently on an isolated runner snapshot under
// a shared read lock; state-mutating or write scripts acquire an exclusive lock
// acting as a sequential barrier.
func (s *Shell) Run(ctx context.Context, script string) Result {
	runID := "r" + strconv.FormatUint(s.runSeq.Add(1), 10)
	start := time.Now()

	file, parseErr := policy.ParseScript(script)
	if parseErr != nil {
		s.mu.RLock()
		cwd := s.runner.Dir
		s.mu.RUnlock()
		return Result{
			RunID:      runID,
			ExitCode:   2,
			Cwd:        cwd,
			DurationMs: time.Since(start).Milliseconds(),
			Stderr:     output.Snapshot{Text: fmt.Sprintf("agsh: syntax error: %v\n", parseErr)},
			Err:        parseErr,
		}
	}

	// Fast concurrent path for pure read-only, shell-state-preserving scripts.
	s.mu.RLock()
	if !s.hasAliases.Load() && len(s.runner.Funcs) == 0 && policy.IsReadOnlyFile(s.policy, file, s.runner.Dir) {
		res := s.runReadOnlyRLocked(ctx, script, file, runID, start)
		s.mu.RUnlock()
		return res
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	cwdBefore := s.runner.Dir
	res := Result{
		RunID: runID,
		Cwd:   cwdBefore,
	}

	if !s.hasBgJobs.Load() && scriptHasBackground(file) {
		s.hasBgJobs.Store(true)
	}

	fgCtx, fgCancel := context.WithCancel(ctx)
	defer fgCancel()
	if s.timeout > 0 {
		if _, hasDeadline := fgCtx.Deadline(); !hasDeadline {
			var timeoutCancel context.CancelFunc
			fgCtx, timeoutCancel = context.WithTimeout(fgCtx, s.timeout)
			defer timeoutCancel()
		}
	}
	runCtx := withRunMeta(fgCtx, runMeta{runID: runID, fgCtx: fgCtx})

	if s.batchApproval {
		preApproved, polErr := s.preflightBatchApproval(runCtx, script, cwdBefore)
		if polErr != nil {
			res.ExitCode = 126
			res.Denied = true
			res.DenyReason = polErr.Error()
			res.Err = polErr
			res.DurationMs = time.Since(start).Milliseconds()
			return res
		}
		runCtx = withPreApproved(runCtx, preApproved)
	}

	outW := output.NewBudgetWriter(s.outCfg)
	errW := output.NewBudgetWriter(s.outCfg)
	var stdoutTarget io.Writer = outW
	if s.streamStdout != nil {
		stdoutTarget = io.MultiWriter(outW, s.streamStdout)
	}
	var stderrTarget io.Writer = errW
	if s.streamStderr != nil {
		stderrTarget = io.MultiWriter(errW, s.streamStderr)
	}
	runStdout := &swapWriter{w: stdoutTarget}
	runStderr := &swapWriter{w: stderrTarget}
	_ = interp.StdIO(s.stdin, runStdout, runStderr)(s.runner)
	s.stdoutSw.set(stdoutTarget)
	s.stderrSw.set(stderrTarget)
	detachWriters := func() {
		runStdout.set(nil)
		runStderr.set(nil)
		s.stdoutSw.set(nil)
		s.stderrSw.set(nil)
	}
	defer detachWriters()

	s.logAudit(runCtx, audit.Event{
		Kind:   audit.KindRunStart,
		Cwd:    cwdBefore,
		Script: script,
	})

	runErr := s.runner.Run(runCtx, file)
	// Cancel fgCtx and detach per-run writers immediately once the foreground script
	// returns, so any surviving background job cannot prompt late or leak output.
	fgCancel()
	detachWriters()

	res.Cwd = s.runner.Dir
	res.DurationMs = time.Since(start).Milliseconds()
	res.Stdout = outW.Finalize()
	res.Stderr = errW.Finalize()

	s.classifyRunError(runCtx, runErr, &res)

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

func (s *Shell) runReadOnlyRLocked(ctx context.Context, script string, file *syntax.File, runID string, start time.Time) Result {
	cwd := s.runner.Dir
	res := Result{
		RunID: runID,
		Cwd:   cwd,
	}

	fgCtx, fgCancel := context.WithCancel(ctx)
	defer fgCancel()
	if s.timeout > 0 {
		if _, hasDeadline := fgCtx.Deadline(); !hasDeadline {
			var timeoutCancel context.CancelFunc
			fgCtx, timeoutCancel = context.WithTimeout(fgCtx, s.timeout)
			defer timeoutCancel()
		}
	}
	runCtx := withRunMeta(fgCtx, runMeta{runID: runID, fgCtx: fgCtx})

	outW := output.NewBudgetWriter(s.outCfg)
	errW := output.NewBudgetWriter(s.outCfg)
	var stdoutTarget io.Writer = outW
	if s.streamStdout != nil {
		stdoutTarget = io.MultiWriter(outW, s.streamStdout)
	}
	var stderrTarget io.Writer = errW
	if s.streamStderr != nil {
		stderrTarget = io.MultiWriter(errW, s.streamStderr)
	}

	s.subshellMu.Lock()
	sub := s.runner.Subshell()
	s.subshellMu.Unlock()
	_ = interp.StdIO(s.stdin, stdoutTarget, stderrTarget)(sub)

	s.logAudit(runCtx, audit.Event{
		Kind:   audit.KindRunStart,
		Cwd:    cwd,
		Script: script,
	})

	runErr := sub.Run(runCtx, file)

	res.DurationMs = time.Since(start).Milliseconds()
	res.Stdout = outW.Finalize()
	res.Stderr = errW.Finalize()

	s.classifyRunError(runCtx, runErr, &res)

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

func (s *Shell) classifyRunError(runCtx context.Context, runErr error, res *Result) {
	if runErr == nil {
		return
	}
	res.Err = runErr
	var polErr *PolicyError
	if errors.As(runErr, &polErr) {
		res.ExitCode = 126
		res.Denied = true
		res.DenyReason = polErr.Error()
		return
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		res.ExitCode = 124
		res.TimedOut = true
		return
	}
	if code, ok := interp.IsExitStatus(runErr); ok {
		res.ExitCode = int(code)
	} else {
		res.ExitCode = 1
	}
}

// Explain statically analyzes script against the Shell's policy engine without
// executing anything.
func (s *Shell) Explain(script string) policy.Explanation {
	s.mu.RLock()
	cwd := s.runner.Dir
	s.mu.RUnlock()
	return policy.Explain(s.policy, script, cwd)
}

// Dir returns the Shell's current working directory.
func (s *Shell) Dir() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.runner.Dir
}

// SetNetworkMode dynamically updates the OS sandbox network posture for future
// external commands spawned by this Shell.
func (s *Shell) SetNetworkMode(mode sandbox.NetworkMode) {
	s.networkMode.Store(uint32(mode))
}

// WaitBackground waits for all background jobs started by this Shell to finish.
func (s *Shell) WaitBackground() {
	s.runner.WaitBackground()
}

// Reset restores the underlying interpreter to its initial state.
func (s *Shell) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hasBgJobs.Store(false)
	s.hasAliases.Store(false)
	s.runner.Reset()
}

func scriptHasBackground(file *syntax.File) bool {
	found := false
	syntax.Walk(file, func(n syntax.Node) bool {
		if found {
			return false
		}
		if st, ok := n.(*syntax.Stmt); ok && st.Background {
			found = true
			return false
		}
		return true
	})
	return found
}

// Close stops all active background jobs, waits for their process groups to exit,
// and flushes/closes the audit sink.
func (s *Shell) Close() error {
	if s.stopJobs != nil {
		s.stopJobs()
	}
	if s.runner != nil {
		s.runner.WaitBackground()
	}
	s.mu.Lock()
	stdinPr := s.stdinPr
	s.stdinPr = nil
	aud := s.audit
	s.mu.Unlock()
	if stdinPr != nil {
		_ = stdinPr.Close()
	}
	if aud != nil {
		return aud.Close()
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
