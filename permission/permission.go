package permission

import (
	"context"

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

func New(mode Mode) runtime.PermissionPolicy {
	return runtime.PermissionPolicyFunc(func(_ context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionVerdict, error) {
		readOnly := spec.ReadOnly || readOnlyTools[call.Name]
		switch mode {
		case ModeBypass:
			return runtime.PermissionVerdict{Decision: runtime.PermissionAllow}, nil
		case ModeReadOnly:
			if readOnly {
				return runtime.PermissionVerdict{Decision: runtime.PermissionAllow}, nil
			}
			return runtime.PermissionVerdict{Decision: runtime.PermissionDeny, Reason: "read-only mode forbids " + call.Name}, nil
		default: // ModeSafe
			if readOnly {
				return runtime.PermissionVerdict{Decision: runtime.PermissionAllow}, nil
			}
			return runtime.PermissionVerdict{Decision: runtime.PermissionAsk, Reason: "requires approval for tool " + call.Name}, nil
		}
	})
}
