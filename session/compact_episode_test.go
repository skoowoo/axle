package session_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/tool/builtin"
	"github.com/skoowoo/axle/workspace"
)

func TestModelEpisodeSegmenterCacheWarmGroundingAndMetrics(t *testing.T) {
	t0 := time.Now().Add(-30 * time.Minute)
	records := []runtime.Record{
		{ID: "cp0", Seq: 1, Kind: runtime.RecordCompact, CreatedAt: t0, Summary: "Earlier setup summary."},
		{ID: "u1", Seq: 2, Kind: runtime.RecordMessage, CreatedAt: t0.Add(1 * time.Minute), Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Configure PostgreSQL connection pool for auth service")}}},
		{ID: "a1", Seq: 3, Kind: runtime.RecordMessage, CreatedAt: t0.Add(2 * time.Minute), Message: &runtime.Message{
			Role: runtime.RoleAssistant,
			Blocks: []runtime.ContentBlock{
				runtime.TextBlock("Checking db config."),
				{Type: runtime.BlockToolCall, ToolCall: &runtime.ToolCall{ID: "tc1", Name: "read", Input: json.RawMessage(`{"path":"db.go"}`)}},
			},
		}},
		{ID: "t1", Seq: 4, Kind: runtime.RecordMessage, CreatedAt: t0.Add(2*time.Minute + 5*time.Second), Message: &runtime.Message{
			Role: runtime.RoleTool,
			Blocks: []runtime.ContentBlock{
				{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "tc1", Name: "read", Content: "max_conns = 20"}},
			},
		}},
		{ID: "u2", Seq: 5, Kind: runtime.RecordMessage, CreatedAt: t0.Add(5 * time.Minute), Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Looks good, thanks!")}}},
		{ID: "a2", Seq: 6, Kind: runtime.RecordMessage, CreatedAt: t0.Add(6 * time.Minute), Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("Done.")}}},
		{ID: "u3", Seq: 7, Kind: runtime.RecordMessage, CreatedAt: t0.Add(20 * time.Minute), Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Now let's redesign the billing webhook retries")}}},
		{ID: "a3", Seq: 8, Kind: runtime.RecordMessage, CreatedAt: t0.Add(21 * time.Minute), Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("Let's inspect webhook.go.")}}},
	}
	projected := store.ProjectRecords(records)
	sys := runtime.SystemPrompt{StaticPrefix: "MAIN_SYSTEM_PREFIX"}
	tools := []runtime.ToolSpec{{Name: "read", Description: "read file"}}

	var captured runtime.ModelRequest
	seg := &session.ModelEpisodeSegmenter{}
	// Simulate an LLM that accidentally includes the checkpoint message and is off-by-one on start_turn,
	// verifying that verbatim start_quote grounding snaps to exact Record IDs cleanly.
	llmReply := "```json\n" + `{
  "episodes": [
    {"title": "Previous summary", "status": "completed", "start_turn": 1, "start_quote": "[Conversation checkpoint]"},
    {"title": "PostgreSQL pool setup", "status": "completed", "start_turn": 2, "start_quote": "Configure PostgreSQL connection pool"},
    {"title": "Billing webhook retries", "status": "active", "start_turn": 4, "start_quote": "Now let's redesign the billing webhook"}
  ]
}` + "\n```"

	eps, usage, err := seg.Segment(context.Background(), session.CompactState{
		SessionID:         "ep-warm",
		Model:             "mock/main",
		ContextWindow:     100_000,
		Records:           records,
		System:            sys,
		Tools:             tools,
		ProjectedMessages: projected,
		ModelClient: runtime.ModelFunc(func(_ context.Context, req runtime.ModelRequest) (runtime.ModelResponse, error) {
			captured = req
			return runtime.ModelResponse{
				Message:    runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock(llmReply)}},
				Usage:      runtime.Usage{InputTokens: 200, CacheReadTokens: 180, OutputTokens: 60},
				StopReason: runtime.StopEndTurn,
			}, nil
		}),
	})
	if err != nil {
		t.Fatalf("Segment: %v", err)
	}
	if usage == nil || usage.CacheReadTokens != 180 {
		t.Fatalf("expected segment usage reported, got %+v", usage)
	}
	// Verify byte-identical cache-warm prefix reuse.
	if captured.System.StaticPrefix != "MAIN_SYSTEM_PREFIX" || len(captured.Tools) != 1 {
		t.Fatalf("expected warm cache System and Tools preserved, got sys=%+v tools=%+v", captured.System, captured.Tools)
	}
	if len(captured.Messages) != len(projected)+1 || !captured.Messages[len(projected)].Ephemeral {
		t.Fatalf("expected projected messages + 1 ephemeral prompt, got %d messages", len(captured.Messages))
	}
	if len(eps) != 2 {
		t.Fatalf("expected 2 grounded episodes, got %d: %+v", len(eps), eps)
	}
	if eps[0].Title != "PostgreSQL pool setup" || eps[0].Status != session.EpisodeCompleted ||
		eps[0].StartRecordID != "u1" || eps[0].EndRecordID != "a2" ||
		eps[0].UserTurns != 2 || eps[0].ToolCalls != 1 || eps[0].MessageCount != 5 || eps[0].Tokens <= 0 {
		t.Fatalf("unexpected episode 0 metrics: %+v", eps[0])
	}
	if eps[1].Title != "Billing webhook retries" || eps[1].Status != session.EpisodeActive ||
		eps[1].StartRecordID != "u3" || eps[1].EndRecordID != "a3" ||
		eps[1].UserTurns != 1 || eps[1].MessageCount != 2 || eps[1].Tokens <= 0 {
		t.Fatalf("unexpected episode 1 metrics: %+v", eps[1])
	}
}

func TestSummaryCompactorCacheWarmIncludesEpisodeBoundaryGuidance(t *testing.T) {
	sys := runtime.SystemPrompt{StaticPrefix: "MAIN_SYSTEM_PREFIX"}
	tools := []runtime.ToolSpec{{Name: "read", Description: "read file"}}
	projected := []runtime.Message{
		{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Chapter 1 start")}},
		{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("Chapter 1 done")}},
		{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Chapter 2 active work")}},
	}
	records := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &projected[0]},
		{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &projected[1]},
	}

	var captured runtime.ModelRequest
	comp := &session.SummaryCompactor{}
	out, err := comp.Compact(context.Background(), session.CompactState{
		SessionID:         "ep-summary",
		Model:             "mock/main",
		ContextWindow:     100_000,
		Records:           records,
		System:            sys,
		Tools:             tools,
		ProjectedMessages: projected,
		KeepFrom:          "u2",
		KeepFromRole:      runtime.RoleAssistant,
		KeepFromPreview:   "Chapter 2 active work",
		CompactedEpisodes: []session.Episode{{Title: "Chapter 1", Status: session.EpisodeCompleted}},
		PreservedEpisodes: []session.Episode{{Title: "Chapter 2", Status: session.EpisodeActive}},
		ModelClient: runtime.ModelFunc(func(_ context.Context, req runtime.ModelRequest) (runtime.ModelResponse, error) {
			captured = req
			return runtime.ModelResponse{
				Message:    runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("Chapter 1 checkpoint")}},
				StopReason: runtime.StopEndTurn,
			}, nil
		}),
	})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if out.Summary != "Chapter 1 checkpoint" || out.Meta["mode"] != "cache_warm" {
		t.Fatalf("unexpected output: %+v", out)
	}
	tailPrompt := captured.Messages[len(captured.Messages)-1].Text()
	for _, want := range []string{
		"<compaction-request>",
		"NOT a user message from the conversation",
		"performing context compaction on the preceding conversation history",
		"Never record compaction meta-instructions",
		"Do NOT copy or restate standing instructions",
		"Chapter 1 (completed)",
		"Chapter 2 (active)",
		"assistant message starting with \"Chapter 2 active work\"",
		"do NOT repeat detailed lists",
	} {
		if !strings.Contains(tailPrompt, want) {
			t.Fatalf("expected cache-warm tail prompt to mention %q, got:\n%s", want, tailPrompt)
		}
	}
}

func TestAsyncEpisodeEarlyCheckSkipCooldownAndChapterKeepFrom(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	sid, err := st.OpenOrCreate(ctx, "ep-async-flow", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}

	// Effective window with cw=10_000 -> eff=8_000; asyncTrigger=60% (4_800), syncTrigger=85% (6_800).
	bigChunk := strings.Repeat("chapter-one-details ", 260) // ~5200 chars ~= 1300 tokens
	for _, r := range []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(bigChunk)}}},
		{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ack 1")}}},
		{ID: "u2", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(bigChunk)}}},
		{ID: "a2", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ack 2")}}},
	} {
		if err := st.Append(ctx, sid, r); err != nil {
			t.Fatal(err)
		}
	}

	var segCalls atomic.Int32
	var compCalls atomic.Int32
	var markCompleted atomic.Bool
	segDone := make(chan int32, 4)

	prov := &dynamicStreamProvider{
		fn: func(call int, _ runtime.ModelRequest) ([]runtime.ModelEvent, error) {
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "reply"},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 5_200, OutputTokens: 30}},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}, nil
		},
	}

	ag, err := openCompactHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session: axle.SessionConfig{
			Store:           st,
			AsyncCompaction: true,
			Engine: session.NewCompactionEngine(
				session.WithTrigger(session.ThresholdTrigger(0.85)),
				session.WithAsyncTrigger(session.ThresholdTrigger(0.60)),
				session.WithEpisodeSegmenter(session.EpisodeSegmenterFunc(func(_ context.Context, st session.CompactState) ([]session.Episode, *runtime.Usage, error) {
					n := segCalls.Add(1)
					defer func() { segDone <- n }()
					active := store.ActiveWindowRecords(st.Records)
					if !markCompleted.Load() {
						// Everything is still one ongoing active chapter -> async must skip!
						return []session.Episode{{
							Title:         "Ongoing chapter 1",
							Status:        session.EpisodeActive,
							StartRecordID: "u1",
							EndRecordID:   active[len(active)-1].ID,
							Tokens:        5_000,
							UserTurns:     3,
						}}, nil, nil
					}
					// Chapter 1 (u1..a2) is completed; Chapter 2 starts at the 3rd user message.
					var userIDs []string
					for _, r := range active {
						if r.Kind == runtime.RecordMessage && r.Message != nil && r.Message.Role == runtime.RoleUser {
							userIDs = append(userIDs, r.ID)
						}
					}
					ep2Start := userIDs[2]
					return []session.Episode{
						{
							Title:         "Completed chapter 1",
							Status:        session.EpisodeCompleted,
							StartRecordID: "u1",
							EndRecordID:   "a2",
							Tokens:        2_600,
							UserTurns:     2,
						},
						{
							Title:         "Active chapter 2",
							Status:        session.EpisodeActive,
							StartRecordID: ep2Start,
							EndRecordID:   active[len(active)-1].ID,
							Tokens:        2_000, // deliberately > 1/6 window (~1333) to verify whole active chapter is preserved!
							UserTurns:     len(userIDs) - 2,
						},
					}, nil, nil
				})),
				session.WithCompactor(session.CompactorFunc(func(_ context.Context, st session.CompactState) (session.CompactOutput, error) {
					compCalls.Add(1)
					if len(st.CompactedEpisodes) != 1 || st.CompactedEpisodes[0].Title != "Completed chapter 1" {
						t.Errorf("expected compacted episode metadata, got %+v", st.CompactedEpisodes)
					}
					return session.CompactOutput{Summary: "Chapter 1 compacted cleanly."}, nil
				})),
			),
		},
	}, 10_000, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()

	// Run 1: tokens=5200 (65% >= 60% async, < 85% sync). Episode is still active -> async skips compaction!
	if _, err := ag.Run(ctx, axle.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("Chapter 2 opening question")},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-segDone:
	case <-time.After(2 * time.Second):
		t.Fatal("expected async episode analysis to run after Run 1")
	}
	time.Sleep(30 * time.Millisecond)
	if compCalls.Load() != 0 {
		t.Fatalf("expected compactor NOT called when no completed episodes exist, got %d", compCalls.Load())
	}

	// Run 2: new user turn clears cooldown; now Chapter 1 is completed and Chapter 2 is active.
	markCompleted.Store(true)
	if _, err := ag.Run(ctx, axle.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("Chapter 2 follow-up question")},
	}); err != nil {
		t.Fatal(err)
	}

	// Wait for background episode compaction to commit.
	deadline := time.Now().Add(2 * time.Second)
	var lastCompact *runtime.Record
	for time.Now().Before(deadline) {
		recs, _ := st.Load(ctx, sid)
		if len(recs) > 0 && recs[len(recs)-1].Kind == runtime.RecordCompact {
			c := recs[len(recs)-1]
			lastCompact = &c
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if lastCompact == nil {
		t.Fatal("expected async episode compaction to commit after Chapter 1 completed")
	}
	if lastCompact.Summary != "Chapter 1 compacted cleanly." {
		t.Fatalf("unexpected summary: %q", lastCompact.Summary)
	}
	if lastCompact.Meta["strategy"] != "episode" || lastCompact.Meta["async"] != true {
		t.Fatalf("expected episode+async metadata, got %+v", lastCompact.Meta)
	}

	// Verify BOTH Chapter 2 turns remain verbatim in the projected window!
	recs, _ := st.Load(ctx, sid)
	msgs := store.ProjectRecords(recs)
	var sawCh2Open, sawCh2Follow, sawCh1Raw bool
	for _, m := range msgs {
		txt := m.Text()
		if strings.Contains(txt, "Chapter 2 opening question") {
			sawCh2Open = true
		}
		if strings.Contains(txt, "Chapter 2 follow-up question") {
			sawCh2Follow = true
		}
		if strings.Contains(txt, "chapter-one-details") {
			sawCh1Raw = true
		}
	}
	if !sawCh2Open || !sawCh2Follow || sawCh1Raw {
		t.Fatalf("expected entire active Chapter 2 preserved verbatim and Chapter 1 folded, got %+v", msgs)
	}
}

func TestSyncSafetyNetAdoptsMidRunStagedAsyncCompactionInZeroMs(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	sid, err := st.OpenOrCreate(ctx, "midrun-adopt", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	// Seed 2 earlier turns (~2600 tokens total).
	chunk := strings.Repeat("earlier-work ", 400) // ~5200 chars ~= 1300 tokens
	for _, r := range []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(chunk)}}},
		{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ack 1")}}},
		{ID: "u2", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(chunk)}}},
		{ID: "a2", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ack 2")}}},
	} {
		if err := st.Append(ctx, sid, r); err != nil {
			t.Fatal(err)
		}
	}

	memFS := workspace.NewMemFS(map[string]string{"/a.txt": "small content\n"})
	var compCalls atomic.Int32
	bgFinished := make(chan struct{})
	var bgOnce sync.Once

	// Effective window cw=10_000 -> eff=8_000. Async=60% (4800), Sync=85% (6800).
	// Step 1: returns tool_call + Usage=5200 (crosses 60% async, < 85% sync).
	// Step 2: MaybeCompact triggers parallel async compaction! Step 2 returns tool_call + Usage=7200 (crosses 85% sync!).
	// Step 3: MaybeCompact sees sync triggered -> adopts the already-completed staged async compaction in 0ms without calling Compactor again!
	var step3Msgs []runtime.Message
	prov := &dynamicStreamProvider{
		fn: func(call int, req runtime.ModelRequest) ([]runtime.ModelEvent, error) {
			switch call {
			case 1:
				return []runtime.ModelEvent{
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "tc1", Name: "read", Input: json.RawMessage(`{"path":"/a.txt"}`)}},
					{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 5_200, OutputTokens: 20}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				}, nil
			case 2:
				// Wait until the parallel async compaction launched before step 2 has finished staging.
				select {
				case <-bgFinished:
				case <-time.After(2 * time.Second):
					t.Error("timed out waiting for mid-run async compaction to stage")
				}
				return []runtime.ModelEvent{
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "tc2", Name: "read", Input: json.RawMessage(`{"path":"/a.txt"}`)}},
					{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 7_200, OutputTokens: 20}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				}, nil
			default:
				step3Msgs = req.Messages
				return []runtime.ModelEvent{
					{Type: runtime.ModelEventTextDelta, Delta: "all done"},
					{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 1_500, OutputTokens: 20}},
					{Type: runtime.ModelEventDone, StopReason: "end_turn"},
				}, nil
			}
		},
	}

	ag, err := openCompactHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Tools:     axle.ToolsConfig{Static: builtin.DefaultWorkspaceTools(memFS, nil)},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session: axle.SessionConfig{
			Store:           st,
			AsyncCompaction: true,
			Engine: session.NewCompactionEngine(
				session.WithTrigger(session.ThresholdTrigger(0.85)),
				session.WithAsyncTrigger(session.ThresholdTrigger(0.60)),
				session.WithCompactor(session.CompactorFunc(func(_ context.Context, _ session.CompactState) (session.CompactOutput, error) {
					compCalls.Add(1)
					bgOnce.Do(func() { close(bgFinished) })
					return session.CompactOutput{Summary: "mid-run adopted async checkpoint"}, nil
				})),
			),
		},
	}, 10_000, permission.NewModeChecker(permission.ModePermissive))
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()

	res, err := ag.Run(ctx, axle.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("inspect /a.txt twice")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Message.Text() != "all done" {
		t.Fatalf("unexpected reply: %q", res.Message.Text())
	}
	if compCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 compactor call (adopted at sync watermark without duplicate sync LLM call), got %d", compCalls.Load())
	}
	var sawAdopted bool
	for _, m := range step3Msgs {
		if strings.Contains(m.Text(), "mid-run adopted async checkpoint") {
			sawAdopted = true
		}
	}
	if !sawAdopted {
		t.Fatalf("expected step 3 to see adopted async checkpoint immediately, got %+v", step3Msgs)
	}
}

func TestManualCompactUsesEpisodeBoundaries(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	sid, err := st.OpenOrCreate(ctx, "manual-ep", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Chapter 1: setup CI")}}},
		{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("CI ready.")}}},
		{ID: "u2", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Chapter 2: fix auth bug")}}},
		{ID: "a2", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("Investigating auth.")}}},
		{ID: "u3", Seq: 5, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Chapter 2 follow-up: check JWT expiry")}}},
		{ID: "a3", Seq: 6, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("Checking JWT expiry.")}}},
	} {
		if err := st.Append(ctx, sid, r); err != nil {
			t.Fatal(err)
		}
	}

	eng := session.NewCompactionEngine(
		session.WithEpisodeSegmenter(session.EpisodeSegmenterFunc(func(_ context.Context, _ session.CompactState) ([]session.Episode, *runtime.Usage, error) {
			return []session.Episode{
				{Title: "CI setup", Status: session.EpisodeCompleted, StartRecordID: "u1", EndRecordID: "a1", Tokens: 500, UserTurns: 1},
				{Title: "Auth bug", Status: session.EpisodeActive, StartRecordID: "u2", EndRecordID: "a3", Tokens: 900, UserTurns: 2},
			}, nil, nil
		})),
		session.WithCompactor(session.CompactorFunc(func(_ context.Context, st session.CompactState) (session.CompactOutput, error) {
			if st.KeepFrom != "u2" {
				t.Errorf("expected episode KeepFrom=u2, got %q", st.KeepFrom)
			}
			return session.CompactOutput{Summary: "Manual episode checkpoint"}, nil
		})),
	)
	svc := session.NewService(session.ServiceConfig{
		Store:        st,
		Engine:       eng,
		DefaultModel: "mock/main",
		ContextWindow: func() int {
			return 100_000
		},
	})
	defer svc.Close()

	sum, err := session.Compact(ctx, session.CompactOptions{
		Service:   svc,
		SessionID: sid,
	})
	if err != nil || sum != "Manual episode checkpoint" {
		t.Fatalf("Compact = (%q, %v)", sum, err)
	}
	recs, _ := st.Load(ctx, sid)
	last := recs[len(recs)-1]
	if last.Kind != runtime.RecordCompact || last.KeepFrom != "u2" || last.Meta["strategy"] != "episode" {
		t.Fatalf("expected episode RecordCompact with KeepFrom=u2, got %+v", last)
	}
}

func TestManualCompactJoinsInFlightAsyncAndCooldownThrottlesReanalysis(t *testing.T) {
	ctx := context.Background()

	t.Run("manual_compact_joins_inflight_async_without_cancelling", func(t *testing.T) {
		st := store.NewMemoryStore()
		sid, err := st.OpenOrCreate(ctx, "manual-joins-async", runtime.SessionMeta{})
		if err != nil {
			t.Fatal(err)
		}
		chunk := strings.Repeat("work-item ", 400)
		for _, r := range []runtime.Record{
			{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(chunk)}}},
			{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ack 1")}}},
			{ID: "u2", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(chunk)}}},
			{ID: "a2", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ack 2")}}},
		} {
			if err := st.Append(ctx, sid, r); err != nil {
				t.Fatal(err)
			}
		}

		bgStarted := make(chan struct{})
		releaseBg := make(chan struct{})
		var calls atomic.Int32
		eng := session.NewCompactionEngine(
			session.WithTrigger(session.ThresholdTrigger(0.80)),
			session.WithAsyncTrigger(session.ThresholdTrigger(0.20)),
			session.WithAsync(true),
			session.WithCompactor(session.CompactorFunc(func(cctx context.Context, _ session.CompactState) (session.CompactOutput, error) {
				calls.Add(1)
				close(bgStarted)
				select {
				case <-releaseBg:
					return session.CompactOutput{Summary: "reused in-flight async summary"}, nil
				case <-cctx.Done():
					return session.CompactOutput{}, cctx.Err()
				}
			})),
		)
		svc := session.NewService(session.ServiceConfig{
			Store:  st,
			Engine: eng,
			ContextWindow: func() int {
				return 10_000
			},
		})
		defer svc.Close()

		recs, _ := st.Load(ctx, sid)
		eng.ScheduleAsync(ctx, session.CompactRequest{
			Store:         st,
			SessionID:     sid,
			ContextWindow: 10_000,
			Records:       recs,
		})
		select {
		case <-bgStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("async never started")
		}

		type manualRes struct {
			sum string
			err error
		}
		done := make(chan manualRes, 1)
		go func() {
			sum, merr := session.Compact(ctx, session.CompactOptions{Service: svc, SessionID: sid})
			done <- manualRes{sum: sum, err: merr}
		}()

		// Give ManualCompact a moment to attach to the in-flight async job, then release it.
		time.Sleep(30 * time.Millisecond)
		close(releaseBg)

		res := <-done
		if res.err != nil || res.sum != "reused in-flight async summary" {
			t.Fatalf("ManualCompact = (%q, %v)", res.sum, res.err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected ManualCompact to join in-flight async with 1 compactor call total, got %d", calls.Load())
		}
	})

	t.Run("manual_compact_forces_run_when_inflight_async_skips", func(t *testing.T) {
		st := store.NewMemoryStore()
		sid, err := st.OpenOrCreate(ctx, "manual-after-skip", runtime.SessionMeta{})
		if err != nil {
			t.Fatal(err)
		}
		chunk := strings.Repeat("active-story ", 300)
		for _, r := range []runtime.Record{
			{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(chunk)}}},
			{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ack 1")}}},
			{ID: "u2", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(chunk)}}},
			{ID: "a2", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ack 2")}}},
		} {
			if err := st.Append(ctx, sid, r); err != nil {
				t.Fatal(err)
			}
		}

		segStarted := make(chan struct{})
		releaseSeg := make(chan struct{})
		var compCalls atomic.Int32
		eng := session.NewCompactionEngine(
			session.WithAsyncTrigger(session.ThresholdTrigger(0.20)),
			session.WithAsync(true),
			session.WithEpisodeSegmenter(session.EpisodeSegmenterFunc(func(_ context.Context, _ session.CompactState) ([]session.Episode, *runtime.Usage, error) {
				close(segStarted)
				<-releaseSeg
				return []session.Episode{{
					Title:         "Still active",
					Status:        session.EpisodeActive,
					StartRecordID: "u1",
					EndRecordID:   "a2",
					Tokens:        2_000,
					UserTurns:     2,
				}}, nil, nil
			})),
			session.WithCompactor(session.CompactorFunc(func(_ context.Context, _ session.CompactState) (session.CompactOutput, error) {
				compCalls.Add(1)
				return session.CompactOutput{Summary: "forced manual summary"}, nil
			})),
		)
		svc := session.NewService(session.ServiceConfig{
			Store:  st,
			Engine: eng,
			ContextWindow: func() int {
				return 10_000
			},
		})
		defer svc.Close()

		recs, _ := st.Load(ctx, sid)
		eng.ScheduleAsync(ctx, session.CompactRequest{
			Store:         st,
			SessionID:     sid,
			ContextWindow: 10_000,
			Records:       recs,
		})
		select {
		case <-segStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("async segmenter never started")
		}

		go func() {
			time.Sleep(25 * time.Millisecond)
			close(releaseSeg)
		}()

		sum, err := session.Compact(ctx, session.CompactOptions{Service: svc, SessionID: sid})
		if err != nil || sum != "forced manual summary" {
			t.Fatalf("ManualCompact after async skip = (%q, %v)", sum, err)
		}
		if compCalls.Load() != 1 {
			t.Fatalf("expected 1 forced compactor call after async skipped, got %d", compCalls.Load())
		}
	})

	t.Run("manual_compact_does_not_race_with_concurrent_turn_flush", func(t *testing.T) {
		st := store.NewMemoryStore()
		sid, err := st.OpenOrCreate(ctx, "manual-no-flush-race", runtime.SessionMeta{})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range []runtime.Record{
			{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 1")}}},
			{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("reply 1")}}},
			{ID: "u2", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 2")}}},
			{ID: "a2", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("reply 2")}}},
		} {
			if err := st.Append(ctx, sid, r); err != nil {
				t.Fatal(err)
			}
		}

		compEntered := make(chan struct{})
		releaseComp := make(chan struct{})
		var endStatuses []string
		var evMu sync.Mutex
		eng := session.NewCompactionEngine(
			session.WithCompactor(session.CompactorFunc(func(_ context.Context, _ session.CompactState) (session.CompactOutput, error) {
				close(compEntered)
				<-releaseComp
				return session.CompactOutput{Summary: "manual direct commit"}, nil
			})),
		)
		svc := session.NewService(session.ServiceConfig{
			Store:  st,
			Engine: eng,
		})
		defer svc.Close()

		runCtx := runtime.WithRunContext(ctx, runtime.RunInfo{SessionID: sid}, runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventCompactEnd {
				evMu.Lock()
				endStatuses = append(endStatuses, ev.Status)
				evMu.Unlock()
			}
		}))

		type res struct {
			sum string
			err error
		}
		done := make(chan res, 1)
		go func() {
			s, merr := session.Compact(runCtx, session.CompactOptions{Service: svc, SessionID: sid})
			done <- res{sum: s, err: merr}
		}()

		<-compEntered
		// Open a concurrent chat turn holding the per-session lock, let manual compactor
		// finish LLM while chat holds the lock, then flush & release chat.
		conv, release, err := svc.Open(ctx, sid, session.OpenOptions{})
		if err != nil {
			t.Fatal(err)
		}
		close(releaseComp)
		time.Sleep(30 * time.Millisecond)
		if flushed, _, ferr := conv.FlushStaged(ctx); ferr != nil || flushed {
			t.Fatalf("manual compact must not stage into shared slot, got flushed=%v err=%v", flushed, ferr)
		}
		release()

		got := <-done
		if got.err != nil || got.sum != "manual direct commit" {
			t.Fatalf("ManualCompact = (%q, %v)", got.sum, got.err)
		}
		evMu.Lock()
		statuses := append([]string(nil), endStatuses...)
		evMu.Unlock()
		if len(statuses) != 1 || statuses[0] != "compacted" {
			t.Fatalf("expected single EventCompactEnd(compacted), got %v", statuses)
		}
	})

	t.Run("cooldown_throttles_repeated_episode_analysis_on_same_turn", func(t *testing.T) {
		st := store.NewMemoryStore()
		sid, err := st.OpenOrCreate(ctx, "cooldown-test", runtime.SessionMeta{})
		if err != nil {
			t.Fatal(err)
		}
		chunk := strings.Repeat("active-work ", 300)
		for _, r := range []runtime.Record{
			{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(chunk)}}},
			{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ack 1")}}},
			{ID: "u2", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(chunk)}}},
			{ID: "a2", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ack 2")}}},
		} {
			if err := st.Append(ctx, sid, r); err != nil {
				t.Fatal(err)
			}
		}

		var segCalls atomic.Int32
		segDone := make(chan struct{}, 4)
		eng := session.NewCompactionEngine(
			session.WithAsyncTrigger(session.ThresholdTrigger(0.20)),
			session.WithAsync(true),
			session.WithEpisodeSegmenter(session.EpisodeSegmenterFunc(func(_ context.Context, _ session.CompactState) ([]session.Episode, *runtime.Usage, error) {
				segCalls.Add(1)
				segDone <- struct{}{}
				return []session.Episode{{
					Title:         "Single active task",
					Status:        session.EpisodeActive,
					StartRecordID: "u1",
					EndRecordID:   "a2",
					Tokens:        2_000,
					UserTurns:     2,
				}}, nil, nil
			})),
			session.WithCompactor(session.CompactorFunc(func(_ context.Context, _ session.CompactState) (session.CompactOutput, error) {
				t.Error("compactor should not be called when episode analysis skips")
				return session.CompactOutput{}, nil
			})),
		)
		defer eng.Close()

		recs, _ := st.Load(ctx, sid)
		req := session.CompactRequest{
			Store:         st,
			SessionID:     sid,
			ContextWindow: 10_000,
			Records:       recs,
		}
		eng.ScheduleAsync(ctx, req)
		select {
		case <-segDone:
		case <-time.After(2 * time.Second):
			t.Fatal("first episode analysis did not run")
		}
		// Wait briefly for goroutine cleanup + cooldown recording.
		time.Sleep(30 * time.Millisecond)

		// Re-scheduling with same user turn count and small token growth must hit cooldown.
		eng.ScheduleAsync(ctx, req)
		time.Sleep(50 * time.Millisecond)
		if segCalls.Load() != 1 {
			t.Fatalf("expected cooldown to prevent immediate re-analysis, got %d segment calls", segCalls.Load())
		}
	})
}
