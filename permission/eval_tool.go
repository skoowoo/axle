package permission

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

// Evaluate implements runtime.PermissionPolicy for all tools (delegating shell
// tools to agsh post-expansion hooks unless running under per-run SuspendApprover).
func (e *Engine) Evaluate(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
	return e.evaluateTool(ctx, call, spec, false)
}

// PreFlightPolicy returns a runtime.PermissionPolicy view of e that also evaluates
// shell tool calls statically pre-flight (used under asynchronous SuspendApprover
// and non-agsh hosts).
func (e *Engine) PreFlightPolicy() runtime.PermissionPolicy {
	return runtime.PermissionPolicyFunc(func(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
		return e.evaluateTool(ctx, call, spec, true)
	})
}

func (e *Engine) evaluateTool(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec, preFlightShell bool) (runtime.PermissionDecision, error) {
	if runtime.IsInteractiveTool(spec) {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if runtime.IsShellTool(spec) {
		if preFlightShell || isRunSuspendApprover(ctx) {
			return e.evaluateBashPreFlight(call.Input), nil
		}
		// Delegated to agsh runtime hooks for post-expansion enforcement.
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}

	if len(call.Resources) > 0 {
		return e.evaluateResources(call.Name, call.Resources), nil
	}

	if spec.ReadOnly {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}

	switch e.DefaultCommand() {
	case runtime.PermissionDeny:
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "policy forbids " + call.Name}, nil
	case runtime.PermissionAllow:
		if isDestructiveSpec(spec) {
			act := e.EvalCategory(agsh.CategoryDestructive)
			if act == runtime.PermissionDeny {
				return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "policy forbids destructive tool: " + call.Name}, nil
			}
			if act == runtime.PermissionAsk {
				return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "destructive tool requires approval: " + call.Name}, nil
			}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	default:
		if isDestructiveSpec(spec) {
			return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "destructive tool requires approval: " + call.Name}, nil
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "requires approval for tool " + call.Name}, nil
	}
}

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
			if c.Dynamic && dec.Action == runtime.PermissionAllow && !e.classifier.IsAlwaysReadOnly(c.Argv[0]) {
				dec.Action = runtime.PermissionAsk
				dec.Reason = "dynamic arguments on flag-sensitive command; will be enforced after runtime expansion"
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

func isDestructiveSpec(spec runtime.ToolSpec) bool {
	return runtime.IsDestructiveTool(spec)
}
