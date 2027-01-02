package session_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/session/store"
)

type sliceStream struct {
	evs []runtime.ModelEvent
	pos int
}

func (s *sliceStream) Next() (runtime.ModelEvent, error) {
	if s.pos >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.pos]
	s.pos++
	return ev, nil
}
func (s *sliceStream) Close() error { return nil }

type scriptProvider struct {
	turns [][]runtime.ModelEvent
	reqs  []runtime.ModelRequest
	idx   int
}

func (p *scriptProvider) ID() string { return "script" }
func (p *scriptProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.reqs = append(p.reqs, req)
	if p.idx >= len(p.turns) {
		return &sliceStream{}, nil
	}
	evs := p.turns[p.idx]
	p.idx++
	return &sliceStream{evs: evs}, nil
}

type overflowMockError struct{}

func (overflowMockError) Error() string           { return "maximum context length exceeded" }
func (overflowMockError) IsContextOverflow() bool { return true }

type dynamicStreamProvider struct {
	mu    sync.Mutex
	calls int
	reqs  []runtime.ModelRequest
	fn    func(call int, req runtime.ModelRequest) ([]runtime.ModelEvent, error)
}

func (p *dynamicStreamProvider) ID() string { return "dynamic" }
func (p *dynamicStreamProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p *dynamicStreamProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.mu.Lock()
	p.calls++
	n := p.calls
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	evs, err := p.fn(n, req)
	if err != nil {
		return nil, err
	}
	return &sliceStream{evs: evs}, nil
}

func openCompactHarness(cfg axle.Config, contextWindow int, checker runtime.PermissionChecker) (*axle.Harness, error) {
	h, err := axle.Open(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	if contextWindow > 0 {
		h.SetContextWindow(contextWindow)
	}
	if checker != nil {
		h.SetPermissionChecker(checker)
	}
	return h, nil
}

func TestForceCompactRuleFallbackWhenCompactorFailsOrNil(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name      string
		compactor session.Compactor
	}{
		{name: "nil_compactor", compactor: nil},
		{name: "failing_compactor", compactor: session.CompactorFunc(func(context.Context, session.CompactState) (session.CompactOutput, error) {
			return session.CompactOutput{}, errors.New("upstream rate limited")
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := store.NewMemoryStore()
			sid, err := st.OpenOrCreate(ctx, "overflow-"+tc.name, runtime.SessionMeta{})
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range []runtime.Record{
				{ID: "cp0", Seq: 1, Kind: runtime.RecordCompact, Summary: "## Standing Constraints\n- Never delete migrations."},
				{ID: "u1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("inspect pkg/auth/token.go")}}},
				{ID: "a1", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("inspected token.go")}}},
				{ID: "u2", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("inspect pkg/db/pool.go")}}},
				{ID: "a2", Seq: 5, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("inspected pool.go")}}},
			} {
				if err := st.Append(ctx, sid, r); err != nil {
					t.Fatal(err)
				}
			}

			prov := &dynamicStreamProvider{
				fn: func(call int, _ runtime.ModelRequest) ([]runtime.ModelEvent, error) {
					if call == 1 {
						return nil, overflowMockError{}
					}
					return []runtime.ModelEvent{
						{Type: runtime.ModelEventTextDelta, Delta: "recovered after rule fallback"},
						{Type: runtime.ModelEventDone, StopReason: "end_turn"},
					}, nil
				},
			}

			var compactStarts, compactEnds int
			var engOpts []session.CompactionOption
			if tc.compactor != nil {
				engOpts = append(engOpts, session.WithCompactor(tc.compactor))
			}
			ag, err := axle.Open(context.Background(), axle.Config{
				Model:     axle.ModelConfig{LLMProvider: prov},
				Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
				Session:   axle.SessionConfig{Store: st, Engine: session.NewCompactionEngine(engOpts...)},
				Sinks: []runtime.EventSink{runtime.EventSinkFunc(func(ev runtime.Event) {
					switch ev.Type {
					case runtime.EventCompactStart:
						compactStarts++
					case runtime.EventCompactEnd:
						compactEnds++
					}
				})},
			})
			if err != nil {
				t.Fatal(err)
			}
			res, err := ag.Run(ctx, axle.RunInput{
				SessionID: sid,
				Blocks:    []runtime.ContentBlock{runtime.TextBlock("now summarize everything")},
			})
			if err != nil {
				t.Fatalf("expected overflow recovery via rule fallback, got err: %v", err)
			}
			if res.Message.Text() != "recovered after rule fallback" {
				t.Fatalf("unexpected reply: %q", res.Message.Text())
			}
			if compactStarts != 1 || compactEnds != 1 {
				t.Fatalf("expected single compact lifecycle (start=%d end=%d), want 1/1", compactStarts, compactEnds)
			}

			recs, _ := st.Load(ctx, sid)
			var lastCompact *runtime.Record
			for i := range recs {
				if recs[i].Kind == runtime.RecordCompact {
					lastCompact = &recs[i]
				}
			}
			if lastCompact == nil || lastCompact.Meta["compactor"] != "rule_fallback" {
				t.Fatalf("expected rule_fallback RecordCompact persisted, got %+v", lastCompact)
			}
			if !strings.Contains(lastCompact.Summary, "Never delete migrations.") {
				t.Fatalf("expected prior checkpoint preserved in rule fallback:\n%s", lastCompact.Summary)
			}
			if !strings.Contains(lastCompact.Summary, "record_id=u1") {
				t.Fatalf("expected dropped user turn recall pointer in rule fallback:\n%s", lastCompact.Summary)
			}
		})
	}
}

func TestAsyncPreCompactionCacheWarmAndOptimisticCAS(t *testing.T) {
	ctx := context.Background()

	t.Run("persists_in_background_without_blocking_run", func(t *testing.T) {
		store := store.NewMemoryStore()
		sid, err := store.OpenOrCreate(ctx, "async-ok", runtime.SessionMeta{})
		if err != nil {
			t.Fatal(err)
		}
		// Seed 3 user turns crossing 80% of effective window (cw=10_000 -> eff=8_000 -> 80%=6_400).
		chunk := strings.Repeat("alpha-beta-gamma ", 500) // ~8.5k chars ~= 2125 tokens each
		for _, r := range []runtime.Record{
			{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(chunk)}}},
			{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ack 1")}}},
			{ID: "u2", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(chunk)}}},
			{ID: "a2", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ack 2")}}},
		} {
			if err := store.Append(ctx, sid, r); err != nil {
				t.Fatal(err)
			}
		}

		started := make(chan struct{})
		release := make(chan struct{})
		var sawProjected atomic.Bool
		var sawSystem atomic.Bool

		prov := &scriptProvider{
			turns: [][]runtime.ModelEvent{
				{
					{Type: runtime.ModelEventTextDelta, Delta: "reply 3"},
					{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 7_000, OutputTokens: 50}},
					{Type: runtime.ModelEventDone, StopReason: "end_turn"},
				},
			},
		}
		ag, err := openCompactHarness(axle.Config{
			Model:     axle.ModelConfig{LLMProvider: prov},
			Prompt:    axle.PromptConfig{Composer: prompt.Static("STATIC_INSTRUCTIONS")},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session: axle.SessionConfig{Store: store, Engine: session.NewCompactionEngine(
				session.WithTrigger(session.ThresholdTrigger(0.80)),
				session.WithAsync(true),
				session.WithCompactor(session.CompactorFunc(func(bgCtx context.Context, st session.CompactState) (session.CompactOutput, error) {
					if len(st.ProjectedMessages) > 0 {
						sawProjected.Store(true)
					}
					if strings.Contains(st.System.StaticPrefix, "STATIC_INSTRUCTIONS") {
						sawSystem.Store(true)
					}
					close(started)
					select {
					case <-release:
					case <-bgCtx.Done():
						return session.CompactOutput{}, bgCtx.Err()
					}
					return session.CompactOutput{Summary: "async warm checkpoint"}, nil
				})),
			)},
		}, 10_000, nil)
		if err != nil {
			t.Fatal(err)
		}

		// Run must return immediately even though the background compactor is blocked on `release`.
		res, err := ag.Run(ctx, axle.RunInput{
			SessionID: sid,
			Blocks:    []runtime.ContentBlock{runtime.TextBlock("short turn 3")},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Message.Text() != "reply 3" {
			t.Fatalf("unexpected reply: %q", res.Message.Text())
		}

		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for background pre-compaction to start")
		}
		close(release)

		// Wait until background pre-compaction finishes cleanly.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			recs, _ := store.Load(ctx, sid)
			if len(recs) > 0 && recs[len(recs)-1].Kind == runtime.RecordCompact {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := ag.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		if !sawProjected.Load() || !sawSystem.Load() {
			t.Fatalf("expected cache-warm snapshot (projected=%v system=%v)", sawProjected.Load(), sawSystem.Load())
		}
		recs, _ := store.Load(ctx, sid)
		last := recs[len(recs)-1]
		if last.Kind != runtime.RecordCompact || last.Summary != "async warm checkpoint" || last.Meta["async"] != true {
			t.Fatalf("expected async RecordCompact appended at tail, got %+v", last)
		}
	})

	t.Run("next_run_executes_in_parallel_and_commits_staged_compaction_on_end", func(t *testing.T) {
		st := store.NewMemoryStore()
		sid, err := st.OpenOrCreate(ctx, "async-parallel", runtime.SessionMeta{})
		if err != nil {
			t.Fatal(err)
		}
		chunk := strings.Repeat("history-block ", 600)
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
		bgFinished := make(chan struct{})
		turn4InModel := make(chan struct{})
		releaseTurn4 := make(chan struct{})
		var compCalls atomic.Int32

		prov := &dynamicStreamProvider{
			fn: func(call int, _ runtime.ModelRequest) ([]runtime.ModelEvent, error) {
				if call == 1 {
					return []runtime.ModelEvent{
						{Type: runtime.ModelEventTextDelta, Delta: "turn 3"},
						{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 7_000, OutputTokens: 20}},
						{Type: runtime.ModelEventDone, StopReason: "end_turn"},
					}, nil
				}
				close(turn4InModel)
				<-releaseTurn4
				return []runtime.ModelEvent{
					{Type: runtime.ModelEventTextDelta, Delta: "turn 4"},
					{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 1_000, OutputTokens: 20}},
					{Type: runtime.ModelEventDone, StopReason: "end_turn"},
				}, nil
			},
		}
		ag, err := openCompactHarness(axle.Config{
			Model:     axle.ModelConfig{LLMProvider: prov},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session: axle.SessionConfig{Store: st, Engine: session.NewCompactionEngine(
				session.WithTrigger(session.ThresholdTrigger(0.80)),
				session.WithAsync(true),
				session.WithCompactor(session.CompactorFunc(func(bgCtx context.Context, _ session.CompactState) (session.CompactOutput, error) {
					if compCalls.Add(1) == 1 {
						close(bgStarted)
					}
					select {
					case <-releaseBg:
						defer close(bgFinished)
						return session.CompactOutput{Summary: "parallel async summary"}, nil
					case <-bgCtx.Done():
						return session.CompactOutput{}, bgCtx.Err()
					}
				})),
			)},
		}, 10_000, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ag.Close()

		if _, err := ag.Run(ctx, axle.RunInput{
			SessionID: sid,
			Blocks:    []runtime.ContentBlock{runtime.TextBlock("turn 3 input")},
		}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-bgStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("background compaction never started")
		}

		// Start Turn 4 immediately while Turn 3's background compaction is running.
		turn4Done := make(chan *runtime.RunResult, 1)
		turn4Err := make(chan error, 1)
		go func() {
			res, rerr := ag.Run(ctx, axle.RunInput{
				SessionID: sid,
				Blocks:    []runtime.ContentBlock{runtime.TextBlock("turn 4 input")},
			})
			turn4Done <- res
			turn4Err <- rerr
		}()

		select {
		case <-turn4InModel:
		case <-time.After(2 * time.Second):
			t.Fatal("Turn 4 did not run in parallel with background compaction")
		}

		// Let background compaction finish while Turn 4 is still running (it must stage, not block).
		close(releaseBg)
		select {
		case <-bgFinished:
		case <-time.After(2 * time.Second):
			t.Fatal("background compaction did not finish")
		}
		// Give the goroutine a brief moment to stage its result while Turn 4 holds the lock.
		time.Sleep(30 * time.Millisecond)

		// Now let Turn 4 finish; it should flush the staged compaction without losing Turn 4's messages.
		close(releaseTurn4)
		res4 := <-turn4Done
		if err := <-turn4Err; err != nil {
			t.Fatalf("Turn 4 failed: %v", err)
		}
		if res4.Message.Text() != "turn 4" {
			t.Fatalf("unexpected Turn 4 reply: %q", res4.Message.Text())
		}

		recs, _ := st.Load(ctx, sid)
		last := recs[len(recs)-1]
		if last.Kind != runtime.RecordCompact || last.Summary != "parallel async summary" || last.KeepFrom == "" {
			t.Fatalf("expected staged async RecordCompact committed at tail, got %+v", last)
		}
		msgs := store.ProjectRecords(recs)
		var sawSummary, sawTurn4Input, sawTurn4Reply bool
		for _, m := range msgs {
			txt := m.Text()
			if strings.Contains(txt, "parallel async summary") {
				sawSummary = true
			}
			if strings.Contains(txt, "turn 4 input") {
				sawTurn4Input = true
			}
			if strings.Contains(txt, "turn 4") && m.Role == runtime.RoleAssistant {
				sawTurn4Reply = true
			}
		}
		if !sawSummary || !sawTurn4Input || !sawTurn4Reply {
			t.Fatalf("expected projected window to include checkpoint AND parallel turn 4 messages, got %+v", msgs)
		}
	})

	t.Run("close_cancels_and_waits_for_inflight_background_compaction", func(t *testing.T) {
		store := store.NewMemoryStore()
		sid, err := store.OpenOrCreate(ctx, "async-close", runtime.SessionMeta{})
		if err != nil {
			t.Fatal(err)
		}
		chunk := strings.Repeat("close-history ", 600)
		for _, r := range []runtime.Record{
			{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(chunk)}}},
			{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ack 1")}}},
			{ID: "u2", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(chunk)}}},
			{ID: "a2", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ack 2")}}},
		} {
			if err := store.Append(ctx, sid, r); err != nil {
				t.Fatal(err)
			}
		}

		bgStarted := make(chan struct{})
		var bgExited atomic.Bool

		prov := &scriptProvider{
			turns: [][]runtime.ModelEvent{
				{
					{Type: runtime.ModelEventTextDelta, Delta: "reply"},
					{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 7_000, OutputTokens: 20}},
					{Type: runtime.ModelEventDone, StopReason: "end_turn"},
				},
			},
		}
		ag, err := openCompactHarness(axle.Config{
			Model:     axle.ModelConfig{LLMProvider: prov},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session: axle.SessionConfig{Store: store, Engine: session.NewCompactionEngine(
				session.WithTrigger(session.ThresholdTrigger(0.80)),
				session.WithAsync(true),
				session.WithCompactor(session.CompactorFunc(func(bgCtx context.Context, _ session.CompactState) (session.CompactOutput, error) {
					close(bgStarted)
					<-bgCtx.Done()
					bgExited.Store(true)
					return session.CompactOutput{}, bgCtx.Err()
				})),
			)},
		}, 10_000, nil)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := ag.Run(ctx, axle.RunInput{
			SessionID: sid,
			Blocks:    []runtime.ContentBlock{runtime.TextBlock("trigger bg")},
		}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-bgStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("background compaction never started")
		}
		if err := ag.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if !bgExited.Load() {
			t.Fatal("expected Close to cancel and wait for in-flight background compaction to exit")
		}
	})
}

func TestAgentIdleTriggerAndMonotonicSeqAcrossCompactRotation(t *testing.T) {
	ctx := context.Background()
	// Default semantic rotation config (KeepCheckpoints=1, RotateIdleGap=12h + new day, MaxActiveBytes=4MiB).
	st, err := store.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sid := "ops-idle-rotate"
	if _, err := st.OpenOrCreate(ctx, sid, runtime.SessionMeta{Model: "mock/main"}); err != nil {
		t.Fatal(err)
	}

	// Seed 2 stale turns from yesterday (> 24h ago, guaranteed different calendar day AND >= 12h idle)
	// so IdleTrigger compacts AND strict new-day+idle rotation fires cleanly on Run 1.
	stale := time.Now().Add(-26 * time.Hour)
	seed := []runtime.Record{
		{ID: "u1", Seq: 2, Kind: runtime.RecordMessage, CreatedAt: stale, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Check host-01 memory")}}},
		{ID: "a1", Seq: 3, Kind: runtime.RecordMessage, CreatedAt: stale, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("host-01 memory at 61%")}}},
		{ID: "u2", Seq: 4, Kind: runtime.RecordMessage, CreatedAt: stale, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Check host-01 disk")}}},
		{ID: "a2", Seq: 5, Kind: runtime.RecordMessage, CreatedAt: stale, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("host-01 disk at 48%")}}},
	}
	for _, r := range seed {
		if err := st.Append(ctx, sid, r); err != nil {
			t.Fatal(err)
		}
	}

	var compactCalls int
	prov := &dynamicStreamProvider{
		fn: func(_ int, _ runtime.ModelRequest) ([]runtime.ModelEvent, error) {
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "All systems healthy."},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}, nil
		},
	}

	ag, err := axle.Open(context.Background(), axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov, Model: "mock/main"},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session: axle.SessionConfig{Store: st, Engine: session.NewCompactionEngine(
			session.WithTrigger(session.AnyTrigger(
				session.ThresholdTrigger(0.80),
				session.IdleTrigger(30*time.Minute, 0),
			)),
			session.WithCompactor(session.CompactorFunc(func(_ context.Context, st session.CompactState) (session.CompactOutput, error) {
				compactCalls++
				if st.IdleDuration < 30*time.Minute {
					t.Errorf("expected IdleDuration >= 30m, got %s", st.IdleDuration)
				}
				return session.CompactOutput{Summary: "Host-01 memory 61%, disk 48%."}, nil
			})),
		)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()

	// Run 1 (after 1h idle): pre-turn IdleTrigger compacts once and rotates u1/a1 into archive/000001.jsonl.
	if _, err := ag.Run(ctx, axle.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("Check host-01 CPU now")},
	}); err != nil {
		t.Fatalf("Run 1: %v", err)
	}
	if compactCalls != 1 {
		t.Fatalf("expected exactly 1 idle compaction call, got %d", compactCalls)
	}

	// Run 2 immediately after: session is active (idle ~0s), so IdleTrigger must NOT fire again.
	if _, err := ag.Run(ctx, axle.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("Follow up status")},
	}); err != nil {
		t.Fatalf("Run 2: %v", err)
	}
	if compactCalls != 1 {
		t.Fatalf("expected no compaction on active follow-up turn, got %d calls", compactCalls)
	}

	// Verify active log stayed small, preserved a non-empty KeepFrom tail,
	// and full timeline across archive + active has strictly monotonic Seq.
	active, err := st.Load(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	var compactRec *runtime.Record
	for i := range active {
		if active[i].Kind == runtime.RecordCompact {
			compactRec = &active[i]
		}
	}
	if compactRec == nil || compactRec.KeepFrom == "" {
		t.Fatalf("expected rotated active log to carry a RecordCompact with non-empty KeepFrom, got %+v", compactRec)
	}
	if compactRec.KeepFrom != "u2" {
		t.Fatalf("expected 2-turn idle compaction to preserve turn 2 (u2) verbatim, got KeepFrom=%q", compactRec.KeepFrom)
	}
	// store.LoadHistory returns the complete timeline across archives + active,
	// while store.Load remains bounded to the active file.
	full, err := st.LoadHistory(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) >= len(full) {
		t.Fatalf("expected active file (%d) strictly smaller than Agent.History (%d)", len(active), len(full))
	}
	if full[1].ID != "u1" {
		t.Fatalf("expected Agent.History to include rotated first turn u1, got %q", full[1].ID)
	}
	var prevSeq int64
	for i, r := range full {
		if i > 0 && r.Seq <= prevSeq {
			t.Fatalf("non-monotonic Seq across rotated archive+active at idx=%d id=%s: prev=%d cur=%d", i, r.ID, prevSeq, r.Seq)
		}
		prevSeq = r.Seq
	}
}

func TestPreTurnCompactionFeedsRunReminderAndStepCompactionUnlocksToolsSameStep(t *testing.T) {
	ctx := context.Background()

	t.Run("pre-turn compaction runs before RunReminder", func(t *testing.T) {
		store := store.NewMemoryStore()
		sid, _ := store.OpenOrCreate(ctx, "preturn-cue", runtime.SessionMeta{})
		stale := time.Now().Add(-2 * time.Hour)
		for _, r := range []runtime.Record{
			{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, CreatedAt: stale, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Old topic Alpha")}}},
			{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, CreatedAt: stale, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("Reply Alpha")}}},
			{ID: "u2", Seq: 3, Kind: runtime.RecordMessage, CreatedAt: stale, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Old topic Beta")}}},
			{ID: "a2", Seq: 4, Kind: runtime.RecordMessage, CreatedAt: stale, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("Reply Beta")}}},
		} {
			_ = store.Append(ctx, sid, r)
		}

		sawCompactedInReminder := false
		prov := &dynamicStreamProvider{
			fn: func(_ int, _ runtime.ModelRequest) ([]runtime.ModelEvent, error) {
				return []runtime.ModelEvent{
					{Type: runtime.ModelEventTextDelta, Delta: "ok"},
					{Type: runtime.ModelEventDone, StopReason: "end_turn"},
				}, nil
			},
		}
		ag, err := axle.Open(context.Background(), axle.Config{
			Model: axle.ModelConfig{LLMProvider: prov},
			Prompt: axle.PromptConfig{RunReminders: []runtime.Reminder{runtime.ReminderFunc(func(ctx context.Context, st runtime.ReminderState) (string, error) {
				recs, _ := store.Load(ctx, st.SessionID)
				if session.HasCompactedHistory(recs) {
					sawCompactedInReminder = true
					return "CUE_PRESENT", nil
				}
				return "", nil
			})}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session: axle.SessionConfig{Store: store, Engine: session.NewCompactionEngine(
				session.WithTrigger(session.IdleTrigger(30*time.Minute, 0)),
				session.WithCompactor(session.CompactorFunc(func(_ context.Context, _ session.CompactState) (session.CompactOutput, error) {
					return session.CompactOutput{Summary: "Compacted Alpha."}, nil
				})),
			)},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ag.Run(ctx, axle.RunInput{
			SessionID: sid,
			Blocks:    []runtime.ContentBlock{runtime.TextBlock("Revisiting Alpha")},
		}); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !sawCompactedInReminder {
			t.Fatal("expected RunReminder to observe post-compaction records on the same turn")
		}
	})

	t.Run("first-time in-step and overflow compaction unlocks dynamic tools on the same step", func(t *testing.T) {
		for _, mode := range []string{"in_step", "overflow"} {
			t.Run(mode, func(t *testing.T) {
				store := store.NewMemoryStore()
				sid, _ := store.OpenOrCreate(ctx, "unlock-"+mode, runtime.SessionMeta{})
				for _, r := range []runtime.Record{
					{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 1")}}},
					{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("reply 1")}}},
				} {
					_ = store.Append(ctx, sid, r)
				}

				dynamicRecall := runtime.ToolSourceFunc(func(ctx context.Context, sc runtime.ToolSourceState) ([]runtime.Tool, error) {
					recs, err := store.Load(ctx, sc.SessionID)
					if err != nil || !session.HasCompactedHistory(recs) {
						return nil, nil
					}
					return []runtime.Tool{compactStubTool{name: "recall_history"}}, nil
				})

				var sawRecallInModelReq bool
				prov := &dynamicStreamProvider{
					fn: func(call int, req runtime.ModelRequest) ([]runtime.ModelEvent, error) {
						if mode == "overflow" && call == 1 {
							return nil, overflowMockError{}
						}
						for _, ts := range req.Tools {
							if ts.Name == "recall_history" {
								sawRecallInModelReq = true
							}
						}
						return []runtime.ModelEvent{
							{Type: runtime.ModelEventTextDelta, Delta: "done"},
							{Type: runtime.ModelEventDone, StopReason: "end_turn"},
						}, nil
					},
				}

				engOpts := []session.CompactionOption{
					session.WithCompactor(session.CompactorFunc(func(_ context.Context, _ session.CompactState) (session.CompactOutput, error) {
						return session.CompactOutput{Summary: "Compacted turn 1."}, nil
					})),
				}
				if mode == "in_step" {
					engOpts = append(engOpts, session.WithTrigger(session.TriggerFunc(func(_ context.Context, st session.CompactState) (bool, string) {
						return len(st.Records) >= 2 && len(st.ProjectedMessages) >= 3, "in-step"
					})))
				}

				ag, err := axle.Open(context.Background(), axle.Config{
					Model:     axle.ModelConfig{LLMProvider: prov},
					Tools:     axle.ToolsConfig{Sources: []runtime.ToolSource{dynamicRecall}},
					Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
					Session:   axle.SessionConfig{Store: store, Engine: session.NewCompactionEngine(engOpts...)},
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := ag.Run(ctx, axle.RunInput{
					SessionID: sid,
					Blocks:    []runtime.ContentBlock{runtime.TextBlock("turn 2")},
				}); err != nil {
					t.Fatalf("Run (%s): %v", mode, err)
				}
				if !sawRecallInModelReq {
					t.Fatalf("expected recall_history unlocked in req.Tools on the same step (%s)", mode)
				}
			})
		}
	})
}

type compactStubTool struct{ name string }

func (t compactStubTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{Name: t.name, Description: "stub", ReadOnly: true}
}

func (t compactStubTool) Execute(_ context.Context, _ runtime.ToolCall) (runtime.ToolResult, error) {
	return runtime.ToolResult{Name: t.name, Content: "ok"}, nil
}

func TestProjectRecordsSkipsOlderCheckpointsWithinKeepFromRange(t *testing.T) {
	recs := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("question")}}},
		{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("step 1")}}},
		{ID: "c1", Seq: 3, Kind: runtime.RecordCompact, Summary: "stale checkpoint", KeepFrom: "u1"},
		{ID: "a2", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("step 2")}}},
		{ID: "c2", Seq: 5, Kind: runtime.RecordCompact, Summary: "latest checkpoint", KeepFrom: "u1"},
	}

	active := store.ActiveWindowRecords(recs)
	compactCount := 0
	for _, r := range active {
		if r.Kind == runtime.RecordCompact {
			compactCount++
			if r.ID != "c2" {
				t.Fatalf("ActiveWindowRecords leaked stale checkpoint %q: %+v", r.ID, active)
			}
		}
	}
	if compactCount != 1 {
		t.Fatalf("expected exactly 1 checkpoint in ActiveWindowRecords, got %d", compactCount)
	}

	msgs := store.ProjectRecords(recs)
	if len(msgs) != 4 {
		t.Fatalf("expected [c2, u1, a1, a2] (4 messages), got %d: %+v", len(msgs), msgs)
	}
	for i, m := range msgs {
		if strings.Contains(m.Text(), "stale checkpoint") {
			t.Fatalf("ProjectRecords leaked stale checkpoint at index %d: %q", i, m.Text())
		}
	}
	if !strings.Contains(msgs[0].Text(), "latest checkpoint") {
		t.Fatalf("expected latest checkpoint at index 0, got %q", msgs[0].Text())
	}
}

func TestRepeatedCompactionSameKeepFromDoesNotSpinOrLeakStaleCheckpoint(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	sid, err := st.OpenOrCreate(ctx, "repeat-compact", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	// Seed prior turn so initial compaction has history before u1.
	for _, r := range []runtime.Record{
		{ID: "u0", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("earlier turn")}}},
		{ID: "a0", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("earlier reply")}}},
	} {
		if err := st.Append(ctx, sid, r); err != nil {
			t.Fatal(err)
		}
	}

	var compactCalls atomic.Int32
	eng := session.NewCompactionEngine(
		session.WithTrigger(session.TriggerFunc(func(_ context.Context, _ session.CompactState) (bool, string) {
			return true, "always"
		})),
		session.WithCompactor(session.CompactorFunc(func(_ context.Context, st session.CompactState) (session.CompactOutput, error) {
			n := compactCalls.Add(1)
			return session.CompactOutput{Summary: fmt.Sprintf("summary-%d (records=%d)", n, len(st.Records))}, nil
		})),
	)
	svc := session.NewService(session.ServiceConfig{
		Store:  st,
		Engine: eng,
	})
	defer svc.Close()

	conv, release, err := svc.Open(ctx, sid, session.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	// Append only a single user message u1 for this turn.
	if err := conv.Append(ctx, runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("current turn")}}); err != nil {
		t.Fatal(err)
	}

	// Compaction 1 folds [u0, a0] into C1(KeepFrom=u1).
	if _, err := conv.MaybeCompact(ctx, runtime.Usage{InputTokens: 5000}); err != nil {
		t.Fatal(err)
	}
	if compactCalls.Load() != 1 {
		t.Fatalf("expected 1 compaction call, got %d", compactCalls.Load())
	}

	// Calling MaybeCompact again with NO new assistant steps must NOT spin on [C1] alone.
	if _, err := conv.MaybeCompact(ctx, runtime.Usage{InputTokens: 5000}); err != nil {
		t.Fatal(err)
	}
	if compactCalls.Load() != 1 {
		t.Fatalf("expected no-op on lone checkpoint without new messages, got %d calls", compactCalls.Load())
	}

	// Add multi-step tool loop inside the same turn without another RoleUser message.
	if err := conv.Append(ctx,
		runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("step 1")}},
		runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("step 2")}},
	); err != nil {
		t.Fatal(err)
	}
	// Compaction 2 must advance the tail (folding C1 + u1 + step 1 into C2) instead of keeping u1 forever.
	if _, err := conv.MaybeCompact(ctx, runtime.Usage{InputTokens: 9000}); err != nil {
		t.Fatal(err)
	}
	if compactCalls.Load() != 2 {
		t.Fatalf("expected 2nd compaction call to fold grown single-turn trace, got %d", compactCalls.Load())
	}

	msgs, err := conv.Messages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	checkpoints := 0
	for _, m := range msgs {
		if strings.HasPrefix(m.Text(), "[Conversation checkpoint]") {
			checkpoints++
		}
	}
	if checkpoints != 1 {
		t.Fatalf("expected exactly 1 checkpoint in projected messages, got %d: %+v", checkpoints, msgs)
	}
	if !strings.Contains(msgs[0].Text(), "summary-2") || msgs[len(msgs)-1].Text() != "step 2" {
		t.Fatalf("expected [summary-2, step 2], got %+v", msgs)
	}
}

func TestManualCompactDoesNotHoldSessionLockDuringCompactorOrEmit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	st := store.NewMemoryStore()
	sid, err := st.OpenOrCreate(ctx, "lock-free-compact", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []runtime.Record{
		{ID: "u1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 1")}}},
		{ID: "a1", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("reply 1")}}},
		{ID: "u2", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 2")}}},
	} {
		if err := st.Append(ctx, sid, r); err != nil {
			t.Fatal(err)
		}
	}

	var svc *session.Service
	var compactorEnteredLock, sinkEnteredLock atomic.Bool
	eng := session.NewCompactionEngine(
		session.WithCompactor(session.CompactorFunc(func(cctx context.Context, _ session.CompactState) (session.CompactOutput, error) {
			// Must NOT deadlock when acquiring the same session's lock during summarization.
			if err := svc.WithLock(cctx, sid, func() error {
				compactorEnteredLock.Store(true)
				return nil
			}); err != nil {
				return session.CompactOutput{}, err
			}
			return session.CompactOutput{Summary: "manual summary"}, nil
		})),
	)
	svc = session.NewService(session.ServiceConfig{
		Store:  st,
		Engine: eng,
	})
	defer svc.Close()

	runCtx := runtime.WithRunContext(ctx, runtime.RunInfo{SessionID: sid}, runtime.EventSinkFunc(func(ev runtime.Event) {
		if ev.Type == runtime.EventCompactEnd {
			if err := svc.WithLock(ctx, sid, func() error {
				sinkEnteredLock.Store(true)
				return nil
			}); err != nil {
				t.Errorf("EventSink WithLock deadlocked or failed: %v", err)
			}
		}
	}))

	sum, err := session.Compact(runCtx, session.CompactOptions{
		Service:   svc,
		SessionID: sid,
	})
	if err != nil {
		t.Fatalf("session.Compact: %v", err)
	}
	if sum != "manual summary" {
		t.Fatalf("unexpected summary: %q", sum)
	}
	if !compactorEnteredLock.Load() || !sinkEnteredLock.Load() {
		t.Fatalf("expected lock-free compactor (%v) and sink (%v)", compactorEnteredLock.Load(), sinkEnteredLock.Load())
	}

	// Seed another user turn so manual compaction has new history to compact:
	// 1. A non-conflicting concurrent message append (u3) must commit cleanly while
	//    preserving u3 verbatim in the active window (prefix-valid CAS).
	// 2. An intervening RecordCompact must be rejected so the window never regresses.
	if err := st.Append(ctx, sid, runtime.Record{
		ID:      "u2b",
		Kind:    runtime.RecordMessage,
		Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 2b")}},
	}); err != nil {
		t.Fatal(err)
	}
	parallelEng := session.NewCompactionEngine(
		session.WithCompactor(session.CompactorFunc(func(cctx context.Context, _ session.CompactState) (session.CompactOutput, error) {
			if err := st.Append(cctx, sid, runtime.Record{
				ID:      "u3",
				Kind:    runtime.RecordMessage,
				Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("concurrent turn")}},
			}); err != nil {
				return session.CompactOutput{}, err
			}
			return session.CompactOutput{Summary: "parallel-safe manual summary"}, nil
		})),
	)
	sum2, err := session.Compact(ctx, session.CompactOptions{
		Service:   svc,
		Engine:    parallelEng,
		SessionID: sid,
	})
	if err != nil || sum2 != "parallel-safe manual summary" {
		t.Fatalf("expected non-conflicting concurrent append to succeed, got (%q, %v)", sum2, err)
	}
	recsAfter, _ := st.Load(ctx, sid)
	var sawConcurrentTurn bool
	for _, m := range store.ProjectRecords(recsAfter) {
		if strings.Contains(m.Text(), "concurrent turn") {
			sawConcurrentTurn = true
		}
	}
	if !sawConcurrentTurn {
		t.Fatalf("expected concurrent turn u3 preserved verbatim after parallel manual compact")
	}

	if err := st.Append(ctx, sid, runtime.Record{
		ID:      "u4",
		Kind:    runtime.RecordMessage,
		Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 4")}},
	}); err != nil {
		t.Fatal(err)
	}
	casEng := session.NewCompactionEngine(
		session.WithCompactor(session.CompactorFunc(func(cctx context.Context, _ session.CompactState) (session.CompactOutput, error) {
			// Simulate an intervening compaction landing before commit.
			if err := st.Append(cctx, sid, runtime.Record{
				ID:       "cp-intervening",
				Kind:     runtime.RecordCompact,
				Summary:  "newer compaction",
				KeepFrom: "u4",
			}); err != nil {
				return session.CompactOutput{}, err
			}
			return session.CompactOutput{Summary: "stale summary"}, nil
		})),
	)
	_, err = session.Compact(ctx, session.CompactOptions{
		Service:   svc,
		Engine:    casEng,
		SessionID: sid,
	})
	if err == nil || !strings.Contains(err.Error(), "changed during compaction") {
		t.Fatalf("expected prefix CAS conflict error on intervening RecordCompact, got %v", err)
	}
}
