package tool

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/workspace"
)

const (
	defaultReadLines  = 500
	maxReadCountLines = 2000
	maxReadCountBytes = 256 << 10
	maxEditFileBytes  = 8 << 20
	maxWriteBytes     = 8 << 20
	maxReadImageBytes = 5 << 20
)

func DefaultWorkspaceTools(fs workspace.FS, exec workspace.Exec) []runtime.Tool {
	tools := []runtime.Tool{
		&ReadTool{FS: fs},
		&EditTool{FS: fs},
		&WriteTool{FS: fs},
	}
	if exec != nil {
		tools = append(tools, &BashTool{Exec: exec})
	}
	return tools
}

type ReadTool struct {
	FS workspace.FS
}

func (t *ReadTool) InspectResources(input json.RawMessage) []runtime.ResourceAccess {
	return []runtime.ResourceAccess{{Path: extractToolPathArg(input), Op: runtime.ResourceRead}}
}

func (t *ReadTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        "read",
		Description: "Read a text file with 1-based line numbers (default 500 lines; paginate with offset/limit) or an image file up to 5 MiB. Read-only.",
		ReadOnly:    true,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "Path to the file"},
				"offset": {"type": "integer", "description": "1-based starting line number"},
				"limit": {"type": "integer", "description": "Maximum number of lines to return"}
			},
			"required": ["path"]
		}`),
	}
}

func (t *ReadTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var in struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "read", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "read", Content: err.Error(), IsError: true}, nil
	}
	resolved, err := t.FS.Resolve(in.Path)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "read", Content: err.Error(), IsError: true}, nil
	}
	info, err := t.FS.Stat(in.Path)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "read", Content: err.Error(), IsError: true}, nil
	}
	if info.IsDir() {
		return runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       "read",
			Content:    fmt.Sprintf("path %q is a directory; specify a file path", in.Path),
			IsError:    true,
		}, nil
	}
	f, err := t.FS.Open(in.Path)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "read", Content: err.Error(), IsError: true}, nil
	}
	defer f.Close()

	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "read", Content: err.Error(), IsError: true}, nil
	}
	head = head[:n]
	if mime := workspace.SniffImageMIME(head); mime != "" {
		summary := fmt.Sprintf("[image %s, %d bytes]", mime, info.Size())
		var blocks []runtime.ContentBlock
		isErr := false
		if info.Size() <= maxReadImageBytes {
			rest, rerr := io.ReadAll(io.LimitReader(f, maxReadImageBytes-int64(len(head))+1))
			if rerr == nil && int64(len(head)+len(rest)) <= maxReadImageBytes {
				full := append(append([]byte(nil), head...), rest...)
				blocks = []runtime.ContentBlock{
					runtime.TextBlock(summary),
					runtime.ImageBase64Block(mime, base64.StdEncoding.EncodeToString(full)),
				}
			}
		}
		if len(blocks) == 0 {
			summary = fmt.Sprintf("[image %s, %d bytes: exceeds inline limit of %d bytes; content omitted]", mime, info.Size(), maxReadImageBytes)
			isErr = true
		}
		return runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       "read",
			Content:    summary,
			Blocks:     blocks,
			IsError:    isErr,
			Locations:  []runtime.Location{{Path: resolved, Action: "read"}},
		}, nil
	}
	if isBinary(head) {
		return runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       "read",
			Content:    fmt.Sprintf("[binary file, %d bytes]", info.Size()),
			Locations:  []runtime.Location{{Path: resolved, Action: "read"}},
		}, nil
	}

	start := 0
	if in.Offset > 1 {
		start = in.Offset - 1
	}
	limit := in.Limit
	if limit <= 0 {
		limit = defaultReadLines
	}

	r := bufio.NewReader(io.MultiReader(bytes.NewReader(head), f))
	var sb strings.Builder
	lineNo := 0
	shown := 0
	more := 0
	moreBytes := 0
	moreTruncated := false
	for {
		if err := ctx.Err(); err != nil {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "read", Content: err.Error(), IsError: true}, nil
		}
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			rawLen := len(line)
			line = bytes.TrimSuffix(line, []byte{'\n'})
			line = bytes.TrimSuffix(line, []byte{'\r'})
			if lineNo >= start && shown < limit {
				fmt.Fprintf(&sb, "%d: %s\n", lineNo+1, line)
				shown++
			} else if lineNo >= start+limit {
				more++
				moreBytes += rawLen
			}
			lineNo++
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "read", Content: err.Error(), IsError: true}, nil
		}
		if more >= maxReadCountLines || moreBytes >= maxReadCountBytes {
			if _, perr := r.Peek(1); perr == nil {
				moreTruncated = true
			}
			break
		}
	}
	if more > 0 {
		if moreTruncated {
			fmt.Fprintf(&sb, "... (more than %d additional lines; use offset=%d to read further)\n", more, start+shown+1)
		} else {
			fmt.Fprintf(&sb, "... (%d more lines)\n", more)
		}
	}
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       "read",
		Content:    sb.String(),
		Locations:  []runtime.Location{{Path: resolved, Action: "read", Line: start + 1}},
	}, nil
}

func isBinary(data []byte) bool {
	n := len(data)
	if n > 512 {
		n = 512
	}
	for i := 0; i < n; i++ {
		if data[i] == 0 {
			return true
		}
	}
	return false
}

type EditTool struct {
	FS workspace.FS
}

func (t *EditTool) InspectResources(input json.RawMessage) []runtime.ResourceAccess {
	return []runtime.ResourceAccess{{Path: extractToolPathArg(input), Op: runtime.ResourceWrite}}
}

func (t *EditTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        "edit",
		Description: "Perform targeted text replacements in an existing file. Each old_text must uniquely match. Batch all changes to the same file via edits.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "Path to the file"},
				"old_text": {"type": "string", "description": "Exact unique text to replace"},
				"new_text": {"type": "string", "description": "Replacement text"},
				"edits": {
					"type": "array",
					"items": {
						"type": "object",
						"properties": {
							"old_text": {"type": "string"},
							"new_text": {"type": "string"}
						},
						"required": ["old_text", "new_text"]
					}
				}
			},
			"required": ["path"]
		}`),
	}
}

func (t *EditTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var in struct {
		Path    string `json:"path"`
		OldText string `json:"old_text"`
		NewText string `json:"new_text"`
		Edits   []struct {
			OldText string `json:"old_text"`
			NewText string `json:"new_text"`
		} `json:"edits"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	if len(in.Edits) == 0 && in.OldText != "" {
		in.Edits = append(in.Edits, struct {
			OldText string `json:"old_text"`
			NewText string `json:"new_text"`
		}{OldText: in.OldText, NewText: in.NewText})
	}
	if len(in.Edits) == 0 {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: "old_text or edits is required", IsError: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: err.Error(), IsError: true}, nil
	}
	resolved, err := t.FS.Resolve(in.Path)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: err.Error(), IsError: true}, nil
	}
	info, err := t.FS.Stat(in.Path)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: err.Error(), IsError: true}, nil
	}
	if info.Size() > maxEditFileBytes {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: "file too large to edit", IsError: true}, nil
	}
	data, err := t.FS.ReadFile(in.Path)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: err.Error(), IsError: true}, nil
	}
	content := string(data)
	for i, ed := range in.Edits {
		if ed.OldText == "" {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: fmt.Sprintf("edit %d: old_text must not be empty", i+1), IsError: true}, nil
		}
		count := strings.Count(content, ed.OldText)
		if count == 0 {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: fmt.Sprintf("edit %d: old_text not found", i+1), IsError: true}, nil
		}
		if count > 1 {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: fmt.Sprintf("edit %d: old_text matched %d times; make it unique", i+1, count), IsError: true}, nil
		}
		content = strings.Replace(content, ed.OldText, ed.NewText, 1)
	}
	perm := info.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	if err := t.FS.WriteFile(in.Path, []byte(content), perm); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: err.Error(), IsError: true}, nil
	}
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       "edit",
		Content:    fmt.Sprintf("applied %d edit(s) to %s", len(in.Edits), in.Path),
		Locations:  []runtime.Location{{Path: resolved, Action: "write"}},
	}, nil
}

type WriteTool struct {
	FS workspace.FS
}

func (t *WriteTool) InspectResources(input json.RawMessage) []runtime.ResourceAccess {
	return []runtime.ResourceAccess{{Path: extractToolPathArg(input), Op: runtime.ResourceWrite}}
}

func extractToolPathArg(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var payload struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return payload.Path
}

func (t *WriteTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        "write",
		Description: "Create a new file or overwrite an existing file with the provided content.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "Path to the file"},
				"content": {"type": "string", "description": "Full file content"}
			},
			"required": ["path", "content"]
		}`),
	}
}

func (t *WriteTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var in struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "write", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "write", Content: err.Error(), IsError: true}, nil
	}
	if len(in.Content) > maxWriteBytes {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "write", Content: "content too large to write", IsError: true}, nil
	}
	resolved, err := t.FS.Resolve(in.Path)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "write", Content: err.Error(), IsError: true}, nil
	}
	if err := t.FS.WriteFile(in.Path, []byte(in.Content), 0o644); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "write", Content: err.Error(), IsError: true}, nil
	}
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       "write",
		Content:    fmt.Sprintf("wrote %d bytes to %s", len(in.Content), in.Path),
		Locations:  []runtime.Location{{Path: resolved, Action: "write"}},
	}, nil
}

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

func formatExecDuration(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	if d >= time.Second && d%time.Second == 0 {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	return d.String()
}
