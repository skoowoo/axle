package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/workspace"
)

type BashTool struct {
	Exec workspace.Exec
}

func (t *BashTool) Spec() runtime.ToolSpec {
	desc := "Execute a shell command in the workspace."
	if t != nil && t.Exec != nil {
		if d, ok := t.Exec.(workspace.ExecToolDescriber); ok {
			if custom := strings.TrimSpace(d.ToolDescription()); custom != "" {
				desc = custom
			}
		}
	}
	return runtime.ToolSpec{
		Name:        "bash",
		Description: desc,
		Annotations: runtime.ToolAnnotations{Shell: true},
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"command": {"type": "string", "description": "Shell command to execute"},
				"timeout_seconds": {"type": "integer", "description": "Optional timeout in seconds"}
			},
			"required": ["command"]
		}`),
	}
}

func (t *BashTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var in struct {
		Command        string `json:"command"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "bash", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	if strings.TrimSpace(in.Command) == "" {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "bash", Content: "command is required", IsError: true}, nil
	}
	if t == nil || t.Exec == nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "bash", Content: "shell executor is not configured", IsError: true}, nil
	}
	res, err := t.Exec.Run(ctx, workspace.ExecRequest{
		Command: in.Command,
		Timeout: time.Duration(in.TimeoutSeconds) * time.Second,
	})
	if _, isSusp := runtime.AsSuspendError(err); isSusp {
		return runtime.ToolResult{}, err
	}
	if err != nil && !res.TimedOut && res.Stdout == "" && res.Stderr == "" {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "bash", Content: err.Error(), IsError: true}, nil
	}
	var sb strings.Builder
	if res.Stdout != "" {
		sb.WriteString(res.Stdout)
	}
	if res.Stderr != "" {
		if sb.Len() > 0 && !strings.HasSuffix(sb.String(), "\n") {
			sb.WriteByte('\n')
		}
		sb.WriteString("[stderr]\n")
		sb.WriteString(res.Stderr)
	}

	var meta []string
	if res.TimedOut {
		if res.Timeout > 0 {
			meta = append(meta, fmt.Sprintf("timed out after %s", formatExecDuration(res.Timeout)))
		} else {
			meta = append(meta, "timed out")
		}
	} else if err != nil {
		meta = append(meta, err.Error())
	}
	if res.ExitCode != 0 {
		meta = append(meta, fmt.Sprintf("exit: %d", res.ExitCode))
	}

	if sb.Len() == 0 && len(meta) == 0 && len(res.BackgroundJobs) == 0 {
		fmt.Fprintf(&sb, "(exit code %d)", res.ExitCode)
	}
	if len(res.BackgroundJobs) > 0 {
		if sb.Len() > 0 && !strings.HasSuffix(sb.String(), "\n") {
			sb.WriteByte('\n')
		}
		bgParts := make([]string, len(res.BackgroundJobs))
		for i, j := range res.BackgroundJobs {
			bgParts[i] = fmt.Sprintf("%%%d pid=%d", j.Job, j.PID)
		}
		fmt.Fprintf(&sb, "[background: %s]", strings.Join(bgParts, ", "))
	}
	if len(meta) > 0 {
		if sb.Len() > 0 && !strings.HasSuffix(sb.String(), "\n") {
			sb.WriteByte('\n')
		}
		sb.WriteByte('[')
		sb.WriteString(strings.Join(meta, " | "))
		sb.WriteByte(']')
	}
	if res.Cwd != "" {
		if sb.Len() > 0 && !strings.HasSuffix(sb.String(), "\n") {
			sb.WriteByte('\n')
		}
		fmt.Fprintf(&sb, "[cwd: %s]", res.Cwd)
	}
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       "bash",
		Content:    sb.String(),
		IsError:    err != nil || res.ExitCode != 0 || res.TimedOut,
	}, nil
}

// IsReadOnlyCall implements runtime.ReadOnlyClassifier by delegating static
// read-only analysis to the backing workspace.Exec (e.g. agsh).
func (t *BashTool) IsReadOnlyCall(_ context.Context, call runtime.ToolCall) bool {
	if t == nil || t.Exec == nil {
		return false
	}
	cls, ok := t.Exec.(workspace.ExecReadOnlyClassifier)
	if !ok {
		return false
	}
	var in struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return false
	}
	return cls.IsReadOnlyCommand(in.Command)
}

func formatExecDuration(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	if d >= time.Second && d%time.Second == 0 {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	return d.String()
}
