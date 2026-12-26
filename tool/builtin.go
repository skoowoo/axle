package tool

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sort"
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

func DefaultBuiltins(fs workspace.FS, exec workspace.Exec) []runtime.Tool {
	tools := []runtime.Tool{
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
	FS workspace.FS
}

func (t *ReadTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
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
			Content:    fmt.Sprintf("path %q is a directory; use glob to list its contents", in.Path),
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
		return runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       "read",
			Content:    summary,
			Blocks:     blocks,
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

type GlobTool struct {
	FS workspace.FS
}

func (t *GlobTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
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

func (t *GlobTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var in struct {
		Path    string `json:"path"`
		Pattern string `json:"pattern"`
		Limit   int    `json:"limit"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "glob", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	root := in.Path
	if root == "" {
		root = "."
	}
	base, err := t.FS.Resolve(root)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "glob", Content: err.Error(), IsError: true}, nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 200
	}
	pat := strings.TrimSpace(in.Pattern)

	var matches []string
	err = t.FS.Walk(root, func(p string, isDir bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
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
		return runtime.ToolResult{ToolCallID: call.ID, Name: "glob", Content: err.Error(), IsError: true}, nil
	}
	sort.Strings(matches)
	truncated := 0
	if len(matches) > limit {
		truncated = len(matches) - limit
		matches = matches[:limit]
	}
	if len(matches) == 0 {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "glob", Content: "(no matching files)"}, nil
	}
	out := strings.Join(matches, "\n")
	total := len(matches) + truncated
	if truncated > 0 {
		out += fmt.Sprintf("\n... (%d more files)", truncated)
	}
	out += fmt.Sprintf("\n(%d files)", total)
	return runtime.ToolResult{ToolCallID: call.ID, Name: "glob", Content: out}, nil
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
	FS workspace.FS
}

func (t *GrepTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        "grep",
		Description: "Search text or regex across workspace files (supports optional surrounding context lines). Always use this instead of bash grep or rg.",
		ReadOnly:    true,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"pattern": {"type": "string", "description": "Regular expression or text to search for"},
				"path": {"type": "string", "description": "Directory or file to search (defaults to workspace root)"},
				"glob": {"type": "string", "description": "Optional filename filter (e.g. '*.go')"},
				"context": {"type": "integer", "description": "Optional number of context lines before and after each match (0-20)"},
				"limit": {"type": "integer", "description": "Maximum number of returned lines (default 100)"}
			},
			"required": ["pattern"]
		}`),
	}
}

func (t *GrepTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var in struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Glob    string `json:"glob"`
		Context int    `json:"context"`
		Limit   int    `json:"limit"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "grep", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	if strings.TrimSpace(in.Pattern) == "" {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "grep", Content: "pattern is required", IsError: true}, nil
	}
	m, err := compileMatcher(in.Pattern)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "grep", Content: "invalid regex: " + err.Error(), IsError: true}, nil
	}
	root := in.Path
	if root == "" {
		root = "."
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 100
	}
	hits, truncated, err := grepFiles(ctx, t.FS, root, in.Glob, m, limit, in.Context)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "grep", Content: err.Error(), IsError: true}, nil
	}
	if len(hits) == 0 {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "grep", Content: "(no matches)"}, nil
	}
	lines := make([]string, len(hits))
	for i, h := range hits {
		lines[i] = h.text
	}
	out := strings.Join(lines, "\n")
	if truncated {
		out += "\n... (limit reached)"
	}
	out += fmt.Sprintf("\n(%d matches)", len(hits))
	return runtime.ToolResult{ToolCallID: call.ID, Name: "grep", Content: out}, nil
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

func (t *EditTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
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
	return runtime.ToolSpec{
		Name:        "bash",
		Description: "Run build, test, git, or system commands in the workspace. Do NOT use for listing, finding, reading line ranges, or searching files (use glob, read with offset/limit, and grep with context instead).",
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
	res, err := t.Exec.Run(ctx, workspace.ExecRequest{
		Command: in.Command,
		Timeout: time.Duration(in.TimeoutSeconds) * time.Second,
	})
	if err != nil {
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
	if sb.Len() == 0 {
		fmt.Fprintf(&sb, "(exit code %d)", res.ExitCode)
	}
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       "bash",
		Content:    sb.String(),
		IsError:    res.ExitCode != 0,
	}, nil
}
