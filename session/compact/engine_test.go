package compact_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/session/compact"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/tool/dispatch"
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

func TestForceCompactRuleFallbackWhenCompactorFailsOrNil(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name      string
		compactor compact.Compactor
	}{
		{name: "nil_compactor", compactor: nil},
		{name: "failing_compactor", compactor: compact.CompactorFunc(func(context.Context, compact.State) (compact.Output, error) {
			return compact.Output{}, errors.New("upstream rate limited")
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := runtime.NewEphemeralStore()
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
			var engOpts []compact.Option
			if tc.compactor != nil {
				engOpts = append(engOpts, compact.WithCompactor(tc.compactor))
			}
			ag, err := runtime.New(
				runtime.WithLLMProvider(prov),
				runtime.WithSessionStore(st),
				runtime.WithSessionEngine(compact.NewEngine(engOpts...)),
				runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
					switch ev.Type {
					case runtime.EventCompactStart:
						compactStarts++
					case runtime.EventCompactEnd:
						compactEnds++
					}
				})),
			)
			if err != nil {
				t.Fatal(err)
			}
			res, err := ag.Run(ctx, runtime.RunInput{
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
		store := runtime.NewEphemeralStore()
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
		ag, err := runtime.New(
			runtime.WithLLMProvider(prov),
			runtime.WithPromptComposer(prompt.Static("STATIC_INSTRUCTIONS")),
			runtime.WithContextWindow(10_000),
			runtime.WithSessionStore(store),
			runtime.WithSessionEngine(compact.NewEngine(
				compact.WithTrigger(compact.ThresholdTrigger(0.80)),
				compact.WithAsync(true),
				compact.WithCompactor(compact.CompactorFunc(func(bgCtx context.Context, st compact.State) (compact.Output, error) {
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
						return compact.Output{}, bgCtx.Err()
					}
					return compact.Output{Summary: "async warm checkpoint"}, nil
				})),
			)),
		)
		if err != nil {
			t.Fatal(err)
		}

		// Run must return immediately even though the background compactor is blocked on `release`.
		res, err := ag.Run(ctx, runtime.RunInput{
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

	t.Run("next_run_cancels_stale_background_compaction_without_blocking", func(t *testing.T) {
		store := runtime.NewEphemeralStore()
		sid, err := store.OpenOrCreate(ctx, "async-cancel", runtime.SessionMeta{})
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
			if err := store.Append(ctx, sid, r); err != nil {
				t.Fatal(err)
			}
		}

		bgStarted := make(chan struct{})
		bgCancelled := make(chan struct{})
		var compCalls atomic.Int32

		prov := &scriptProvider{
			turns: [][]runtime.ModelEvent{
				{
					{Type: runtime.ModelEventTextDelta, Delta: "turn 3"},
					{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 7_000, OutputTokens: 20}},
					{Type: runtime.ModelEventDone, StopReason: "end_turn"},
				},
				{
					{Type: runtime.ModelEventTextDelta, Delta: "turn 4"},
					{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 1_000, OutputTokens: 20}},
					{Type: runtime.ModelEventDone, StopReason: "end_turn"},
				},
			},
		}
		ag, err := runtime.New(
			runtime.WithLLMProvider(prov),
			runtime.WithContextWindow(10_000),
			runtime.WithSessionStore(store),
			runtime.WithSessionEngine(compact.NewEngine(
				compact.WithTrigger(compact.ThresholdTrigger(0.80)),
				compact.WithAsync(true),
				compact.WithCompactor(compact.CompactorFunc(func(bgCtx context.Context, _ compact.State) (compact.Output, error) {
					if compCalls.Add(1) == 1 {
						close(bgStarted)
					}
					<-bgCtx.Done()
					select {
					case <-bgCancelled:
					default:
						close(bgCancelled)
					}
					return compact.Output{}, bgCtx.Err()
				})),
			)),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer ag.Close()

		if _, err := ag.Run(ctx, runtime.RunInput{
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

		// Turn 4 starts immediately while Turn 3's background compaction is still blocked.
		res4, err := ag.Run(ctx, runtime.RunInput{
			SessionID: sid,
			Blocks:    []runtime.ContentBlock{runtime.TextBlock("turn 4 input")},
		})
		if err != nil {
			t.Fatalf("Turn 4 failed: %v", err)
		}
		if res4.Message.Text() != "turn 4" {
			t.Fatalf("unexpected Turn 4 reply: %q", res4.Message.Text())
		}
		select {
		case <-bgCancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("expected Turn 4 to cancel stale background compaction")
		}
	})

	t.Run("close_cancels_and_waits_for_inflight_background_compaction", func(t *testing.T) {
		store := runtime.NewEphemeralStore()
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
		ag, err := runtime.New(
			runtime.WithLLMProvider(prov),
			runtime.WithContextWindow(10_000),
			runtime.WithSessionStore(store),
			runtime.WithSessionEngine(compact.NewEngine(
				compact.WithTrigger(compact.ThresholdTrigger(0.80)),
				compact.WithAsync(true),
				compact.WithCompactor(compact.CompactorFunc(func(bgCtx context.Context, _ compact.State) (compact.Output, error) {
					close(bgStarted)
					<-bgCtx.Done()
					bgExited.Store(true)
					return compact.Output{}, bgCtx.Err()
				})),
			)),
		)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := ag.Run(ctx, runtime.RunInput{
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

	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithModel("mock/main"),
		runtime.WithSessionStore(st),
		runtime.WithSessionEngine(compact.NewEngine(
			compact.WithTrigger(compact.AnyTrigger(
				compact.ThresholdTrigger(0.80),
				compact.IdleTrigger(30*time.Minute, 0),
			)),
			compact.WithCompactor(compact.CompactorFunc(func(_ context.Context, st compact.State) (compact.Output, error) {
				compactCalls++
				if st.IdleDuration < 30*time.Minute {
					t.Errorf("expected IdleDuration >= 30m, got %s", st.IdleDuration)
				}
				return compact.Output{Summary: "Host-01 memory 61%, disk 48%."}, nil
			})),
		)),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()

	// Run 1 (after 1h idle): pre-turn IdleTrigger compacts once and rotates u1/a1 into archive/000001.jsonl.
	if _, err := ag.Run(ctx, runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("Check host-01 CPU now")},
	}); err != nil {
		t.Fatalf("Run 1: %v", err)
	}
	if compactCalls != 1 {
		t.Fatalf("expected exactly 1 idle compaction call, got %d", compactCalls)
	}

	// Run 2 immediately after: session is active (idle ~0s), so IdleTrigger must NOT fire again.
	if _, err := ag.Run(ctx, runtime.RunInput{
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
		store := runtime.NewEphemeralStore()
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
		ag, err := runtime.New(
			runtime.WithLLMProvider(prov),
			runtime.WithSessionStore(store),
			runtime.WithSessionEngine(compact.NewEngine(
				compact.WithTrigger(compact.IdleTrigger(30*time.Minute, 0)),
				compact.WithCompactor(compact.CompactorFunc(func(_ context.Context, _ compact.State) (compact.Output, error) {
					return compact.Output{Summary: "Compacted Alpha."}, nil
				})),
			)),
			runtime.WithRunReminders(runtime.ReminderFunc(func(_ context.Context, st runtime.ReminderState) (string, error) {
				if session.HasCompactedHistory(st.Records) {
					sawCompactedInReminder = true
					return "CUE_PRESENT", nil
				}
				return "", nil
			})),
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ag.Run(ctx, runtime.RunInput{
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
				store := runtime.NewEphemeralStore()
				sid, _ := store.OpenOrCreate(ctx, "unlock-"+mode, runtime.SessionMeta{})
				for _, r := range []runtime.Record{
					{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 1")}}},
					{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("reply 1")}}},
				} {
					_ = store.Append(ctx, sid, r)
				}

				dynamicRecall := runtime.ToolSourceFunc(func(ctx context.Context, sc runtime.ToolSourceState) ([]runtime.Tool, error) {
					st := sc.Store
					if st == nil {
						st = store
					}
					recs, err := st.Load(ctx, sc.SessionID)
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

				engOpts := []compact.Option{
					compact.WithCompactor(compact.CompactorFunc(func(_ context.Context, _ compact.State) (compact.Output, error) {
						return compact.Output{Summary: "Compacted turn 1."}, nil
					})),
				}
				if mode == "in_step" {
					engOpts = append(engOpts, compact.WithTrigger(compact.TriggerFunc(func(_ context.Context, st compact.State) (bool, string) {
						return len(st.Records) >= 2 && len(st.ProjectedMessages) >= 3, "in-step"
					})))
				}

				ag, err := runtime.New(
					runtime.WithToolDispatcher(dispatch.New()),
					runtime.WithLLMProvider(prov),
					runtime.WithSessionStore(store),
					runtime.WithToolSources(dynamicRecall),
					runtime.WithSessionEngine(compact.NewEngine(engOpts...)),
				)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := ag.Run(ctx, runtime.RunInput{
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
