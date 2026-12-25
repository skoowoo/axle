package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func TestJSONLStoreBlobsIndexForkRewindRenameAndResolve(t *testing.T) {
	dir := t.TempDir()
	store, err := NewJSONLStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	id, err := store.OpenOrCreate(ctx, "sess-alpha-1234", runtime.SessionMeta{Cwd: "/repo/a", Model: "deepseek/deepseek-flash"})
	if err != nil {
		t.Fatal(err)
	}
	// Large tool output (>16 KiB) + inline image must offload into blobs/.
	bigOutput := strings.Repeat("line-of-log-output\n", 1200)
	if err := store.Append(ctx, id, runtime.Record{
		ID:   "r-user-1",
		Kind: runtime.RecordMessage,
		Message: &runtime.Message{
			Role: runtime.RoleUser,
			Blocks: []runtime.ContentBlock{
				runtime.TextBlock("inspect build"),
				runtime.ImageBase64Block("image/png", "iVBORw0KGgoAAAANSUhEUg=="),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(ctx, id, runtime.Record{
		ID:   "r-tool-1",
		Kind: runtime.RecordMessage,
		Message: &runtime.Message{
			Role: runtime.RoleTool,
			Blocks: []runtime.ContentBlock{{
				Type: runtime.BlockToolResult,
				ToolResult: &runtime.ToolResult{
					ToolCallID: "tc1",
					Name:       "bash",
					Content:    bigOutput,
				},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(ctx, id, runtime.Record{
		ID:   "r-user-2",
		Kind: runtime.RecordMessage,
		Message: &runtime.Message{
			Role:   runtime.RoleUser,
			Blocks: []runtime.ContentBlock{runtime.TextBlock("wrong turn to rewind")},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Verify JSONL file on disk is much smaller than bigOutput because of blob offloading.
	info, err := os.Stat(filepath.Join(dir, id+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() >= int64(len(bigOutput)) {
		t.Fatalf("expected JSONL file (%d bytes) smaller than offloaded output (%d bytes)", info.Size(), len(bigOutput))
	}

	// Load hydrates active window transparently.
	loaded, err := store.Load(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if loaded[1].Message.Blocks[1].ImageData != "iVBORw0KGgoAAAANSUhEUg==" || loaded[1].Message.Blocks[1].BlobRef == "" {
		t.Fatalf("expected hydrated image with BlobRef, got %+v", loaded[1].Message.Blocks[1])
	}
	if loaded[2].Message.Blocks[0].ToolResult.Content != bigOutput || loaded[2].Message.Blocks[0].ToolResult.BlobRef == "" {
		t.Fatalf("expected hydrated big tool output with BlobRef")
	}

	// Rename + ResolveID prefix + index metadata.
	if err := store.Rename(ctx, id, "Build Debugging"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	resolved, err := store.ResolveID("sess-alpha")
	if err != nil || resolved != id {
		t.Fatalf("ResolveID = %q, %v", resolved, err)
	}
	list, err := store.ListSessions()
	if err != nil || len(list) != 1 || list[0].Title != "Build Debugging" || list[0].Cwd != "/repo/a" || list[0].TurnCount != 2 {
		t.Fatalf("unexpected indexed summary: %+v err=%v", list, err)
	}

	// Rewind drops r-user-2 logically while staying append-only.
	if err := store.Rewind(ctx, id, "r-tool-1"); err != nil {
		t.Fatalf("Rewind: %v", err)
	}
	afterRewind, err := store.Load(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	eff := runtime.EffectiveRecords(afterRewind)
	for _, r := range eff {
		if r.ID == "r-user-2" {
			t.Fatalf("r-user-2 should be excluded after Rewind")
		}
	}

	// Fork creates an independent new linear session preserving lineage (also accepts unique record prefix).
	forkedID, err := store.Fork(ctx, id, "r-tool", "")
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	forkedRecs, err := store.Load(ctx, forkedID)
	if err != nil {
		t.Fatal(err)
	}
	if len(forkedRecs) < 3 || forkedRecs[0].ForkedFrom == nil || forkedRecs[0].ForkedFrom.SessionID != id || forkedRecs[0].ForkedFrom.RecordID != "r-tool-1" {
		t.Fatalf("expected ForkedFrom lineage on forked session, got %+v", forkedRecs[0])
	}
}

func TestResolveIDPrefixAndSentinels(t *testing.T) {
	dir := t.TempDir()
	store, err := NewJSONLStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	id1 := "fef5d24f-9e7a-4111-aaaa-111111111111"
	id2 := "fef5d24f-8b00-4222-bbbb-222222222222"
	if _, err := store.OpenOrCreate(ctx, id1, runtime.SessionMeta{}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenOrCreate(ctx, id2, runtime.SessionMeta{}); err != nil {
		t.Fatal(err)
	}

	got, err := store.ResolveID("fef5d24f-9e7")
	if err != nil || got != id1 {
		t.Fatalf("unique prefix ResolveID = (%q, %v), want %q", got, err, id1)
	}
	if _, err := store.ResolveID("fef5d24f"); !errors.Is(err, ErrAmbiguousSessionID) {
		t.Fatalf("expected ErrAmbiguousSessionID, got %v", err)
	}
	if _, err := store.ResolveID("nonexistent-id"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound, got %v", err)
	}
}
