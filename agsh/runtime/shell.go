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
	RunID          string              `json:"run_id"`
	ExitCode       int                 `json:"exit_code"`
	Cwd            string              `json:"cwd"`
	DurationMs     int64               `json:"duration_ms"`
	TimedOut       bool                `json:"timed_out,omitempty"`
	Denied         bool                `json:"denied,omitempty"`
	DenyReason     string              `json:"deny_reason,omitempty"`
	BackgroundJobs []BackgroundJobInfo `json:"background_jobs,omitempty"`
	Stdout         output.Snapshot     `json:"stdout"`
	Stderr         output.Snapshot     `json:"stderr"`
	Err            error               `json:"-"`
}

// swapWriter isolates an ephemeral Runner's stdout/stderr so unredirected
// background output is silently discarded once the foreground Run returns.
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
	defer sw.mu.RUnlock()
	if sw.w == nil {
		return len(p), nil
	}
	return sw.w.Write(p)
}

// Shell is a two-layer, sandboxed POSIX/Bash execution manager:
//
//  1. Management layer (Shell): holds PathGuard, Classifier, binary hooks,
//     OS Sandbox, Audit, and the OS background-process registry + lifecycle context.
//     Closing Shell terminates and reaps all surviving background process groups.
//  2. Ephemeral execution layer (Run): each Run creates a fresh stateless
//     interpreter anchored at Config.Dir with a clean environment. Foreground
//     completion never disturbs '&' background OS processes, which remain
//     manageable across subsequent Runs via jobs/kill/wait or OS PID tools.
type Shell struct {
	sessionID string
	dir       string
	baseEnv   []string
	runSeq    atomic.Uint64

	stdin   io.Reader
	stdinPr *os.File

	lifeMu   sync.RWMutex // RLock held by in-flight Runs; Lock held by Close/Reset
	closed   bool
	jobsCtx  context.Context
	stopJobs context.CancelFunc
	bgWG     sync.WaitGroup
	jobs     *bgRegistry
	auditMu  sync.Mutex

	pathGuard         *policy.PathGuard
	classifier        *policy.Classifier
	allowWrite        atomic.Bool
	manageTempWrite   bool
	beforeRun         func(ctx context.Context, script, cwd string) (context.Context, error)
	beforeExec        func(ctx context.Context, ev ExecEvent) error
	beforeFile        func(ctx context.Context, ev FileEvent) error
	beforeDir         func(ctx context.Context, ev DirEvent) error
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
}

// New constructs a configured Shell manager ready for stateless per-Run
// execution with persistent OS background process management.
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
	manageTempWrite := false
	if pg == nil {
		manageTempWrite = !cfg.Sandbox.DenyTempWrite
		pg = policy.NewPathGuard(policy.PathGuardConfig{
			Root:           absDir,
			AllowTempWrite: !cfg.ReadOnly && !cfg.Sandbox.DenyTempWrite,
		})
	} else {
		manageTempWrite = pg.TempWriteAllowed() && !cfg.Sandbox.DenyTempWrite
	}

	cls := cfg.Classifier
	if cls == nil {
		cls = policy.DefaultClassifier()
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

	// When Stdin is nil, interp uses nil (os.DevNull) with zero pipe overhead.
	// When Stdin is a non-file io.Reader, bridge it once into an *os.File pipe.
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
		dir:               absDir,
		baseEnv:           buildEnviron(cfg.Env, baseFilter),
		stdin:             stdin,
		stdinPr:           stdinPr,
		jobsCtx:           jobsCtx,
		stopJobs:          stopJobs,
		jobs:              newBgRegistry(),
		pathGuard:         pg,
		classifier:        cls,
		manageTempWrite:   manageTempWrite,
		beforeRun:         cfg.BeforeRun,
		beforeExec:        cfg.BeforeExec,
		beforeFile:        cfg.BeforeFile,
		beforeDir:         cfg.BeforeDir,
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
	s.allowWrite.Store(!cfg.ReadOnly)
	s.networkMode.Store(uint32(cfg.Sandbox.Network))
	return s, nil
}

// IsReadOnlyScript reports whether script is pure read-only under the shell's
// classifier and safe for concurrent execution alongside other read-only scripts.
func (s *Shell) IsReadOnlyScript(script string) bool {
	if strings.TrimSpace(script) == "" {
		return false
	}
	file, err := policy.ParseScript(script)
	if err != nil {
		return false
	}
	return policy.IsReadOnlyFile(s.classifier, file)
}

// Inspect statically analyzes script without executing anything.
func (s *Shell) Inspect(script string) policy.Inspection {
	return policy.Inspect(s.classifier, script)
}

// Run parses and executes script in a fresh stateless interpreter anchored at
// s.Dir(). Multiple Run calls may execute concurrently without sharing cwd,
// shell variables, or functions, while '&' background processes survive until
// explicitly stopped or Shell.Close() is called.
func (s *Shell) Run(ctx context.Context, script string) Result {
	runID := "r" + strconv.FormatUint(s.runSeq.Add(1), 10)
	start := time.Now()
	res := Result{
		RunID: runID,
		Cwd:   s.dir,
	}

	file, parseErr := policy.ParseScript(script)
	if parseErr != nil {
		res.ExitCode = 2
		res.DurationMs = time.Since(start).Milliseconds()
		res.Stderr = output.Snapshot{Text: fmt.Sprintf("agsh: syntax error: %v\n", parseErr)}
		res.Err = parseErr
		return res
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

	expectedBg := countBackgroundStmts(file)
	var bgCollector *runBgCollector
	if expectedBg > 0 {
		bgCollector = newRunBgCollector(expectedBg)
	}
	runCtx := withRunMeta(fgCtx, runMeta{
		runID:       runID,
		fgCtx:       fgCtx,
		bgCollector: bgCollector,
	})

	if s.beforeRun != nil {
		nextCtx, hookErr := s.beforeRun(runCtx, script, s.dir)
		if hookErr != nil {
			blk := wrapBlockError("run", script, hookErr)
			res.ExitCode = 126
			res.Denied = true
			res.DenyReason = blk.Error()
			res.Err = blk
			res.DurationMs = time.Since(start).Milliseconds()
			code := res.ExitCode
			s.logAudit(runCtx, audit.Event{
				Kind:   audit.KindRunStart,
				Cwd:    s.dir,
				Script: script,
			})
			s.logAudit(runCtx, audit.Event{
				Kind:       audit.KindRunEnd,
				Cwd:        res.Cwd,
				ExitCode:   &code,
				DurationMs: res.DurationMs,
				Reason:     res.DenyReason,
			})
			return res
		}
		if nextCtx != nil {
			runCtx = nextCtx
		}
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
	detachWriters := func() {
		runStdout.set(nil)
		runStderr.set(nil)
	}
	defer detachWriters()

	s.lifeMu.RLock()
	if s.closed {
		s.lifeMu.RUnlock()
		res.ExitCode = 1
		res.DurationMs = time.Since(start).Milliseconds()
		res.Stderr = output.Snapshot{Text: "agsh: shell is closed\n"}
		res.Err = errors.New("agsh: shell is closed")
		return res
	}
	jobsCtx := s.jobsCtx

	runner, err := interp.New(
		interp.Dir(s.dir),
		interp.Env(expand.ListEnviron(s.baseEnv...)),
		interp.StdIO(s.stdin, runStdout, runStderr),
		interp.BackgroundContext(jobsCtx),
		interp.CallHandler(s.callGuard),
		interp.ExecHandler(s.execGuardMiddleware(s.agshJobBuiltinMiddleware(s.builtinExecMiddleware(s.execExternal)))),
		interp.OpenHandler(s.openGuard),
		interp.ReadDirHandler2(s.readDirGuard),
		interp.StatHandler(s.statGuard),
	)
	if err != nil {
		s.lifeMu.RUnlock()
		res.ExitCode = 1
		res.DurationMs = time.Since(start).Milliseconds()
		res.Stderr = output.Snapshot{Text: fmt.Sprintf("agsh: init interpreter: %v\n", err)}
		res.Err = err
		return res
	}

	s.logAudit(runCtx, audit.Event{
		Kind:   audit.KindRunStart,
		Cwd:    s.dir,
		Script: script,
	})

	runErr := runner.Run(runCtx, file)
	// Cancel fgCtx and detach per-run writers immediately once the foreground script
	// returns, so surviving background jobs cannot prompt late or leak output.
	fgCancel()
	detachWriters()

	var bgDone chan struct{}
	if expectedBg > 0 {
		bgDone = make(chan struct{})
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			defer close(bgDone)
			runner.WaitBackground()
		}()
	}
	s.lifeMu.RUnlock()

	if expectedBg > 0 {
		select {
		case <-bgCollector.ready():
		case <-bgDone:
		case <-time.After(150 * time.Millisecond):
		}
		res.BackgroundJobs = bgCollector.snapshot()
	}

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
	var blkErr *BlockError
	if errors.As(runErr, &blkErr) {
		res.ExitCode = 126
		res.Denied = true
		res.DenyReason = blkErr.Error()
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

// Dir returns the Shell's anchored working directory (immutable across Runs).
func (s *Shell) Dir() string {
	return s.dir
}

// PathGuard returns the Shell's active filesystem PathGuard.
func (s *Shell) PathGuard() *policy.PathGuard {
	return s.pathGuard
}

// SetAllowWrite dynamically toggles shell & OS sandbox write posture (and /tmp
// write allowance on PathGuard when enabled) for future commands.
func (s *Shell) SetAllowWrite(allow bool) {
	s.allowWrite.Store(allow)
	if s.pathGuard != nil && s.manageTempWrite {
		s.pathGuard.SetTempWriteAllowed(allow && !s.denyTempWrite)
	}
}

// AllowWrite reports whether writes are currently enabled on this Shell.
func (s *Shell) AllowWrite() bool {
	return s.allowWrite.Load()
}

// SetNetworkMode dynamically updates the OS sandbox network posture for future
// external commands spawned by this Shell.
func (s *Shell) SetNetworkMode(mode sandbox.NetworkMode) {
	s.networkMode.Store(uint32(mode))
}

// BackgroundJobs returns a snapshot of all currently tracked background OS jobs
// (both running and not-yet-reported exited jobs).
func (s *Shell) BackgroundJobs() []BackgroundJobInfo {
	vis := s.jobs.listVisible()
	if len(vis) == 0 {
		return nil
	}
	out := make([]BackgroundJobInfo, 0, len(vis))
	for _, j := range vis {
		out = append(out, BackgroundJobInfo{
			Job:     j.num,
			PID:     j.pid,
			Command: j.command,
		})
	}
	return out
}

// WaitBackground waits for all background jobs started by this Shell to finish.
func (s *Shell) WaitBackground() {
	s.bgWG.Wait()
}

// Reset stops any active background jobs and clears the background job table
// while keeping the Shell manager usable for future Runs.
func (s *Shell) Reset() {
	s.lifeMu.Lock()
	if s.closed {
		s.lifeMu.Unlock()
		return
	}
	oldStop := s.stopJobs
	s.jobsCtx, s.stopJobs = context.WithCancel(context.Background())
	if oldStop != nil {
		oldStop()
	}
	s.bgWG.Wait()
	s.jobs.reset()
	s.lifeMu.Unlock()
}

func countBackgroundStmts(file *syntax.File) int {
	count := 0
	syntax.Walk(file, func(n syntax.Node) bool {
		if st, ok := n.(*syntax.Stmt); ok && st.Background {
			count++
		}
		return true
	})
	return count
}

// Close stops all active background OS process groups, waits for them to exit,
// and flushes/closes the audit sink. Safe to call multiple times or concurrently.
func (s *Shell) Close() error {
	s.lifeMu.Lock()
	s.closed = true
	stop := s.stopJobs
	s.stopJobs = nil
	s.lifeMu.Unlock()

	if stop != nil {
		stop()
	}
	for _, j := range s.jobs.listAll() {
		if !j.isDone() {
			j.killed.Store(true)
		}
	}
	s.bgWG.Wait()

	s.lifeMu.Lock()
	stdinPr := s.stdinPr
	s.stdinPr = nil
	s.lifeMu.Unlock()

	s.auditMu.Lock()
	aud := s.audit
	s.audit = nil
	s.auditMu.Unlock()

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
	e.Time = time.Now().UTC()
	e.SessionID = s.sessionID
	e.RunID = getRunID(ctx)
	s.auditMu.Lock()
	aud := s.audit
	if aud != nil {
		aud.Log(e)
	}
	s.auditMu.Unlock()
}
