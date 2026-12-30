package runtime

import "testing"

func TestCompactWindowBoundsMissingKeepFromFallsBackAfterCheckpoint(t *testing.T) {
	records := []Record{
		{ID: "u1", Kind: RecordMessage},
		{ID: "cp1", Kind: RecordCompact, KeepFrom: "missing"},
		{ID: "u2", Kind: RecordMessage},
	}
	last, keep := CompactWindowBounds(records)
	if last != 1 || keep != 2 {
		t.Fatalf("bounds = (%d, %d), want (1, 2)", last, keep)
	}
	got := ActiveWindowRecords(records)
	if len(got) != 2 || got[0].ID != "cp1" || got[1].ID != "u2" {
		t.Fatalf("active window = %+v", got)
	}
}

func TestCompactWindowBoundsUsesKeepFromWhenPresent(t *testing.T) {
	records := []Record{
		{ID: "u1", Kind: RecordMessage},
		{ID: "u2", Kind: RecordMessage},
		{ID: "cp1", Kind: RecordCompact, KeepFrom: "u2"},
		{ID: "u3", Kind: RecordMessage},
	}
	last, keep := CompactWindowBounds(records)
	if last != 2 || keep != 1 {
		t.Fatalf("bounds = (%d, %d), want (2, 1)", last, keep)
	}
	got := ActiveWindowRecords(records)
	if len(got) != 3 || got[0].ID != "cp1" || got[1].ID != "u2" || got[2].ID != "u3" {
		t.Fatalf("active window = %+v", got)
	}
}
