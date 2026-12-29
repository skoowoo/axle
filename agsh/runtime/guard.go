package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"

	"github.com/skoowoo/axle/agsh/audit"
	"github.com/skoowoo/axle/agsh/guard"
	"github.com/skoowoo/axle/agsh/sandbox"
)

// runMetaKey attaches per-Run metadata (runID, fgCtx, bgCollector) to the execution context.
type runMetaKey struct{}

type runMeta struct {
	runID       string
	fgCtx       context.Context
	bgCollector *runBgCollector
}

func withRunMeta(ctx context.Context, meta runMeta) context.Context {
	return context.WithValue(ctx, runMetaKey{}, meta)
}

func getRunID(ctx context.Context) string {
	if m, ok := ctx.Value(runMetaKey{}).(runMeta); ok {
		return m.runID
	}
	return ""
}

func getFgCtx(ctx context.Context) context.Context {
	if m, ok := ctx.Value(runMetaKey{}).(runMeta); ok {
		return m.fgCtx
	}
	return nil
}

func getBgCollector(ctx context.Context) *runBgCollector {
	if m, ok := ctx.Value(runMetaKey{}).(runMeta); ok {
		return m.bgCollector
	}
	return nil
}

// isBackgroundExec reports whether ctx belongs to a detached background job
// (derived via context.WithoutCancel from the originating foreground runCtx).
func isBackgroundExec(ctx context.Context) bool {
	fgCtx := getFgCtx(ctx)
	return fgCtx != nil && ctx.Done() != fgCtx.Done()
}

// ForegroundContext bounds a host interactive hook (such as an approval prompt)
// to the originating foreground Run context. If the foreground Run has already
// finished (e.g. a detached background job firing late), it returns ok=false so
// hosts can fail closed instead of prompting after the command returned.
func ForegroundContext(ctx context.Context) (context.Context, func(), bool) {
	fgCtx := getFgCtx(ctx)
	if fgCtx == nil {
		return ctx, func() {}, true
	}
	if fgCtx.Err() != nil {
		return nil, func() {}, false
	}
	boundCtx, cancelBound := context.WithCancel(ctx)
	stop := context.AfterFunc(fgCtx, cancelBound)
	return boundCtx, func() {
		stop()
		cancelBound()
	}, true
}

// callGuard inspects every simple command (including builtins and shell functions)
// AFTER variable and glob expansion. It enforces workspace containment on `cd`/`pushd`
// and blocks dangerous shell meta-builtins (such as `enable -f` dynamic loading).
func (s *Shell) callGuard(ctx context.Context, args []string) ([]string, error) {
	if len(args) == 0 {
		return args, nil
	}
	hc := interp.HandlerCtx(ctx)
	cmd := args[0]

	switch cmd {
	case "cd", "pushd":
		target := resolveCDTarget(hc, args[1:])
		if s.pathGuard != nil {
			if ok, reason := s.pathGuard.CheckDirChange(target); !ok {
				s.logAudit(ctx, audit.Event{
					Kind:   audit.KindDirChange,
					Cwd:    hc.Dir,
					Path:   target,
					Action: "deny",
					Rule:   "path_guard",
					Reason: reason,
				})
				return nil, interp.Fatal(126, &BlockError{
					Kind:   "dir",
					Target: target,
					Reason: reason,
				})
			}
		}
		if s.beforeDir != nil {
			if err := s.beforeDir(ctx, DirEvent{Target: target, Cwd: hc.Dir}); err != nil {
				blk := wrapBlockError("dir", target, err)
				s.logAudit(ctx, audit.Event{
					Kind:   audit.KindDirChange,
					Cwd:    hc.Dir,
					Path:   target,
					Action: "deny",
					Reason: blk.Reason,
				})
				return nil, interp.Fatal(126, blk)
			}
		}

	case "jobs":
		out := make([]string, len(args))
		copy(out, args)
		out[0] = internalJobsCmd
		return out, nil

	case "kill":
		out := make([]string, len(args))
		copy(out, args)
		out[0] = internalKillCmd
		return out, nil

	case "wait":
		out := make([]string, len(args))
		copy(out, args)
		out[0] = internalWaitCmd
		return out, nil

	case "enable":
		// Block loading dynamic shared libraries into the shell process.
		for _, a := range args[1:] {
			if a == "-f" || strings.HasPrefix(a, "-f") {
				return nil, interp.Fatal(126, &BlockError{
					Kind:   "builtin",
					Target: formatArgv(args),
					Reason: "dynamic builtin loading via enable -f is disabled",
				})
			}
		}
	}

	return args, nil
}

func resolveCDTarget(hc interp.HandlerContext, args []string) string {
	var raw string
	for _, a := range args {
		if a == "--" {
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			continue
		}
		raw = a
		break
	}
	switch raw {
	case "":
		if home := hc.Env.Get("HOME").String(); home != "" {
			return filepath.Clean(home)
		}
		return hc.Dir
	case "-":
		if old := hc.Env.Get("OLDPWD").String(); old != "" {
			return filepath.Clean(old)
		}
		return hc.Dir
	default:
		return resolveAbs(hc.Dir, raw)
	}
}

// execGuardMiddleware invokes the host BeforeExec hook (or built-in ReadOnly guard)
// after all shell expansions have resolved the exact argv, and emits audit events.
func (s *Shell) execGuardMiddleware(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
	return func(ctx context.Context, args []string) error {
		hc := interp.HandlerCtx(ctx)
		evalArgs := args
		if len(args) > 0 {
			switch args[0] {
			case internalJobsCmd:
				evalArgs = append([]string{"jobs"}, args[1:]...)
			case internalKillCmd:
				evalArgs = append([]string{"kill"}, args[1:]...)
			case internalWaitCmd:
				evalArgs = append([]string{"wait"}, args[1:]...)
			}
		}

		cat, catReason := s.classifier.Classify(evalArgs)
		if s.beforeExec != nil {
			if err := s.beforeExec(ctx, ExecEvent{
				Argv:           evalArgs,
				Cwd:            hc.Dir,
				Category:       cat,
				CategoryReason: catReason,
			}); err != nil {
				blk := wrapBlockError("command", formatArgv(evalArgs), err)
				s.logAudit(ctx, audit.Event{
					Kind:     audit.KindExec,
					Cwd:      hc.Dir,
					Argv:     evalArgs,
					Action:   "deny",
					Category: cat.String(),
					Reason:   blk.Reason,
				})
				return interp.Fatal(126, blk)
			}
		} else if !s.allowWrite.Load() && cat != guard.CategoryReadOnly {
			reason := "read-only shell blocks " + catReason
			s.logAudit(ctx, audit.Event{
				Kind:     audit.KindExec,
				Cwd:      hc.Dir,
				Argv:     evalArgs,
				Action:   "deny",
				Category: cat.String(),
				Reason:   reason,
			})
			return interp.Fatal(126, &BlockError{
				Kind:   "command",
				Target: formatArgv(evalArgs),
				Reason: reason,
			})
		}

		start := time.Now()
		err := next(ctx, args)
		code := extractExitCode(err)
		s.logAudit(ctx, audit.Event{
			Kind:       audit.KindExec,
			Cwd:        hc.Dir,
			Argv:       evalArgs,
			Action:     "allow",
			Category:   cat.String(),
			ExitCode:   &code,
			DurationMs: time.Since(start).Milliseconds(),
			Sandbox:    s.sandboxName,
		})
		return err
	}
}

// builtinExecMiddleware dispatches registered pure-Go in-process commands
// without spawning an OS process.
func (s *Shell) builtinExecMiddleware(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
	return func(ctx context.Context, args []string) error {
		if s.builtins == nil || len(args) == 0 {
			return next(ctx, args)
		}
		// Only intercept bare command names (not explicit paths like /bin/ls).
		if strings.IndexByte(args[0], '/') >= 0 {
			return next(ctx, args)
		}
		fn, ok := s.builtins.Lookup(args[0])
		if !ok {
			return next(ctx, args)
		}
		hc := interp.HandlerCtx(ctx)
		code, err := fn(ctx, s.makeBuiltinIO(hc), args[1:])
		if err != nil {
			return err
		}
		if code != 0 {
			return interp.ExitStatus(code)
		}
		return nil
	}
}

// execExternal resolves and runs an external binary with process-group isolation
// and optional OS sandbox wrapping.
func (s *Shell) execExternal(ctx context.Context, args []string) error {
	hc := interp.HandlerCtx(ctx)
	path, err := interp.LookPathDir(hc.Dir, hc.Env, args[0])
	if err != nil {
		fmt.Fprintf(hc.Stderr, "agsh: %s\n", err)
		return interp.ExitStatus(127)
	}

	envList := flattenEnviron(hc.Env)
	if s.envFilter != nil {
		envList, _ = s.envFilter.Filter(envList)
	}

	cmd := exec.CommandContext(ctx, path, args[1:]...)
	cmd.Args = args
	cmd.Dir = hc.Dir
	cmd.Env = envList
	cmd.Stdin = hc.Stdin
	cmd.Stdout = hc.Stdout
	cmd.Stderr = hc.Stderr

	if s.sandbox != nil {
		prof := s.buildSandboxProfile(hc.Dir, envList)
		cmd, err = s.sandbox.WrapCommand(ctx, cmd, prof)
		if err != nil {
			return interp.Fatal(126, fmt.Errorf("agsh sandbox: %w", err))
		}
	}

	cleanupPG := configureProcessGroup(ctx, cmd, defaultKillGrace)
	err = cmd.Start()
	if err != nil {
		cleanupPG()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fmt.Fprintf(hc.Stderr, "agsh: %v\n", err)
		return interp.ExitStatus(126)
	}

	var job *bgJob
	if isBackgroundExec(ctx) && cmd.Process != nil {
		pid := cmd.Process.Pid
		job = s.jobs.register(getRunID(ctx), pid, pid, formatArgv(args))
		if col := getBgCollector(ctx); col != nil {
			col.add(job)
		}
	}

	err = cmd.Wait()
	cleanupPG()
	if err == nil {
		if job != nil {
			s.jobs.markDone(job, 0, false)
		}
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code, signaled := exitStatusFromExecError(exitErr)
		if job != nil {
			s.jobs.markDone(job, code, signaled)
			if job.killed.Load() {
				return interp.Fatal(code, context.Canceled)
			}
		}
		if (s.jobs.hasJobs() || isVirtualJobID(hc.Env.Get("!").Str)) && len(args) > 1 {
			if jobID, ok := findVirtualJobIDArg(args[1:]); ok {
				fmt.Fprintf(hc.Stderr, "agsh: hint: %q is an agsh virtual job ID from $!, not an OS PID; use `jobs -p` or the reported [background: pid=...] for the real OS PID, or manage via shell builtins (jobs, wait, kill %%1, kill $!)\n", jobID)
			}
		}
		return interp.ExitStatus(uint8(code))
	}
	if job != nil {
		s.jobs.markDone(job, 1, false)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	fmt.Fprintf(hc.Stderr, "agsh: %v\n", err)
	return interp.ExitStatus(126)
}

func findVirtualJobIDArg(args []string) (string, bool) {
	for _, a := range args {
		cand := a
		if _, val, ok := strings.Cut(a, "="); ok {
			cand = val
		} else if strings.HasPrefix(a, "-p") && len(a) > 2 {
			cand = a[2:]
		}
		for part := range strings.SplitSeq(cand, ",") {
			if isVirtualJobID(part) {
				return part, true
			}
		}
	}
	return "", false
}

func isVirtualJobID(s string) bool {
	if len(s) < 2 || s[0] != 'g' || s[1] < '1' || s[1] > '9' {
		return false
	}
	for i := 2; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func (s *Shell) buildSandboxProfile(dir string, env []string) sandbox.Profile {
	prof := sandbox.Profile{
		Dir:            dir,
		Env:            env,
		AllowWrite:     s.allowWrite.Load(),
		DenyTempWrite:  s.denyTempWrite,
		DenyCacheWrite: s.denyCacheWrite,
		Network:        sandbox.NetworkMode(s.networkMode.Load()),
	}
	if s.pathGuard != nil {
		prof.WorkspaceRoot = s.pathGuard.Root()
		prof.DefaultReadDeny = s.pathGuard.DefaultRead() == guard.ReadDeny
		prof.ReadablePaths = s.pathGuard.ReadablePaths()
		prof.WritablePaths = s.pathGuard.WritablePaths()
		prof.DeniedReadPaths = s.pathGuard.DeniedReadPaths()
		prof.DeniedWritePaths = s.pathGuard.DeniedWritePaths()
	}
	return prof
}

// openGuard enforces PathGuard, AllowWrite, and the host BeforeFile hook on
// every shell-opened file (redirections, `source`/`.`, `< file`, `> file`, `>> file`).
func (s *Shell) openGuard(ctx context.Context, path string, flag int, perm os.FileMode) (io.ReadWriteCloser, error) {
	hc := interp.HandlerCtx(ctx)
	if runtime.GOOS == "windows" && path == "/dev/null" {
		return os.OpenFile("NUL", flag&^os.O_TRUNC, perm)
	}

	abs := resolveAbs(hc.Dir, path)
	op := guard.FileRead
	if isWriteOpenFlag(flag) {
		op = guard.FileWrite
	}

	var chk guard.PathCheck
	if s.pathGuard != nil {
		chk = s.pathGuard.Check(guard.FileRequest{Path: abs, Op: op, Cwd: hc.Dir})
		if !chk.Allowed {
			s.logAudit(ctx, audit.Event{
				Kind:   audit.KindFileOpen,
				Cwd:    hc.Dir,
				Path:   abs,
				Op:     op.String(),
				Action: "deny",
				Rule:   chk.Rule,
				Reason: chk.Reason,
			})
			return nil, interp.Fatal(126, &BlockError{
				Kind:   "file",
				Target: abs,
				Reason: chk.Reason,
			})
		}
	} else {
		chk.Allowed = true
	}

	if op == guard.FileWrite && abs != "/dev/null" && !s.allowWrite.Load() {
		reason := "read-only shell blocks file write: " + abs
		s.logAudit(ctx, audit.Event{
			Kind:   audit.KindFileOpen,
			Cwd:    hc.Dir,
			Path:   abs,
			Op:     op.String(),
			Action: "deny",
			Reason: reason,
		})
		return nil, interp.Fatal(126, &BlockError{
			Kind:   "file",
			Target: abs,
			Reason: reason,
		})
	}

	if s.beforeFile != nil && abs != "/dev/null" {
		if err := s.beforeFile(ctx, FileEvent{
			Path:          abs,
			Op:            op,
			Cwd:           hc.Dir,
			ExplicitAllow: chk.Explicit,
		}); err != nil {
			blk := wrapBlockError("file", abs, err)
			s.logAudit(ctx, audit.Event{
				Kind:   audit.KindFileOpen,
				Cwd:    hc.Dir,
				Path:   abs,
				Op:     op.String(),
				Action: "deny",
				Reason: blk.Reason,
			})
			return nil, interp.Fatal(126, blk)
		}
	}

	if op == guard.FileWrite {
		s.logAudit(ctx, audit.Event{
			Kind:   audit.KindFileOpen,
			Cwd:    hc.Dir,
			Path:   abs,
			Op:     op.String(),
			Action: "allow",
		})
	}

	return os.OpenFile(abs, flag, perm)
}

func (s *Shell) readDirGuard(ctx context.Context, path string) ([]fs.DirEntry, error) {
	hc := interp.HandlerCtx(ctx)
	abs := resolveAbs(hc.Dir, path)
	if s.pathGuard != nil {
		if chk := s.pathGuard.Check(guard.FileRequest{Path: abs, Op: guard.FileReadDir, Cwd: hc.Dir}); !chk.Allowed {
			s.logAudit(ctx, audit.Event{
				Kind:   audit.KindFileStat,
				Cwd:    hc.Dir,
				Path:   abs,
				Op:     guard.FileReadDir.String(),
				Action: "deny",
				Rule:   chk.Rule,
				Reason: chk.Reason,
			})
			return nil, &os.PathError{Op: "readdir", Path: path, Err: fs.ErrPermission}
		}
	}
	return os.ReadDir(abs)
}

func (s *Shell) statGuard(ctx context.Context, path string, followSymlinks bool) (fs.FileInfo, error) {
	hc := interp.HandlerCtx(ctx)
	abs := resolveAbs(hc.Dir, path)
	if s.pathGuard != nil {
		if chk := s.pathGuard.Check(guard.FileRequest{Path: abs, Op: guard.FileStat, Cwd: hc.Dir}); !chk.Allowed {
			return nil, &os.PathError{Op: "stat", Path: path, Err: fs.ErrPermission}
		}
	}
	if !followSymlinks {
		return os.Lstat(abs)
	}
	return os.Stat(abs)
}

func isWriteOpenFlag(flag int) bool {
	return flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0
}

func flattenEnviron(env expand.Environ) []string {
	out := make([]string, 0, 32)
	for name, vr := range env.Each {
		if !vr.Exported || !vr.IsSet() {
			continue
		}
		out = append(out, name+"="+vr.String())
	}
	return out
}

func extractExitCode(err error) int {
	if err == nil {
		return 0
	}
	if code, ok := interp.IsExitStatus(err); ok {
		return int(code)
	}
	return 1
}
