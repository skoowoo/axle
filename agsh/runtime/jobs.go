package runtime

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mvdan.cc/sh/v3/interp"
)

// BackgroundJobInfo describes an OS-backed background process started during a Run.
type BackgroundJobInfo struct {
	Job     int    `json:"job"`
	PID     int    `json:"pid"`
	Command string `json:"command,omitempty"`
}

type bgJob struct {
	num       int
	pid       int
	pgid      int
	command   string
	runID     string
	runJobSeq int // 1-based sequence within originating Run (maps same-run virtual IDs like "g1")
	started   time.Time

	done     chan struct{}
	exitCode int
	signaled bool
	hidden   bool
	notified bool
	killed   atomic.Bool
}

func (j *bgJob) isDone() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

// bgRegistry tracks OS background processes owned by a top-level Shell across
// stateless interpreter Runs. Signals via the `kill` builtin are strictly
// confined to jobs registered here, preventing accidental signalling of
// unrelated host processes.
type bgRegistry struct {
	mu      sync.Mutex
	nextNum int
	jobs    []*bgJob
	runSeq  map[string]int
}

func newBgRegistry() *bgRegistry {
	return &bgRegistry{
		runSeq: map[string]int{},
	}
}

func (r *bgRegistry) register(runID string, pid, pgid int, command string) *bgJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked()
	r.nextNum++
	seq := 0
	if runID != "" {
		r.runSeq[runID]++
		seq = r.runSeq[runID]
	}
	if pgid <= 0 {
		pgid = pid
	}
	j := &bgJob{
		num:       r.nextNum,
		pid:       pid,
		pgid:      pgid,
		command:   command,
		runID:     runID,
		runJobSeq: seq,
		started:   time.Now(),
		done:      make(chan struct{}),
	}
	r.jobs = append(r.jobs, j)
	return j
}

// pruneLocked removes completed, already-reported (hidden) jobs so long-lived
// Shells never accumulate unbounded job history or stale PID entries.
func (r *bgRegistry) pruneLocked() {
	if len(r.jobs) == 0 {
		return
	}
	kept := r.jobs[:0]
	activeRuns := make(map[string]struct{}, len(r.runSeq))
	for _, j := range r.jobs {
		if j.hidden && j.isDone() {
			continue
		}
		kept = append(kept, j)
		if j.runID != "" {
			activeRuns[j.runID] = struct{}{}
		}
	}
	clear(r.jobs[len(kept):])
	r.jobs = kept
	for rid := range r.runSeq {
		if _, ok := activeRuns[rid]; !ok {
			delete(r.runSeq, rid)
		}
	}
}

func (r *bgRegistry) markDone(j *bgJob, exitCode int, signaled bool) {
	if j == nil {
		return
	}
	r.mu.Lock()
	j.exitCode = exitCode
	j.signaled = signaled
	select {
	case <-j.done:
	default:
		close(j.done)
	}
	r.mu.Unlock()
}

func (r *bgRegistry) listVisible() []*bgJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*bgJob
	for _, j := range r.jobs {
		if !j.hidden {
			out = append(out, j)
		}
	}
	return out
}

func (r *bgRegistry) listAll() []*bgJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*bgJob, len(r.jobs))
	copy(out, r.jobs)
	return out
}

func (r *bgRegistry) find(runID, spec string) (*bgJob, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.findLocked(runID, spec)
}

func (r *bgRegistry) findLocked(runID, spec string) (*bgJob, error) {
	if rest, ok := strings.CutPrefix(spec, "%"); ok {
		var visible []*bgJob
		for _, j := range r.jobs {
			if !j.hidden {
				visible = append(visible, j)
			}
		}
		var match *bgJob
		switch n, err := strconv.Atoi(rest); {
		case rest == "" || rest == "%" || rest == "+":
			if len(visible) > 0 {
				match = visible[len(visible)-1]
			}
		case rest == "-":
			if len(visible) > 1 {
				match = visible[len(visible)-2]
			}
		case err == nil:
			for _, j := range visible {
				if j.num == n {
					match = j
					break
				}
			}
		default:
			for _, j := range visible {
				if strings.HasPrefix(j.command, rest) {
					if match != nil {
						return nil, fmt.Errorf("%s: ambiguous job spec", rest)
					}
					match = j
				}
			}
		}
		if match == nil {
			return nil, fmt.Errorf("%s: no such job", spec)
		}
		return match, nil
	}

	// Numeric OS PID lookup (search backwards in case OS reused a PID).
	if pid, err := strconv.Atoi(spec); err == nil && pid > 0 {
		for i := len(r.jobs) - 1; i >= 0; i-- {
			if r.jobs[i].pid == pid {
				return r.jobs[i], nil
			}
		}
		return nil, fmt.Errorf("%s: no such job", spec)
	}

	// Same-run virtual job ID compatibility (e.g. `sleep 30 & kill "$!"` where mvdan/sh expands $! to "g1").
	if isVirtualJobID(spec) && runID != "" {
		seq, err := strconv.Atoi(spec[1:])
		if err == nil && seq > 0 {
			for i := len(r.jobs) - 1; i >= 0; i-- {
				if r.jobs[i].runID == runID && r.jobs[i].runJobSeq == seq {
					return r.jobs[i], nil
				}
			}
		}
	}

	return nil, fmt.Errorf("%s: no such job", spec)
}

// signalLocked atomically looks up spec, verifies the job has not already been
// reaped (eliminating PID-reuse TOCTOU against markDone), and signals its OS
// process group while holding r.mu.
func (r *bgRegistry) signalSpec(runID, spec string, sig int) (notFound bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, err := r.findLocked(runID, spec)
	if err != nil {
		return true, err
	}
	if j.isDone() {
		return false, fmt.Errorf("(%d) - No such process", j.pid)
	}
	if sig == 0 {
		if serr := signalProcessGroup(j.pid, j.pgid, 0); serr != nil {
			return false, fmt.Errorf("(%d) - No such process", j.pid)
		}
		return false, nil
	}
	j.killed.Store(true)
	if serr := signalProcessGroup(j.pid, j.pgid, sig); serr != nil && !j.isDone() {
		return false, fmt.Errorf("(%d) - %v", j.pid, serr)
	}
	return false, nil
}

func (r *bgRegistry) hasJobs() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.jobs) > 0
}

func (r *bgRegistry) reset() {
	r.mu.Lock()
	r.nextNum = 0
	r.jobs = nil
	r.runSeq = map[string]int{}
	r.mu.Unlock()
}

// runBgCollector captures background jobs started during a single Run and signals
// readiness once expected OS processes have called cmd.Start().
type runBgCollector struct {
	mu       sync.Mutex
	expected int
	jobs     []*bgJob
	readyCh  chan struct{}
	closed   bool
}

func newRunBgCollector(expected int) *runBgCollector {
	c := &runBgCollector{
		expected: expected,
		readyCh:  make(chan struct{}),
	}
	if expected <= 0 {
		close(c.readyCh)
		c.closed = true
	}
	return c
}

func (c *runBgCollector) add(j *bgJob) {
	if c == nil || j == nil {
		return
	}
	c.mu.Lock()
	c.jobs = append(c.jobs, j)
	if !c.closed && len(c.jobs) >= c.expected {
		close(c.readyCh)
		c.closed = true
	}
	c.mu.Unlock()
}

func (c *runBgCollector) ready() <-chan struct{} {
	if c == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return c.readyCh
}

// snapshot returns only background jobs that are still running when Run finishes.
func (c *runBgCollector) snapshot() []BackgroundJobInfo {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []BackgroundJobInfo
	for _, j := range c.jobs {
		if j.isDone() {
			continue
		}
		out = append(out, BackgroundJobInfo{
			Job:     j.num,
			PID:     j.pid,
			Command: j.command,
		})
	}
	return out
}

// Internal sentinel names used by callGuard to route jobs/kill/wait to Shell's
// top-level OS background registry across stateless interpreter runs.
const (
	internalJobsCmd = "__agsh_builtin_jobs"
	internalKillCmd = "__agsh_builtin_kill"
	internalWaitCmd = "__agsh_builtin_wait"
)

var posixSignalNames = [...]string{
	1:  "HUP",
	2:  "INT",
	3:  "QUIT",
	6:  "ABRT",
	9:  "KILL",
	14: "ALRM",
	15: "TERM",
}

func parsePOSIXSignal(s string) (int, bool) {
	if n, err := strconv.Atoi(s); err == nil {
		if n == 0 {
			return 0, true
		}
		return n, n > 0 && n < len(posixSignalNames) && posixSignalNames[n] != ""
	}
	name := strings.TrimPrefix(strings.ToUpper(s), "SIG")
	if idx := slices.Index(posixSignalNames[:], name); idx > 0 {
		return idx, true
	}
	return 0, false
}

func (s *Shell) agshJobBuiltinMiddleware(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
	return func(ctx context.Context, args []string) error {
		if len(args) == 0 {
			return next(ctx, args)
		}
		switch args[0] {
		case internalJobsCmd:
			return s.runJobsBuiltin(ctx, args[1:])
		case internalKillCmd:
			return s.runKillBuiltin(ctx, args[1:])
		case internalWaitCmd:
			return s.runWaitBuiltin(ctx, args[1:])
		default:
			return next(ctx, args)
		}
	}
}

func (s *Shell) runJobsBuiltin(ctx context.Context, args []string) error {
	hc := interp.HandlerCtx(ctx)
	runID := getRunID(ctx)
	form := ""
	runningOnly := false
	var specs []string
	parsingFlags := true
	for _, a := range args {
		if parsingFlags && a == "--" {
			parsingFlags = false
			continue
		}
		if parsingFlags && strings.HasPrefix(a, "-") && len(a) > 1 {
			for i := 1; i < len(a); i++ {
				switch a[i] {
				case 'l':
					// Default format already includes PID; -l switches off -p when combined.
					if form == "-p" {
						form = ""
					}
				case 'p':
					form = "-p"
				case 'n':
					form = "-n"
				case 'r':
					runningOnly = true
				default:
					fmt.Fprintf(hc.Stderr, "jobs: invalid option \"-%c\"\n", a[i])
					return interp.ExitStatus(2)
				}
			}
			continue
		}
		parsingFlags = false
		specs = append(specs, a)
	}

	var lines []string
	var errLines []string
	exitCode := uint8(0)

	// Build output lines under s.jobs.mu, then release the lock before writing to hc.Stdout/hc.Stderr.
	s.jobs.mu.Lock()
	var all []*bgJob
	for _, j := range s.jobs.jobs {
		if !j.hidden {
			all = append(all, j)
		}
	}
	targets := all
	if len(specs) > 0 {
		targets = nil
		for _, sp := range specs {
			j, err := s.jobs.findLocked(runID, sp)
			if err != nil {
				errLines = append(errLines, fmt.Sprintf("jobs: %v\n", err))
				exitCode = 1
				continue
			}
			targets = append(targets, j)
		}
	}
	for _, j := range targets {
		done := j.isDone()
		if runningOnly && done {
			continue
		}
		if form == "-p" {
			lines = append(lines, fmt.Sprintf("%d\n", j.pid))
			continue
		}
		if form == "-n" && !done && j.notified {
			continue
		}
		mark, status, suffix := " ", "Running", " &"
		if n := len(all); n > 0 && j == all[n-1] {
			mark = "+"
		} else if n > 1 && j == all[n-2] {
			mark = "-"
		}
		if done {
			suffix = ""
			switch {
			case j.exitCode == 0:
				status = "Done"
			case j.signaled:
				status = "Terminated"
			default:
				status = fmt.Sprintf("Exit %d", j.exitCode)
			}
		}
		lines = append(lines, fmt.Sprintf("[%d]%s  %-14s pid=%-7d %s%s\n", j.num, mark, status, j.pid, j.command, suffix))
		j.notified = true
		if done {
			j.hidden = true
		}
	}
	s.jobs.pruneLocked()
	s.jobs.mu.Unlock()

	for _, e := range errLines {
		_, _ = hc.Stderr.Write([]byte(e))
	}
	for _, l := range lines {
		_, _ = hc.Stdout.Write([]byte(l))
	}

	if exitCode != 0 {
		return interp.ExitStatus(exitCode)
	}
	return nil
}

func (s *Shell) runKillBuiltin(ctx context.Context, args []string) error {
	hc := interp.HandlerCtx(ctx)
	runID := getRunID(ctx)
	sig := 15 // SIGTERM

	if len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' {
		opt := args[0][1:]
		args = args[1:]
		switch opt {
		case "-":
			opt = "TERM"
		case "l", "L":
			if len(args) == 0 {
				for n, name := range posixSignalNames {
					if name != "" {
						fmt.Fprintf(hc.Stdout, "%d) SIG%s\n", n, name)
					}
				}
				return nil
			}
			for _, a := range args {
				n, ok := parsePOSIXSignal(a)
				if !ok || n == 0 {
					fmt.Fprintf(hc.Stderr, "kill: %s: invalid signal specification\n", a)
					return interp.ExitStatus(1)
				}
				if a == strconv.Itoa(n) {
					fmt.Fprintf(hc.Stdout, "%s\n", posixSignalNames[n])
				} else {
					fmt.Fprintf(hc.Stdout, "%d\n", n)
				}
			}
			return nil
		case "s", "n":
			if len(args) == 0 {
				fmt.Fprintf(hc.Stderr, "kill: -%s: option requires an argument\n", opt)
				return interp.ExitStatus(2)
			}
			opt, args = args[0], args[1:]
		}
		var ok bool
		if sig, ok = parsePOSIXSignal(opt); !ok {
			fmt.Fprintf(hc.Stderr, "kill: %s: invalid signal specification\n", opt)
			return interp.ExitStatus(1)
		}
	}
	if len(args) == 0 {
		fmt.Fprintln(hc.Stderr, "kill: usage: kill [-s sigspec | -n signum | -sigspec] pid | jobspec ... or kill -l [sigspec]")
		return interp.ExitStatus(2)
	}

	exitCode := uint8(0)
	for _, spec := range args {
		notFound, err := s.jobs.signalSpec(runID, spec, sig)
		if notFound && isVirtualJobID(spec) {
			// If same-run virtual ID was passed right after `cmd &`, wait briefly for cmd.Start() to register it.
			if col := getBgCollector(ctx); col != nil {
				select {
				case <-col.ready():
				case <-ctx.Done():
				case <-time.After(100 * time.Millisecond):
				}
				_, err = s.jobs.signalSpec(runID, spec, sig)
			}
		}
		if err != nil {
			fmt.Fprintf(hc.Stderr, "kill: %v\n", err)
			exitCode = 1
		}
	}
	if exitCode != 0 {
		return interp.ExitStatus(exitCode)
	}
	return nil
}

func (s *Shell) runWaitBuiltin(ctx context.Context, args []string) error {
	hc := interp.HandlerCtx(ctx)
	runID := getRunID(ctx)

	if len(args) == 0 {
		visible := s.jobs.listVisible()
		for _, j := range visible {
			select {
			case <-j.done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		s.jobs.mu.Lock()
		for _, j := range visible {
			j.hidden = true
		}
		s.jobs.pruneLocked()
		s.jobs.mu.Unlock()
		return nil
	}

	var lastCode uint8
	for _, spec := range args {
		j, err := s.jobs.find(runID, spec)
		if err != nil && isVirtualJobID(spec) {
			if col := getBgCollector(ctx); col != nil {
				select {
				case <-col.ready():
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(100 * time.Millisecond):
				}
				j, err = s.jobs.find(runID, spec)
			}
		}
		if err != nil {
			fmt.Fprintf(hc.Stderr, "wait: %v\n", err)
			lastCode = 127
			continue
		}
		select {
		case <-j.done:
			s.jobs.mu.Lock()
			lastCode = uint8(j.exitCode)
			j.hidden = true
			s.jobs.pruneLocked()
			s.jobs.mu.Unlock()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if lastCode != 0 {
		return interp.ExitStatus(lastCode)
	}
	return nil
}
