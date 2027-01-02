package permission

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

// Evaluate implements runtime.PermissionChecker for all tools.
//
// Synchronous bash is admitted here and enforced after expansion by agsh hooks.
// SuspendApprover and engines built with PreflightShell evaluate bash statically
// before execution so approval can suspend or fail closed without a live shell.
func (e *Engine) Evaluate(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
	if e == nil {
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "no permission engine"}, nil
	}
	if snap := e.snap.Load(); snap != nil {
		for _, checker := range snap.checkers {
			dec, err := checker.Evaluate(ctx, call, spec)
			if err != nil {
				return dec, err
			}
			if dec.Action != runtime.PermissionPass {
				return dec, nil
			}
		}
	}
	if spec.Annotations.Interactive {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if spec.Annotations.Shell {
		if e.preflightShell.Load() || isRunSuspendApprover(ctx) {
			return e.evaluateBashPreFlight(call.Input), nil
		}
		// Hooks enforce the real command after expansion; admission only lets the call start.
		return runtime.PermissionDecision{Action: runtime.PermissionAllow, Reason: "shell command enforced after expansion"}, nil
	}

	if len(call.Resources) > 0 {
		return e.evaluateResources(call.Name, call.Resources), nil
	}

	if spec.ReadOnly {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}

	switch e.Mode() {
	case ModeReadOnly:
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only policy forbids " + call.Name}, nil
	case ModeSupervised:
		if spec.Annotations.Destructive {
			return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "destructive tool requires approval: " + call.Name}, nil
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "requires approval for tool " + call.Name}, nil
	case ModePermissive:
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	default: // ModeStandard
		if spec.Annotations.Destructive {
			return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "destructive tool requires approval: " + call.Name}, nil
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
}

// ScriptPlan is the evaluated static AST plan for a bash script.
type ScriptPlan struct {
	Script         string
	ParseError     string
	Overall        runtime.PermissionAction
	Commands       []PlannedCommand
	Redirects      []PlannedRedirect
	HasDynamicCode bool
}

type PlannedCommand struct {
	Argv     []string
	Dynamic  bool
	Decision CommandDecision
}

type PlannedRedirect struct {
	Op       string
	Target   string
	Write    bool
	Dynamic  bool
	Decision *FileDecision
}

// EvalScript statically inspects script via agsh.Inspect and evaluates every
// extracted command and write redirection against e.
func (e *Engine) EvalScript(script, cwd string) ScriptPlan {
	if cwd == "" {
		cwd = e.cwd
	}
	ins := agsh.Inspect(e.classifier, script)
	plan := ScriptPlan{
		Script:         script,
		ParseError:     ins.ParseError,
		Overall:        runtime.PermissionAllow,
		HasDynamicCode: ins.HasDynamicCode,
	}
	if ins.ParseError != "" {
		plan.Overall = runtime.PermissionDeny
		return plan
	}
	s := e.snap.Load()
	for _, c := range ins.Commands {
		var dec CommandDecision
		if c.Dynamic && len(c.Argv) > 0 && c.Argv[0] == "<dynamic>" {
			dec = CommandDecision{
				Action:   runtime.PermissionAsk,
				Category: agsh.CategoryUnknown,
				Reason:   "dynamic command name; will be enforced after runtime expansion",
			}
		} else {
			dec = e.EvalCommand(agsh.CommandRequest{Argv: c.Argv, Cwd: cwd})
			if c.Dynamic && dec.Action == runtime.PermissionAllow {
				base0 := agsh.CommandBaseName(c.Argv[0])
				if defaultCommandForMode(s.mode) != runtime.PermissionAllow {
					if !e.classifier.IsAlwaysReadOnly(c.Argv[0]) {
						dec.Action = runtime.PermissionAsk
						dec.Reason = "dynamic arguments on flag-sensitive command; will be enforced after runtime expansion"
					}
				} else if commandMayEscalateWithDynamicArgs(base0, s) {
					dec.Action = runtime.PermissionAsk
					dec.Reason = "dynamic arguments on rule-sensitive command; will be enforced after runtime expansion"
				}
			}
		}
		plan.Commands = append(plan.Commands, PlannedCommand{
			Argv:     c.Argv,
			Dynamic:  c.Dynamic,
			Decision: dec,
		})
		plan.Overall = combinePermissionAction(plan.Overall, dec.Action)
	}
	for _, r := range ins.Redirects {
		pr := PlannedRedirect{
			Op:      r.Op,
			Target:  r.Target,
			Write:   r.Write,
			Dynamic: r.Dynamic,
		}
		if r.Write {
			if r.Dynamic {
				d := FileDecision{Action: runtime.PermissionAsk, Reason: "dynamic write redirect; will be enforced at runtime"}
				pr.Decision = &d
				plan.Overall = combinePermissionAction(plan.Overall, runtime.PermissionAsk)
			} else {
				d := e.EvalFile(agsh.FileRequest{Path: r.Target, Op: agsh.FileWrite, Cwd: cwd})
				pr.Decision = &d
				plan.Overall = combinePermissionAction(plan.Overall, d.Action)
			}
		}
		plan.Redirects = append(plan.Redirects, pr)
	}
	return plan
}

// --- Internal Helpers ---

func (e *Engine) evaluateResources(toolName string, resources []runtime.ResourceAccess) runtime.PermissionDecision {
	worst := runtime.PermissionDecision{Action: runtime.PermissionAllow}
	for _, r := range resources {
		var dec runtime.PermissionDecision
		switch r.Op {
		case runtime.ResourceRead:
			target := r.Path
			if target == "" {
				target = "."
			}
			abs := resolvePolicyPath(e.cwd, target)
			fd := e.EvalFile(agsh.FileRequest{Path: abs, Op: agsh.FileRead, Cwd: e.cwd})
			dec = runtime.PermissionDecision{Action: fd.Action, Reason: fd.Reason}
		case runtime.ResourceWrite:
			if r.Path == "" {
				switch e.DefaultWrite() {
				case runtime.PermissionDeny:
					dec = runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only policy forbids " + toolName}
				case runtime.PermissionAllow:
					dec = runtime.PermissionDecision{Action: runtime.PermissionAllow}
				default:
					dec = runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "requires approval for " + toolName}
				}
			} else {
				abs := resolvePolicyPath(e.cwd, r.Path)
				fd := e.EvalFile(agsh.FileRequest{Path: abs, Op: agsh.FileWrite, Cwd: e.cwd})
				dec = runtime.PermissionDecision{Action: fd.Action, Reason: fd.Reason}
			}
		default:
			continue
		}
		if dec.Action == runtime.PermissionDeny {
			return dec
		}
		if dec.Action == runtime.PermissionAsk && worst.Action != runtime.PermissionAsk {
			worst = dec
		}
	}
	return worst
}

func (e *Engine) evaluateBashPreFlight(raw json.RawMessage) runtime.PermissionDecision {
	ro := e.IsReadOnly()
	cmd := strings.TrimSpace(ExtractBashCommand(raw))
	if cmd == "" {
		if ro {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only policy forbids empty bash command"}
		}
		if e.DefaultCommand() == runtime.PermissionAllow {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "requires approval for bash command"}
	}
	plan := e.EvalScript(cmd, e.cwd)
	if plan.ParseError != "" {
		if ro {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only policy forbids bash: " + plan.ParseError}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "bash syntax error requires approval: " + plan.ParseError}
	}
	switch plan.Overall {
	case runtime.PermissionAllow:
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}
	case runtime.PermissionDeny:
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: firstPlanReason(plan, "policy forbids bash command")}
	default:
		if ro {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: firstPlanReason(plan, "read-only policy forbids dynamic or mutating bash command")}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: firstPlanReason(plan, "requires approval for bash command")}
	}
}

func combinePermissionAction(a, b runtime.PermissionAction) runtime.PermissionAction {
	if a == runtime.PermissionDeny || b == runtime.PermissionDeny {
		return runtime.PermissionDeny
	}
	if a == runtime.PermissionAsk || b == runtime.PermissionAsk {
		return runtime.PermissionAsk
	}
	return runtime.PermissionAllow
}

func firstPlanReason(plan ScriptPlan, fallback string) string {
	for _, c := range plan.Commands {
		if c.Decision.Action == plan.Overall && c.Decision.Reason != "" {
			return c.Decision.Reason
		}
	}
	for _, r := range plan.Redirects {
		if r.Decision != nil && r.Decision.Action == plan.Overall && r.Decision.Reason != "" {
			return r.Decision.Reason
		}
	}
	return fallback
}

func isRunSuspendApprover(ctx context.Context) bool {
	runAp, ok := runtime.RunApproverFromContext(ctx)
	return ok && runtime.IsSuspendApprover(runAp)
}

func resolvePolicyPath(cwd, target string) string {
	if filepath.IsAbs(target) || cwd == "" {
		return filepath.Clean(target)
	}
	return filepath.Clean(filepath.Join(cwd, target))
}
