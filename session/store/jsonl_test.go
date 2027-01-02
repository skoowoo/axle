package store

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

	list, err := store.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("ListSessions = %v, %v", list, err)
	}
	if list[0].Preview != "hello world second line" {
		t.Fatalf("preview = %q, want %q", list[0].Preview, "hello world second line")
	}

	latest, err := store.LatestID()
	if err != nil || latest != id1 {
		t.Fatalf("LatestSessionID = %q, %v; want %q", latest, err, id1)
	}

	if err := store.Delete(id1); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := store.Delete("missing"); err == nil {
		t.Fatal("expected deleting missing session to fail")
	}
	if latest, err := store.LatestID(); err != nil || latest != "" {
		t.Fatalf("LatestSessionID after delete = %q, %v", latest, err)
	}
}

func TestJSONLStoreBlobsIndexForkRenameAndResolve(t *testing.T) {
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

	// Load hydrates blobs from the latest KeepFrom boundary onward.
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
	list, err := store.List()
	if err != nil || len(list) != 1 || list[0].Title != "Build Debugging" || list[0].Cwd != "/repo/a" || list[0].TurnCount != 2 {
		t.Fatalf("unexpected indexed summary: %+v err=%v", list, err)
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

	// Invalid session IDs (traversal / dots) must be rejected.
	for _, bad := range []string{".", "..", "a/b", `a\b`} {
		if _, err := store.OpenOrCreate(ctx, bad, runtime.SessionMeta{}); err == nil {
			t.Fatalf("expected OpenOrCreate(%q) to fail", bad)
		}
		if err := store.Delete(bad); err == nil {
			t.Fatalf("expected Delete(%q) to fail", bad)
		}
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

func TestJSONLStoreGCBlobsPreservesForksAndReclaimsOrphans(t *testing.T) {
	dir := t.TempDir()
	store, err := NewJSONLStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	idA, err := store.OpenOrCreate(ctx, "sess-a", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	sharedImg := strings.Repeat("A", 128)
	if err := store.Append(ctx, idA, runtime.Record{
		ID:   "r-a1",
		Kind: runtime.RecordMessage,
		Message: &runtime.Message{
			ID:     "m-a1",
			Role:   runtime.RoleUser,
			Blocks: []runtime.ContentBlock{runtime.ImageBase64Block("image/png", sharedImg)},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Fork B shares the same content-addressed blob as A.
	idB, err := store.Fork(ctx, idA, "", "sess-b")
	if err != nil {
		t.Fatal(err)
	}

	// Session C owns a distinct large blob.
	idC, err := store.OpenOrCreate(ctx, "sess-c", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	bigC := strings.Repeat("C", 24*1024)
	if err := store.Append(ctx, idC, runtime.Record{
		ID:   "r-c1",
		Kind: runtime.RecordMessage,
		Message: &runtime.Message{
			ID:   "m-c1",
			Role: runtime.RoleTool,
			Blocks: []runtime.ContentBlock{{
				Type:       runtime.BlockToolResult,
				ToolResult: &runtime.ToolResult{ToolCallID: "t1", Name: "read", Content: bigC},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Before deleting anything, GC removes 0 blobs.
	rep0, err := store.GCBlobs()
	if err != nil || rep0.Removed != 0 || rep0.Referenced != 2 {
		t.Fatalf("initial GCBlobs = %+v, err=%v (want referenced=2 removed=0)", rep0, err)
	}

	// Delete C -> only C's blob is reclaimed; shared A/B blob survives.
	if err := store.Delete(idC); err != nil {
		t.Fatal(err)
	}
	rep1, err := store.GCBlobs()
	if err != nil || rep1.Removed != 1 || rep1.Referenced != 1 || rep1.ReclaimedBytes != int64(len(bigC)) {
		t.Fatalf("after delete C GCBlobs = %+v, err=%v", rep1, err)
	}

	// Delete A -> B still references sharedImg, so 0 removed.
	if err := store.Delete(idA); err != nil {
		t.Fatal(err)
	}
	rep2, err := store.GCBlobs()
	if err != nil || rep2.Removed != 0 || rep2.Referenced != 1 {
		t.Fatalf("after delete A GCBlobs = %+v, err=%v", rep2, err)
	}

	// Delete B -> sharedImg is now orphaned and reclaimed.
	if err := store.Delete(idB); err != nil {
		t.Fatal(err)
	}
	rep3, err := store.GCBlobs()
	if err != nil || rep3.Removed != 1 || rep3.Referenced != 0 {
		t.Fatalf("after delete B GCBlobs = %+v, err=%v", rep3, err)
	}
}

func TestJSONLStoreReadBlobBoundsRead(t *testing.T) {
	store, err := NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sid, err := store.OpenOrCreate(ctx, "s-prefix", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	big := "HEADER-START:" + strings.Repeat("X", 32*1024)
	if err := store.Append(ctx, sid, runtime.Record{
		ID:   "r1",
		Kind: runtime.RecordMessage,
		Message: &runtime.Message{
			Role: runtime.RoleTool,
			Blocks: []runtime.ContentBlock{{
				Type:       runtime.BlockToolResult,
				ToolResult: &runtime.ToolResult{ToolCallID: "c1", Name: "read", Content: big},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	recs, err := store.Load(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	var ref string
	for _, r := range recs {
		if r.Kind == runtime.RecordMessage && r.Message != nil && len(r.Message.Blocks) > 0 && r.Message.Blocks[0].ToolResult != nil {
			ref = r.Message.Blocks[0].ToolResult.BlobRef
			break
		}
	}
	if ref == "" {
		t.Fatal("expected externalized blob ref")
	}
	prefix, err := store.ReadBlob(ref, 64)
	if err != nil {
		t.Fatalf("ReadBlob(maxBytes=64): %v", err)
	}
	if len(prefix) != 64 || !strings.HasPrefix(string(prefix), "HEADER-START:") {
		t.Fatalf("unexpected prefix len=%d content=%q", len(prefix), string(prefix))
	}
	full, err := store.ReadBlob(ref, 0)
	if err != nil || len(full) != len(big) {
		t.Fatalf("expected full ReadBlob(maxBytes=0) unchanged, len=%d err=%v", len(full), err)
	}
}

func TestJSONLStoreCrashTailRecoveryAppendRecordMetadataAndMissingBlob(t *testing.T) {
	dir := t.TempDir()
	st, err := NewJSONLStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sid, err := st.OpenOrCreate(ctx, "durability-1", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}

	// 1. AppendRecord populates ID, CreatedAt, and Seq in the returned slice.
	recs, err := st.Load(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	recs, err = AppendRecord(ctx, st, sid, recs, runtime.Record{
		Kind: runtime.RecordMessage,
		Message: &runtime.Message{
			Role:   runtime.RoleUser,
			Blocks: []runtime.ContentBlock{runtime.ImageBase64Block("image/png", "ZmFrZS1pbWFnZS1kYXRh")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	last := recs[len(recs)-1]
	if last.ID == "" || last.CreatedAt.IsZero() || last.Seq <= 1 {
		t.Fatalf("expected AppendRecord to populate ID/CreatedAt/Seq, got %+v", last)
	}

	// 2. Truncated trailing fragment without newline is cleaned automatically on Load.
	p := filepath.Join(dir, sid+".jsonl")
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"id":"half-written","kind":"msg"`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	loaded, err := st.Load(ctx, sid)
	if err != nil {
		t.Fatalf("Load after incomplete crash tail failed: %v", err)
	}
	if len(loaded) != 2 {
		t.Fatalf("expected 2 valid records after truncating crash tail, got %d", len(loaded))
	}

	// 3. Missing image blob degrades visibly to a text placeholder instead of empty image block.
	blobRef := loaded[1].Message.Blocks[0].BlobRef
	if err := os.Remove(filepath.Join(dir, "blobs", blobRef)); err != nil {
		t.Fatal(err)
	}
	loadedMissing, err := st.Load(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	b := loadedMissing[1].Message.Blocks[0]
	if b.Type != runtime.BlockText || !strings.Contains(b.Text, "missing image blob") {
		t.Fatalf("expected missing image blob to degrade to text placeholder, got %+v", b)
	}

	// 4. Delete preserves .locks/<id>.lock inode stability.
	lockPath := filepath.Join(dir, ".locks", sid+".lock")
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("expected lockfile before Delete: %v", err)
	}
	if err := st.Delete(sid); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("expected Delete to preserve lockfile inode, stat err=%v", err)
	}
}
