package session_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/session"
)

func TestIdleTriggerAndAnyTrigger(t *testing.T) {
	ctx := context.Background()
	idle := session.IdleTrigger(30*time.Minute, 0.35)

	if ok, _ := idle.ShouldCompact(ctx, session.CompactState{
		ContextWindow:         100_000,
		ReservedOutput:        20_000,
		EstimatedTokens:       40_000,
		StepsSinceLastCompact: 3,
		IdleDuration:          15 * time.Minute,
	}); ok {
		t.Fatal("expected IdleTrigger false when below idle duration")
	}

	if ok, _ := idle.ShouldCompact(ctx, session.CompactState{
		ContextWindow:         100_000,
		ReservedOutput:        20_000,
		EstimatedTokens:       40_000,
		StepsSinceLastCompact: 0,
		IdleDuration:          45 * time.Minute,
	}); ok {
		t.Fatal("expected IdleTrigger false when StepsSinceLastCompact == 0")
	}

	if ok, _ := idle.ShouldCompact(ctx, session.CompactState{
		ContextWindow:         100_000,
		ReservedOutput:        20_000,
		EstimatedTokens:       10_000,
		StepsSinceLastCompact: 2,
		IdleDuration:          45 * time.Minute,
	}); ok {
		t.Fatal("expected IdleTrigger false when below minRatio")
	}

	if ok, reason := idle.ShouldCompact(ctx, session.CompactState{
		ContextWindow:         100_000,
		ReservedOutput:        20_000,
		EstimatedTokens:       30_000,
		StepsSinceLastCompact: 2,
		IdleDuration:          45 * time.Minute,
	}); !ok || !strings.Contains(reason, "idle") {
		t.Fatalf("expected IdleTrigger to fire, got ok=%v reason=%q", ok, reason)
	}

	combined := session.AnyTrigger(nil, session.ThresholdTrigger(0.80), session.IdleTrigger(30*time.Minute, 0.35))
	if ok, reason := combined.ShouldCompact(ctx, session.CompactState{
		ContextWindow:         100_000,
		ReservedOutput:        20_000,
		EstimatedTokens:       30_000,
		StepsSinceLastCompact: 2,
		IdleDuration:          35 * time.Minute,
	}); !ok || !strings.Contains(reason, "idle") {
		t.Fatalf("expected AnyTrigger to fire via IdleTrigger, got ok=%v reason=%q", ok, reason)
	}
	if ok, reason := combined.ShouldCompact(ctx, session.CompactState{
		ContextWindow:         100_000,
		ReservedOutput:        20_000,
		EstimatedTokens:       70_000,
		StepsSinceLastCompact: 2,
		IdleDuration:          1 * time.Minute,
	}); !ok || !strings.Contains(reason, "tokens") {
		t.Fatalf("expected AnyTrigger to fire via ThresholdTrigger, got ok=%v reason=%q", ok, reason)
	}
}

func TestAdaptiveAsyncRatioAndTrigger(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		effWindow int
		wantRatio float64
	}{
		{32_000, 0.60},
		{64_000, 0.60},
		{128_000, 0.55},
		{200_000, 0.50},
		{400_000, 0.40},
		{1_000_000, 0.30},
		{2_000_000, 0.30},
	}
	prevLimit := 0
	for _, tc := range cases {
		got := session.AdaptiveAsyncRatio(tc.effWindow)
		if got < tc.wantRatio-1e-6 || got > tc.wantRatio+1e-6 {
			t.Fatalf("AdaptiveAsyncRatio(%d) = %.4f, want %.4f", tc.effWindow, got, tc.wantRatio)
		}
		limit := int(float64(tc.effWindow) * got)
		if limit < prevLimit {
			t.Fatalf("expected monotonic token threshold as window grows: eff=%d limit=%d < prev=%d", tc.effWindow, limit, prevLimit)
		}
		prevLimit = limit
	}

	trig := session.AdaptiveAsyncTrigger()
	// 1M effective window -> 30% = 300k tokens.
	if ok, _ := trig.ShouldCompact(ctx, session.CompactState{
		ContextWindow:   1_016_384,
		ReservedOutput:  16_384,
		EstimatedTokens: 299_999,
	}); ok {
		t.Fatal("expected AdaptiveAsyncTrigger false below 30% on 1M window")
	}
	if ok, reason := trig.ShouldCompact(ctx, session.CompactState{
		ContextWindow:   1_016_384,
		ReservedOutput:  16_384,
		EstimatedTokens: 300_000,
	}); !ok || !strings.Contains(reason, "30%") {
		t.Fatalf("expected AdaptiveAsyncTrigger to fire at 30%% on 1M window, got ok=%v reason=%q", ok, reason)
	}

	// Small 32k effective window -> 60% = 19_200 tokens.
	if ok, _ := trig.ShouldCompact(ctx, session.CompactState{
		ContextWindow:   38_400,
		ReservedOutput:  6_400,
		EstimatedTokens: 19_199,
	}); ok {
		t.Fatal("expected AdaptiveAsyncTrigger false below 60% on 32k window")
	}
	if ok, reason := trig.ShouldCompact(ctx, session.CompactState{
		ContextWindow:   38_400,
		ReservedOutput:  6_400,
		EstimatedTokens: 19_200,
	}); !ok || !strings.Contains(reason, "60%") {
		t.Fatalf("expected AdaptiveAsyncTrigger to fire at 60%% on 32k window, got ok=%v reason=%q", ok, reason)
	}
}
