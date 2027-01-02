package session_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/session/store"
)

type stubProvider struct {
	reqs []runtime.ModelRequest
	fn   func(call int, req runtime.ModelRequest) ([]runtime.ModelEvent, error)
}

func (p *stubProvider) ID() string { return "stub" }

func (p *stubProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	idx := len(p.reqs)
	p.reqs = append(p.reqs, req)
	evs, err := p.fn(idx, req)
	if err != nil {
		return nil, err
	}
	return &stubStream{evs: evs}, nil
}

type stubStream struct {
	evs []runtime.ModelEvent
	pos int
}

func (s *stubStream) Next() (runtime.ModelEvent, error) {
	if s.pos >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.pos]
	s.pos++
	return ev, nil
}

func (s *stubStream) Close() error { return nil }

func TestStandaloneHistoryExistsForkAndCompact(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()

	ok, err := session.Exists(ctx, st, "missing")
	if err != nil || ok {
		t.Fatalf("Exists(missing) = (%v, %v), want (false, nil)", ok, err)
	}

	sid, err := st.OpenOrCreate(ctx, "s1", runtime.SessionMeta{Model: "mock/main"})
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

	ok, err = session.Exists(ctx, st, sid)
	if err != nil || !ok {
		t.Fatalf("Exists(s1) = (%v, %v), want (true, nil)", ok, err)
	}
	recs, err := session.History(ctx, st, sid)
	if err != nil || len(recs) < 4 {
		t.Fatalf("History(s1) = (%d recs, %v), want >=4", len(recs), err)
	}

	// Standalone Fork (at u1 prefix) without any Agent.
	forkID, err := session.Fork(ctx, session.ForkOptions{
		Store:           st,
		SourceSessionID: sid,
		AtRecordID:      "a1",
		NewSessionID:    "s1-fork",
	})
	if err != nil || forkID != "s1-fork" {
		t.Fatalf("Fork = (%q, %v), want (s1-fork, nil)", forkID, err)
	}
	forkRecs, err := session.History(ctx, st, forkID)
	if err != nil {
		t.Fatal(err)
	}
	var msgCount int
	var sawForkOrigin bool
	for _, r := range forkRecs {
		if r.Kind == runtime.RecordMessage {
			msgCount++
		}
		if r.ForkedFrom != nil && r.ForkedFrom.SessionID == sid && r.ForkedFrom.RecordID == "a1" {
			sawForkOrigin = true
		}
	}
	if msgCount != 2 || !sawForkOrigin {
		t.Fatalf("unexpected fork timeline: msgs=%d sawOrigin=%v", msgCount, sawForkOrigin)
	}

	// Standalone Compact without any Agent.
	prov := &stubProvider{
		fn: func(_ int, _ runtime.ModelRequest) ([]runtime.ModelEvent, error) {
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "## Active Goal & Current State\n- Offline compacted."},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}, nil
		},
	}
	summary, err := session.Compact(ctx, session.CompactOptions{
		Store:       st,
		SessionID:   sid,
		ModelClient: llmprovider.NewModel(prov, nil),
		Model:       "mock/cheap",
	})
	if err != nil || !strings.Contains(summary, "Offline compacted") {
		t.Fatalf("Compact = (%q, %v)", summary, err)
	}
	if len(prov.reqs) != 1 || prov.reqs[0].Model != "mock/cheap" {
		t.Fatalf("unexpected compact request: %+v", prov.reqs)
	}
}

func TestCompactWithAgentReusesCacheWarmPrefixAndRejectsSuspended(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	sid, err := st.OpenOrCreate(ctx, "manual-warm", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 1")}}},
		{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("reply 1")}}},
	} {
		if err := st.Append(ctx, sid, r); err != nil {
			t.Fatal(err)
		}
	}

	prov := &stubProvider{
		fn: func(_ int, _ runtime.ModelRequest) ([]runtime.ModelEvent, error) {
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "## Active Goal & Current State\n- Compacted."},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}, nil
		},
	}
	h, err := axle.Open(ctx, axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov, Model: "mock/main"},
		Prompt:    axle.PromptConfig{Composer: prompt.Static("MANUAL_STATIC_PREFIX")},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session: axle.SessionConfig{
			Store:  st,
			Engine: session.NewCompactionEngine(session.WithCompactor(&session.SummaryCompactor{})),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// Seed cached prefix on the service by simulating one turn's observed prefix (or opening & running).
	conv, rel, err := h.SessionService().Open(ctx, sid, session.OpenOptions{Model: "mock/main"})
	if err != nil {
		t.Fatal(err)
	}
	conv.ObserveStep(runtime.SystemPrompt{StaticPrefix: "MANUAL_STATIC_PREFIX"}, nil, runtime.Usage{})
	rel()

	// 1. Same model (empty override) must reuse warm prefix (System + ProjectedMessages + Ephemeral tail).
	if _, err := session.Compact(ctx, session.CompactOptions{Service: h.SessionService(), SessionID: sid}); err != nil {
		t.Fatalf("Compact same model: %v", err)
	}
	if len(prov.reqs) != 1 {
		t.Fatalf("expected 1 model request, got %d", len(prov.reqs))
	}
	sameReq := prov.reqs[0]
	if !strings.Contains(sameReq.System.StaticPrefix, "MANUAL_STATIC_PREFIX") {
		t.Fatalf("expected main System StaticPrefix reused on manual compact, got %q", sameReq.System.StaticPrefix)
	}
	if len(sameReq.Messages) != 3 || !sameReq.Messages[2].Ephemeral {
		t.Fatalf("expected 2 projected messages + 1 ephemeral compaction prompt, got %d msgs", len(sameReq.Messages))
	}

	// 2. Explicit different model override must skip cache-warm and use standalone transcript mode.
	if err := st.Append(ctx, sid, runtime.Record{
		ID:      "u3",
		Seq:     10,
		Kind:    runtime.RecordMessage,
		Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 3")}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := session.Compact(ctx, session.CompactOptions{Service: h.SessionService(), SessionID: sid, Model: "mock/cheap"}); err != nil {
		t.Fatalf("Compact different model: %v", err)
	}
	if len(prov.reqs) != 2 {
		t.Fatalf("expected 2 model requests, got %d", len(prov.reqs))
	}
	diffReq := prov.reqs[1]
	if strings.Contains(diffReq.System.StaticPrefix, "MANUAL_STATIC_PREFIX") {
		t.Fatalf("expected standalone compact prompt for different model, got main system prefix")
	}
	if len(diffReq.Messages) != 1 || diffReq.Messages[0].Ephemeral {
		t.Fatalf("expected single transcript user message for different model, got %+v", diffReq.Messages)
	}

	// 3. Suspended session must reject manual compaction with runtime.ErrSessionSuspended.
	if err := st.Append(ctx, sid, runtime.Record{
		ID:      "susp-1",
		Seq:     99,
		Kind:    runtime.RecordSuspend,
		Pending: &runtime.PendingBatch{Action: runtime.PendingAction{Token: "tok-1"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := session.Compact(ctx, session.CompactOptions{Service: h.SessionService(), SessionID: sid}); !errors.Is(err, runtime.ErrSessionSuspended) {
		t.Fatalf("expected ErrSessionSuspended, got %v", err)
	}
}

type noManualEngine struct{}

func (noManualEngine) Project(context.Context, []runtime.Record) ([]runtime.Message, error) {
	return nil, nil
}
func (noManualEngine) MaybeCompact(_ context.Context, req session.CompactRequest) ([]runtime.Record, *runtime.Usage, error) {
	return req.Records, nil, nil
}
func (noManualEngine) ForceCompact(_ context.Context, req session.CompactRequest, _ string) ([]runtime.Record, *runtime.Usage, error) {
	return req.Records, nil, nil
}

func TestCompactRejectsEngineWithoutManualCompactor(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	sid, err := st.OpenOrCreate(ctx, "no-manual", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = session.Compact(ctx, session.CompactOptions{
		Store:     st,
		Engine:    noManualEngine{},
		SessionID: sid,
	})
	if err == nil || !strings.Contains(err.Error(), "does not support manual compaction") {
		t.Fatalf("expected unsupported manual compaction error, got %v", err)
	}
}

type readOnlyStore struct{}

func (readOnlyStore) OpenOrCreate(_ context.Context, id string, _ runtime.SessionMeta) (string, error) {
	return id, nil
}
func (readOnlyStore) Append(context.Context, string, runtime.Record) error   { return nil }
func (readOnlyStore) Load(context.Context, string) ([]runtime.Record, error) { return nil, nil }

func TestDeleteStandaloneAndWithAgent(t *testing.T) {
	ctx := context.Background()

	// 1. Standalone delete on store.MemoryStore.
	mem := store.NewMemoryStore()
	sid, err := mem.OpenOrCreate(ctx, "mem-1", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Append(ctx, sid, runtime.Record{
		ID:      "u1",
		Seq:     1,
		Kind:    runtime.RecordMessage,
		Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := session.Delete(ctx, session.DeleteOptions{Store: mem, SessionID: sid}); err != nil {
		t.Fatalf("session.Delete(mem): %v", err)
	}
	if ok, err := session.Exists(ctx, mem, sid); err != nil || ok {
		t.Fatalf("Exists after delete = (%v, %v), want (false, nil)", ok, err)
	}
	if err := session.Delete(ctx, session.DeleteOptions{Store: mem, SessionID: sid}); !errors.Is(err, fs.ErrNotExist) || !os.IsNotExist(err) {
		t.Fatalf("delete missing from mem = %v, want fs.ErrNotExist", err)
	}

	// 2. Agent-coordinated delete on persistent JSONLStore (inherits Agent.SessionStore).
	jsonl, err := store.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	persistedID, err := jsonl.OpenOrCreate(ctx, "disk-1", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	svc := session.NewService(session.ServiceConfig{
		Store:  jsonl,
		Engine: session.NewCompactionEngine(),
	})
	if err := session.Delete(ctx, session.DeleteOptions{Service: svc, SessionID: persistedID}); err != nil {
		t.Fatalf("session.Delete(service+jsonl): %v", err)
	}
	if ok, err := session.Exists(ctx, jsonl, persistedID); err != nil || ok {
		t.Fatalf("Exists after jsonl delete = (%v, %v), want (false, nil)", ok, err)
	}
	if err := session.Delete(ctx, session.DeleteOptions{Service: svc, SessionID: persistedID}); !errors.Is(err, fs.ErrNotExist) || !os.IsNotExist(err) {
		t.Fatalf("delete missing from jsonl = %v, want fs.ErrNotExist", err)
	}

	// 3. Error cases: empty session id, missing store, non-Deleter store.
	if err := session.Delete(ctx, session.DeleteOptions{Store: mem}); err == nil || !strings.Contains(err.Error(), "session id is required") {
		t.Fatalf("expected session id required, got %v", err)
	}
	if err := session.Delete(ctx, session.DeleteOptions{SessionID: "x"}); err == nil || !strings.Contains(err.Error(), "store is required") {
		t.Fatalf("expected store required, got %v", err)
	}
	if err := session.Delete(ctx, session.DeleteOptions{Store: readOnlyStore{}, SessionID: "x"}); err == nil || !strings.Contains(err.Error(), "does not support delete") {
		t.Fatalf("expected unsupported delete error, got %v", err)
	}
}

func TestServiceOpenMustExistRejectsMissingAndTrimsSessionID(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := session.NewService(session.ServiceConfig{
		Store:  st,
		Engine: session.NewCompactionEngine(),
	})

	if _, _, err := svc.Open(ctx, "does-not-exist", session.OpenOptions{MustExist: true}); !errors.Is(err, store.ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound for missing MustExist session, got %v", err)
	}
	if ok, err := session.Exists(ctx, st, "does-not-exist"); err != nil || ok {
		t.Fatalf("MustExist failure must not create session file: exists=%v err=%v", ok, err)
	}

	conv, release, err := svc.Open(ctx, "  trimmed-id  ", session.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if conv.SessionID() != "trimmed-id" {
		release()
		t.Fatalf("expected trimmed session ID, got %q", conv.SessionID())
	}
	release()

	conv2, release2, err := svc.Open(ctx, "  trimmed-id  ", session.OpenOptions{MustExist: true})
	if err != nil {
		t.Fatalf("expected MustExist to open existing trimmed session: %v", err)
	}
	if conv2.SessionID() != "trimmed-id" {
		release2()
		t.Fatalf("expected trimmed session ID on MustExist, got %q", conv2.SessionID())
	}
	release2()
}
