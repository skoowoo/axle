package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/cmd/axle/internal/host"
	"github.com/skoowoo/axle/runtime"
	sessionstore "github.com/skoowoo/axle/session/store"
)

func TestResolveCLISessionIDPrefixReuseAndCreate(t *testing.T) {
	store, err := sessionstore.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	full1 := "fef5d24f-9e7a-4111-aaaa-111111111111"
	full2 := "fef5d24f-8b00-4222-bbbb-222222222222"
	if _, err := store.OpenOrCreate(ctx, full1, runtime.SessionMeta{}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenOrCreate(ctx, full2, runtime.SessionMeta{}); err != nil {
		t.Fatal(err)
	}

	svc := host.NewSessionService(store)

	// Passing the 12-char short ID printed by `axle sessions list` must resolve to the existing full UUID.
	got, err := svc.ResolveSessionID(ctx, "fef5d24f-9e7", "", false)
	if err != nil || got != full1 {
		t.Fatalf("ResolveSessionID(short prefix) = (%q, %v), want %q", got, err, full1)
	}

	// Passing an unknown custom session ID preserves it so callers can pre-allocate new session IDs.
	got, err = svc.ResolveSessionID(ctx, "my-custom-session", "", false)
	if err != nil || got != "my-custom-session" {
		t.Fatalf("ResolveSessionID(new custom) = (%q, %v), want my-custom-session", got, err)
	}

	// Passing an ambiguous prefix returns an error instead of creating a duplicate session.
	if _, err := svc.ResolveSessionID(ctx, "fef5d24f", "", false); !errors.Is(err, sessionstore.ErrAmbiguousSessionID) {
		t.Fatalf("expected ErrAmbiguousSessionID, got %v", err)
	}
}

func TestRenderSessionsListDisambiguatesCollidingShortIDs(t *testing.T) {
	now := time.Now()
	list := []sessionstore.SessionInfo{
		{ID: "fef5d24f-9e7", Preview: "short accidental", UpdatedAt: now},
		{ID: "fef5d24f-9e7a-4111-aaaa-111111111111", Preview: "full uuid", UpdatedAt: now.Add(-time.Minute)},
		{ID: "2989096e-6f91-4222-bbbb-222222222222", Preview: "unique uuid", UpdatedAt: now.Add(-2 * time.Minute)},
	}
	var buf bytes.Buffer
	renderSessionsList(&buf, list, false, 100)
	out := buf.String()

	if !strings.Contains(out, "fef5d24f-9e7a-4111-aaaa-111111111111") {
		t.Fatalf("expected colliding full UUID to be expanded in list output:\n%s", out)
	}
	if !strings.Contains(out, "2989096e-6f9") || strings.Contains(out, "2989096e-6f91-4222") {
		t.Fatalf("expected non-colliding UUID to stay compact 12-char shortID:\n%s", out)
	}
	// Oldest session should appear first, newest session at the bottom right above the prompt.
	idxOldest := strings.Index(out, "unique uuid")
	idxMiddle := strings.Index(out, "full uuid")
	idxNewest := strings.Index(out, "short accidental")
	if !(idxOldest >= 0 && idxOldest < idxMiddle && idxMiddle < idxNewest) {
		t.Fatalf("expected oldest-to-newest display order (newest at bottom), got:\n%s", out)
	}
}

func TestSessionsMultiDeleteAndVerboseShow(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("AXLE_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	t.Setenv("AXLE_DATA_DIR", dataDir)

	store, err := sessionstore.NewJSONLStore(filepath.Join(dataDir, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id1, err := store.OpenOrCreate(ctx, "sess-alpha-1111", runtime.SessionMeta{Model: "mock/m1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Append(ctx, id1, runtime.Record{
		ID:   "r1",
		Kind: runtime.RecordMessage,
		Message: &runtime.Message{
			Role: runtime.RoleAssistant,
			Blocks: []runtime.ContentBlock{
				runtime.ThoughtBlock("internal plan"),
				runtime.TextBlock("Hello world"),
				{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "t1", Name: "read", Content: "file body"}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	id2, err := store.OpenOrCreate(ctx, "sess-beta-2222", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	code := executeWithIO(ctx, []string{"sessions", "show", "sess-alpha", "-v"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitOK || errBuf.Len() != 0 {
		t.Fatalf("sessions show -v failed: code=%d stderr=%q", code, errBuf.String())
	}
	for _, want := range []string{"mock/m1", "[thought] internal plan", "Hello world", "[tool_result] read (ok): file body"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("sessions show -v missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	errBuf.Reset()
	code = executeWithIO(ctx, []string{"sessions", "rm", "sess-alpha", "sess-beta", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitOK || errBuf.Len() != 0 {
		t.Fatalf("sessions rm multiple failed: code=%d stderr=%q", code, errBuf.String())
	}
	var delResp struct {
		OK      bool     `json:"ok"`
		Deleted []string `json:"deleted"`
	}
	if err := json.Unmarshal(out.Bytes(), &delResp); err != nil || !delResp.OK || len(delResp.Deleted) != 2 || delResp.Deleted[0] != id1 || delResp.Deleted[1] != id2 {
		t.Fatalf("unexpected multi-delete json: %q", out.String())
	}
}

func TestSessionsShowIncludesRotatedArchives(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("AXLE_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	t.Setenv("AXLE_DATA_DIR", dataDir)

	store, err := sessionstore.NewJSONLStore(filepath.Join(dataDir, "sessions"), sessionstore.WithRotation(sessionstore.RotationConfig{
		KeepCheckpoints: 1,
		RotateIdleGap:   -1,
		MaxActiveBytes:  -1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sid, err := store.OpenOrCreate(ctx, "sess-rot-show", runtime.SessionMeta{Model: "mock/m1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range []runtime.Record{
		{ID: "u1", Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("ARCHIVED_TURN_ONE")}}},
		{ID: "a1", Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ARCHIVED_REPLY_ONE")}}},
		{ID: "u2", Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("TURN_TWO")}}},
		{ID: "cp1", Kind: runtime.RecordCompact, Summary: "summary one", KeepFrom: "u2"},
		{ID: "u3", Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("ACTIVE_TURN_THREE")}}},
		{ID: "cp2", Kind: runtime.RecordCompact, Summary: "summary two", KeepFrom: "u3"},
	} {
		if err := store.Append(ctx, sid, rec); err != nil {
			t.Fatal(err)
		}
	}

	var out, errBuf bytes.Buffer
	code := executeWithIO(ctx, []string{"sessions", "show", sid}, strings.NewReader(""), &out, &errBuf)
	if code != ExitOK || errBuf.Len() != 0 {
		t.Fatalf("sessions show failed: code=%d stderr=%q", code, errBuf.String())
	}
	for _, want := range []string{"ARCHIVED_TURN_ONE", "ARCHIVED_REPLY_ONE", "ACTIVE_TURN_THREE"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("sessions show missing %q after rotation:\n%s", want, out.String())
		}
	}
}
