package cli

import (
	"context"
	"testing"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
)

func TestACPSessionAdminListAndDelete(t *testing.T) {
	store, err := session.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := store.OpenOrCreate(ctx, "sess-a", runtime.SessionMeta{Cwd: "/tmp/a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenOrCreate(ctx, "sess-b", runtime.SessionMeta{Cwd: "/tmp/b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenOrCreate(ctx, "sess-empty", runtime.SessionMeta{Cwd: ""}); err != nil {
		t.Fatal(err)
	}

	admin := acpSessionAdmin{store: store}
	all, err := admin.ListSessions(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("list = %+v", all)
	}
	filtered, err := admin.ListSessions(ctx, "/tmp/a/")
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != 1 || filtered[0].SessionID != "sess-a" || filtered[0].Cwd != "/tmp/a" {
		t.Fatalf("filtered = %+v", filtered)
	}
	if err := admin.DeleteSession(ctx, "sess-a"); err != nil {
		t.Fatal(err)
	}
	left, err := admin.ListSessions(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 {
		t.Fatalf("after delete = %+v", left)
	}
}
