package tool_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/tool"
)

func TestRecallHistorySurroundingWindow(t *testing.T) {
	ctx := context.Background()
	store := runtime.NewEphemeralSessionStore()
	sid, err := store.OpenOrCreate(ctx, "s-window", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	records := []runtime.Record{
		{ID: "m0", Seq: 1, Kind: runtime.RecordMeta, CreatedAt: now},
		{ID: "u1", Seq: 2, Kind: runtime.RecordMessage, CreatedAt: now, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Proposal: let us use Redis for sessions")}}},
		{ID: "a1", Seq: 3, Kind: runtime.RecordMessage, CreatedAt: now, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("Sure, I can draft a Redis adapter.")}}},
		{ID: "m1", Seq: 4, Kind: runtime.RecordMeta, CreatedAt: now},
		{ID: "u2", Seq: 5, Kind: runtime.RecordMessage, CreatedAt: now, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Actually cancel Redis; use local JSONL instead.")}}},
		{ID: "a2", Seq: 6, Kind: runtime.RecordMessage, CreatedAt: now, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("Understood, switching to JSONL.")}}},
	}
	for _, r := range records {
		if err := store.Append(ctx, sid, r); err != nil {
			t.Fatal(err)
		}
	}

	rt := tool.NewRecallTool(store, sid)

	// Default surrounding=1 on a1 should include u1 ([context before]) and u2 ([context after]), skipping RecordMeta.
	res, err := rt.Execute(ctx, runtime.ToolCall{
		ID:    "tc1",
		Name:  "recall_history",
		Input: json.RawMessage(`{"record_id":"a1"}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("recall default window failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "[context before]") ||
		!strings.Contains(res.Content, "Proposal: let us use Redis") ||
		!strings.Contains(res.Content, ">>> [target record]") ||
		!strings.Contains(res.Content, "[context after]") ||
		!strings.Contains(res.Content, "Actually cancel Redis; use local JSONL instead.") {
		t.Fatalf("expected surrounding proposal + rejection window, got:\n%s", res.Content)
	}

	// Explicit surrounding=0 returns only the target record.
	res0, err := rt.Execute(ctx, runtime.ToolCall{
		ID:    "tc2",
		Name:  "recall_history",
		Input: json.RawMessage(`{"record_id":"a1","surrounding":0}`),
	})
	if err != nil || res0.IsError {
		t.Fatalf("recall surrounding=0 failed: res=%+v err=%v", res0, err)
	}
	if strings.Contains(res0.Content, "[context before]") || strings.Contains(res0.Content, "Actually cancel Redis") {
		t.Fatalf("expected only target record when surrounding=0, got:\n%s", res0.Content)
	}
	if !strings.Contains(res0.Content, "Sure, I can draft a Redis adapter.") {
		t.Fatalf("expected target content, got:\n%s", res0.Content)
	}
}

func TestRecallCueReminderPrecisionAndArchiveScope(t *testing.T) {
	ctx := context.Background()
	rem := tool.NewRecallCueReminder()

	// 1. Fresh uncompacted session must stay silent.
	freshRecs := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("check cmd/gateway/retry.go")}}},
	}
	got, err := rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("update cmd/gateway/retry.go")},
		Records:   freshRecs,
	})
	if err != nil || got != "" {
		t.Fatalf("expected silent cue on uncompacted session, got %q err=%v", got, err)
	}

	// 2. Compacted session: compacted prefix has retry.go & SECRET_PORT=9876 & 数据库分片;
	// active KeepFrom tail has active_visible_file.go.
	compactedRecs := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("We fixed backoff bugs in cmd/gateway/retry.go and set SECRET_PORT=9876.")}}},
		{ID: "u2", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("另外关于数据库分片策略，我们决定先按租户路由。")}}},
		{ID: "u3", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Now editing active_visible_file.go in the live tail.")}}},
		{ID: "cp1", Seq: 4, Kind: runtime.RecordCompact, Summary: "Earlier work compacted.", KeepFrom: "u3"},
	}

	// Mentioning something ONLY in the verbatim active tail must stay silent.
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("change active_visible_file.go")},
		Records:   compactedRecs,
	})
	if err != nil || got != "" {
		t.Fatalf("expected silent cue for active-window-only term, got %q err=%v", got, err)
	}

	// Generic chatter must stay silent.
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("please check this and continue")},
		Records:   compactedRecs,
	})
	if err != nil || got != "" {
		t.Fatalf("expected silent cue for generic prompt, got %q err=%v", got, err)
	}

	// Mentioning compacted file path must surface exact record_id=u1 cue.
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("revisit cmd/gateway/retry.go backoff")},
		Records:   compactedRecs,
	})
	if err != nil || !strings.Contains(got, "record_id=u1") || !strings.Contains(got, "cmd/gateway/retry.go") {
		t.Fatalf("expected compacted path cue for u1, got %q err=%v", got, err)
	}

	// Mentioning compacted CJK topic must surface record_id=u2 cue.
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("回头再确认一下数据库分片的方案")},
		Records:   compactedRecs,
	})
	if err != nil || !strings.Contains(got, "record_id=u2") || !strings.Contains(got, "数据库分片") {
		t.Fatalf("expected compacted CJK cue for u2, got %q err=%v", got, err)
	}

	// Compacted tool outputs with BlobRef must match inline previews without reading disk blobs.
	blobRecs := []runtime.Record{
		{
			ID:   "t-blob",
			Seq:  1,
			Kind: runtime.RecordMessage,
			Message: &runtime.Message{
				Role: runtime.RoleTool,
				Blocks: []runtime.ContentBlock{{
					Type: runtime.BlockToolResult,
					ToolResult: &runtime.ToolResult{
						ToolCallID: "c1",
						Name:       "bash",
						Content:    "build failed in cmd/worker/scheduler.go: missing lock",
						BlobRef:    "deadbeef-nonexistent-disk-blob",
					},
				}},
			},
		},
		{ID: "cp1", Seq: 2, Kind: runtime.RecordCompact, Summary: "Compacted."},
	}
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("check cmd/worker/scheduler.go")},
		Records:   blobRecs,
	})
	if err != nil || !strings.Contains(got, "record_id=t-blob") {
		t.Fatalf("expected inline preview match without blob IO, got %q err=%v", got, err)
	}
}

func TestRecallHistoryRecordWideByteCapAcrossMultipleBlocks(t *testing.T) {
	ctx := context.Background()
	store := runtime.NewEphemeralSessionStore()
	sid, err := store.OpenOrCreate(ctx, "s-cap", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	chunk := strings.Repeat("A", 10*1024)
	rec := runtime.Record{
		ID:        "t-multi",
		Seq:       1,
		Kind:      runtime.RecordMessage,
		CreatedAt: time.Now(),
		Message: &runtime.Message{
			Role: runtime.RoleTool,
			Blocks: []runtime.ContentBlock{
				{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "c1", Name: "read", Content: chunk}},
				{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "c2", Name: "read", Content: chunk}},
				{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "c3", Name: "read", Content: chunk}},
				{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "c4", Name: "read", Content: chunk}},
			},
		},
	}
	if err := store.Append(ctx, sid, rec); err != nil {
		t.Fatal(err)
	}
	rt := tool.NewRecallTool(store, sid)
	res, err := rt.Execute(ctx, runtime.ToolCall{
		ID:    "rc-cap",
		Name:  "recall_history",
		Input: json.RawMessage(`{"record_id":"t-multi","surrounding":0}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("recall multi-block failed: res=%+v err=%v", res, err)
	}
	// Total payload must stay bounded around 24 KiB (plus small header/truncation line), never 40 KiB.
	if len(res.Content) > 25*1024 {
		t.Fatalf("expected record-wide ~24 KiB cap across multiple blocks, got %d bytes", len(res.Content))
	}
	if !strings.Contains(res.Content, "bytes truncated") {
		t.Fatalf("expected truncation marker on oversized multi-block record")
	}
}

func TestRecallCueReminderMixedCJKCamelCaseAndWordBoundaries(t *testing.T) {
	ctx := context.Background()
	rem := tool.NewRecallCueReminder()

	records := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("We chose PostgreSQL with read replicas for billing.")}}},
		{ID: "u2", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("关于数据库分片策略，我们决定先按租户路由。")}}},
		{ID: "u3", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Fixed nil panic in runtime/compact.go CompactState handling.")}}},
		{ID: "u4", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("import fmt; report export support status code 200")}}},
		{ID: "cp1", Seq: 5, Kind: runtime.RecordCompact, Summary: "Earlier turns compacted."},
	}

	// 1. Mixed CJK+ASCII without spaces must still extract paths & camelCase identifiers cleanly.
	got, err := rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s-mix",
		Input:     []runtime.ContentBlock{runtime.TextBlock("看一下runtime/compact.go的报错")},
		Records:   records,
	})
	if err != nil || !strings.Contains(got, "record_id=u3") {
		t.Fatalf("expected mixed CJK+path without spaces to cue u3, got %q err=%v", got, err)
	}

	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s-mix",
		Input:     []runtime.ContentBlock{runtime.TextBlock("修改CompactState逻辑")},
		Records:   records,
	})
	if err != nil || !strings.Contains(got, "record_id=u3") {
		t.Fatalf("expected mixed CJK+camelCase without spaces to cue u3, got %q err=%v", got, err)
	}

	// 2. CJK 2-gram matching must hit partial/rephrased Chinese phrases (e.g. "数据库分片策略怎么改").
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s-mix",
		Input:     []runtime.ContentBlock{runtime.TextBlock("之前说的数据库分片策略怎么改")},
		Records:   records,
	})
	if err != nil || !strings.Contains(got, "record_id=u2") {
		t.Fatalf("expected CJK 2-gram to match rephrased phrase on u2, got %q err=%v", got, err)
	}

	// 3. CamelCase sub-token matching: "SQL" matches "PostgreSQL".
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s-mix",
		Input:     []runtime.ContentBlock{runtime.TextBlock("check SQL billing setup")},
		Records:   records,
	})
	if err != nil || !strings.Contains(got, "record_id=u1") {
		t.Fatalf("expected SQL to match PostgreSQL via camelCase sub-token on u1, got %q err=%v", got, err)
	}

	// 4. ASCII word boundaries: "port" must NOT false-match "import"/"report"/"export"/"support".
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s-mix",
		Input:     []runtime.ContentBlock{runtime.TextBlock("check port 200")},
		Records:   records,
	})
	if err != nil || got != "" {
		t.Fatalf("expected zero false positive for 'port 200' against import/report/200, got %q err=%v", got, err)
	}

	// 5. Japanese (Katakana + Kanji + Hiragana) and Korean (Hangul) recall cues & stopword suppression.
	panCJKRecords := []runtime.Record{
		{ID: "jp1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("データベースのキャッシュ戦略とエラーハンドリングを見直した。")}}},
		{ID: "kr1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("데이터베이스 샤딩 전략을 테넌트 기준으로 결정했다.")}}},
		{ID: "cp1", Seq: 3, Kind: runtime.RecordCompact, Summary: "Archived."},
	}

	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s-cjk",
		Input:     []runtime.ContentBlock{runtime.TextBlock("キャッシュ設定はどうなった？")},
		Records:   panCJKRecords,
	})
	if err != nil || !strings.Contains(got, "record_id=jp1") {
		t.Fatalf("expected Japanese Katakana cue for jp1, got %q err=%v", got, err)
	}

	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s-cjk",
		Input:     []runtime.ContentBlock{runtime.TextBlock("샤딩 전략 어떻게 바꿀까?")},
		Records:   panCJKRecords,
	})
	if err != nil || !strings.Contains(got, "record_id=kr1") {
		t.Fatalf("expected Korean Hangul cue for kr1, got %q err=%v", got, err)
	}

	for _, casual := range []string{"これを確認してください", "이것을 다시 확인해 주세요"} {
		got, err = rem.Remind(ctx, runtime.ReminderState{
			SessionID: "s-cjk",
			Input:     []runtime.ContentBlock{runtime.TextBlock(casual)},
			Records:   panCJKRecords,
		})
		if err != nil || got != "" {
			t.Fatalf("expected zero false positive for casual CJK prompt %q, got %q err=%v", casual, got, err)
		}
	}
}

type prefixOnlyBlobStore struct {
	runtime.SessionStore
	prefixCalls int
	fullCalls   int
	payload     []byte
}

func (s *prefixOnlyBlobStore) ReadBlob(ref string) ([]byte, error) {
	s.fullCalls++
	return s.payload, nil
}

func (s *prefixOnlyBlobStore) ReadBlobPrefix(ref string, maxBytes int) ([]byte, error) {
	s.prefixCalls++
	if maxBytes < len(s.payload) {
		return s.payload[:maxBytes], nil
	}
	return s.payload, nil
}

func TestRecallToolUsesBlobPrefixReaderWithoutFullRead(t *testing.T) {
	ctx := context.Background()
	mem := runtime.NewEphemeralSessionStore()
	sid, err := mem.OpenOrCreate(ctx, "s-prefix", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	bigBlob := []byte("NEEDLE_IN_PREFIX\n" + strings.Repeat("Z", 128*1024))
	if err := mem.Append(ctx, sid, runtime.Record{
		ID:        "t-big",
		Seq:       1,
		Kind:      runtime.RecordMessage,
		CreatedAt: time.Now(),
		Message: &runtime.Message{
			Role: runtime.RoleTool,
			Blocks: []runtime.ContentBlock{{
				Type: runtime.BlockToolResult,
				ToolResult: &runtime.ToolResult{
					ToolCallID: "c1",
					Name:       "bash",
					Content:    "short preview",
					BlobRef:    "blob-123",
				},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	wrapped := &prefixOnlyBlobStore{SessionStore: mem, payload: bigBlob}
	rt := tool.NewRecallTool(wrapped, sid)

	// 1. Search path must call ReadBlobPrefix, never ReadBlob.
	resSearch, err := rt.Execute(ctx, runtime.ToolCall{
		ID:    "rc-s",
		Name:  "recall_history",
		Input: json.RawMessage(`{"query":"NEEDLE_IN_PREFIX"}`),
	})
	if err != nil || resSearch.IsError || !strings.Contains(resSearch.Content, "t-big") {
		t.Fatalf("search failed: res=%+v err=%v", resSearch, err)
	}

	// 2. Record read path must also call ReadBlobPrefix, never ReadBlob.
	resRead, err := rt.Execute(ctx, runtime.ToolCall{
		ID:    "rc-r",
		Name:  "recall_history",
		Input: json.RawMessage(`{"record_id":"t-big","surrounding":0}`),
	})
	if err != nil || resRead.IsError || !strings.Contains(resRead.Content, "NEEDLE_IN_PREFIX") {
		t.Fatalf("record read failed: res=%+v err=%v", resRead, err)
	}
	if wrapped.prefixCalls != 2 || wrapped.fullCalls != 0 {
		t.Fatalf("expected 2 ReadBlobPrefix calls and 0 full ReadBlob calls, got prefix=%d full=%d", wrapped.prefixCalls, wrapped.fullCalls)
	}
}

type countingCompactedStore struct {
	*session.JSONLStore
	loadCalls int
}

func (s *countingCompactedStore) Load(ctx context.Context, sessionID string) ([]runtime.Record, error) {
	s.loadCalls++
	return s.JSONLStore.Load(ctx, sessionID)
}

func TestRecallToolSourceAvoidsPerStepDiskLoads(t *testing.T) {
	ctx := context.Background()
	rawStore, err := session.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sid, err := rawStore.OpenOrCreate(ctx, "s-cache", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if err := rawStore.Append(ctx, sid, runtime.Record{
		ID:      "u1",
		Kind:    runtime.RecordMessage,
		Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("hello")}},
	}); err != nil {
		t.Fatal(err)
	}

	store := &countingCompactedStore{JSONLStore: rawStore}
	src := tool.NewRecallToolSource(store)

	// Uncompacted session: HasCompactedHistory caches false without calling Load.
	tools, err := src.Tools(ctx, runtime.ToolSourceState{Step: 1, SessionID: sid})
	if err != nil || len(tools) != 0 {
		t.Fatalf("expected no recall tool before compaction, got %v err=%v", tools, err)
	}
	tools, err = src.Tools(ctx, runtime.ToolSourceState{Step: 2, SessionID: sid})
	if err != nil || len(tools) != 0 {
		t.Fatalf("expected no recall tool on step 2, got %v err=%v", tools, err)
	}

	// Appending a compaction checkpoint flips the cached state without calling Load.
	if err := rawStore.Append(ctx, sid, runtime.Record{
		ID:      "cp1",
		Kind:    runtime.RecordCompact,
		Summary: "Compacted summary.",
	}); err != nil {
		t.Fatal(err)
	}
	tools, err = src.Tools(ctx, runtime.ToolSourceState{Step: 3, SessionID: sid})
	if err != nil || len(tools) != 1 || tools[0].Spec().Name != "recall_history" {
		t.Fatalf("expected recall_history after compaction, got %v err=%v", tools, err)
	}
	if store.loadCalls != 0 {
		t.Fatalf("expected 0 Load calls via HasCompactedHistory fast path, got %d", store.loadCalls)
	}
}

func TestRecallHistorySearchesAndHydratesRotatedArchives(t *testing.T) {
	ctx := context.Background()
	store, err := session.NewJSONLStore(t.TempDir(), session.WithRotation(session.RotationConfig{
		KeepCheckpoints: 1,
		RotateIdleGap:   -1,
		MaxActiveBytes:  -1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	sid, err := store.OpenOrCreate(ctx, "rot-recall", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}

	archiveBlob := "ARCHIVED_REDIS_INCIDENT_8841\n" + strings.Repeat("log-line\n", 3000)
	_ = store.Append(ctx, sid, runtime.Record{
		ID:      "u1",
		Kind:    runtime.RecordMessage,
		Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Investigate redis-primary outage")}},
	})
	_ = store.Append(ctx, sid, runtime.Record{
		ID:   "t1",
		Kind: runtime.RecordMessage,
		Message: &runtime.Message{
			Role: runtime.RoleTool,
			Blocks: []runtime.ContentBlock{{
				Type:       runtime.BlockToolResult,
				ToolResult: &runtime.ToolResult{ToolCallID: "c1", Name: "bash", Content: archiveBlob},
			}},
		},
	})
	_ = store.Append(ctx, sid, runtime.Record{
		ID:      "u2",
		Kind:    runtime.RecordMessage,
		Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Check nginx status now")}},
	})
	// Compact #1 stays in the active log (KeepCheckpoints=1).
	_ = store.Append(ctx, sid, runtime.Record{
		ID:       "cp1",
		Kind:     runtime.RecordCompact,
		Summary:  "Earlier redis-primary issue was logged; now checking nginx.",
		KeepFrom: "u2",
	})
	// Compact #2 rotates the first compacted span (u1, t1, u2, cp1) into archive/000001.jsonl while keeping
	// u3 (WARM_KAFKA_TOKEN_9921) in the active file before KeepFrom=u4.
	_ = store.Append(ctx, sid, runtime.Record{
		ID:      "u3",
		Kind:    runtime.RecordMessage,
		Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Inspect WARM_KAFKA_TOKEN_9921 consumer lag")}},
	})
	_ = store.Append(ctx, sid, runtime.Record{
		ID:      "u4",
		Kind:    runtime.RecordMessage,
		Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Verify prometheus alerts")}},
	})
	_ = store.Append(ctx, sid, runtime.Record{
		ID:       "cp2",
		Kind:     runtime.RecordCompact,
		Summary:  "Checked kafka lag; now verifying prometheus.",
		KeepFrom: "u4",
	})

	active, err := store.Load(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	// Active log holds [Meta, u3 (retained compacted turn), u4 (live tail), cp2].
	if len(active) != 4 {
		t.Fatalf("expected rotated active log with 4 records, got %d", len(active))
	}

	// RecallToolSource still exposes recall_history on the rotated session.
	tools, err := tool.NewRecallToolSource(store).Tools(ctx, runtime.ToolSourceState{Step: 1, SessionID: sid})
	if err != nil || len(tools) != 1 || tools[0].Spec().Name != "recall_history" {
		t.Fatalf("expected recall_history on rotated session, got %v err=%v", tools, err)
	}
	recall := tools[0]

	// Query search must find the rotated tool blob across retained archive files.
	searchRes, err := recall.Execute(ctx, runtime.ToolCall{
		ID:    "rc-1",
		Name:  "recall_history",
		Input: []byte(`{"query":"ARCHIVED_REDIS_INCIDENT_8841"}`),
	})
	if err != nil || searchRes.IsError || !strings.Contains(searchRes.Content, "record_id=t1") {
		t.Fatalf("expected archive search match for t1, got res=%+v err=%v", searchRes, err)
	}

	// Contextual read by record_id must hydrate the archive blob and include neighboring archive context.
	readRes, err := recall.Execute(ctx, runtime.ToolCall{
		ID:    "rc-2",
		Name:  "recall_history",
		Input: []byte(`{"record_id":"t1","surrounding":1}`),
	})
	if err != nil || readRes.IsError || !strings.Contains(readRes.Content, "ARCHIVED_REDIS_INCIDENT_8841") || !strings.Contains(readRes.Content, "redis-primary outage") {
		t.Fatalf("expected hydrated archive record with surrounding context, got res=%+v err=%v", readRes, err)
	}

	// RecallCueReminder stays alive for the recently compacted turn (u3) still in the active log...
	warmCue, err := tool.NewRecallCueReminder().Remind(ctx, runtime.ReminderState{
		SessionID: sid,
		Records:   active,
		Input:     []runtime.ContentBlock{runtime.TextBlock("Re-check WARM_KAFKA_TOKEN_9921")},
	})
	if err != nil || !strings.Contains(warmCue, "record_id=u3") {
		t.Fatalf("expected RecallCueReminder to match retained compacted record u3, got cue=%q err=%v", warmCue, err)
	}
	// ...while staying bounded to active-log records and never reading archive files from disk.
	archiveCue, err := tool.NewRecallCueReminder().Remind(ctx, runtime.ReminderState{
		SessionID: sid,
		Records:   active,
		Input:     []runtime.ContentBlock{runtime.TextBlock("Check ARCHIVED_REDIS_INCIDENT_8841 again")},
	})
	if err != nil || archiveCue != "" {
		t.Fatalf("expected RecallCueReminder to stay bounded to active-log records, got cue=%q err=%v", archiveCue, err)
	}
}

type countingBlobStore struct {
	*session.JSONLStore
	prefixCalls int
}

func (s *countingBlobStore) ReadBlobPrefix(ref string, maxBytes int) ([]byte, error) {
	s.prefixCalls++
	return s.JSONLStore.ReadBlobPrefix(ref, maxBytes)
}

func TestRecallTimelineBoundsCheckpointPreviewBlobBudgetAndStoreOverride(t *testing.T) {
	ctx := context.Background()

	// 1. Timeline overview caps at 60 latest entries and skips Markdown heading lines on checkpoints.
	mem := runtime.NewEphemeralSessionStore()
	sid, _ := mem.OpenOrCreate(ctx, "long-timeline", runtime.SessionMeta{})
	for i := 1; i <= 75; i++ {
		_ = mem.Append(ctx, sid, runtime.Record{
			ID:      fmt.Sprintf("u%02d", i),
			Kind:    runtime.RecordMessage,
			Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(fmt.Sprintf("Turn number %02d", i))}},
		})
	}
	_ = mem.Append(ctx, sid, runtime.Record{
		ID:       "cp-heading",
		Kind:     runtime.RecordCompact,
		Summary:  "## User Preferences & Standing Constraints\n- Always verify backups before migration.\n",
		KeepFrom: "u75",
	})
	rt := tool.NewRecallTool(mem, sid)
	tl, err := rt.Execute(ctx, runtime.ToolCall{ID: "tl1", Name: "recall_history", Input: []byte(`{}`)})
	if err != nil || tl.IsError {
		t.Fatalf("timeline failed: res=%+v err=%v", tl, err)
	}
	if !strings.Contains(tl.Content, "showing latest 60 of 76") {
		t.Fatalf("expected bounded timeline header (60 of 76), got:\n%s", tl.Content)
	}
	if strings.Contains(tl.Content, "Turn number 01") || !strings.Contains(tl.Content, "Turn number 75") {
		t.Fatalf("expected timeline to keep latest turns and drop oldest beyond cap:\n%s", tl.Content)
	}
	if !strings.Contains(tl.Content, "Always verify backups before migration.") || strings.Contains(tl.Content, "## User Preferences") {
		t.Fatalf("expected checkpoint preview to skip Markdown heading line, got:\n%s", tl.Content)
	}

	// 2. Search respects total blob read budget (<= 2 MiB) across many externalized blobs
	// while still matching inline previews beyond the budget.
	rawStore, err := session.NewJSONLStore(t.TempDir(), session.WithoutRotation())
	if err != nil {
		t.Fatal(err)
	}
	bsid, _ := rawStore.OpenOrCreate(ctx, "blob-budget", runtime.SessionMeta{})
	// Record 1 (oldest): needle is in the inline head preview so it must STILL be found even after budget expires.
	_ = rawStore.Append(ctx, bsid, runtime.Record{
		ID:   "oldest-inline-match",
		Kind: runtime.RecordMessage,
		Message: &runtime.Message{
			Role: runtime.RoleTool,
			Blocks: []runtime.ContentBlock{{
				Type:       runtime.BlockToolResult,
				ToolResult: &runtime.ToolResult{ToolCallID: "c0", Name: "bash", Content: "OLDEST_INLINE_NEEDLE_777\n" + strings.Repeat("Z", 70*1024)},
			}},
		},
	})
	// 40 newer 70 KiB blobs (40 * 64 KiB = 2.5 MiB > 2 MiB budget) with no match.
	for i := 1; i <= 40; i++ {
		payload := fmt.Sprintf("BLOB_%02d_", i) + strings.Repeat("X", 70*1024)
		_ = rawStore.Append(ctx, bsid, runtime.Record{
			ID:   fmt.Sprintf("b%02d", i),
			Kind: runtime.RecordMessage,
			Message: &runtime.Message{
				Role: runtime.RoleTool,
				Blocks: []runtime.ContentBlock{{
					Type:       runtime.BlockToolResult,
					ToolResult: &runtime.ToolResult{ToolCallID: fmt.Sprintf("c%d", i), Name: "bash", Content: payload},
				}},
			},
		})
	}
	wrapped := &countingBlobStore{JSONLStore: rawStore}
	bt := tool.NewRecallTool(wrapped, bsid)
	searchRes, err := bt.Execute(ctx, runtime.ToolCall{ID: "s1", Name: "recall_history", Input: []byte(`{"query":"OLDEST_INLINE_NEEDLE_777"}`)})
	if err != nil || searchRes.IsError || !strings.Contains(searchRes.Content, "record_id=oldest-inline-match") {
		t.Fatalf("expected inline match beyond blob budget, got res=%+v err=%v", searchRes, err)
	}
	// 2 MiB / 64 KiB = 32 blobs max read from disk (out of 41 total blobs).
	if wrapped.prefixCalls > 33 {
		t.Fatalf("expected total blob reads bounded by 2 MiB budget (<=33), got %d", wrapped.prefixCalls)
	}

	// 3. NewRecallToolSource honors ToolSourceState.Store (isolates NoPersist ephemeral runs).
	src := tool.NewRecallToolSource(mem) // mem has compacted sid "long-timeline"
	ephemeral := runtime.NewEphemeralSessionStore()
	tools, err := src.Tools(ctx, runtime.ToolSourceState{Step: 1, SessionID: sid, Store: ephemeral})
	if err != nil || len(tools) != 0 {
		t.Fatalf("expected NoPersist ephemeral store override to hide persistent recall_history, got %v err=%v", tools, err)
	}
}
