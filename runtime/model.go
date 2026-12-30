package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
)

type modelCallOutcome struct {
	Message    Message
	Usage      Usage
	StopReason StopReason
	TTFTMs     int64
}

func (a *Agent) callModel(ctx context.Context, sessionID string, step int, stepStarted time.Time, req ModelRequest) (modelCallOutcome, error) {
	prov := a.live.getLLMProvider()

	effectiveModel := req.Model
	streamFn := a.wrapModelStream(func(ctx context.Context, r ModelRequest) (ModelStream, error) {
		effectiveModel = r.Model
		return prov.Stream(ctx, r)
	})

	for attempt := 0; ; attempt++ {
		effectiveModel = req.Model
		stream, err := streamFn(ctx, req)
		if err != nil {
			if !a.waitRetry(ctx, sessionID, step, attempt, err) {
				return modelCallOutcome{}, err
			}
			continue
		}

		sigProvider := resolveLLMProviderID(prov, effectiveModel)
		out, emittedAny, serr := a.consumeStream(ctx, stream, sessionID, step, stepStarted, effectiveModel, sigProvider)
		_ = stream.Close()
		if serr == nil {
			return out, nil
		}
		// Only retry mid-stream failures if nothing was emitted to the caller yet.
		if !emittedAny && a.waitRetry(ctx, sessionID, step, attempt, serr) {
			continue
		}
		return out, serr
	}
}

func (a *Agent) openStreamWithRetry(ctx context.Context, sessionID string, step int, streamFn StreamFunc, req ModelRequest) (ModelStream, error) {
	for attempt := 0; ; attempt++ {
		stream, err := streamFn(ctx, req)
		if err == nil {
			return stream, nil
		}
		if !a.waitRetry(ctx, sessionID, step, attempt, err) {
			return nil, err
		}
	}
}

func (a *Agent) wrapModelStream(base StreamFunc) StreamFunc {
	fn := base
	for i := len(a.modelInterceptors) - 1; i >= 0; i-- {
		fn = a.modelInterceptors[i](fn)
	}
	return fn
}

func (a *Agent) waitRetry(ctx context.Context, sessionID string, step, attempt int, err error) bool {
	if a.retry == nil || ctx.Err() != nil {
		return false
	}
	dec := a.retry.Decide(attempt, err)
	if !dec.Retry {
		return false
	}
	status := fmt.Sprintf("retrying model call (attempt %d, waiting %s): %s",
		attempt+1, dec.Delay.Round(time.Millisecond), strings.TrimSpace(err.Error()))
	a.emit(ctx, Event{
		Type:      EventStatus,
		SessionID: sessionID,
		Step:      step,
		Status:    status,
	})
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

func (a *Agent) consumeStream(
	ctx context.Context,
	stream ModelStream,
	sessionID string,
	step int,
	stepStarted time.Time,
	model, sigProvider string,
) (modelCallOutcome, bool, error) {
	var textBuf, thoughtBuf strings.Builder
	var thoughtSig string
	var calls []ToolCall
	var usage Usage
	var stopReason StopReason
	var ttftMs int64
	gotFirstToken := false
	emittedAny := false

	for {
		ev, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return modelCallOutcome{Usage: usage, TTFTMs: ttftMs}, emittedAny, err
		}
		switch ev.Type {
		case ModelEventTextDelta:
			if ev.Delta != "" {
				emittedAny = true
				if !gotFirstToken {
					gotFirstToken = true
					ttftMs = time.Since(stepStarted).Milliseconds()
				}
				textBuf.WriteString(ev.Delta)
				a.emit(ctx, Event{Type: EventTextDelta, SessionID: sessionID, Step: step, Delta: ev.Delta})
			}
			if ev.Signature != "" {
				thoughtSig = ev.Signature
			}
		case ModelEventThoughtDelta:
			if ev.Delta != "" {
				emittedAny = true
				if !gotFirstToken {
					gotFirstToken = true
					ttftMs = time.Since(stepStarted).Milliseconds()
				}
				thoughtBuf.WriteString(ev.Delta)
				a.emit(ctx, Event{Type: EventThoughtDelta, SessionID: sessionID, Step: step, Delta: ev.Delta})
			}
			if ev.Signature != "" {
				thoughtSig = ev.Signature
			}
		case ModelEventToolCall:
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
		case ModelEventUsage:
			if ev.Usage != nil {
				usage.Add(*ev.Usage)
			}
		case ModelEventDone:
			if ev.StopReason != "" {
				stopReason = normalizeModelStopReason(ev.StopReason)
			}
		}
	}

	if usage.Total() > 0 {
		a.emit(ctx, Event{
			Type:       EventUsage,
			SessionID:  sessionID,
			Step:       step,
			Usage:      &usage,
			DurationMs: time.Since(stepStarted).Milliseconds(),
			TTFTMs:     ttftMs,
		})
	}

	var blocks []ContentBlock
	if thoughtBuf.Len() > 0 {
		blocks = append(blocks, ContentBlock{
			Type:              BlockThought,
			Thought:           thoughtBuf.String(),
			Signature:         thoughtSig,
			SignatureProvider: sigProvider,
		})
	}
	if textBuf.Len() > 0 {
		tb := TextBlock(textBuf.String())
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
		blocks = append(blocks, ContentBlock{
			Type:              BlockToolCall,
			ToolCall:          &c,
			Signature:         sig,
			SignatureProvider: sp,
		})
	}

	msg := Message{
		ID:        uuid.NewString(),
		Role:      RoleAssistant,
		Blocks:    blocks,
		Model:     model,
		Usage:     &usage,
		CreatedAt: time.Now(),
	}
	return modelCallOutcome{
		Message:    msg,
		Usage:      usage,
		StopReason: stopReason,
		TTFTMs:     ttftMs,
	}, emittedAny, nil
}

type providerIDResolver interface {
	ResolveLLMProviderID(modelSpec string) string
}

func resolveLLMProviderID(prov LLMProvider, modelSpec string) string {
	if r, ok := prov.(providerIDResolver); ok {
		if id := r.ResolveLLMProviderID(modelSpec); id != "" {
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

func isContextOverflow(err error) bool {
	if kind, _ := ClassifyError(err); kind == ErrKindContextOverflow {
		return true
	}
	var ov interface{ IsContextOverflow() bool }
	return errors.As(err, &ov) && ov.IsContextOverflow()
}

// normalizeModelStopReason maps provider-native finish reasons (OpenAI "stop"/"length",
// Gemini "stop"/"safety", Anthropic "end_turn"/"max_tokens") onto runtime.Stop* constants.
func normalizeModelStopReason(raw string) StopReason {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "end_turn", "stop", "stop_sequence":
		return StopEndTurn
	case "max_tokens", "length":
		return StopMaxTokens
	case "tool_use", "tool_calls":
		return StopReason("tool_use")
	case "refusal", "content_filter", "safety", "recitation", "prohibited_content":
		return StopRefusal
	default:
		return StopReason(strings.TrimSpace(raw))
	}
}
