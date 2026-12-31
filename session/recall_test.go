package session_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/session/store"
)

func TestRecallHistorySurroundingWindow(t *testing.T) {
	ctx := context.Background()
	store := runtime.NewEphemeralStore()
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

	rt := session.NewRecallTool(store, sid)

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

func TestRecallHistoryRecordWideByteCapAcrossMultipleBlocks(t *testing.T) {
	ctx := context.Background()
	store := runtime.NewEphemeralStore()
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
	rt := session.NewRecallTool(store, sid)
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

type boundedBlobStore struct {
	runtime.SessionStore
	boundedCalls int
	fullCalls    int
	payload      []byte
}

func (s *boundedBlobStore) ReadBlob(_ string, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		s.fullCalls++
		return s.payload, nil
	}
	s.boundedCalls++
	if maxBytes < len(s.payload) {
		return s.payload[:maxBytes], nil
	}
	return s.payload, nil
}

func TestRecallToolUsesBoundedBlobReaderWithoutFullRead(t *testing.T) {
	ctx := context.Background()
	mem := runtime.NewEphemeralStore()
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

	wrapped := &boundedBlobStore{SessionStore: mem, payload: bigBlob}
	rt := session.NewRecallTool(wrapped, sid)

	// 1. Search path must pass a positive maxBytes bound, never an unbounded full read.
	resSearch, err := rt.Execute(ctx, runtime.ToolCall{
		ID:    "rc-s",
		Name:  "recall_history",
		Input: json.RawMessage(`{"query":"NEEDLE_IN_PREFIX"}`),
	})
	if err != nil || resSearch.IsError || !strings.Contains(resSearch.Content, "t-big") {
		t.Fatalf("search failed: res=%+v err=%v", resSearch, err)
	}

	// 2. Record read path must also pass a positive maxBytes bound.
	resRead, err := rt.Execute(ctx, runtime.ToolCall{
		ID:    "rc-r",
		Name:  "recall_history",
		Input: json.RawMessage(`{"record_id":"t-big","surrounding":0}`),
	})
	if err != nil || resRead.IsError || !strings.Contains(resRead.Content, "NEEDLE_IN_PREFIX") {
		t.Fatalf("record read failed: res=%+v err=%v", resRead, err)
	}
	if wrapped.boundedCalls != 2 || wrapped.fullCalls != 0 {
		t.Fatalf("expected 2 bounded ReadBlob calls and 0 full ReadBlob calls, got bounded=%d full=%d", wrapped.boundedCalls, wrapped.fullCalls)
	}
}

type countingCompactedStore struct {
	*store.JSONLStore
	loadCalls int
}

func (s *countingCompactedStore) Load(ctx context.Context, sessionID string) ([]runtime.Record, error) {
	s.loadCalls++
	return s.JSONLStore.Load(ctx, sessionID)
}

func TestRecallToolSourceAvoidsPerStepDiskLoads(t *testing.T) {
	ctx := context.Background()
	rawStore, err := store.NewJSONLStore(t.TempDir())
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
	src := session.NewRecallToolSource(store)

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
	s, err := store.NewJSONLStore(t.TempDir(), store.WithRotation(store.RotationConfig{
		KeepCheckpoints: 1,
		RotateIdleGap:   -1,
		MaxActiveBytes:  -1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	sid, err := s.OpenOrCreate(ctx, "rot-recall", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}

	archiveBlob := "ARCHIVED_REDIS_INCIDENT_8841\n" + strings.Repeat("log-line\n", 3000)
	_ = s.Append(ctx, sid, runtime.Record{
		ID:      "u1",
		Kind:    runtime.RecordMessage,
		Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Investigate redis-primary outage")}},
	})
	_ = s.Append(ctx, sid, runtime.Record{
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
	_ = s.Append(ctx, sid, runtime.Record{
		ID:      "u2",
		Kind:    runtime.RecordMessage,
		Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Check nginx status now")}},
	})
	// Compact #1 stays in the active log (KeepCheckpoints=1).
	_ = s.Append(ctx, sid, runtime.Record{
		ID:       "cp1",
		Kind:     runtime.RecordCompact,
		Summary:  "Earlier redis-primary issue was logged; now checking nginx.",
		KeepFrom: "u2",
	})
	// Compact #2 rotates the first compacted span (u1, t1, u2, cp1) into archive/000001.jsonl while keeping
	// u3 (WARM_KAFKA_TOKEN_9921) in the active file before KeepFrom=u4.
	_ = s.Append(ctx, sid, runtime.Record{
		ID:      "u3",
		Kind:    runtime.RecordMessage,
		Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Inspect WARM_KAFKA_TOKEN_9921 consumer lag")}},
	})
	_ = s.Append(ctx, sid, runtime.Record{
		ID:      "u4",
		Kind:    runtime.RecordMessage,
		Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Verify prometheus alerts")}},
	})
	_ = s.Append(ctx, sid, runtime.Record{
		ID:       "cp2",
		Kind:     runtime.RecordCompact,
		Summary:  "Checked kafka lag; now verifying prometheus.",
		KeepFrom: "u4",
	})

	active, err := s.Load(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	// Active log holds [Meta, u3 (retained compacted turn), u4 (live tail), cp2].
	if len(active) != 4 {
		t.Fatalf("expected rotated active log with 4 records, got %d", len(active))
	}

	// RecallToolSource still exposes recall_history on the rotated session.
	tools, err := session.NewRecallToolSource(s).Tools(ctx, runtime.ToolSourceState{Step: 1, SessionID: sid})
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
	warmCue, err := session.NewRecallCueReminder().Remind(ctx, runtime.ReminderState{
		SessionID: sid,
		Records:   active,
		Input:     []runtime.ContentBlock{runtime.TextBlock("Re-check WARM_KAFKA_TOKEN_9921")},
	})
	if err != nil || !strings.Contains(warmCue, "record_id=u3") {
		t.Fatalf("expected RecallCueReminder to match retained compacted record u3, got cue=%q err=%v", warmCue, err)
	}
	// ...while staying bounded to active-log records and never reading archive files from disk.
	archiveCue, err := session.NewRecallCueReminder().Remind(ctx, runtime.ReminderState{
		SessionID: sid,
		Records:   active,
		Input:     []runtime.ContentBlock{runtime.TextBlock("Check ARCHIVED_REDIS_INCIDENT_8841 again")},
	})
	if err != nil || archiveCue != "" {
		t.Fatalf("expected RecallCueReminder to stay bounded to active-log records, got cue=%q err=%v", archiveCue, err)
	}
}

type countingBlobStore struct {
	*store.JSONLStore
	prefixCalls int
}

func (s *countingBlobStore) ReadBlob(ref string, maxBytes int) ([]byte, error) {
	if maxBytes > 0 {
		s.prefixCalls++
	}
	return s.JSONLStore.ReadBlob(ref, maxBytes)
}

func TestRecallTimelineBoundsCheckpointPreviewBlobBudgetAndStoreOverride(t *testing.T) {
	ctx := context.Background()

	// 1. Timeline overview caps at 60 latest entries and skips Markdown heading lines on checkpoints.
	mem := runtime.NewEphemeralStore()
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
	rt := session.NewRecallTool(mem, sid)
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
	rawStore, err := store.NewJSONLStore(t.TempDir(), store.WithoutRotation())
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
	bt := session.NewRecallTool(wrapped, bsid)
	searchRes, err := bt.Execute(ctx, runtime.ToolCall{ID: "s1", Name: "recall_history", Input: []byte(`{"query":"OLDEST_INLINE_NEEDLE_777"}`)})
	if err != nil || searchRes.IsError || !strings.Contains(searchRes.Content, "record_id=oldest-inline-match") {
		t.Fatalf("expected inline match beyond blob budget, got res=%+v err=%v", searchRes, err)
	}
	// 2 MiB / 64 KiB = 32 blobs max read from disk (out of 41 total blobs).
	if wrapped.prefixCalls > 33 {
		t.Fatalf("expected total blob reads bounded by 2 MiB budget (<=33), got %d", wrapped.prefixCalls)
	}

	// 3. NewRecallToolSource honors ToolSourceState.Store (isolates NoPersist ephemeral runs).
	src := session.NewRecallToolSource(mem) // mem has compacted sid "long-timeline"
	ephemeral := runtime.NewEphemeralStore()
	tools, err := src.Tools(ctx, runtime.ToolSourceState{Step: 1, SessionID: sid, Store: ephemeral})
	if err != nil || len(tools) != 0 {
		t.Fatalf("expected NoPersist ephemeral store override to hide persistent recall_history, got %v err=%v", tools, err)
	}
}

type loadOnlyStore struct {
	runtime.SessionStore
}

func TestRecallToolSourceFallsBackToLoadWithoutCompactionChecker(t *testing.T) {
	ctx := context.Background()
	inner := runtime.NewEphemeralStore()
	sid, err := inner.OpenOrCreate(ctx, "s-fallback", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if err := inner.Append(ctx, sid, runtime.Record{
		ID:      "cp1",
		Kind:    runtime.RecordCompact,
		Summary: "Compacted summary.",
	}); err != nil {
		t.Fatal(err)
	}

	src := session.NewRecallToolSource(loadOnlyStore{SessionStore: inner})
	tools, err := src.Tools(ctx, runtime.ToolSourceState{Step: 1, SessionID: sid})
	if err != nil || len(tools) != 1 || tools[0].Spec().Name != "recall_history" {
		t.Fatalf("expected Load fallback to expose recall_history, got %v err=%v", tools, err)
	}
}
