package session

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/runtime"
)

func userRecord(id, text string) runtime.Record {
	return runtime.Record{
		ID:   id,
		Kind: runtime.RecordMessage,
		Message: &runtime.Message{
			ID:     "m-" + id,
			Role:   runtime.RoleUser,
			Blocks: []runtime.ContentBlock{runtime.TextBlock(text)},
		},
	}
}

func userRecordAt(id, text string, ts time.Time) runtime.Record {
	r := userRecord(id, text)
	r.CreatedAt = ts
	return r
}

func assistantRecord(id, text string) runtime.Record {
	return runtime.Record{
		ID:   id,
		Kind: runtime.RecordMessage,
		Message: &runtime.Message{
			ID:     "m-" + id,
			Role:   runtime.RoleAssistant,
			Blocks: []runtime.ContentBlock{runtime.TextBlock(text)},
		},
	}
}

func assistantRecordAt(id, text string, ts time.Time) runtime.Record {
	r := assistantRecord(id, text)
	r.CreatedAt = ts
	return r
}

func bigToolRecord(id, payload string) runtime.Record {
	return runtime.Record{
		ID:   id,
		Kind: runtime.RecordMessage,
		Message: &runtime.Message{
			ID:   "m-" + id,
			Role: runtime.RoleTool,
			Blocks: []runtime.ContentBlock{{
				Type: runtime.BlockToolResult,
				ToolResult: &runtime.ToolResult{
					ToolCallID: "tc-" + id,
					Name:       "bash",
					Content:    payload,
				},
			}},
		},
	}
}

func TestJSONLStoreCompactRotationCheckpointLagAndLoadHistory(t *testing.T) {
	dir := t.TempDir()
	store, err := NewJSONLStore(dir, WithRotation(RotationConfig{
		KeepCheckpoints: 1,
		RotateIdleGap:   -1,
		MaxActiveBytes:  -1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	sid, err := store.OpenOrCreate(ctx, "bot-main", runtime.SessionMeta{
		Cwd:   "/srv/ops",
		Model: "deepseek/deepseek-flash",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Rename(ctx, sid, "Prod Ops Bot"); err != nil {
		t.Fatal(err)
	}

	// Compact #1: stays in the active file so recently compacted turns remain available for lexical cues.
	_ = store.Append(ctx, sid, userRecord("u1", "user turn 1"))
	_ = store.Append(ctx, sid, assistantRecord("a1", "assistant turn 1"))
	_ = store.Append(ctx, sid, userRecord("u2", "user turn 2"))
	_ = store.Append(ctx, sid, assistantRecord("a2", "assistant turn 2"))
	if err := store.Append(ctx, sid, runtime.Record{
		ID:       "cp1",
		Kind:     runtime.RecordCompact,
		Summary:  "Checkpoint 1 summary",
		KeepFrom: "u2",
	}); err != nil {
		t.Fatal(err)
	}
	if store.hasArchivesUnlocked(sid) {
		t.Fatal("expected 1st compaction to remain in the active file without rotating")
	}

	// Compact #2: rotates the first compacted span (u1..cp1) into archive/000001.jsonl,
	// keeping u3/a3 in the active file before cp2's KeepFrom=u4.
	tailBlob := "TAIL-BLOB:" + strings.Repeat("T", 20*1024)
	_ = store.Append(ctx, sid, userRecord("u3", "user turn 3"))
	_ = store.Append(ctx, sid, assistantRecord("a3", "assistant turn 3"))
	_ = store.Append(ctx, sid, userRecord("u4", "user turn 4"))
	_ = store.Append(ctx, sid, bigToolRecord("tool-tail", tailBlob))
	if err := store.Append(ctx, sid, runtime.Record{
		ID:       "cp2",
		Kind:     runtime.RecordCompact,
		Summary:  "Checkpoint 2 summary",
		KeepFrom: "u4",
	}); err != nil {
		t.Fatal(err)
	}

	active, err := store.Load(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	// Active log must hold [HeaderMeta, u3, a3 (retained compacted turns), u4, tool-tail (live tail), cp2].
	if len(active) != 6 {
		t.Fatalf("expected 6 records in rotated active log, got %d: %+v", len(active), active)
	}
	if active[0].Kind != runtime.RecordMeta || active[1].ID != "u3" || active[2].ID != "a3" || active[3].ID != "u4" || active[4].ID != "tool-tail" || active[5].ID != "cp2" {
		t.Fatalf("unexpected active log order: %s, %s, %s, %s, %s, %s", active[0].Kind, active[1].ID, active[2].ID, active[3].ID, active[4].ID, active[5].ID)
	}
	if active[4].Message.Blocks[0].ToolResult.Content != tailBlob {
		t.Fatalf("expected retained tail blob to hydrate cleanly")
	}

	// Archive file 000001.jsonl must end with cp1.
	archive1Path := filepath.Join(dir, "archive", sid, "000001.jsonl")
	archive1, err := readRecordsFile(archive1Path, "archive1")
	if err != nil || len(archive1) != 5 || archive1[0].ID != "u1" || archive1[4].ID != "cp1" {
		t.Fatalf("unexpected archive file 1: len=%d err=%v recs=%+v", len(archive1), err, archive1)
	}

	// Compact #3: rotates the second compacted span (u3..cp2) into archive/000002.jsonl.
	_ = store.Append(ctx, sid, userRecord("u5", "user turn 5"))
	_ = store.Append(ctx, sid, assistantRecord("a5", "assistant turn 5"))
	_ = store.Append(ctx, sid, userRecord("u6", "user turn 6"))
	if err := store.Append(ctx, sid, runtime.Record{
		ID:       "cp3",
		Kind:     runtime.RecordCompact,
		Summary:  "Checkpoint 3 summary",
		KeepFrom: "u6",
	}); err != nil {
		t.Fatal(err)
	}

	// LoadHistory must reconstruct the exact chronological timeline with strictly increasing Seq and zero duplicates.
	full, err := store.LoadHistory(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	// Expected: 1 header + 6 user + 4 assistant + 1 tool + 3 compacts = 15 records.
	if len(full) != 15 {
		t.Fatalf("expected 15 records in LoadHistory, got %d", len(full))
	}
	// Rotated header Meta must not carry synthetic bookkeeping magic keys.
	for _, forbidden := range []string{"preview", "archivedTurns", "segment"} {
		if _, exists := active[0].Meta[forbidden]; exists {
			t.Fatalf("unexpected synthetic key %q in rotated header Meta: %+v", forbidden, active[0].Meta)
		}
	}
	seenIDs := map[string]bool{}
	var prevSeq int64
	for i, r := range full {
		if seenIDs[r.ID] {
			t.Fatalf("duplicate record ID %q in LoadHistory", r.ID)
		}
		seenIDs[r.ID] = true
		if i > 0 && r.Seq <= prevSeq {
			t.Fatalf("non-monotonic seq at index %d (%s): prev=%d cur=%d", i, r.ID, prevSeq, r.Seq)
		}
		prevSeq = r.Seq
	}

	// Delete index.json and verify self-healing rebuild preserves Title, Preview, Cwd, Model, cumulative TurnCount, and ArchiveCount.
	if err := os.Remove(filepath.Join(dir, indexFileName)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	list, err := store.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("List = %+v, err=%v", list, err)
	}
	info := list[0]
	if info.Title != "Prod Ops Bot" || info.Preview != "user turn 1" || info.Cwd != "/srv/ops" || info.Model != "deepseek/deepseek-flash" {
		t.Fatalf("unexpected rebuilt SessionInfo metadata: %+v", info)
	}
	if info.TurnCount != 6 {
		t.Fatalf("TurnCount = %d, want 6", info.TurnCount)
	}
	if info.ArchiveCount != 2 {
		t.Fatalf("ArchiveCount = %d, want 2", info.ArchiveCount)
	}
}

func TestJSONLStoreRotationNewDayAndIdleStrictAND(t *testing.T) {
	ctx := context.Background()
	loc := time.FixedZone("CST", 8*3600)

	newStore := func(t *testing.T) *JSONLStore {
		t.Helper()
		s, err := NewJSONLStore(t.TempDir(), WithRotation(RotationConfig{
			KeepCheckpoints: -1, // isolate day+idle rule
			RotateIdleGap:   12 * time.Hour,
			MaxActiveBytes:  -1,
		}))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	t.Run("crossed midnight but short idle does NOT rotate", func(t *testing.T) {
		store := newStore(t)
		sid, _ := store.OpenOrCreate(ctx, "midnight", runtime.SessionMeta{})
		day1Late := time.Date(2026, 12, 29, 23, 55, 0, 0, loc)
		day2Early := time.Date(2026, 12, 30, 0, 5, 0, 0, loc)
		_ = store.Append(ctx, sid, userRecordAt("u1", "late night", day1Late))
		_ = store.Append(ctx, sid, assistantRecordAt("a1", "reply", day1Late))
		_ = store.Append(ctx, sid, userRecordAt("u2", "10m after midnight", day2Early))
		_ = store.Append(ctx, sid, runtime.Record{
			ID:        "cp1",
			Kind:      runtime.RecordCompact,
			Summary:   "midnight compact",
			KeepFrom:  "u2",
			CreatedAt: day2Early.Add(time.Second),
		})
		if store.hasArchivesUnlocked(sid) {
			t.Fatal("expected NO rotation when calendar day crossed with only 10m idle (< 12h)")
		}
	})

	t.Run("long idle on same calendar day does NOT rotate", func(t *testing.T) {
		store := newStore(t)
		sid, _ := store.OpenOrCreate(ctx, "same-day", runtime.SessionMeta{})
		morning := time.Date(2026, 12, 30, 8, 0, 0, 0, loc)
		evening := time.Date(2026, 12, 30, 21, 0, 0, 0, loc) // 13h gap, same calendar day
		_ = store.Append(ctx, sid, userRecordAt("u1", "morning task", morning))
		_ = store.Append(ctx, sid, assistantRecordAt("a1", "done", morning))
		_ = store.Append(ctx, sid, userRecordAt("u2", "evening continuation", evening))
		_ = store.Append(ctx, sid, runtime.Record{
			ID:        "cp1",
			Kind:      runtime.RecordCompact,
			Summary:   "same-day compact",
			KeepFrom:  "u2",
			CreatedAt: evening.Add(time.Second),
		})
		if store.hasArchivesUnlocked(sid) {
			t.Fatal("expected NO rotation when idle >= 12h on the same calendar day")
		}
	})

	t.Run("crossed day AND idle >= 12h before compact rotates cleanly", func(t *testing.T) {
		store := newStore(t)
		sid, _ := store.OpenOrCreate(ctx, "overnight-preturn", runtime.SessionMeta{})
		day1 := time.Date(2026, 12, 29, 20, 0, 0, 0, loc)
		day2 := time.Date(2026, 12, 30, 9, 30, 0, 0, loc) // crossed day + 13.5h idle
		_ = store.Append(ctx, sid, userRecordAt("u1", "yesterday 1", day1))
		_ = store.Append(ctx, sid, assistantRecordAt("a1", "reply 1", day1))
		_ = store.Append(ctx, sid, userRecordAt("u2", "yesterday 2", day1.Add(5*time.Minute)))
		_ = store.Append(ctx, sid, assistantRecordAt("a2", "reply 2", day1.Add(5*time.Minute)))
		_ = store.Append(ctx, sid, runtime.Record{
			ID:        "cp1",
			Kind:      runtime.RecordCompact,
			Summary:   "overnight summary",
			KeepFrom:  "u2",
			CreatedAt: day2,
		})
		if !store.hasArchivesUnlocked(sid) {
			t.Fatal("expected rotation on crossed calendar day AND idle >= 12h")
		}
		active, err := store.Load(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		if len(active) != 4 || active[1].ID != "u2" || active[2].ID != "a2" || active[3].ID != "cp1" {
			t.Fatalf("unexpected active records after overnight pre-turn rotate: %+v", active)
		}
	})

	t.Run("crossed day AND idle >= 12h across KeepFrom rotates cleanly", func(t *testing.T) {
		store := newStore(t)
		sid, _ := store.OpenOrCreate(ctx, "overnight-first-turn", runtime.SessionMeta{})
		day1 := time.Date(2026, 12, 29, 20, 0, 0, 0, loc)
		day2 := time.Date(2026, 12, 30, 9, 30, 0, 0, loc) // crossed day + 13.5h idle
		_ = store.Append(ctx, sid, userRecordAt("u1", "yesterday", day1))
		_ = store.Append(ctx, sid, assistantRecordAt("a1", "reply", day1))
		_ = store.Append(ctx, sid, userRecordAt("u2", "next morning turn", day2))
		_ = store.Append(ctx, sid, runtime.Record{
			ID:        "cp1",
			Kind:      runtime.RecordCompact,
			Summary:   "morning step compact",
			KeepFrom:  "u2",
			CreatedAt: day2.Add(2 * time.Second),
		})
		if !store.hasArchivesUnlocked(sid) {
			t.Fatal("expected rotation when KeepFrom boundary crossed day AND idle >= 12h")
		}
		active, err := store.Load(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		if len(active) != 3 || active[1].ID != "u2" || active[2].ID != "cp1" {
			t.Fatalf("unexpected active records after overnight first-turn rotate: %+v", active)
		}
	})
}

func TestJSONLStoreCompactRotationByteBackstopAndRequiresKeepFrom(t *testing.T) {
	dir := t.TempDir()
	store, err := NewJSONLStore(dir, WithRotation(RotationConfig{
		KeepCheckpoints: -1,
		RotateIdleGap:   -1,
		MaxActiveBytes:  512,
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	sid, err := store.OpenOrCreate(ctx, "byte-rot", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Append(ctx, sid, userRecord("u1", strings.Repeat("hello ", 80)))
	_ = store.Append(ctx, sid, assistantRecord("a1", strings.Repeat("world ", 80)))
	_ = store.Append(ctx, sid, userRecord("u2", "follow up"))

	// A RecordCompact without KeepFrom must not trigger rotation.
	if err := store.Append(ctx, sid, runtime.Record{
		ID:      "cp-no-tail",
		Kind:    runtime.RecordCompact,
		Summary: "Legacy no-tail checkpoint",
	}); err != nil {
		t.Fatal(err)
	}
	if store.hasArchivesUnlocked(sid) {
		t.Fatal("expected rotation skipped when KeepFrom is empty")
	}

	// Next turn + RecordCompact with KeepFrom rotates once byte backstop is met, keeping [Meta, u3, cp-with-tail].
	_ = store.Append(ctx, sid, userRecord("u3", "latest turn"))
	if err := store.Append(ctx, sid, runtime.Record{
		ID:       "cp-with-tail",
		Kind:     runtime.RecordCompact,
		Summary:  "Checkpoint with preserved tail",
		KeepFrom: "u3",
	}); err != nil {
		t.Fatal(err)
	}

	active, err := store.Load(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 3 || active[0].Kind != runtime.RecordMeta || active[1].ID != "u3" || active[2].ID != "cp-with-tail" {
		t.Fatalf("expected [Meta, u3, cp-with-tail] in active log, got %+v", active)
	}
	full, err := store.LoadHistory(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(full) != 7 || full[1].ID != "u1" || full[2].ID != "a1" || full[3].ID != "u2" || full[4].ID != "cp-no-tail" || full[5].ID != "u3" || full[6].ID != "cp-with-tail" {
		t.Fatalf("unexpected LoadHistory records: %+v", full)
	}
}

func TestJSONLStoreRotationRetentionPruneAndGCBlobs(t *testing.T) {
	dir := t.TempDir()
	store, err := NewJSONLStore(dir, WithRotation(RotationConfig{
		KeepCheckpoints: 1,
		RotateIdleGap:   -1,
		MaxActiveBytes:  -1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	sid, err := store.OpenOrCreate(ctx, "ops-gc", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}

	blob1 := "SEG1:" + strings.Repeat("1", 20*1024)
	blob2 := "SEG2:" + strings.Repeat("2", 20*1024)
	blobTail := "TAIL:" + strings.Repeat("9", 20*1024)

	// Compact #1 (kept in the active file, no rotate yet).
	_ = store.Append(ctx, sid, userRecord("u1", "check 1"))
	_ = store.Append(ctx, sid, bigToolRecord("t1", blob1))
	_ = store.Append(ctx, sid, userRecord("u2", "check 2"))
	_ = store.Append(ctx, sid, runtime.Record{ID: "cp1", Kind: runtime.RecordCompact, Summary: "s1", KeepFrom: "u2"})

	// Compact #2 -> rotates the first compacted span (u1, t1/blob1, u2, cp1) into archive/000001.jsonl.
	_ = store.Append(ctx, sid, bigToolRecord("t2", blob2))
	_ = store.Append(ctx, sid, userRecord("u3", "check 3"))
	_ = store.Append(ctx, sid, runtime.Record{ID: "cp2", Kind: runtime.RecordCompact, Summary: "s2", KeepFrom: "u3"})

	// Compact #3 -> rotates the second compacted span (t2/blob2, u3, cp2) into archive/000002.jsonl; blobTail stays in the active log.
	_ = store.Append(ctx, sid, userRecord("u4", "check 4"))
	_ = store.Append(ctx, sid, bigToolRecord("t4", blobTail))
	_ = store.Append(ctx, sid, runtime.Record{ID: "cp3", Kind: runtime.RecordCompact, Summary: "s3", KeepFrom: "u4"})

	// While both archives are retained, GCBlobs must preserve all 3 blobs.
	rep0, err := store.GCBlobs()
	if err != nil || rep0.Referenced != 3 || rep0.Removed != 0 {
		t.Fatalf("GCBlobs with retained archives = %+v, err=%v; want referenced=3 removed=0", rep0, err)
	}

	// Re-open with ArchiveRetention{MaxFiles: 1, MaxAge: 24h}; PruneArchives removes archive 1.
	storeRetain, err := NewJSONLStore(dir,
		WithRotation(RotationConfig{
			KeepCheckpoints: 1,
			RotateIdleGap:   -1,
			MaxActiveBytes:  -1,
		}),
		WithArchiveRetention(ArchiveRetention{
			MaxFiles: 1,
			MaxAge:   24 * time.Hour,
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	pruneRep, err := storeRetain.PruneArchives()
	if err != nil || pruneRep.RemovedFiles != 1 {
		t.Fatalf("PruneArchives = %+v, err=%v; want removed=1", pruneRep, err)
	}

	// GCBlobs must now reclaim ONLY blob1 (archive 1), preserving blob2 (archive 2) and blobTail (active).
	rep1, err := storeRetain.GCBlobs()
	if err != nil || rep1.Removed != 1 || rep1.Referenced != 2 || rep1.ReclaimedBytes != int64(len(blob1)) {
		t.Fatalf("GCBlobs after pruning archive 1 = %+v, err=%v", rep1, err)
	}

	// Age archive 2 past MaxAge and prune again -> removes archive 2 and frees blob2; blobTail survives.
	archive2Path := filepath.Join(dir, "archive", sid, "000002.jsonl")
	oldTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(archive2Path, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	pruneRep2, err := storeRetain.PruneArchives()
	if err != nil || pruneRep2.RemovedFiles != 1 {
		t.Fatalf("age-based PruneArchives = %+v, err=%v; want removed=1", pruneRep2, err)
	}
	rep2, err := storeRetain.GCBlobs()
	if err != nil || rep2.Removed != 1 || rep2.Referenced != 1 {
		t.Fatalf("GCBlobs after age prune = %+v, err=%v; want removed=1 referenced=1", rep2, err)
	}

	// Delete removes active file + archive dir and lets GCBlobs reclaim blobTail.
	if err := storeRetain.Delete(sid); err != nil {
		t.Fatal(err)
	}
	rep3, err := storeRetain.GCBlobs()
	if err != nil || rep3.Removed != 1 || rep3.Referenced != 0 {
		t.Fatalf("GCBlobs after Delete = %+v, err=%v; want removed=1 referenced=0", rep3, err)
	}
}

func TestJSONLStoreRotationSkipsSuspendedAndDisabled(t *testing.T) {
	ctx := context.Background()

	// WithoutRotation keeps everything in a single file even after multiple compactions.
	dirOff := t.TempDir()
	storeOff, err := NewJSONLStore(dirOff, WithoutRotation())
	if err != nil {
		t.Fatal(err)
	}
	sidOff, _ := storeOff.OpenOrCreate(ctx, "no-rot", runtime.SessionMeta{})
	_ = storeOff.Append(ctx, sidOff, userRecord("u1", "msg 1"))
	_ = storeOff.Append(ctx, sidOff, userRecord("u2", "msg 2"))
	_ = storeOff.Append(ctx, sidOff, runtime.Record{ID: "cp1", Kind: runtime.RecordCompact, Summary: "sum 1", KeepFrom: "u2"})
	_ = storeOff.Append(ctx, sidOff, userRecord("u3", "msg 3"))
	_ = storeOff.Append(ctx, sidOff, runtime.Record{ID: "cp2", Kind: runtime.RecordCompact, Summary: "sum 2", KeepFrom: "u3"})
	if storeOff.hasArchivesUnlocked(sidOff) {
		t.Fatal("expected no archive files when rotation is disabled")
	}

	// Active suspend checkpoint blocks rotation so pending resume state stays intact.
	dirSusp := t.TempDir()
	storeSusp, err := NewJSONLStore(dirSusp, WithRotation(RotationConfig{KeepCheckpoints: 1, RotateIdleGap: -1, MaxActiveBytes: -1}))
	if err != nil {
		t.Fatal(err)
	}
	sidSusp, _ := storeSusp.OpenOrCreate(ctx, "susp", runtime.SessionMeta{})
	_ = storeSusp.Append(ctx, sidSusp, userRecord("u1", "a"))
	_ = storeSusp.Append(ctx, sidSusp, userRecord("u2", "b"))
	_ = storeSusp.Append(ctx, sidSusp, runtime.Record{ID: "cp1", Kind: runtime.RecordCompact, Summary: "sum 1", KeepFrom: "u2"})
	_ = storeSusp.Append(ctx, sidSusp, userRecord("u3", "c"))
	_ = storeSusp.Append(ctx, sidSusp, runtime.Record{
		ID:      "s1",
		Kind:    runtime.RecordSuspend,
		Suspend: &runtime.SuspendCheckpoint{Action: runtime.PendingAction{Token: "tok-1", Kind: runtime.SuspendKindApproval}},
	})
	_ = storeSusp.Append(ctx, sidSusp, runtime.Record{ID: "cp2", Kind: runtime.RecordCompact, Summary: "sum 2", KeepFrom: "u3"})
	if storeSusp.hasArchivesUnlocked(sidSusp) {
		t.Fatal("expected rotation to skip session with unresolved suspend checkpoint")
	}
}

func TestJSONLStoreForkOnRotatedSession(t *testing.T) {
	dir := t.TempDir()
	store, err := NewJSONLStore(dir, WithRotation(RotationConfig{
		KeepCheckpoints: 1,
		RotateIdleGap:   -1,
		MaxActiveBytes:  -1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	sid, _ := store.OpenOrCreate(ctx, "rot-fork", runtime.SessionMeta{Cwd: "/work", Model: "m1"})
	_ = store.Append(ctx, sid, userRecord("u1", "first"))
	_ = store.Append(ctx, sid, assistantRecord("a1", "reply 1"))
	_ = store.Append(ctx, sid, userRecord("u2", "second"))
	_ = store.Append(ctx, sid, runtime.Record{ID: "cp1", Kind: runtime.RecordCompact, Summary: "sum 1", KeepFrom: "u2"})
	_ = store.Append(ctx, sid, userRecord("u3", "third"))
	_ = store.Append(ctx, sid, runtime.Record{ID: "cp2", Kind: runtime.RecordCompact, Summary: "sum 2", KeepFrom: "u3"})

	// Default Fork (empty atRecordID) copies the complete chronological timeline across archives + active.
	latestFork, err := store.Fork(ctx, sid, "", "fork-latest")
	if err != nil {
		t.Fatalf("Fork latest: %v", err)
	}
	recsLatest, err := store.LoadHistory(ctx, latestFork)
	if err != nil {
		t.Fatal(err)
	}
	if len(recsLatest) != 7 || recsLatest[1].ID != "u1" || recsLatest[2].ID != "a1" || recsLatest[4].ID != "cp1" || recsLatest[5].ID != "u3" || recsLatest[6].ID != "cp2" {
		t.Fatalf("expected default Fork to copy full timeline (u1..cp2), got %+v", recsLatest)
	}

	// Fork targeting a record ID stored in an archive file resolves through archive files.
	archFork, err := store.Fork(ctx, sid, "a1", "fork-archived")
	if err != nil {
		t.Fatalf("Fork archived: %v", err)
	}
	recsArch, err := store.LoadHistory(ctx, archFork)
	if err != nil {
		t.Fatal(err)
	}
	if len(recsArch) != 3 || recsArch[1].ID != "u1" || recsArch[2].ID != "a1" {
		t.Fatalf("unexpected fork-archived records: %+v", recsArch)
	}
}

func TestJSONLStoreRotationErrorIsPropagated(t *testing.T) {
	dir := t.TempDir()
	store, err := NewJSONLStore(dir, WithRotation(RotationConfig{
		KeepCheckpoints: 1,
		RotateIdleGap:   -1,
		MaxActiveBytes:  -1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sid, _ := store.OpenOrCreate(ctx, "rot-err", runtime.SessionMeta{})
	_ = store.Append(ctx, sid, userRecord("u1", "turn 1"))
	_ = store.Append(ctx, sid, userRecord("u2", "turn 2"))
	_ = store.Append(ctx, sid, runtime.Record{ID: "cp1", Kind: runtime.RecordCompact, Summary: "s1", KeepFrom: "u2"})
	_ = store.Append(ctx, sid, userRecord("u3", "turn 3"))

	// Place a regular file at archive/ so MkdirAll(archive/<id>) fails when rotation runs.
	if err := os.WriteFile(filepath.Join(dir, "archive"), []byte("blocker"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = store.Append(ctx, sid, runtime.Record{ID: "cp2", Kind: runtime.RecordCompact, Summary: "s2", KeepFrom: "u3"})
	if err == nil || !strings.Contains(err.Error(), "rotate session") {
		t.Fatalf("expected rotation error to be surfaced by Append, got %v", err)
	}
}

func TestIdleTriggerAndAnyTrigger(t *testing.T) {
	ctx := context.Background()
	idle := IdleTrigger(30*time.Minute, 0.35)

	// Not idle long enough -> false.
	if ok, _ := idle.ShouldCompact(ctx, runtime.CompactState{
		ContextWindow:         100_000,
		ReservedOutput:        20_000, // eff = 80,000; 35% = 28,000
		EstimatedTokens:       40_000,
		StepsSinceLastCompact: 3,
		IdleDuration:          15 * time.Minute,
	}); ok {
		t.Fatal("expected IdleTrigger false when below idle duration")
	}

	// Idle long enough, but no new steps since last compact -> false.
	if ok, _ := idle.ShouldCompact(ctx, runtime.CompactState{
		ContextWindow:         100_000,
		ReservedOutput:        20_000,
		EstimatedTokens:       40_000,
		StepsSinceLastCompact: 0,
		IdleDuration:          45 * time.Minute,
	}); ok {
		t.Fatal("expected IdleTrigger false when StepsSinceLastCompact == 0")
	}

	// Idle long enough, but below minRatio token floor -> false.
	if ok, _ := idle.ShouldCompact(ctx, runtime.CompactState{
		ContextWindow:         100_000,
		ReservedOutput:        20_000,
		EstimatedTokens:       10_000,
		StepsSinceLastCompact: 2,
		IdleDuration:          45 * time.Minute,
	}); ok {
		t.Fatal("expected IdleTrigger false when below minRatio")
	}

	// Idle >= 30m, new steps, tokens >= 35% -> fires.
	if ok, reason := idle.ShouldCompact(ctx, runtime.CompactState{
		ContextWindow:         100_000,
		ReservedOutput:        20_000,
		EstimatedTokens:       30_000,
		StepsSinceLastCompact: 2,
		IdleDuration:          45 * time.Minute,
	}); !ok || !strings.Contains(reason, "idle") {
		t.Fatalf("expected IdleTrigger to fire, got ok=%v reason=%q", ok, reason)
	}

	// AnyTrigger fires on whichever sub-trigger matches first.
	combined := AnyTrigger(nil, ThresholdTrigger(0.80), IdleTrigger(30*time.Minute, 0.35))
	if ok, reason := combined.ShouldCompact(ctx, runtime.CompactState{
		ContextWindow:         100_000,
		ReservedOutput:        20_000,
		EstimatedTokens:       30_000,
		StepsSinceLastCompact: 2,
		IdleDuration:          35 * time.Minute,
	}); !ok || !strings.Contains(reason, "idle") {
		t.Fatalf("expected AnyTrigger to fire via IdleTrigger, got ok=%v reason=%q", ok, reason)
	}
	if ok, reason := combined.ShouldCompact(ctx, runtime.CompactState{
		ContextWindow:         100_000,
		ReservedOutput:        20_000,
		EstimatedTokens:       70_000,
		StepsSinceLastCompact: 2,
		IdleDuration:          1 * time.Minute,
	}); !ok || !strings.Contains(reason, "tokens") {
		t.Fatalf("expected AnyTrigger to fire via ThresholdTrigger, got ok=%v reason=%q", ok, reason)
	}
}

func TestJSONLStoreRotationCrashRecoveryAndIdempotency(t *testing.T) {
	dir := t.TempDir()
	store, err := NewJSONLStore(dir, WithRotation(RotationConfig{
		KeepCheckpoints: 1,
		RotateIdleGap:   -1,
		MaxActiveBytes:  -1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	sid, err := store.OpenOrCreate(ctx, "crash-rec", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Append(ctx, sid, userRecord("u1", "turn 1"))
	_ = store.Append(ctx, sid, assistantRecord("a1", "reply 1"))
	_ = store.Append(ctx, sid, userRecord("u2", "turn 2"))
	_ = store.Append(ctx, sid, assistantRecord("a2", "reply 2"))
	_ = store.Append(ctx, sid, runtime.Record{ID: "cp1", Kind: runtime.RecordCompact, Summary: "sum 1", KeepFrom: "u2"})
	_ = store.Append(ctx, sid, userRecord("u3", "turn 3"))
	_ = store.Append(ctx, sid, assistantRecord("a3", "reply 3"))
	_ = store.Append(ctx, sid, userRecord("u4", "turn 4"))
	_ = store.Append(ctx, sid, assistantRecord("a4", "reply 4"))

	// Simulate a crash right after step 1 (writing archive/000001.jsonl with u1..cp1)
	// and before step 2 (atomically renaming the rewritten active <id>.jsonl).
	activeBefore, err := store.Load(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	archDir := filepath.Join(dir, "archive", sid)
	if err := os.MkdirAll(archDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeRecordsAtomic(archDir, ".seg-*", filepath.Join(archDir, "000001.jsonl"), activeBefore[1:6]); err != nil {
		t.Fatal(err)
	}

	// 1. LoadHistory must immediately deduplicate overlapping records between archive and active.
	fullMidCrash, err := store.LoadHistory(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(fullMidCrash) != len(activeBefore) {
		t.Fatalf("expected deduplicated LoadHistory len=%d, got %d", len(activeBefore), len(fullMidCrash))
	}

	// 2. Appending cp2 triggers idempotent rotation: reuses 000001.jsonl without duplicating
	// into 000002.jsonl and completes the active file rewrite cleanly.
	if err := store.Append(ctx, sid, runtime.Record{
		ID:       "cp2",
		Kind:     runtime.RecordCompact,
		Summary:  "sum 2",
		KeepFrom: "u4",
	}); err != nil {
		t.Fatal(err)
	}

	files, err := store.listArchiveFilesUnlocked(sid)
	if err != nil || len(files) != 1 {
		t.Fatalf("expected idempotent reuse of single archive file 000001.jsonl, got %d err=%v", len(files), err)
	}
	activeAfter, err := store.Load(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(activeAfter) != 6 || activeAfter[1].ID != "u3" || activeAfter[5].ID != "cp2" {
		t.Fatalf("unexpected active records after crash-recovered rotation: %+v", activeAfter)
	}
	fullAfter, err := store.LoadHistory(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(fullAfter) != len(activeBefore)+1 {
		t.Fatalf("expected %d unique records in LoadHistory after recovery, got %d", len(activeBefore)+1, len(fullAfter))
	}

	// 3. Dedicated stable lockfile exists under .locks/ and does not pollute List().
	if _, err := os.Stat(filepath.Join(dir, ".locks", sid+".lock")); err != nil {
		t.Fatalf("expected stable per-session lockfile under .locks/: %v", err)
	}
	list, err := store.List()
	if err != nil || len(list) != 1 || list[0].ID != sid {
		t.Fatalf("unexpected List() with .locks present: %+v err=%v", list, err)
	}
}
