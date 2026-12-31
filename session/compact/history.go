package compact

import (
	"context"

	"github.com/skoowoo/axle/runtime"
)

// ActiveWindowRecords returns the record sequence currently visible to the LLM:
// if a RecordCompact exists, it returns [lastCompact] followed by its preserved KeepFrom tail
// and all subsequent records (in chronological order), excluding already-compacted older records.
func ActiveWindowRecords(records []runtime.Record) []runtime.Record {
	return runtime.ActiveWindowRecords(records)
}

// DefaultHistoryView projects linear session records into a cache-friendly,
// sanitized Message slice ready for LLM requests.
func DefaultHistoryView(_ context.Context, records []runtime.Record) ([]runtime.Message, error) {
	return runtime.ProjectRecords(records), nil
}
