package session

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/skoowoo/axle/runtime"
)

func TestLoadRejectsCorruptLine(t *testing.T) {
	dir := t.TempDir()
	store, err := NewJSONLStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	id, err := store.OpenOrCreate(context.Background(), "t1", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, id+".jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{not-json\n"); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := store.Load(context.Background(), id); err == nil {
		t.Fatal("expected corrupt session to fail")
	}
	dropped, err := store.Repair(id)
	if err != nil || dropped != 1 {
		t.Fatalf("Repair = %d, %v; want 1, nil", dropped, err)
	}
	recs, err := store.Load(context.Background(), id)
	if err != nil || len(recs) != 1 {
		t.Fatalf("expected repaired session to load 1 header record, got %d err=%v", len(recs), err)
	}
}

func TestSessionPreviewLatestAndDelete(t *testing.T) {
	dir := t.TempDir()
	store, err := NewJSONLStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	id1, err := store.OpenOrCreate(ctx, "s1", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Append(ctx, id1, runtime.Record{
		Kind: runtime.RecordMessage,
		Message: &runtime.Message{
			Role:   runtime.RoleUser,
			Blocks: []runtime.ContentBlock{runtime.TextBlock("  hello   world\nsecond line  ")},
		},
	}); err != nil {
		t.Fatal(err)
	}

	list, err := store.ListSessions()
	if err != nil || len(list) != 1 {
		t.Fatalf("ListSessions = %v, %v", list, err)
	}
	if list[0].Preview != "hello world second line" {
		t.Fatalf("preview = %q, want %q", list[0].Preview, "hello world second line")
	}

	latest, err := store.LatestSessionID()
	if err != nil || latest != id1 {
		t.Fatalf("LatestSessionID = %q, %v; want %q", latest, err, id1)
	}

	if err := store.Delete(id1); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := store.Delete("missing"); err == nil {
		t.Fatal("expected deleting missing session to fail")
	}
	if latest, err := store.LatestSessionID(); err != nil || latest != "" {
		t.Fatalf("LatestSessionID after delete = %q, %v", latest, err)
	}
}
