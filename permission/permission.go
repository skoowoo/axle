package permission

import (
	"context"

	"github.com/skoowoo/axle/agent"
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

func New(mode Mode) agent.PermissionPolicy {
	return agent.PermissionPolicyFunc(func(_ context.Context, call agent.ToolCall, spec agent.ToolSpec) (agent.PermissionVerdict, error) {
		readOnly := spec.ReadOnly || readOnlyTools[call.Name]
		switch mode {
		case ModeBypass:
			return agent.PermissionVerdict{Decision: agent.PermissionAllow}, nil
		case ModeReadOnly:
			if readOnly {
				return agent.PermissionVerdict{Decision: agent.PermissionAllow}, nil
			}
			return agent.PermissionVerdict{Decision: agent.PermissionDeny, Reason: "read-only mode forbids " + call.Name}, nil
		default: // ModeSafe
			if readOnly {
				return agent.PermissionVerdict{Decision: agent.PermissionAllow}, nil
			}
			return agent.PermissionVerdict{Decision: agent.PermissionAsk, Reason: "requires approval for tool " + call.Name}, nil
		}
	})
}
