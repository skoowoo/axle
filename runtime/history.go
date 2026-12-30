package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// --- Record Log Helpers ---

// AppendRecord assigns the next monotonic sequence number (when rec.Seq <= 0),
// appends rec to store, and returns the updated records slice.
func AppendRecord(ctx context.Context, store SessionStore, sessionID string, records []Record, rec Record) ([]Record, error) {
	if rec.Seq <= 0 {
		rec.Seq = nextRecordSeq(records)
	}
	if err := store.Append(ctx, sessionID, rec); err != nil {
		return records, err
	}
	return append(records, rec), nil
}

// ResolveRecordID matches an exact record ID or unique ID prefix against records.
func ResolveRecordID(records []Record, target string) (int, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return -1, fmt.Errorf("record id is required")
	}
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].ID == target {
			return i, nil
		}
	}
	var matches []int
	for i, r := range records {
		if strings.HasPrefix(r.ID, target) {
			matches = append(matches, i)
		}
	}
	switch len(matches) {
	case 0:
		return -1, fmt.Errorf("record %q not found", target)
	case 1:
		return matches[0], nil
	default:
		return -1, fmt.Errorf("ambiguous record prefix %q (%d matches)", target, len(matches))
	}
}

// CompactWindowBounds returns the last compact checkpoint index and the KeepFrom
// tail start. lastCompact is -1 when the log has not been compacted.
// A missing KeepFrom ID falls back to lastCompact+1, matching the compaction engine.
func CompactWindowBounds(records []Record) (lastCompact, keepFrom int) {
	lastCompact = -1
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == RecordCompact {
			lastCompact = i
			break
		}
	}
	if lastCompact < 0 {
		return -1, 0
	}
	keepFrom = lastCompact + 1
	if id := records[lastCompact].KeepFrom; id != "" {
		for i, r := range records {
			if r.ID == id {
				keepFrom = i
				break
			}
		}
	}
	return lastCompact, keepFrom
}

// ActiveWindowRecords returns the record sequence currently visible to the LLM:
// if a RecordCompact exists, it returns [lastCompact] followed by its preserved KeepFrom tail
// and all subsequent records (in chronological order), excluding already-compacted older records.
func ActiveWindowRecords(records []Record) []Record {
	if len(records) == 0 {
		return nil
	}
	lastCompact, keepFrom := CompactWindowBounds(records)
	if lastCompact < 0 {
		return records
	}
	out := make([]Record, 0, len(records)-keepFrom+1)
	out = append(out, records[lastCompact])
	for i := keepFrom; i < len(records); i++ {
		if i == lastCompact {
			continue
		}
		out = append(out, records[i])
	}
	return out
}

func nextRecordSeq(records []Record) int64 {
	var maxSeq int64
	for _, r := range records {
		if r.Seq > maxSeq {
			maxSeq = r.Seq
		}
	}
	if n := int64(len(records)); n > maxSeq {
		return n + 1
	}
	return maxSeq + 1
}

// --- Compaction Request Assembly ---

// BuildCompactRequest assembles a live SessionCompactRequest for sessionID using
// this Agent's active prompt, tools, model, retry-wrapped stream, and event sink.
// Callers (such as session.Compact) should invoke it inside WithSessionLock.
func (a *Agent) BuildCompactRequest(ctx context.Context, sessionID, model string, records []Record) (SessionCompactRequest, error) {
	if a == nil {
		return SessionCompactRequest{}, errors.New("axle: agent is required")
	}
	if sessionID == "" {
		return SessionCompactRequest{}, errors.New("axle: session id is required")
	}
	resolvedModel := a.resolveModel(model)
	sameModel := resolvedModel == a.model
	var (
		sysPrompt SystemPrompt
		specs     []ToolSpec
	)
	if sameModel {
		tools, err := a.resolveTools(ctx, 1, sessionID, a.sessions, nil)
		if err != nil {
			return SessionCompactRequest{}, err
		}
		specs = make([]ToolSpec, 0, len(tools))
		for _, t := range tools {
			specs = append(specs, t.Spec())
		}
		sysPrompt, err = a.promptComposer.Compose(ctx, PromptState{
			SessionID: sessionID,
			Tools:     specs,
		})
		if err != nil {
			return SessionCompactRequest{}, err
		}
	}
	return SessionCompactRequest{
		Store:         a.sessions,
		SessionID:     sessionID,
		Model:         resolvedModel,
		ContextWindow: a.ContextWindow(),
		MaxTokens:     a.maxTokens,
		System:        sysPrompt,
		Tools:         specs,
		Records:       records,
		SameModel:     sameModel,
		Stream:        a.compactionStreamFunc(sessionID, 0),
		Emit:          func(ev Event) { a.emit(ctx, ev) },
		AcquireLock:   a.locks.acquire,
	}, nil
}

func (a *Agent) compactionStreamFunc(sessionID string, step int) StreamFunc {
	return func(ctx context.Context, req ModelRequest) (ModelStream, error) {
		prov := a.live.getLLMProvider()
		if prov == nil {
			return nil, errors.New("axle: provider is not configured")
		}
		return a.openStreamWithRetry(ctx, sessionID, step, a.wrapModelStream(prov.Stream), req)
	}
}
