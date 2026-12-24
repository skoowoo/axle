package permission

import (
	"context"
	"encoding/json"

	"github.com/skoowoo/axle/runtime"
)

type Mode string

const (
	ModeBypass   Mode = "bypass"
	ModeSafe     Mode = "safe"
	ModeReadOnly Mode = "readonly"
)

var readOnlyTools = map[string]bool{
	"read": true,
	"glob": true,
	"grep": true,
}

type modePolicy struct {
	mode Mode
}

func New(mode Mode) runtime.PermissionPolicy {
	return modePolicy{mode: mode}
}

func (m modePolicy) Evaluate(_ context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionVerdict, error) {
	return m.evaluateWithAnalysis(call, spec, nil), nil
}

func (m modePolicy) evaluateWithAnalysis(call runtime.ToolCall, spec runtime.ToolSpec, cached *BashAnalysis) runtime.PermissionVerdict {
	if m.mode == ModeBypass {
		return runtime.PermissionVerdict{Decision: runtime.PermissionAllow}
	}
	if spec.ReadOnly || readOnlyTools[call.Name] {
		return runtime.PermissionVerdict{Decision: runtime.PermissionAllow}
	}
	if call.Name == "bash" {
		if verdict, ok := evaluateBashMode(m.mode, call.Input, cached); ok {
			return verdict
		}
	}
	if m.mode == ModeReadOnly {
		return runtime.PermissionVerdict{Decision: runtime.PermissionDeny, Reason: "read-only mode forbids " + call.Name}
	}
	return runtime.PermissionVerdict{Decision: runtime.PermissionAsk, Reason: "requires approval for tool " + call.Name}
}

func evaluateBashMode(mode Mode, raw json.RawMessage, cached *BashAnalysis) (runtime.PermissionVerdict, bool) {
	var readOnly bool
	var reason string
	if cached != nil {
		readOnly, reason = cached.ReadOnly, cached.Reason
	} else {
		cmd := ExtractBashCommand(raw)
		if cmd == "" {
			return runtime.PermissionVerdict{}, false
		}
		readOnly, reason = analyzeBashReadOnlyFast(cmd)
	}
	if readOnly {
		return runtime.PermissionVerdict{Decision: runtime.PermissionAllow}, true
	}
	if reason == "" {
		return runtime.PermissionVerdict{}, false
	}
	if mode == ModeReadOnly {
		return runtime.PermissionVerdict{
			Decision: runtime.PermissionDeny,
			Reason:   "read-only mode forbids bash: " + reason,
		}, true
	}
	return runtime.PermissionVerdict{
		Decision: runtime.PermissionAsk,
		Reason:   reason,
	}, true
}
