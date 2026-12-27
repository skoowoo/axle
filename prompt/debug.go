package prompt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/skoowoo/axle/runtime"
)

// DebugOptions controls how FormatRequest and the debug ModelInterceptors render a ModelRequest.
type DebugOptions struct {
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
}

// RequestStats summarizes the size, estimated token distribution, and cache-prefix hash
// of an assembled runtime.ModelRequest.
type RequestStats struct {
	PrefixHash     string `json:"prefixHash"`
	SystemChars    int    `json:"systemChars"`
	ToolChars      int    `json:"toolChars"`
	HistoryChars   int    `json:"historyChars"`
	ThoughtChars   int    `json:"thoughtChars,omitempty"`
	ReminderChars  int    `json:"reminderChars"`
	SystemTokens   int    `json:"systemTokens"`
	ToolTokens     int    `json:"toolTokens"`
	HistoryTokens  int    `json:"historyTokens"`
	ThoughtTokens  int    `json:"thoughtTokens,omitempty"`
	ReminderTokens int    `json:"reminderTokens"`
	TotalTokens    int    `json:"totalTokens"`
	ToolCount      int    `json:"toolCount"`
	MessageCount   int    `json:"messageCount"`
	HasReminder    bool   `json:"hasReminder"`
}

// AnalyzeRequest computes size/token breakdowns and a byte-stable PrefixHash
// over StaticPrefix and Tools so developers can verify prompt-cache stability across steps.
// Stored BlockThought tokens are tracked separately in ThoughtChars/ThoughtTokens because
// many providers strip historical reasoning on the wire.
func AnalyzeRequest(req runtime.ModelRequest) RequestStats {
	st := RequestStats{
		PrefixHash:   prefixHash(req),
		SystemChars:  len(req.System.StaticPrefix) + len(req.System.DynamicSuffix),
		SystemTokens: estimateTextTokens(req.System.StaticPrefix) + estimateTextTokens(req.System.DynamicSuffix),
		ToolCount:    len(req.Tools),
		MessageCount: len(req.Messages),
	}
	for _, t := range req.Tools {
		st.ToolChars += len(t.Name) + len(t.Description) + len(t.InputSchema)
		st.ToolTokens += estimateTextTokens(t.Name) + estimateTextTokens(t.Description) + len(t.InputSchema)/4
	}
	for i, m := range req.Messages {
		chars, toks, thoughtChars, thoughtToks := analyzeMessage(m)
		if i == len(req.Messages)-1 && isEphemeralReminderMessage(m) {
			st.HasReminder = true
			st.ReminderChars += chars
			st.ReminderTokens += toks
			continue
		}
		st.HistoryChars += chars
		st.HistoryTokens += toks
		st.ThoughtChars += thoughtChars
		st.ThoughtTokens += thoughtToks
	}
	st.TotalTokens = st.SystemTokens + st.ToolTokens + st.HistoryTokens + st.ReminderTokens
	return st
}

// FormatRequest renders an assembled runtime.ModelRequest into a developer-friendly
// diagnostic view (human-readable text/Markdown by default, or sanitized JSON when opts.JSON is true).
func FormatRequest(req runtime.ModelRequest, opts DebugOptions) string {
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
	if strings.TrimSpace(req.System.DynamicSuffix) != "" {
		fmt.Fprintf(&sb, "\n── SYSTEM (DynamicSuffix · %d chars) ──\n", len(req.System.DynamicSuffix))
		sb.WriteString(req.System.DynamicSuffix)
		if !strings.HasSuffix(req.System.DynamicSuffix, "\n") {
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

	return sb.String()
}

// ContextRecorder captures the most recent ModelRequest sent to the LLM so hosts
// (such as TUI /context and /context dump) can inspect or export assembled context on demand.
type ContextRecorder struct {
	mu           sync.Mutex
	hasLast      bool
	lastReq      runtime.ModelRequest
	lastStep     int
	prevHash     string
	sessionSteps map[string]int
	sessionHash  map[string]string
}

// NewContextRecorder returns an empty concurrency-safe ContextRecorder.
func NewContextRecorder() *ContextRecorder {
	return &ContextRecorder{
		sessionSteps: map[string]int{},
		sessionHash:  map[string]string{},
	}
}

// Interceptor returns a runtime.ModelInterceptor that records every outgoing ModelRequest.
func (r *ContextRecorder) Interceptor() runtime.ModelInterceptor {
	return func(next runtime.StreamFunc) runtime.StreamFunc {
		return func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
			if r != nil {
				r.record(req)
			}
			return next(ctx, req)
		}
	}
}

func (r *ContextRecorder) record(req runtime.ModelRequest) {
	hash := prefixHash(req)
	key := req.SessionID
	r.mu.Lock()
	defer r.mu.Unlock()
	step := r.sessionSteps[key] + 1
	r.sessionSteps[key] = step
	r.prevHash = r.sessionHash[key]
	r.sessionHash[key] = hash
	r.lastReq = cloneModelRequest(req)
	r.lastStep = step
	r.hasLast = true
}

// Last returns the most recently recorded ModelRequest along with its step number
// and the previous step's prefix hash for cache-stability comparison.
func (r *ContextRecorder) Last() (req runtime.ModelRequest, step int, prevHash string, ok bool) {
	if r == nil {
		return runtime.ModelRequest{}, 0, "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.hasLast {
		return runtime.ModelRequest{}, 0, "", false
	}
	return cloneModelRequest(r.lastReq), r.lastStep, r.prevHash, true
}

// Reset clears recorded history (for example when starting a new session).
func (r *ContextRecorder) Reset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hasLast = false
	r.lastReq = runtime.ModelRequest{}
	r.lastStep = 0
	r.prevHash = ""
	r.sessionSteps = map[string]int{}
	r.sessionHash = map[string]string{}
}

// DumpToWriter returns a ModelInterceptor that writes each assembled ModelRequest to w.
// Cross-step folding and prefix-hash cache tracking are enabled automatically unless opts.Full is true.
func DumpToWriter(w io.Writer, opts DebugOptions) runtime.ModelInterceptor {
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
func DumpToDir(dir string, opts DebugOptions) runtime.ModelInterceptor {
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

				callOpts := opts
				callOpts.Step = step
				callOpts.PrevPrefixHash = prev
				rendered := FormatRequest(req, callOpts)

				if err := os.MkdirAll(dir, 0o755); err == nil {
					sid := sanitizeFilenamePart(shortID(req.SessionID))
					if sid == "" {
						sid = "session"
					}
					name := fmt.Sprintf("%03d-%s-step%d%s", mySeq, sid, step, ext)
					_ = os.WriteFile(filepath.Join(dir, name), []byte(rendered), 0o600)
				}
			}
			return next(ctx, req)
		}
	}
}

func formatRequestJSON(req runtime.ModelRequest, stats RequestStats, opts DebugOptions) string {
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
			fmt.Fprintf(sb, "    [tool_result %s · %s%s · %d chars]\n",
				b.ToolResult.ToolCallID, b.ToolResult.Name, status, len(b.ToolResult.Content))
			if b.ToolResult.Content != "" {
				writeIndented(sb, b.ToolResult.Content, "    ")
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
	if b.ImagePath != "" {
		return fmt.Sprintf("image %s · %s", mime, b.ImagePath)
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

func prefixHash(req runtime.ModelRequest) string {
	h := sha256.New()
	_, _ = h.Write([]byte(req.System.StaticPrefix))
	_, _ = h.Write([]byte{0})
	for _, t := range req.Tools {
		_, _ = h.Write([]byte(t.Name))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(t.Description))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(t.InputSchema)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:8]
}

func isEphemeralReminderMessage(m runtime.Message) bool {
	if m.Role != runtime.RoleUser {
		return false
	}
	txt := strings.TrimSpace(m.Text())
	return strings.HasPrefix(txt, "<system-reminder>") && strings.HasSuffix(txt, "</system-reminder>")
}

func analyzeMessage(m runtime.Message) (chars, tokens, thoughtChars, thoughtTokens int) {
	for _, b := range m.Blocks {
		if b.Text != "" {
			chars += len(b.Text)
			tokens += estimateTextTokens(b.Text)
		}
		if b.Thought != "" {
			thoughtChars += len(b.Thought)
			thoughtTokens += estimateTextTokens(b.Thought)
		}
		if b.ToolCall != nil {
			chars += len(b.ToolCall.Name) + len(b.ToolCall.Input)
			tokens += estimateTextTokens(b.ToolCall.Name) + len(b.ToolCall.Input)/4
		}
		if b.ToolResult != nil {
			chars += len(b.ToolResult.Name)
			tokens += estimateTextTokens(b.ToolResult.Name)
			if len(b.ToolResult.Blocks) > 0 {
				for _, tb := range b.ToolResult.Blocks {
					if tb.Text != "" {
						chars += len(tb.Text)
						tokens += estimateTextTokens(tb.Text)
					}
					if tb.Type == runtime.BlockImage {
						chars += 1024
						tokens += 1000
					}
				}
			} else if b.ToolResult.Content != "" {
				chars += len(b.ToolResult.Content)
				tokens += estimateTextTokens(b.ToolResult.Content)
			}
		}
		if b.Type == runtime.BlockImage {
			chars += 1024 // rough display proxy
			tokens += 1000
		}
	}
	return chars, tokens, thoughtChars, thoughtTokens
}

// estimateTextTokens mirrors runtime's ASCII/CJK token heuristic (~4 ASCII chars/token,
// ~1.5 tokens per non-ASCII rune) so context dumps match runtime token accounting.
func estimateTextTokens(s string) int {
	if s == "" {
		return 0
	}
	ascii := 0
	nonASCII := 0
	for _, r := range s {
		if r < 128 {
			ascii++
		} else {
			nonASCII++
		}
	}
	tok := ascii/4 + (nonASCII*3+1)/2
	if tok == 0 {
		return 1
	}
	return tok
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

func cloneModelRequest(req runtime.ModelRequest) runtime.ModelRequest {
	cp := req
	if len(req.Tools) > 0 {
		cp.Tools = append([]runtime.ToolSpec(nil), req.Tools...)
	}
	if len(req.Messages) > 0 {
		cp.Messages = append([]runtime.Message(nil), req.Messages...)
	}
	return cp
}
