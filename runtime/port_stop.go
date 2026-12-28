package runtime

import (
	"context"
	"time"
)

type StopState struct {
	Step                  int
	TotalUsage            Usage
	Elapsed               time.Duration
	ConsecutiveToolErrors int
	Meta                  map[string]any
}

type StopCondition interface {
	ShouldStop(ctx context.Context, state StopState) (bool, StopReason)
}

type StopConditionFunc func(ctx context.Context, state StopState) (bool, StopReason)

func (f StopConditionFunc) ShouldStop(ctx context.Context, state StopState) (bool, StopReason) {
	return f(ctx, state)
}
