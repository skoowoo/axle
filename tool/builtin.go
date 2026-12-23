package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/sandbox"
)

func DefaultBuiltins(fs sandbox.FS, exec sandbox.Exec) []agent.Tool {
	tools := []agent.Tool{
		&ReadTool{FS: fs},
		&GlobTool{FS: fs},
		&GrepTool{FS: fs},
		&EditTool{FS: fs},
		&WriteTool{FS: fs},
	}
	if exec != nil {
		tools = append(tools, &BashTool{Exec: exec})
	}
	return tools
}

type ReadTool struct {
	FS sandbox.FS
}

func (t *ReadTool) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name:        "read",
		Description: "Read a text file with optional 1-based line offset and limit. Always use this instead of bash cat/head/tail/sed.",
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

func (t *ReadTool) Execute(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var in struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "read", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	resolved, err := t.FS.Resolve(in.Path)
	if err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "read", Content: err.Error(), IsError: true}, nil
	}
	data, err := t.FS.ReadFile(in.Path)
	if err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "read", Content: err.Error(), IsError: true}, nil
	}
	if mime := sniffImageMIME(data); mime != "" {
		return agent.ToolResult{
			ToolCallID: call.ID,
			Name:       "read",
			Content:    fmt.Sprintf("[image %s, %d bytes]", mime, len(data)),
			Locations:  []agent.Location{{Path: resolved, Action: "read"}},
		}, nil
	}
	if isBinary(data) {
		return agent.ToolResult{
			ToolCallID: call.ID,
			Name:       "read",
			Content:    fmt.Sprintf("[binary file, %d bytes]", len(data)),
			Locations:  []agent.Location{{Path: resolved, Action: "read"}},
		}, nil
	}

	lines := strings.Split(string(data), "\n")
	start := 0
	if in.Offset > 1 {
		start = in.Offset - 1
	}
	if start > len(lines) {
		start = len(lines)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 500
	}
	end := start + limit
	if end > len(lines) {
		end = len(lines)
	}

	var sb strings.Builder
	for i := start; i < end; i++ {
		fmt.Fprintf(&sb, "%d: %s\n", i+1, lines[i])
	}
	if end < len(lines) {
		fmt.Fprintf(&sb, "... (%d more lines)\n", len(lines)-end)
	}
	return agent.ToolResult{
		ToolCallID: call.ID,
		Name:       "read",
		Content:    sb.String(),
		Locations:  []agent.Location{{Path: resolved, Action: "read", Line: start + 1}},
	}, nil
}

type GlobTool struct {
	FS sandbox.FS
}

func (t *GlobTool) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name:        "glob",
		Description: "List or find workspace files by optional glob pattern (e.g. '*.go', 'provider/*.go'). Always use this instead of bash ls or find.",
		ReadOnly:    true,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "Directory to search (defaults to workspace root)"},
				"pattern": {"type": "string", "description": "Optional filename or relative path glob pattern (e.g. '*.go')"},
				"limit": {"type": "integer", "description": "Maximum number of results (default 200)"}
			}
		}`),
	}
}

func (t *GlobTool) Execute(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var in struct {
		Path    string `json:"path"`
		Pattern string `json:"pattern"`
		Limit   int    `json:"limit"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "glob", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	root := in.Path
	if root == "" {
		root = "."
	}
	base, err := t.FS.Resolve(root)
	if err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "glob", Content: err.Error(), IsError: true}, nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 200
	}
	pat := strings.TrimSpace(in.Pattern)

	var matches []string
	err = t.FS.Walk(root, func(p string, isDir bool) error {
		if isDir {
			return nil
		}
		rel, rerr := filepath.Rel(base, p)
		if rerr != nil {
			rel = p
		}
		rel = filepath.ToSlash(rel)
		if pat != "" && !matchGlob(pat, rel) {
			return nil
		}
		matches = append(matches, rel)
		return nil
	})
	if err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "glob", Content: err.Error(), IsError: true}, nil
	}
	sort.Strings(matches)
	truncated := 0
	if len(matches) > limit {
		truncated = len(matches) - limit
		matches = matches[:limit]
	}
	if len(matches) == 0 {
		return agent.ToolResult{ToolCallID: call.ID, Name: "glob", Content: "(no matching files)"}, nil
	}
	out := strings.Join(matches, "\n")
	total := len(matches) + truncated
	if truncated > 0 {
		out += fmt.Sprintf("\n... (%d more files)", truncated)
	}
	out += fmt.Sprintf("\n(%d files)", total)
	return agent.ToolResult{ToolCallID: call.ID, Name: "glob", Content: out}, nil
}

func matchGlob(pattern, rel string) bool {
	pattern = filepath.ToSlash(pattern)
	if strings.Contains(pattern, "/") {
		ok, _ := filepath.Match(pattern, rel)
		if ok {
			return true
		}
		if strings.HasPrefix(pattern, "**/") {
			sub := strings.TrimPrefix(pattern, "**/")
			if ok2, _ := filepath.Match(sub, filepath.Base(rel)); ok2 {
				return true
			}
			if ok3, _ := filepath.Match(sub, rel); ok3 {
				return true
			}
		}
		return false
	}
	ok, _ := filepath.Match(pattern, filepath.Base(rel))
	return ok
}

type GrepTool struct {
	FS sandbox.FS
}

func (t *GrepTool) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name:        "grep",
		Description: "Search text or regex across workspace files. Always use this instead of bash grep or rg.",
		ReadOnly:    true,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"pattern": {"type": "string", "description": "Regular expression or text to search for"},
				"path": {"type": "string", "description": "Directory or file to search (defaults to workspace root)"},
				"glob": {"type": "string", "description": "Optional filename filter (e.g. '*.go')"},
				"limit": {"type": "integer", "description": "Maximum number of matching lines (default 100)"}
			},
			"required": ["pattern"]
		}`),
	}
}

func (t *GrepTool) Execute(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var in struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Glob    string `json:"glob"`
		Limit   int    `json:"limit"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "grep", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	if strings.TrimSpace(in.Pattern) == "" {
		return agent.ToolResult{ToolCallID: call.ID, Name: "grep", Content: "pattern is required", IsError: true}, nil
	}
	re, err := regexp.Compile(in.Pattern)
	if err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "grep", Content: "invalid regex: " + err.Error(), IsError: true}, nil
	}
	root := in.Path
	if root == "" {
		root = "."
	}
	base, err := t.FS.Resolve(root)
	if err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "grep", Content: err.Error(), IsError: true}, nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 100
	}

	var hits []string
	var totalHits int
	err = t.FS.Walk(root, func(p string, isDir bool) error {
		if isDir {
			return nil
		}
		rel, rerr := filepath.Rel(base, p)
		if rerr != nil {
			rel = p
		}
		rel = filepath.ToSlash(rel)
		if in.Glob != "" && !matchGlob(in.Glob, rel) {
			return nil
		}
		data, rerr := t.FS.ReadFile(p)
		if rerr != nil || len(data) > 2<<20 || isBinary(data) {
			return nil
		}
		for i, line := range strings.Split(string(data), "\n") {
			if re.MatchString(line) {
				totalHits++
				if len(hits) < limit {
					hits = append(hits, fmt.Sprintf("%s:%d: %s", rel, i+1, line))
				}
			}
		}
		return nil
	})
	if err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "grep", Content: err.Error(), IsError: true}, nil
	}
	if len(hits) == 0 {
		return agent.ToolResult{ToolCallID: call.ID, Name: "grep", Content: "(no matches)"}, nil
	}
	out := strings.Join(hits, "\n")
	if totalHits > len(hits) {
		out += fmt.Sprintf("\n... (%d more matches)", totalHits-len(hits))
	}
	out += fmt.Sprintf("\n(%d matches)", totalHits)
	return agent.ToolResult{ToolCallID: call.ID, Name: "grep", Content: out}, nil
}

func sniffImageMIME(data []byte) string {
	if len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n" {
		return "image/png"
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "image/jpeg"
	}
	if len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a") {
		return "image/gif"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	return ""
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
	FS sandbox.FS
}

func (t *EditTool) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name:        "edit",
		Description: "Perform targeted text replacements in an existing file. Each old_text must uniquely match. Batch all changes to the same file (including imports) in one call via edits.",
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

func (t *EditTool) Execute(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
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
		return agent.ToolResult{ToolCallID: call.ID, Name: "edit", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	if len(in.Edits) == 0 && in.OldText != "" {
		in.Edits = append(in.Edits, struct {
			OldText string `json:"old_text"`
			NewText string `json:"new_text"`
		}{OldText: in.OldText, NewText: in.NewText})
	}
	if len(in.Edits) == 0 {
		return agent.ToolResult{ToolCallID: call.ID, Name: "edit", Content: "old_text or edits is required", IsError: true}, nil
	}
	resolved, err := t.FS.Resolve(in.Path)
	if err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "edit", Content: err.Error(), IsError: true}, nil
	}
	data, err := t.FS.ReadFile(in.Path)
	if err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "edit", Content: err.Error(), IsError: true}, nil
	}
	content := string(data)
	for i, ed := range in.Edits {
		count := strings.Count(content, ed.OldText)
		if count == 0 {
			return agent.ToolResult{ToolCallID: call.ID, Name: "edit", Content: fmt.Sprintf("edit %d: old_text not found", i+1), IsError: true}, nil
		}
		if count > 1 {
			return agent.ToolResult{ToolCallID: call.ID, Name: "edit", Content: fmt.Sprintf("edit %d: old_text matched %d times; make it unique", i+1, count), IsError: true}, nil
		}
		content = strings.Replace(content, ed.OldText, ed.NewText, 1)
	}
	if err := t.FS.WriteFile(in.Path, []byte(content), 0o644); err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "edit", Content: err.Error(), IsError: true}, nil
	}
	return agent.ToolResult{
		ToolCallID: call.ID,
		Name:       "edit",
		Content:    fmt.Sprintf("applied %d edit(s) to %s", len(in.Edits), in.Path),
		Locations:  []agent.Location{{Path: resolved, Action: "write"}},
	}, nil
}

type WriteTool struct {
	FS sandbox.FS
}

func (t *WriteTool) Spec() agent.ToolSpec {
	return agent.ToolSpec{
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

func (t *WriteTool) Execute(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var in struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "write", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	resolved, err := t.FS.Resolve(in.Path)
	if err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "write", Content: err.Error(), IsError: true}, nil
	}
	if err := t.FS.WriteFile(in.Path, []byte(in.Content), 0o644); err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "write", Content: err.Error(), IsError: true}, nil
	}
	return agent.ToolResult{
		ToolCallID: call.ID,
		Name:       "write",
		Content:    fmt.Sprintf("wrote %d bytes to %s", len(in.Content), in.Path),
		Locations:  []agent.Location{{Path: resolved, Action: "write"}},
	}, nil
}

type BashTool struct {
	Exec sandbox.Exec
}

func (t *BashTool) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name:        "bash",
		Description: "Run build, test, git, or system commands in the workspace. Do NOT use for listing, finding, reading, or searching files (use glob, read, grep instead).",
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

func (t *BashTool) Execute(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var in struct {
		Command        string `json:"command"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "bash", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	if strings.TrimSpace(in.Command) == "" {
		return agent.ToolResult{ToolCallID: call.ID, Name: "bash", Content: "command is required", IsError: true}, nil
	}
	res, err := t.Exec.Run(ctx, sandbox.ExecRequest{
		Command: in.Command,
		Timeout: time.Duration(in.TimeoutSeconds) * time.Second,
	})
	if err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: "bash", Content: err.Error(), IsError: true}, nil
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
	if sb.Len() == 0 {
		fmt.Fprintf(&sb, "(exit code %d)", res.ExitCode)
	}
	return agent.ToolResult{
		ToolCallID: call.ID,
		Name:       "bash",
		Content:    sb.String(),
		IsError:    res.ExitCode != 0,
	}, nil
}
