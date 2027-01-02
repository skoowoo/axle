package session

import (
	"context"
	"fmt"
	"time"
)

// ThresholdTrigger triggers compacting when estimated tokens cross ratio of
// the effective input context window (ContextWindow minus ReservedOutput).
func ThresholdTrigger(ratio float64) Trigger {
	if ratio <= 0 || ratio >= 1 {
		ratio = DefaultThreshold
	}
	return TriggerFunc(func(_ context.Context, s CompactState) (bool, string) {
		eff := s.EffectiveWindow()
		if eff <= 0 {
			return false, ""
		}
		limit := int(float64(eff) * ratio)
		if s.EstimatedTokens >= limit {
			return true, fmt.Sprintf("tokens %d >= %d", s.EstimatedTokens, limit)
		}
		return false, ""
	})
}

// IdleTrigger triggers compacting when a long-lived session has been idle for at
// least idleAfter (for example, past provider prompt-cache TTL), has accumulated
// new steps since the last compaction, and estimated tokens reach minRatio of the
// effective input context window. Setting minRatio <= 0 skips the token floor.
func IdleTrigger(idleAfter time.Duration, minRatio float64) Trigger {
	return TriggerFunc(func(_ context.Context, s CompactState) (bool, string) {
		if idleAfter <= 0 || s.IdleDuration < idleAfter || s.StepsSinceLastCompact <= 0 {
			return false, ""
		}
		if minRatio > 0 {
			eff := s.EffectiveWindow()
			if eff <= 0 {
				return false, ""
			}
			limit := int(float64(eff) * minRatio)
			if s.EstimatedTokens < limit {
				return false, ""
			}
		}
		return true, fmt.Sprintf("idle %s >= %s", s.IdleDuration.Round(time.Second), idleAfter)
	})
}

// AnyTrigger composes multiple Triggers, firing as soon as any non-nil
// trigger returns true.
func AnyTrigger(triggers ...Trigger) Trigger {
	var active []Trigger
	for _, t := range triggers {
		if t != nil {
			active = append(active, t)
		}
	}
	return TriggerFunc(func(ctx context.Context, s CompactState) (bool, string) {
		for _, t := range active {
			if ok, reason := t.ShouldCompact(ctx, s); ok {
				return true, reason
			}
		}
		return false, ""
	})
}
