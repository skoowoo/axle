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
		ratio = DefaultSyncThreshold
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

// AdaptiveAsyncRatio returns the dynamic background async compaction ratio of
// EffectiveWindow: 60% for smaller windows (<=64k), tapering smoothly down to
// 30% for 1M+ windows so large-context sessions compact completed episodes well
// before latency and token costs balloon.
func AdaptiveAsyncRatio(effWindow int) float64 {
	type anchor struct {
		window float64
		ratio  float64
	}
	anchors := [...]anchor{
		{64_000, 0.60},
		{128_000, 0.55},
		{200_000, 0.50},
		{400_000, 0.40},
		{1_000_000, 0.30},
	}
	if effWindow <= 0 {
		return anchors[0].ratio
	}
	w := float64(effWindow)
	if w <= anchors[0].window {
		return anchors[0].ratio
	}
	last := anchors[len(anchors)-1]
	if w >= last.window {
		return last.ratio
	}
	for i := 1; i < len(anchors); i++ {
		if w <= anchors[i].window {
			lo, hi := anchors[i-1], anchors[i]
			t := (w - lo.window) / (hi.window - lo.window)
			return lo.ratio + t*(hi.ratio-lo.ratio)
		}
	}
	return last.ratio
}

// AdaptiveAsyncTrigger triggers background async compaction using
// AdaptiveAsyncRatio(EffectiveWindow).
func AdaptiveAsyncTrigger() Trigger {
	return TriggerFunc(func(_ context.Context, s CompactState) (bool, string) {
		eff := s.EffectiveWindow()
		if eff <= 0 {
			return false, ""
		}
		ratio := AdaptiveAsyncRatio(eff)
		limit := int(float64(eff) * ratio)
		if s.EstimatedTokens >= limit {
			return true, fmt.Sprintf("tokens %d >= %d (%.0f%%)", s.EstimatedTokens, limit, ratio*100)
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
