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
	StopReason string
	TTFTMs     int64
}

type providerIDResolver interface {
	ResolveProviderID(modelSpec string) string
}

func resolveProviderID(prov Provider, modelSpec string) string {
	if r, ok := prov.(providerIDResolver); ok {
		if id := r.ResolveProviderID(modelSpec); id != "" {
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

func (e *Agent) wrapModelStream(base StreamFunc) StreamFunc {
	fn := base
	for i := len(e.modelInterceptors) - 1; i >= 0; i-- {
		fn = e.modelInterceptors[i](fn)
	}
	return fn
}

func (e *Agent) openStreamWithRetry(ctx context.Context, sessionID string, step int, streamFn StreamFunc, req ModelRequest) (ModelStream, error) {
	for attempt := 0; ; attempt++ {
		stream, err := streamFn(ctx, req)
		if err == nil {
			return stream, nil
		}
		if !e.waitRetry(ctx, sessionID, step, attempt, err) {
			return nil, err
		}
	}
}

func (e *Agent) callModel(ctx context.Context, sessionID string, step int, stepStarted time.Time, req ModelRequest) (modelCallOutcome, error) {
	e.mu.RLock()
	prov := e.provider
	e.mu.RUnlock()

	effectiveModel := req.Model
	streamFn := e.wrapModelStream(func(ctx context.Context, r ModelRequest) (ModelStream, error) {
		effectiveModel = r.Model
		return prov.Stream(ctx, r)
	})

	for attempt := 0; ; attempt++ {
		effectiveModel = req.Model
		stream, err := streamFn(ctx, req)
		if err != nil {
			if !e.waitRetry(ctx, sessionID, step, attempt, err) {
				return modelCallOutcome{}, err
			}
			continue
		}

		sigProvider := resolveProviderID(prov, effectiveModel)
		out, emittedAny, serr := e.consumeStream(ctx, stream, sessionID, step, stepStarted, effectiveModel, sigProvider)
		_ = stream.Close()
		if serr == nil {
			return out, nil
		}
		// Only retry mid-stream failures if nothing was emitted to the caller yet.
		if !emittedAny && e.waitRetry(ctx, sessionID, step, attempt, serr) {
			continue
		}
		return out, serr
	}
}

func (e *Agent) waitRetry(ctx context.Context, sessionID string, step, attempt int, err error) bool {
	if e.retry == nil || ctx.Err() != nil {
		return false
	}
	dec := e.retry.Decide(attempt, err)
	if !dec.Retry {
		return false
	}
	status := fmt.Sprintf("retrying model call (attempt %d, waiting %s): %s",
		attempt+1, dec.Delay.Round(time.Millisecond), strings.TrimSpace(err.Error()))
	e.emit(ctx, Event{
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

func (e *Agent) consumeStream(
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
	var stopReason string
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
				e.emit(ctx, Event{Type: EventTextDelta, SessionID: sessionID, Step: step, Delta: ev.Delta})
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
				e.emit(ctx, Event{Type: EventThoughtDelta, SessionID: sessionID, Step: step, Delta: ev.Delta})
			}
			if ev.Signature != "" {
				thoughtSig = ev.Signature
			}
		case ModelEventToolCall:
			if ev.ToolCall != nil {
				emittedAny = true
				c := *ev.ToolCall
				if ev.Signature != "" {
					if c.Meta == nil {
						c.Meta = map[string]any{}
					}
					c.Meta["signature"] = ev.Signature
					if sigProvider != "" {
						c.Meta["signatureProvider"] = sigProvider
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
		e.emit(ctx, Event{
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
		sig := ""
		sp := ""
		if c.Meta != nil {
			sig, _ = c.Meta["signature"].(string)
			sp, _ = c.Meta["signatureProvider"].(string)
		}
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

// normalizeModelStopReason maps provider-native finish reasons (OpenAI "stop"/"length",
// Gemini "stop"/"safety", Anthropic "end_turn"/"max_tokens") onto runtime.Stop* constants.
func normalizeModelStopReason(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "end_turn", "stop", "stop_sequence":
		return StopEndTurn
	case "max_tokens", "length":
		return StopMaxTokens
	case "tool_use", "tool_calls":
		return "tool_use"
	case "refusal", "content_filter", "safety", "recitation", "prohibited_content":
		return StopRefusal
	default:
		return strings.TrimSpace(raw)
	}
}
