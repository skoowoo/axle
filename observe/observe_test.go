package observe

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skoowoo/axle/runtime"
)

func noopModel() runtime.Model {
	return runtime.ModelFunc(func(context.Context, runtime.ModelRequest) (runtime.ModelResponse, error) {
		return runtime.ModelResponse{}, nil
	})
}

func sampleModelRequest() runtime.ModelRequest {
	return runtime.ModelRequest{
		SessionID: "sess-1234567890",
		Model:     "deepseek/deepseek-flash",
		Reasoning: runtime.ReasoningHigh,
		System: runtime.SystemPrompt{
			StaticPrefix: "You are a helpful assistant.",
		},
		Tools: []runtime.ToolSpec{
			{
				Name:        "read",
				Description: "Read a file from disk.\nSecond line ignored in summary.",
				ReadOnly:    true,
				InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
			},
		},
		Messages: []runtime.Message{
			{
				Role: runtime.RoleUser,
				Blocks: []runtime.ContentBlock{
					runtime.TextBlock("Inspect this screenshot"),
					runtime.ImageBase64Block("image/png", strings.Repeat("A", 4000)),
				},
			},
			{
				Role:      runtime.RoleUser,
				Ephemeral: true,
				Blocks: []runtime.ContentBlock{
					runtime.TextBlock("<system-reminder>\nFocus on layout bugs.\n</system-reminder>"),
				},
			},
		},
	}
}

func TestAnalyzeAndFormatRequest(t *testing.T) {
	req := sampleModelRequest()
	st := AnalyzeRequest(req)
	if len(st.PrefixHash) != 8 {
		t.Fatalf("expected 8-char PrefixHash, got %q", st.PrefixHash)
	}
	if !st.HasReminder || st.ReminderChars == 0 || st.SystemTokens == 0 || st.ToolTokens == 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}

	out := FormatRequest(req, FormatOptions{Step: 1, IncludeToolSchemas: true})
	for _, want := range []string{
		"AXLE CONTEXT · session=sess-123 · step=1 · deepseek/deepseek-flash · reasoning=high",
		"prefix_hash=" + st.PrefixHash + " (initial)",
		"You are a helpful assistant.",
		"- read [readonly] — Read a file from disk.",
		`schema: {"properties":{"path":{"type":"string"}},"type":"object"}`,
		"[image image/png · ~2.9 KiB]",
		"user (ephemeral <system-reminder>)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("formatted output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, strings.Repeat("A", 64)) {
		t.Fatalf("raw base64 image data leaked into formatted output")
	}

	jout := FormatRequest(req, FormatOptions{Step: 1, JSON: true})
	if strings.Contains(jout, strings.Repeat("A", 64)) {
		t.Fatalf("raw base64 image data leaked into JSON output")
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(jout), &decoded); err != nil {
		t.Fatalf("FormatRequest JSON invalid: %v\n%s", err, jout)
	}
}

func TestDumpToWriterFoldsUnchangedPrefixAndFlagsDrift(t *testing.T) {
	var buf bytes.Buffer
	m := DumpToWriter(&buf, FormatOptions{})(noopModel())

	req := sampleModelRequest()
	if _, err := m.Generate(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Generate(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	reqChanged := req
	reqChanged.System.StaticPrefix += "\nmutated"
	if _, err := m.Generate(context.Background(), reqChanged); err != nil {
		t.Fatal(err)
	}

	got := buf.String()
	if !strings.Contains(got, "unchanged — cache-hot") || !strings.Contains(got, "(unchanged from previous step") {
		t.Fatalf("expected step 2 to fold unchanged prefix:\n%s", got)
	}
	if !strings.Contains(got, "CHANGED from") {
		t.Fatalf("expected step 3 to flag prefix cache drift:\n%s", got)
	}
}

func TestDumpToDirAndContextRecorder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ctx-dumps")
	rec := NewContextRecorder()
	m := DumpToDir(dir, FormatOptions{})(rec.Middleware()(noopModel()))

	req := sampleModelRequest()
	if _, err := m.Generate(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Generate(context.Background(), req); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 dump files, got %d", len(entries))
	}
	info, err := os.Stat(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on dump file, got %04o", info.Mode().Perm())
	}

	gotReq, step, prevHash, ok := rec.Last()
	if !ok || step != 2 || prevHash == "" || gotReq.Model != req.Model {
		t.Fatalf("unexpected ContextRecorder.Last: ok=%v step=%d prevHash=%q model=%q", ok, step, prevHash, gotReq.Model)
	}
	rec.Reset()
	if _, _, _, ok := rec.Last(); ok {
		t.Fatal("expected ContextRecorder.Reset to clear state")
	}
}

func TestRecorderAndDumpToDirCaptureAssistantResponse(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ctx-dumps")
	rec := NewContextRecorder()
	usage := runtime.Usage{InputTokens: 120, OutputTokens: 34}
	base := runtime.ModelFunc(func(context.Context, runtime.ModelRequest) (runtime.ModelResponse, error) {
		return runtime.ModelResponse{
			Message: runtime.Message{
				Role: runtime.RoleAssistant,
				Blocks: []runtime.ContentBlock{
					runtime.ThoughtBlock("Plan the final summary."),
					runtime.TextBlock("Here is the final assistant reply."),
				},
				Usage: &usage,
			},
			Usage:      usage,
			StopReason: runtime.StopEndTurn,
		}, nil
	})
	m := DumpToDir(dir, FormatOptions{})(rec.Middleware()(base))

	if _, err := m.Generate(context.Background(), sampleModelRequest()); err != nil {
		t.Fatal(err)
	}

	snap, ok := rec.LastSnapshot()
	if !ok || snap.Response == nil || snap.Response.Role != runtime.RoleAssistant || snap.Response.Text() != "Here is the final assistant reply." {
		t.Fatalf("unexpected LastSnapshot: ok=%v snap=%+v", ok, snap)
	}
	if snap.Response.Usage == nil || snap.Response.Usage.InputTokens != 120 || snap.Response.Usage.OutputTokens != 34 {
		t.Fatalf("expected usage captured, got %+v", snap.Response.Usage)
	}

	md := FormatRequest(snap.Request, FormatOptions{Step: snap.Step, PrevPrefixHash: snap.PrevPrefixHash, Full: true, Response: snap.Response})
	for _, want := range []string{"── RESPONSE (assistant) ──", "Plan the final summary.", "Here is the final assistant reply."} {
		if !strings.Contains(md, want) {
			t.Fatalf("FormatRequest markdown missing %q:\n%s", want, md)
		}
	}

	js := FormatRequest(snap.Request, FormatOptions{Step: snap.Step, JSON: true, Response: snap.Response})
	if !strings.Contains(js, `"response"`) || !strings.Contains(js, "Here is the final assistant reply.") {
		t.Fatalf("FormatRequest JSON missing response:\n%s", js)
	}

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 dump file, got entries=%v err=%v", entries, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "── RESPONSE (assistant) ──") || !strings.Contains(string(raw), "Here is the final assistant reply.") {
		t.Fatalf("DumpToDir file missing captured assistant response:\n%s", string(raw))
	}
}

func TestAnalyzeAndFormatRequestSeparatesThoughtTokens(t *testing.T) {
	req := sampleModelRequest()
	req.Messages = []runtime.Message{
		{
			Role:   runtime.RoleUser,
			Blocks: []runtime.ContentBlock{runtime.TextBlock("检查代码")},
		},
		{
			Role: runtime.RoleAssistant,
			Blocks: []runtime.ContentBlock{
				runtime.ThoughtBlock(strings.Repeat("internal chain of thought ", 40)),
				runtime.TextBlock("我先检查仓库状态。"),
			},
		},
	}

	st := AnalyzeRequest(req)
	if st.ThoughtChars == 0 || st.ThoughtTokens == 0 {
		t.Fatalf("expected non-zero ThoughtChars/ThoughtTokens, got %+v", st)
	}
	if st.TotalTokens != st.SystemTokens+st.ToolTokens+st.HistoryTokens+st.ReminderTokens {
		t.Fatalf("expected TotalTokens to exclude stored ThoughtTokens: %+v", st)
	}

	out := FormatRequest(req, FormatOptions{Step: 2})
	for _, want := range []string{
		"· thought≈",
		"    [thought · ",
		"    │ internal chain of thought",
		"\n    我先检查仓库状态。\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("formatted output missing %q:\n%s", want, out)
		}
	}
}

func TestContextRecorderDeepCopiesToolCallInputAndUsage(t *testing.T) {
	rec := NewContextRecorder()
	inputBuf := json.RawMessage(`{"path":"a.go"}`)
	usage := &runtime.Usage{InputTokens: 100, OutputTokens: 20}
	req := runtime.ModelRequest{
		SessionID: "deep-copy",
		Model:     "test/m",
		Meta:      map[string]any{"k": "v1"},
		Messages: []runtime.Message{{
			Role:  runtime.RoleAssistant,
			Usage: usage,
			Meta:  map[string]any{"mk": "mv1"},
			Blocks: []runtime.ContentBlock{
				{
					Type: runtime.BlockToolCall,
					ToolCall: &runtime.ToolCall{
						ID:    "tc1",
						Name:  "read",
						Input: inputBuf,
						Meta:  map[string]any{"tk": "tv1"},
					},
				},
				{
					Type: runtime.BlockToolResult,
					ToolResult: &runtime.ToolResult{
						ToolCallID: "tc1",
						Content:    "orig",
						Usage:      &runtime.Usage{InputTokens: 5},
					},
				},
			},
		}},
	}
	gen := rec.record(req)
	respMsg := runtime.Message{
		Role:  runtime.RoleAssistant,
		Usage: &runtime.Usage{InputTokens: 50, OutputTokens: 10},
		Blocks: []runtime.ContentBlock{
			{Type: runtime.BlockToolCall, ToolCall: &runtime.ToolCall{ID: "tc2", Name: "write", Input: json.RawMessage(`{"a":1}`)}},
		},
	}
	rec.setResponse(gen, &respMsg)

	// Mutate originals after recording.
	inputBuf[2] = 'X'
	usage.InputTokens = 999
	req.Meta["k"] = "mutated"
	req.Messages[0].Blocks[1].ToolResult.Content = "mutated"
	respMsg.Usage.OutputTokens = 888
	respMsg.Blocks[0].ToolCall.Input[2] = 'Z'

	snap, ok := rec.LastSnapshot()
	if !ok {
		t.Fatal("expected snapshot")
	}
	if string(snap.Request.Messages[0].Blocks[0].ToolCall.Input) != `{"path":"a.go"}` {
		t.Fatalf("ToolCall.Input aliased original slice: %s", snap.Request.Messages[0].Blocks[0].ToolCall.Input)
	}
	if snap.Request.Messages[0].Usage.InputTokens != 100 {
		t.Fatalf("Message.Usage aliased original pointer: %+v", snap.Request.Messages[0].Usage)
	}
	if snap.Request.Meta["k"] != "v1" || snap.Request.Messages[0].Blocks[1].ToolResult.Content != "orig" {
		t.Fatalf("Request Meta or ToolResult aliased original: meta=%v tr=%+v", snap.Request.Meta, snap.Request.Messages[0].Blocks[1].ToolResult)
	}
	if snap.Response.Usage.OutputTokens != 10 || string(snap.Response.Blocks[0].ToolCall.Input) != `{"a":1}` {
		t.Fatalf("Response aliased original: usage=%+v input=%s", snap.Response.Usage, snap.Response.Blocks[0].ToolCall.Input)
	}
}
