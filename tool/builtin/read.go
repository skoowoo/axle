package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/workspace"
)

const (
	defaultReadLines  = 500
	maxReadCountLines = 2000
	maxReadCountBytes = 256 << 10
	maxReadImageBytes = 5 << 20
)

type ReadTool struct {
	FS workspace.FS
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
	if t == nil || t.FS == nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "read", Content: "workspace filesystem is not configured", IsError: true}, nil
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

func (t *ReadTool) InspectResources(input json.RawMessage) []runtime.ResourceAccess {
	return []runtime.ResourceAccess{{Path: extractToolPathArg(input), Op: runtime.ResourceRead}}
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
