package compact

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
)

// fallbackRuleCompact provides a zero-model deterministic emergency compaction
// path so context-overflow recovery never deadlocks when LLM summarization is
// unconfigured or fails. When startEmitted is true, EventCompactStart was
// already emitted for this attempt and fallbackRuleCompact closes that single lifecycle.
func (e *Engine) fallbackRuleCompact(ctx context.Context, req runtime.SessionCompactRequest, reason string, startEmitted bool) ([]runtime.Record, error) {
	closeFailedIfStarted := func() {
		if startEmitted {
			emitEvent(req.Emit, runtime.Event{Type: runtime.EventCompactEnd, SessionID: req.SessionID, Step: req.Step, Status: "failed"})
		}
	}

	beforeTokens := 0
	if st, err := e.buildCompactState(ctx, req, req.Records, false); err == nil {
		beforeTokens = st.EstimatedTokens
	}

	active := ActiveWindowRecords(req.Records)
	if len(active) <= 1 {
		closeFailedIfStarted()
		return req.Records, nil
	}

	keepFrom := selectRuleFallbackKeepFrom(active, req.KeepFrom)
	if keepFrom == "" {
		closeFailedIfStarted()
		return req.Records, nil
	}
	dropped := activeRecordsBefore(active, keepFrom)
	if len(dropped) == 0 {
		closeFailedIfStarted()
		return req.Records, nil
	}
	summary := buildRuleFallbackSummary(dropped)
	if strings.TrimSpace(summary) == "" {
		closeFailedIfStarted()
		return req.Records, nil
	}

	if !startEmitted {
		emitEvent(req.Emit, runtime.Event{Type: runtime.EventCompactStart, SessionID: req.SessionID, Step: req.Step, Status: "rule_fallback"})
	}
	records, err := runtime.AppendRecord(ctx, req.Store, req.SessionID, req.Records, runtime.Record{
		ID:        uuid.NewString(),
		Kind:      runtime.RecordCompact,
		Summary:   summary,
		KeepFrom:  keepFrom,
		CreatedAt: time.Now(),
		Meta: map[string]any{
			"compactor": "rule_fallback",
			"reason":    reason,
		},
	})
	endStatus := "compacted"
	var compactInfo *runtime.CompactInfo
	if err != nil {
		endStatus = "failed"
	} else {
		afterTokens := 0
		if afterMsgs, perr := e.historyView.Messages(ctx, records); perr == nil {
			afterTokens = e.tokenEstimator.Estimate(req.System, afterMsgs, runtime.Usage{})
		}
		compactInfo = &runtime.CompactInfo{
			BeforeTokens: beforeTokens,
			AfterTokens:  afterTokens,
			KeepFrom:     keepFrom,
		}
	}
	emitEvent(req.Emit, runtime.Event{Type: runtime.EventCompactEnd, SessionID: req.SessionID, Step: req.Step, Status: endStatus, Compact: compactInfo})
	return records, err
}

func selectRuleFallbackKeepFrom(active []runtime.Record, explicitKeepFrom string) string {
	if explicitKeepFrom != "" {
		for i, r := range active {
			if r.ID == explicitKeepFrom && i > 0 {
				return explicitKeepFrom
			}
		}
	}
	var userIndices []int
	for i, r := range active {
		if r.Kind == runtime.RecordMessage && r.Message != nil && r.Message.Role == runtime.RoleUser {
			userIndices = append(userIndices, i)
		}
	}
	if len(userIndices) >= 2 {
		pick := userIndices[len(userIndices)/2]
		if pick == 0 {
			pick = userIndices[len(userIndices)-1]
		}
		if pick > 0 {
			return active[pick].ID
		}
	}
	mid := len(active) / 2
	if mid < 1 {
		mid = 1
	}
	for i := mid; i < len(active); i++ {
		if active[i].Kind == runtime.RecordMessage && active[i].Message != nil && active[i].Message.Role != runtime.RoleTool {
			return active[i].ID
		}
	}
	if mid < len(active) {
		return active[mid].ID
	}
	return ""
}

func activeRecordsBefore(active []runtime.Record, keepFrom string) []runtime.Record {
	for i, r := range active {
		if r.ID == keepFrom {
			return active[:i]
		}
	}
	return nil
}

func buildRuleFallbackSummary(dropped []runtime.Record) string {
	var sb strings.Builder
	sb.WriteString("## Emergency Rule-Based Compaction\n")
	sb.WriteString("- Earlier context was compacted deterministically because model summarization was unavailable. Use recall_history with record_id or query to recover exact earlier details.\n")

	const maxPrevChars = 4000
	for _, r := range dropped {
		if r.Kind == runtime.RecordCompact && strings.TrimSpace(r.Summary) != "" {
			prev := strings.TrimSpace(r.Summary)
			if len(prev) > maxPrevChars {
				prev = prev[:runtime.AlignUTF8End(prev, maxPrevChars)] + "\n...[truncated]"
			}
			sb.WriteString("\n## Preserved Previous Checkpoint\n")
			sb.WriteString(prev)
			sb.WriteString("\n")
			break
		}
	}

	var userPointers []string
	droppedAssistants := 0
	droppedTools := 0
	for _, r := range dropped {
		if r.Kind != runtime.RecordMessage || r.Message == nil {
			continue
		}
		switch r.Message.Role {
		case runtime.RoleUser:
			preview := compactOneLinePreview(r.Message.Text(), 120)
			if preview != "" {
				userPointers = append(userPointers, fmt.Sprintf("- record_id=%s (seq %d): %s", r.ID, r.Seq, preview))
			}
		case runtime.RoleAssistant:
			droppedAssistants++
		case runtime.RoleTool:
			droppedTools++
		}
	}

	if len(userPointers) > 0 {
		const maxPointers = 12
		if len(userPointers) > maxPointers {
			userPointers = userPointers[len(userPointers)-maxPointers:]
		}
		sb.WriteString("\n## Dropped Earlier Turns (Recall Pointers)\n")
		for _, p := range userPointers {
			sb.WriteString(p + "\n")
		}
	}
	if droppedAssistants > 0 || droppedTools > 0 {
		fmt.Fprintf(&sb, "\n- Omitted %d assistant message(s) and %d tool result(s) (recoverable via recall_history).\n", droppedAssistants, droppedTools)
	}
	return strings.TrimSpace(sb.String())
}

func compactOneLinePreview(s string, maxRunes int) string {
	flat := strings.Join(strings.Fields(s), " ")
	runes := []rune(flat)
	if len(runes) <= maxRunes {
		return flat
	}
	return string(runes[:maxRunes]) + "…"
}
