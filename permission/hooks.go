package permission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

// NewShellHooks builds binary agsh.Hooks backed by eng and Axle's unified
// runtime.Approver. When a decision is PermissionAsk, it invokes the active
// runtime.Approver directly (honoring per-run RunInput.Approver overrides,
// post-Resume IsApprovedCall bypasses, and ForegroundContext background guards).
// Any SuspendError or UserRejectionError returned by Approver propagates verbatim.
func NewShellHooks(eng *Engine, fallbackApprover runtime.Approver, aud agsh.AuditSink) agsh.Hooks {
	resolveApprover := func(ctx context.Context) runtime.Approver {
		if runAp, ok := runtime.RunApproverFromContext(ctx); ok {
			return runAp
		}
		return fallbackApprover
	}

	logApproval := func(cwd, script, path, op string, argv []string, approved bool, cat, rule, reason string) {
		if aud == nil {
			return
		}
		act := "deny"
		if approved {
			act = "allow"
		}
		aud.Log(agsh.AuditEvent{
			Time:     time.Now().UTC(),
			Kind:     agsh.AuditKindApproval,
			Cwd:      cwd,
			Script:   script,
			Argv:     argv,
			Path:     path,
			Op:       op,
			Action:   act,
			Category: cat,
			Rule:     rule,
			Reason:   reason,
		})
	}

	beforeRun := func(ctx context.Context, script, cwd string) (context.Context, error) {
		if eng == nil || eng.IsReadOnly() {
			return ctx, nil
		}
		approvedCall := runtime.IsApprovedCall(ctx)
		plan := eng.EvalScript(script, cwd)
		if approvedCall {
			// Bind pre-flight approval strictly to the statically-visible Ask commands
			// and write redirects in this script, never blindly approving dynamically
			// expanded runtime commands.
			if plan.ParseError != "" {
				return ctx, nil
			}
			absDir := cleanDir(cwd)
			cmdKeys := map[string]bool{}
			fileKeys := map[string]bool{}
			for _, c := range plan.Commands {
				if c.Decision.Action == runtime.PermissionAsk && len(c.Argv) > 0 {
					cmdKeys[joinCmdKey(absDir, c.Argv)] = true
				}
			}
			for _, r := range plan.Redirects {
				if !r.Write || r.Decision == nil || r.Decision.Action != runtime.PermissionAsk {
					continue
				}
				target := agsh.ExpandHome(r.Target)
				if !filepath.IsAbs(target) {
					target = filepath.Join(absDir, target)
				}
				fileKeys[joinFileKey(filepath.Clean(target), agsh.FileWrite)] = true
			}
			if len(cmdKeys) == 0 && len(fileKeys) == 0 {
				return ctx, nil
			}
			return context.WithValue(ctx, preApprovedKey{}, &preApprovedSet{
				commands: cmdKeys,
				files:    fileKeys,
			}), nil
		}
		app := resolveApprover(ctx)
		if app == nil {
			return ctx, nil
		}
		if plan.ParseError != "" || plan.HasDynamicCode || plan.Overall != runtime.PermissionAsk {
			return ctx, nil
		}
		for _, c := range plan.Commands {
			if len(c.Argv) > 0 {
				switch filepath.Base(c.Argv[0]) {
				case "cd", "pushd", "popd":
					return ctx, nil
				}
			}
		}

		absDir := cleanDir(cwd)
		var (
			subItems  []string
			cmdKeys   = map[string]bool{}
			fileKeys  = map[string]bool{}
			scopeSeen = map[string]bool{}
			scopes    []string
			allScoped = true
			dangerous = false
			reason    = "multiple operations require approval"
		)

		for _, c := range plan.Commands {
			if c.Decision.Action != runtime.PermissionAsk {
				continue
			}
			key := joinCmdKey(absDir, c.Argv)
			if !cmdKeys[key] {
				cmdKeys[key] = true
				subItems = append(subItems, strings.Join(c.Argv, " "))
			}
			if c.Decision.Category == agsh.CategoryDestructive {
				dangerous = true
				allScoped = false
				if c.Decision.Reason != "" {
					reason = c.Decision.Reason
				}
			} else if c.Decision.Scope == "" {
				allScoped = false
			} else if !scopeSeen[c.Decision.Scope] {
				scopeSeen[c.Decision.Scope] = true
				scopes = append(scopes, c.Decision.Scope)
			}
		}

		for _, r := range plan.Redirects {
			if !r.Write || r.Decision == nil || r.Decision.Action != runtime.PermissionAsk {
				continue
			}
			allScoped = false
			target := agsh.ExpandHome(r.Target)
			if !filepath.IsAbs(target) {
				target = filepath.Join(absDir, target)
			}
			fkey := joinFileKey(filepath.Clean(target), agsh.FileWrite)
			if !fileKeys[fkey] {
				fileKeys[fkey] = true
				subItems = append(subItems, r.Op+" "+r.Target)
			}
		}

		if len(subItems) < 2 {
			return ctx, nil
		}

		approval := &runtime.ApprovalInfo{
			Dangerous:  dangerous,
			BatchItems: subItems,
		}
		if allScoped && !dangerous && len(scopes) > 0 {
			approval.Scopes = make([]runtime.ApprovalScope, len(scopes))
			for i, s := range scopes {
				approval.Scopes[i] = runtime.ApprovalScope{
					Key:   "bash:" + s,
					Label: s,
				}
			}
		}

		ok, err := invokeBashApprover(ctx, app, script, reason, approval)
		catStr := agsh.CategoryMutating.String()
		if dangerous {
			catStr = agsh.CategoryDestructive.String()
		}
		logApproval(absDir, script, "", "", nil, ok && err == nil, catStr, "batch_preflight", reason)
		if err != nil {
			return ctx, err
		}
		if !ok {
			return ctx, errors.New("user denied approval")
		}
		return context.WithValue(ctx, preApprovedKey{}, &preApprovedSet{
			commands: cmdKeys,
			files:    fileKeys,
		}), nil
	}

	handleAsk := func(
		ctx context.Context,
		preApproved bool,
		decisionReason, noApproverFallback, defaultPromptReason, display string,
		approval *runtime.ApprovalInfo,
		onAudit func(approved bool, reason string),
	) error {
		if preApproved {
			return nil
		}
		approveCtx, release, ok := agsh.ForegroundContext(ctx)
		if !ok {
			return errors.New("background job requires approval after foreground command finished")
		}
		defer release()

		app := resolveApprover(approveCtx)
		if app == nil {
			if decisionReason != "" {
				return errors.New(decisionReason)
			}
			return errors.New(noApproverFallback)
		}
		reason := decisionReason
		if reason == "" {
			reason = defaultPromptReason
		}
		approved, err := invokeBashApprover(approveCtx, app, display, reason, approval)
		if onAudit != nil {
			onAudit(approved && err == nil, reason)
		}
		if err != nil {
			return err
		}
		if !approved {
			return errors.New("user denied approval")
		}
		return nil
	}

	beforeExec := func(ctx context.Context, ev agsh.ExecEvent) error {
		if eng == nil {
			return nil
		}
		dec := eng.EvalCommand(agsh.CommandRequest{Argv: ev.Argv, Cwd: ev.Cwd})
		switch dec.Action {
		case runtime.PermissionAllow:
			return nil
		case runtime.PermissionDeny:
			if dec.Reason != "" {
				return errors.New(dec.Reason)
			}
			return errors.New("command denied by policy")
		case runtime.PermissionAsk:
			dangerous := dec.Category == agsh.CategoryDestructive
			approval := &runtime.ApprovalInfo{Dangerous: dangerous}
			if !dangerous && dec.Scope != "" {
				approval.Scopes = []runtime.ApprovalScope{{
					Key:   "bash:" + dec.Scope,
					Label: dec.Scope,
				}}
			}
			return handleAsk(
				ctx,
				isPreApprovedCommand(ctx, ev.Cwd, ev.Argv),
				dec.Reason,
				"command requires approval",
				"shell operation requires approval",
				formatArgvDisplay(ev.Argv),
				approval,
				func(approved bool, reason string) {
					logApproval(ev.Cwd, "", "", "", ev.Argv, approved, dec.Category.String(), dec.Rule, reason)
				},
			)
		}
		return errors.New("command denied by policy")
	}

	beforeFile := func(ctx context.Context, ev agsh.FileEvent) error {
		// agsh's openGuard has already enforced PathGuard (read + write bounds)
		// and Shell.AllowWrite (read-only mode). Here we only apply the soft
		// write approval gate (ModeSupervised).
		if eng == nil || ev.Op != agsh.FileWrite {
			return nil
		}
		switch eng.DefaultWrite() {
		case runtime.PermissionAllow:
			return nil
		case runtime.PermissionDeny:
			return errors.New("read-only policy blocks file write: " + ev.Path)
		case runtime.PermissionAsk:
			approval := &runtime.ApprovalInfo{Dangerous: false}
			return handleAsk(
				ctx,
				isPreApprovedFile(ctx, ev.Path, ev.Op),
				"file write requires approval: "+ev.Path,
				"file access requires approval",
				"shell file operation requires approval",
				fmt.Sprintf("> %s", ev.Path),
				approval,
				func(approved bool, reason string) {
					logApproval(ev.Cwd, "", ev.Path, ev.Op.String(), nil, approved, "", "", reason)
				},
			)
		}
		return errors.New("file access denied by policy")
	}

	return agsh.Hooks{
		BeforeRun:  beforeRun,
		BeforeExec: beforeExec,
		BeforeFile: beforeFile,
	}
}

// --- Internal Approval & Formatting Helpers ---

type preApprovedKey struct{}

type preApprovedSet struct {
	commands map[string]bool
	files    map[string]bool
}

func invokeBashApprover(ctx context.Context, app runtime.Approver, displayCmd, reason string, approval *runtime.ApprovalInfo) (bool, error) {
	payload, _ := json.Marshal(struct {
		Command string `json:"command"`
	}{Command: displayCmd})
	return app.Approve(ctx, runtime.ToolCall{
		ID:          runtime.ToolCallIDFromContext(ctx),
		Name:        "bash",
		Input:       payload,
		Destructive: approval != nil && approval.Dangerous,
		Approval:    approval,
	}, reason)
}

func isPreApprovedCommand(ctx context.Context, cwd string, argv []string) bool {
	set, _ := ctx.Value(preApprovedKey{}).(*preApprovedSet)
	if set == nil || len(set.commands) == 0 {
		return false
	}
	return set.commands[joinCmdKey(cleanDir(cwd), argv)]
}

func isPreApprovedFile(ctx context.Context, absPath string, op agsh.FileOp) bool {
	set, _ := ctx.Value(preApprovedKey{}).(*preApprovedSet)
	if set == nil || len(set.files) == 0 {
		return false
	}
	return set.files[joinFileKey(filepath.Clean(absPath), op)]
}

func joinCmdKey(dir string, argv []string) string {
	return dir + "\x00" + strings.Join(argv, "\x00")
}

func joinFileKey(absPath string, op agsh.FileOp) string {
	return absPath + "\x00" + op.String()
}

func cleanDir(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(dir)
}

func formatArgvDisplay(argv []string) string {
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
