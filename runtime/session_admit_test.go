package runtime

import (
	"context"
	"errors"
	"testing"
	"time"
)

type nopProvider struct{}

func (nopProvider) ID() string { return "nop" }
func (nopProvider) Stream(context.Context, ModelRequest) (ModelStream, error) {
	return nil, errors.New("unused")
}

type trackingAsyncEngine struct {
	passthroughSessionEngine
	cancelled []string
	asyncOn   bool
}

func (e *trackingAsyncEngine) ScheduleAsync(context.Context, SessionCompactRequest) {}
func (e *trackingAsyncEngine) CancelAsync(sessionID string) {
	e.cancelled = append(e.cancelled, sessionID)
}
func (e *trackingAsyncEngine) SetAsync(enabled bool) { e.asyncOn = enabled }

type aliasStore struct {
	inner SessionStore
	alias map[string]string
}

func (s *aliasStore) OpenOrCreate(ctx context.Context, sessionID string, meta SessionMeta) (string, error) {
	if mapped, ok := s.alias[sessionID]; ok {
		sessionID = mapped
	}
	return s.inner.OpenOrCreate(ctx, sessionID, meta)
}

func (s *aliasStore) Append(ctx context.Context, sessionID string, rec Record) error {
	return s.inner.Append(ctx, sessionID, rec)
}

func (s *aliasStore) Load(ctx context.Context, sessionID string) ([]Record, error) {
	return s.inner.Load(ctx, sessionID)
}

func TestEnterSessionCancelsAsyncCompactFromEngine(t *testing.T) {
	eng := &trackingAsyncEngine{}
	ag, err := New(WithLLMProvider(nopProvider{}), WithSessionEngine(eng))
	if err != nil {
		t.Fatal(err)
	}
	release, err := ag.enterSession(context.Background(), "sess-1")
	if err != nil {
		t.Fatal(err)
	}
	release()
	if len(eng.cancelled) != 1 || eng.cancelled[0] != "sess-1" {
		t.Fatalf("CancelAsync calls = %v, want [sess-1]", eng.cancelled)
	}
	ag.SetAsyncCompaction(true)
	if !eng.asyncOn {
		t.Fatal("SetAsyncCompaction should reach the SessionEngine")
	}
}

func TestAdmitSessionRebindsLockWhenStoreAssignsID(t *testing.T) {
	inner := NewEphemeralStore()
	store := &aliasStore{inner: inner, alias: map[string]string{"alias": "real-id"}}
	ag, err := New(WithLLMProvider(nopProvider{}), WithSessionStore(store))
	if err != nil {
		t.Fatal(err)
	}

	sessionID, _, _, release, err := ag.admitSession(context.Background(), store, "alias", SessionMeta{}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if sessionID != "real-id" {
		t.Fatalf("sessionID = %q, want real-id", sessionID)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := ag.gate.lock(ctx, "real-id"); err == nil {
		t.Fatal("expected assigned session lock to be held after admit")
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel2()
	unlock, err := ag.gate.lock(ctx2, "alias")
	if err != nil {
		t.Fatalf("requested alias lock should be released after rebind: %v", err)
	}
	unlock()
}

func TestNewCompactRequestSharesLiveAgentFields(t *testing.T) {
	ag, err := New(WithLLMProvider(nopProvider{}), WithModel("mock/main"), WithContextWindow(1234))
	if err != nil {
		t.Fatal(err)
	}
	manual, err := ag.BuildCompactRequest(context.Background(), "sess-1", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	loopReq := ag.newCompactRequest(context.Background(), ag.sessions, "sess-1", 3, "mock/main", SystemPrompt{}, nil, nil, nil)
	if manual.ContextWindow != 1234 || loopReq.ContextWindow != 1234 {
		t.Fatalf("ContextWindow manual=%d loop=%d", manual.ContextWindow, loopReq.ContextWindow)
	}
	if manual.MaxTokens != loopReq.MaxTokens || manual.Model != loopReq.Model {
		t.Fatalf("shared model fields drifted: manual=%+v loop=%+v", manual, loopReq)
	}
	if manual.Stream == nil || loopReq.Stream == nil || manual.AcquireLock == nil || loopReq.AcquireLock == nil {
		t.Fatal("expected shared Stream and AcquireLock on both compact requests")
	}
	if !manual.SameModel {
		t.Fatal("BuildCompactRequest should mark SameModel when using the Agent model")
	}
	if loopReq.Step != 3 {
		t.Fatalf("loop step = %d, want 3", loopReq.Step)
	}
}
