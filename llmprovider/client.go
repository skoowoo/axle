package llmprovider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
)

// DefaultRetryPolicy retries transient model errors up to 3 times with exponential backoff.
func DefaultRetryPolicy(attempt int, err error) runtime.RetryDecision {
	if attempt >= 3 || err == nil || !retryableError(err) {
		return runtime.RetryDecision{}
	}
	return runtime.RetryDecision{
		Retry: true,
		Delay: 400 * time.Millisecond * time.Duration(1<<attempt),
	}
}

// NewModel adapts a static runtime.LLMProvider into a message-level runtime.Model
// using Axle's single stream assembler and retry policy.
func NewModel(prov runtime.LLMProvider, retry runtime.RetryPolicy) runtime.Model {
	return NewDynamicModel(func() runtime.LLMProvider { return prov }, retry)
}

// NewDynamicModel adapts a hot-swappable provider getter into a message-level
// runtime.Model. It consumes provider streams, emits delta/usage events to ctx's
// EventSink (unless req.Silent is true), tracks TTFT and thinking signatures,
// normalizes stop reasons, and retries transient errors before any output is emitted.
func NewDynamicModel(getProvider func() runtime.LLMProvider, retry runtime.RetryPolicy) runtime.Model {
	if retry == nil {
		retry = runtime.RetryPolicyFunc(DefaultRetryPolicy)
	}
	return runtime.ModelFunc(func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelResponse, error) {
		prov := getProvider()
		if prov == nil {
			return runtime.ModelResponse{}, errors.New("llmprovider: provider is not configured")
		}
		stepStarted := time.Now()
		for attempt := 0; ; attempt++ {
			stream, err := prov.Stream(ctx, req)
			if err != nil {
				if !waitRetry(ctx, retry, req, attempt, err) {
					return runtime.ModelResponse{}, err
				}
				continue
			}
			sigProvider := resolveProviderID(prov, req.Model)
			resp, emittedAny, serr := consumeStream(ctx, stream, req, stepStarted, sigProvider)
			_ = stream.Close()
			if serr == nil {
				return resp, nil
			}
			if !emittedAny && waitRetry(ctx, retry, req, attempt, serr) {
				continue
			}
			return resp, serr
		}
	})
}

// Chain applies ModelMiddlewares left-to-right (outermost first) around base.
func Chain(base runtime.Model, middlewares ...runtime.ModelMiddleware) runtime.Model {
	m := base
	for i := len(middlewares) - 1; i >= 0; i-- {
		if middlewares[i] != nil {
			m = middlewares[i](m)
		}
	}
	return m
}

func waitRetry(ctx context.Context, retry runtime.RetryPolicy, req runtime.ModelRequest, attempt int, err error) bool {
	if retry == nil || ctx.Err() != nil {
		return false
	}
	dec := retry.Decide(attempt, err)
	if !dec.Retry {
		return false
	}
	if !req.Silent {
		status := fmt.Sprintf("retrying model call (attempt %d, waiting %s): %s",
			attempt+1, dec.Delay.Round(time.Millisecond), strings.TrimSpace(err.Error()))
		runtime.Emit(ctx, runtime.Event{
			Type:      runtime.EventStatus,
			SessionID: req.SessionID,
			Step:      req.Step,
			Status:    status,
		})
	}
	if dec.Delay <= 0 {
		return true
	}
	timer := time.NewTimer(dec.Delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func consumeStream(
	ctx context.Context,
	stream runtime.ModelStream,
	req runtime.ModelRequest,
	stepStarted time.Time,
	sigProvider string,
) (runtime.ModelResponse, bool, error) {
	var textBuf, thoughtBuf strings.Builder
	var thoughtSig string
	var calls []runtime.ToolCall
	var usage runtime.Usage
	var stopReason runtime.StopReason
	var ttftMs int64
	gotFirstToken := false
	emittedAny := false

	for {
		ev, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return runtime.ModelResponse{Usage: usage, TTFTMs: ttftMs, System: req.System}, emittedAny, err
		}
		switch ev.Type {
		case runtime.ModelEventTextDelta:
			if ev.Delta != "" {
				emittedAny = true
				if !gotFirstToken {
					gotFirstToken = true
					ttftMs = time.Since(stepStarted).Milliseconds()
				}
				textBuf.WriteString(ev.Delta)
				if !req.Silent {
					runtime.Emit(ctx, runtime.Event{
						Type:      runtime.EventTextDelta,
						SessionID: req.SessionID,
						Step:      req.Step,
						Delta:     ev.Delta,
					})
				}
			}
			if ev.Signature != "" {
				thoughtSig = ev.Signature
			}
		case runtime.ModelEventThoughtDelta:
			if ev.Delta != "" {
				emittedAny = true
				if !gotFirstToken {
					gotFirstToken = true
					ttftMs = time.Since(stepStarted).Milliseconds()
				}
				thoughtBuf.WriteString(ev.Delta)
				if !req.Silent {
					runtime.Emit(ctx, runtime.Event{
						Type:      runtime.EventThoughtDelta,
						SessionID: req.SessionID,
						Step:      req.Step,
						Delta:     ev.Delta,
					})
				}
			}
			if ev.Signature != "" {
				thoughtSig = ev.Signature
			}
		case runtime.ModelEventToolCall:
			if ev.ToolCall != nil {
				emittedAny = true
				c := *ev.ToolCall
				if ev.Signature != "" {
					c.Signature = ev.Signature
					if sigProvider != "" {
						c.SignatureProvider = sigProvider
					}
				}
				calls = append(calls, c)
			}
		case runtime.ModelEventUsage:
			if ev.Usage != nil {
				usage.Add(*ev.Usage)
			}
		case runtime.ModelEventDone:
			if ev.StopReason != "" {
				stopReason = NormalizeStopReason(ev.StopReason)
			}
		}
	}

	if !req.Silent && usage.Total() > 0 {
		u := usage
		runtime.Emit(ctx, runtime.Event{
			Type:       runtime.EventUsage,
			SessionID:  req.SessionID,
			Step:       req.Step,
			Usage:      &u,
			DurationMs: time.Since(stepStarted).Milliseconds(),
			TTFTMs:     ttftMs,
		})
	}

	var blocks []runtime.ContentBlock
	if thoughtBuf.Len() > 0 {
		sp := ""
		if thoughtSig != "" {
			sp = sigProvider
		}
		blocks = append(blocks, runtime.ContentBlock{
			Type:              runtime.BlockThought,
			Thought:           thoughtBuf.String(),
			Signature:         thoughtSig,
			SignatureProvider: sp,
		})
	}
	if textBuf.Len() > 0 {
		tb := runtime.TextBlock(textBuf.String())
		if thoughtBuf.Len() == 0 && thoughtSig != "" {
			tb.Signature = thoughtSig
			tb.SignatureProvider = sigProvider
		}
		blocks = append(blocks, tb)
	}
	for i := range calls {
		c := calls[i]
		sig := c.Signature
		sp := c.SignatureProvider
		if sig != "" && sp == "" {
			sp = sigProvider
		}
		blocks = append(blocks, runtime.ContentBlock{
			Type:              runtime.BlockToolCall,
			ToolCall:          &c,
			Signature:         sig,
			SignatureProvider: sp,
		})
	}

	u := usage
	msg := runtime.Message{
		ID:        uuid.NewString(),
		Role:      runtime.RoleAssistant,
		Blocks:    blocks,
		Model:     req.Model,
		Usage:     &u,
		CreatedAt: time.Now(),
	}
	return runtime.ModelResponse{
		Message:    msg,
		Usage:      usage,
		StopReason: stopReason,
		TTFTMs:     ttftMs,
		System:     req.System,
	}, emittedAny, nil
}

func resolveProviderID(prov runtime.LLMProvider, modelSpec string) string {
	if r, ok := prov.(*Router); ok {
		if id := r.resolveProviderID(modelSpec); id != "" {
			return id
		}
	}
	if prefix, _, ok := strings.Cut(modelSpec, "/"); ok && prefix != "" {
		return prefix
	}
	if prov != nil {
		if id := prov.ID(); id != "" && id != "router" {
			return id
		}
	}
	return ""
}

func retryableError(err error) bool {
	if _, retryable := runtime.ClassifyError(err); retryable {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// NormalizeStopReason maps provider-native finish reasons onto runtime.Stop* constants.
func NormalizeStopReason(raw string) runtime.StopReason {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "end_turn", "stop", "stop_sequence":
		return runtime.StopEndTurn
	case "max_tokens", "length":
		return runtime.StopMaxTokens
	case "tool_use", "tool_calls":
		return runtime.StopReason("tool_use")
	case "refusal", "content_filter", "safety", "recitation", "prohibited_content":
		return runtime.StopRefusal
	default:
		return runtime.StopReason(strings.TrimSpace(raw))
	}
}
