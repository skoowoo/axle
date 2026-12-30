package observe

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skoowoo/axle/runtime"
)

type noopStream struct{}

func (noopStream) Next() (runtime.ModelEvent, error) { return runtime.ModelEvent{}, io.EOF }
func (noopStream) Close() error                      { return nil }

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
	next := func(context.Context, runtime.ModelRequest) (runtime.ModelStream, error) {
		return noopStream{}, nil
	}
	fn := DumpToWriter(&buf, FormatOptions{})(next)

	req := sampleModelRequest()
	if _, err := fn(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := fn(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	reqChanged := req
	reqChanged.System.StaticPrefix += "\nmutated"
	if _, err := fn(context.Background(), reqChanged); err != nil {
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
	next := func(context.Context, runtime.ModelRequest) (runtime.ModelStream, error) {
		return noopStream{}, nil
	}
	fn := DumpToDir(dir, FormatOptions{})(rec.Interceptor()(next))

	req := sampleModelRequest()
	if _, err := fn(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := fn(context.Background(), req); err != nil {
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

type scriptedStream struct {
	events []runtime.ModelEvent
	idx    int
}

func (s *scriptedStream) Next() (runtime.ModelEvent, error) {
	if s.idx >= len(s.events) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.events[s.idx]
	s.idx++
	return ev, nil
}
func (s *scriptedStream) Close() error { return nil }

func TestRecorderAndDumpToDirCaptureAssistantResponse(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ctx-dumps")
	rec := NewContextRecorder()
	next := func(context.Context, runtime.ModelRequest) (runtime.ModelStream, error) {
		return &scriptedStream{
			events: []runtime.ModelEvent{
				{Type: runtime.ModelEventThoughtDelta, Delta: "Plan the final summary."},
				{Type: runtime.ModelEventTextDelta, Delta: "Here is the final assistant reply."},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 120, OutputTokens: 34}},
			},
		}, nil
	}
	fn := DumpToDir(dir, FormatOptions{})(rec.Interceptor()(next))

	stream, err := fn(context.Background(), sampleModelRequest())
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := stream.Next(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	_ = stream.Close()

	snap, ok := rec.LastSnapshot()
	if !ok || snap.Response == nil || snap.Response.Role != runtime.RoleAssistant || snap.Response.Text() != "Here is the final assistant reply." {
		t.Fatalf("unexpected LastSnapshot: ok=%v snap=%+v", ok, snap)
	}
	if snap.Response.Usage == nil || snap.Response.Usage.InputTokens != 120 || snap.Response.Usage.OutputTokens != 34 {
		t.Fatalf("expected trailing usage after Done captured, got %+v", snap.Response.Usage)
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
