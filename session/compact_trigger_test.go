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
