package observe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/skoowoo/axle/runtime"
)

// FormatOptions controls how FormatRequest and the dump ModelInterceptors render a ModelRequest.
type FormatOptions struct {
	// Step optionally labels the step number in the header. Interceptors fill this automatically.
	Step int
	// PrevPrefixHash is the previous step's PrefixHash used to detect prompt-cache drift
	// and collapse unchanged StaticPrefix/Tools blocks when Full is false.
	PrevPrefixHash string
	// Full disables cross-step folding so StaticPrefix and Tools are always printed in full.
	Full bool
	// IncludeToolSchemas prints each tool's full JSON InputSchema in text mode.
	IncludeToolSchemas bool
	// JSON outputs sanitized pretty-printed JSON instead of human-readable Markdown/text.
	JSON bool
	// Response optionally appends the assistant message produced by this model call.
	Response *runtime.Message
}

// FormatRequest renders an assembled runtime.ModelRequest (and optional opts.Response
// assistant reply) into a developer-friendly diagnostic view (human-readable Markdown/text
// by default, or sanitized JSON when opts.JSON is true).
func FormatRequest(req runtime.ModelRequest, opts FormatOptions) string {
	stats := AnalyzeRequest(req)
	if opts.JSON {
		return formatRequestJSON(req, stats, opts)
	}

	var sb strings.Builder
	const bar = "════════════════════════════════════════════════════════════════"
	sb.WriteString(bar + "\n")
	header := "AXLE CONTEXT"
	if req.SessionID != "" {
		header += " · session=" + shortID(req.SessionID)
	}
	if opts.Step > 0 {
		header += fmt.Sprintf(" · step=%d", opts.Step)
	}
	if req.Model != "" {
		header += " · " + req.Model
	}
	if req.Reasoning != "" {
		header += " · reasoning=" + string(req.Reasoning)
	}
	sb.WriteString(header + "\n")

	if stats.ThoughtTokens > 0 {
		fmt.Fprintf(&sb, "tokens≈%d (system=%d · tools=%d · history=%d · reminder=%d) · thought≈%d\n",
			stats.TotalTokens, stats.SystemTokens, stats.ToolTokens, stats.HistoryTokens, stats.ReminderTokens, stats.ThoughtTokens)
	} else {
		fmt.Fprintf(&sb, "tokens≈%d (system=%d · tools=%d · history=%d · reminder=%d)\n",
			stats.TotalTokens, stats.SystemTokens, stats.ToolTokens, stats.HistoryTokens, stats.ReminderTokens)
	}

	cacheNote := "initial"
	prefixUnchanged := false
	if opts.PrevPrefixHash != "" {
		if opts.PrevPrefixHash == stats.PrefixHash {
			cacheNote = "unchanged — cache-hot"
			prefixUnchanged = true
		} else {
			cacheNote = fmt.Sprintf("CHANGED from %s — cache miss", opts.PrevPrefixHash)
		}
	}
	fmt.Fprintf(&sb, "prefix_hash=%s (%s)\n", stats.PrefixHash, cacheNote)
	sb.WriteString(bar + "\n\n")

	// 1. System Prompt
	fmt.Fprintf(&sb, "── SYSTEM (StaticPrefix · %d chars) ──\n", len(req.System.StaticPrefix))
	switch {
	case req.System.StaticPrefix == "":
		sb.WriteString("(empty)\n")
	case !opts.Full && prefixUnchanged:
		fmt.Fprintf(&sb, "(unchanged from previous step · sha256:%s)\n", stats.PrefixHash)
	default:
		sb.WriteString(req.System.StaticPrefix)
		if !strings.HasSuffix(req.System.StaticPrefix, "\n") {
			sb.WriteByte('\n')
		}
	}
	// 2. Tools
	toolNames := make([]string, 0, len(req.Tools))
	for _, t := range req.Tools {
		toolNames = append(toolNames, t.Name)
	}
	if len(toolNames) == 0 {
		sb.WriteString("\n── TOOLS (0) ──\n(none)\n")
	} else {
		fmt.Fprintf(&sb, "\n── TOOLS (%d: %s) ──\n", len(req.Tools), strings.Join(toolNames, ", "))
		if !opts.Full && prefixUnchanged {
			sb.WriteString("(unchanged from previous step)\n")
		} else {
			for _, t := range req.Tools {
				tag := ""
				if t.ReadOnly {
					tag = " [readonly]"
				}
				desc := firstLine(t.Description)
				if desc != "" {
					fmt.Fprintf(&sb, "- %s%s — %s\n", t.Name, tag, desc)
				} else {
					fmt.Fprintf(&sb, "- %s%s\n", t.Name, tag)
				}
				if opts.IncludeToolSchemas && len(t.InputSchema) > 0 {
					fmt.Fprintf(&sb, "  schema: %s\n", compactJSON(t.InputSchema))
				}
			}
		}
	}

	// 3. ResponseFormat (optional)
	if req.ResponseFormat != nil && len(req.ResponseFormat.Schema) > 0 {
		fmt.Fprintf(&sb, "\n── RESPONSE FORMAT (%s, strict=%v) ──\n%s\n",
			req.ResponseFormat.Name, req.ResponseFormat.Strict, compactJSON(req.ResponseFormat.Schema))
	}

	// 4. Messages
	if len(req.Messages) > 0 {
		fmt.Fprintf(&sb, "\n── MESSAGES (%d) ──\n", len(req.Messages))
		for i, m := range req.Messages {
			roleLabel := string(m.Role)
			if i == len(req.Messages)-1 && isEphemeralReminderMessage(m) {
				roleLabel = "user (ephemeral <system-reminder>)"
			}
			fmt.Fprintf(&sb, "\n[%d] %s\n", i+1, roleLabel)
			for _, b := range m.Blocks {
				formatBlock(&sb, b)
			}
		}
	}

	// 5. Assistant Response (optional)
	if opts.Response != nil && len(opts.Response.Blocks) > 0 {
		sb.WriteString("\n── RESPONSE (assistant) ──\n\n[assistant]\n")
		for _, b := range opts.Response.Blocks {
			formatBlock(&sb, b)
		}
	}

	return sb.String()
}

// DumpToWriter returns a ModelInterceptor that writes each assembled ModelRequest to w.
func DumpToWriter(w io.Writer, opts FormatOptions) runtime.ModelInterceptor {
	var (
		mu       sync.Mutex
		steps    = map[string]int{}
		prevHash = map[string]string{}
	)
	return func(next runtime.StreamFunc) runtime.StreamFunc {
		return func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
			if w != nil {
				curHash := prefixHash(req)
				mu.Lock()
				step := steps[req.SessionID] + 1
				steps[req.SessionID] = step
				prev := prevHash[req.SessionID]
				prevHash[req.SessionID] = curHash

				callOpts := opts
				callOpts.Step = step
				callOpts.PrevPrefixHash = prev
				rendered := FormatRequest(req, callOpts)
				_, _ = io.WriteString(w, rendered)
				if !strings.HasSuffix(rendered, "\n") {
					_, _ = io.WriteString(w, "\n")
				}
				mu.Unlock()
			}
			return next(ctx, req)
		}
	}
}

// DumpToDir returns a ModelInterceptor that writes one file per model call into dir
// (e.g. 001-a1b2c3d4-step1.md or .json with 0600 permissions), without disturbing stdout or TUI output.
func DumpToDir(dir string, opts FormatOptions) runtime.ModelInterceptor {
	var (
		mu       sync.Mutex
		seq      int
		steps    = map[string]int{}
		prevHash = map[string]string{}
	)
	ext := ".md"
	if opts.JSON {
		ext = ".json"
	}
	return func(next runtime.StreamFunc) runtime.StreamFunc {
		return func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
			var (
				filePath string
				callOpts FormatOptions
				reqCopy  runtime.ModelRequest
			)
			if strings.TrimSpace(dir) != "" {
				curHash := prefixHash(req)
				mu.Lock()
				seq++
				mySeq := seq
				step := steps[req.SessionID] + 1
				steps[req.SessionID] = step
				prev := prevHash[req.SessionID]
				prevHash[req.SessionID] = curHash
				mu.Unlock()

				callOpts = opts
				callOpts.Step = step
				callOpts.PrevPrefixHash = prev
				reqCopy = cloneModelRequest(req)
				rendered := FormatRequest(reqCopy, callOpts)

				if err := os.MkdirAll(dir, 0o755); err == nil {
					sid := sanitizeFilenamePart(shortID(req.SessionID))
					if sid == "" {
						sid = "session"
					}
					name := fmt.Sprintf("%03d-%s-step%d%s", mySeq, sid, step, ext)
					filePath = filepath.Join(dir, name)
					_ = writeFileAtomic(filePath, []byte(rendered), 0o600)
				}
			}
			stream, err := next(ctx, req)
			if err != nil || stream == nil || filePath == "" {
				return stream, err
			}
			return newCaptureStream(stream, func(msg *runtime.Message) {
				updatedOpts := callOpts
				updatedOpts.Response = msg
				_ = writeFileAtomic(filePath, []byte(FormatRequest(reqCopy, updatedOpts)), 0o600)
			}), nil
		}
	}
}

func formatRequestJSON(req runtime.ModelRequest, stats RequestStats, opts FormatOptions) string {
	type sanitizedBlock struct {
		Type       runtime.BlockType   `json:"type"`
		Text       string              `json:"text,omitempty"`
		Thought    string              `json:"thought,omitempty"`
		Image      string              `json:"image,omitempty"`
		ToolCall   *runtime.ToolCall   `json:"toolCall,omitempty"`
		ToolResult *runtime.ToolResult `json:"toolResult,omitempty"`
	}
	type sanitizedMessage struct {
		Role      runtime.Role     `json:"role"`
		Ephemeral bool             `json:"ephemeral,omitempty"`
		Blocks    []sanitizedBlock `json:"blocks"`
	}
	msgs := make([]sanitizedMessage, 0, len(req.Messages))
	for i, m := range req.Messages {
		sm := sanitizedMessage{
			Role:      m.Role,
			Ephemeral: i == len(req.Messages)-1 && isEphemeralReminderMessage(m),
			Blocks:    make([]sanitizedBlock, 0, len(m.Blocks)),
		}
		for _, b := range m.Blocks {
			sb := sanitizedBlock{
				Type:       b.Type,
				Text:       b.Text,
				Thought:    b.Thought,
				ToolCall:   b.ToolCall,
				ToolResult: b.ToolResult,
			}
			if b.Type == runtime.BlockImage {
				sb.Image = imageSummary(b)
			}
			sm.Blocks = append(sm.Blocks, sb)
		}
		msgs = append(msgs, sm)
	}
	var respView *sanitizedMessage
	if opts.Response != nil && len(opts.Response.Blocks) > 0 {
		rm := sanitizedMessage{
			Role:   opts.Response.Role,
			Blocks: make([]sanitizedBlock, 0, len(opts.Response.Blocks)),
		}
		for _, b := range opts.Response.Blocks {
			sb := sanitizedBlock{
				Type:       b.Type,
				Text:       b.Text,
				Thought:    b.Thought,
				ToolCall:   b.ToolCall,
				ToolResult: b.ToolResult,
			}
			if b.Type == runtime.BlockImage {
				sb.Image = imageSummary(b)
			}
			rm.Blocks = append(rm.Blocks, sb)
		}
		respView = &rm
	}
	payload := struct {
		Step           int                     `json:"step,omitempty"`
		SessionID      string                  `json:"sessionId,omitempty"`
		Model          string                  `json:"model,omitempty"`
		Reasoning      runtime.ReasoningEffort `json:"reasoning,omitempty"`
		MaxTokens      int                     `json:"maxTokens,omitempty"`
		Stats          RequestStats            `json:"stats"`
		System         runtime.SystemPrompt    `json:"system"`
		Tools          []runtime.ToolSpec      `json:"tools,omitempty"`
		ResponseFormat *runtime.ResponseFormat `json:"responseFormat,omitempty"`
		Messages       []sanitizedMessage      `json:"messages,omitempty"`
		Response       *sanitizedMessage       `json:"response,omitempty"`
	}{
		Step:           opts.Step,
		SessionID:      req.SessionID,
		Model:          req.Model,
		Reasoning:      req.Reasoning,
		MaxTokens:      req.MaxTokens,
		Stats:          stats,
		System:         req.System,
		Tools:          req.Tools,
		ResponseFormat: req.ResponseFormat,
		Messages:       msgs,
		Response:       respView,
	}
	b, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "{}\n"
	}
	return string(b) + "\n"
}

func formatBlock(sb *strings.Builder, b runtime.ContentBlock) {
	switch b.Type {
	case runtime.BlockText:
		writeIndented(sb, b.Text, "    ")
	case runtime.BlockThought:
		fmt.Fprintf(sb, "    [thought · %d chars]\n", len(b.Thought))
		writeIndented(sb, b.Thought, "    │ ")
	case runtime.BlockImage:
		fmt.Fprintf(sb, "    [%s]\n", imageSummary(b))
	case runtime.BlockToolCall:
		if b.ToolCall != nil {
			fmt.Fprintf(sb, "    [tool_call %s] %s %s\n", b.ToolCall.ID, b.ToolCall.Name, compactJSON(b.ToolCall.Input))
		}
	case runtime.BlockToolResult:
		if b.ToolResult != nil {
			status := ""
			if b.ToolResult.IsError {
				status = " · ERROR"
			}
			text := b.ToolResult.TextContent()
			fmt.Fprintf(sb, "    [tool_result %s · %s%s · %d chars]\n",
				b.ToolResult.ToolCallID, b.ToolResult.Name, status, len(text))
			if text != "" {
				writeIndented(sb, text, "    ")
			}
			for _, sub := range b.ToolResult.Blocks {
				if sub.Type == runtime.BlockImage {
					fmt.Fprintf(sb, "    [%s]\n", imageSummary(sub))
				}
			}
		}
	}
}

func writeIndented(sb *strings.Builder, text, indent string) {
	if text == "" {
		return
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for _, ln := range lines {
		sb.WriteString(indent)
		sb.WriteString(ln)
		sb.WriteByte('\n')
	}
}

func imageSummary(b runtime.ContentBlock) string {
	mime := b.MimeType
	if mime == "" {
		mime = "image"
	}
	if b.ImageData != "" {
		approxBytes := len(b.ImageData) * 3 / 4
		return fmt.Sprintf("image %s · ~%s", mime, formatApproxBytes(approxBytes))
	}
	if b.BlobRef != "" {
		return fmt.Sprintf("image %s · blob:%s", mime, shortID(b.BlobRef))
	}
	return "image " + mime
}

func formatApproxBytes(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1024:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

func compactJSON(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "{}"
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return trimmed
	}
	b, err := json.Marshal(v)
	if err != nil {
		return trimmed
	}
	return string(b)
}

func shortID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func sanitizeFilenamePart(s string) string {
	var sb strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".axle-ctx-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
