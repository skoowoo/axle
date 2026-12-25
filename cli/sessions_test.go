package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
)

func TestResolveCLISessionIDPrefixReuseAndCreate(t *testing.T) {
	store, err := session.NewJSONLStore(t.TempDir())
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

	// Passing the 12-char short ID printed by `axle sessions list` must resolve to the existing full UUID.
	got, err := resolveCLISessionID(ctx, store, "fef5d24f-9e7", "", false)
	if err != nil || got != full1 {
		t.Fatalf("resolveCLISessionID(short prefix) = (%q, %v), want %q", got, err, full1)
	}

	// Passing an unknown custom session ID preserves it so callers can pre-allocate new session IDs.
	got, err = resolveCLISessionID(ctx, store, "my-custom-session", "", false)
	if err != nil || got != "my-custom-session" {
		t.Fatalf("resolveCLISessionID(new custom) = (%q, %v), want my-custom-session", got, err)
	}

	// Passing an ambiguous prefix returns an error instead of creating a duplicate session.
	if _, err := resolveCLISessionID(ctx, store, "fef5d24f", "", false); !errors.Is(err, session.ErrAmbiguousSessionID) {
		t.Fatalf("expected ErrAmbiguousSessionID, got %v", err)
	}
}

func TestRenderSessionsListDisambiguatesCollidingShortIDs(t *testing.T) {
	now := time.Now()
	list := []session.SessionSummary{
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
