package prompt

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
				Role: runtime.RoleUser,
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

	out := FormatRequest(req, DebugOptions{Step: 1, IncludeToolSchemas: true})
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
	// Raw base64 payload must never leak into debug output.
	if strings.Contains(out, strings.Repeat("A", 64)) {
		t.Fatalf("raw base64 image data leaked into formatted output")
	}

	// JSON output sanitizes images and includes stats.
	jout := FormatRequest(req, DebugOptions{Step: 1, JSON: true})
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
	fn := DumpToWriter(&buf, DebugOptions{})(next)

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
	fn := DumpToDir(dir, DebugOptions{})(rec.Interceptor()(next))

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

	out := FormatRequest(req, DebugOptions{Step: 2})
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
