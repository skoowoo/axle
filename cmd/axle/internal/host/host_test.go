package host

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
)

func TestSessionServiceListAndDelete(t *testing.T) {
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

	svc := NewSessionService(store)
	all, err := svc.ListByCwd(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("list = %+v", all)
	}
	filtered, err := svc.ListByCwd(ctx, "/tmp/a/")
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != 1 || filtered[0].SessionID != "sess-a" || filtered[0].Cwd != "/tmp/a" {
		t.Fatalf("filtered = %+v", filtered)
	}
	if err := svc.Delete(ctx, "sess-a"); err != nil {
		t.Fatal(err)
	}
	left, err := svc.ListByCwd(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 {
		t.Fatalf("after delete = %+v", left)
	}
}

func TestIsBroadWorkspaceRoot(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	if !IsBroadWorkspaceRoot(home) || !IsBroadWorkspaceRoot(string(filepath.Separator)) {
		t.Fatalf("expected home and root to be treated as broad workspace roots")
	}
	proj := filepath.Join(t.TempDir(), "proj")
	if IsBroadWorkspaceRoot(proj) {
		t.Fatalf("did not expect project dir %q to be treated as broad workspace root", proj)
	}
}

func TestHarnessPortAccessorsReturnTrueNil(t *testing.T) {
	var empty Harness
	if empty.ModelCatalog() != nil {
		t.Fatal("expected nil ModelCatalog interface")
	}
	if empty.SessionCatalog() != nil {
		t.Fatal("expected nil SessionCatalog interface")
	}
	if empty.MCPInspector() != nil {
		t.Fatal("expected nil MCPInspector interface")
	}
}
