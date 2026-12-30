package axle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
)

// --- Structured Output API ---

// Runner is the minimal execution contract accepted by RunTyped and RunTypedText.
// Both *axle.Harness and *runtime.Agent satisfy Runner directly.
type Runner interface {
	Run(ctx context.Context, in runtime.RunInput) (*runtime.RunResult, error)
}

// TypedResult holds the parsed structured output alongside the underlying runtime.RunResult.
type TypedResult[T any] struct {
	Value  T
	Raw    string
	Result *runtime.RunResult
}

// RunTypedText is a convenience wrapper for running a single text prompt on
// sessionID constrained to the JSON Schema of T.
func RunTypedText[T any](ctx context.Context, r Runner, sessionID, text string, opts ...TypedOption[T]) (*TypedResult[T], error) {
	return RunTyped[T](ctx, r, runtime.RunInput{
		SessionID: sessionID,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock(text)},
	}, opts...)
}

// RunTyped executes an agent run and decodes the final response into T using a JSON Schema
// derived automatically from T. If the model returns invalid JSON or fails validation,
// RunTyped feeds the error back to the model and retries up to the configured repair limit.
func RunTyped[T any](ctx context.Context, r Runner, in runtime.RunInput, opts ...TypedOption[T]) (*TypedResult[T], error) {
	if r == nil {
		return nil, errors.New("axle: runner is required")
	}
	cfg := typedCfg[T]{
		name:    "output",
		retries: 2,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	var schemaBytes json.RawMessage
	if in.ResponseFormat != nil && len(in.ResponseFormat.Schema) > 0 {
		schemaBytes = in.ResponseFormat.Schema
	} else {
		sch, err := jsonschema.For[T](nil)
		if err != nil {
			return nil, fmt.Errorf("axle: derive schema for structured output: %w", err)
		}
		b, err := json.Marshal(sch)
		if err != nil {
			return nil, fmt.Errorf("axle: marshal structured output schema: %w", err)
		}
		schemaBytes = b
	}

	rf := &runtime.ResponseFormat{
		Name:   cfg.name,
		Schema: schemaBytes,
		Strict: true,
	}
	if in.ResponseFormat != nil {
		if in.ResponseFormat.Name != "" {
			rf.Name = in.ResponseFormat.Name
		}
		if len(in.ResponseFormat.Schema) > 0 {
			rf.Strict = in.ResponseFormat.Strict
		}
	}

	schemaGuidance := fmt.Sprintf(
		"Return ONLY a single valid JSON value matching this JSON Schema (no markdown fences, no extra commentary):\n%s",
		string(schemaBytes),
	)

	runIn := in
	runIn.ResponseFormat = rf
	baseReminder := strings.TrimSpace(runIn.Reminder)
	if baseReminder != "" {
		runIn.Reminder = baseReminder + "\n\n" + schemaGuidance
	} else {
		runIn.Reminder = schemaGuidance
	}

	// When NoPersist is requested, share one ephemeral in-memory store across repair
	// attempts so repair turns keep full prompt and tool history without writing to ag's store.
	if in.NoPersist && runIn.SessionStore == nil {
		runIn.SessionStore = store.NewEphemeralStore()
	}

	var totalUsage runtime.Usage
	var totalSteps int
	var lastRes *runtime.RunResult
	var lastErr error

	for attempt := 0; attempt <= cfg.retries; attempt++ {
		res, err := r.Run(ctx, runIn)
		if err != nil {
			return nil, err
		}
		lastRes = res
		totalSteps += res.Steps
		totalUsage.Add(res.TotalUsage)

		if res.StopReason != "" && res.StopReason != runtime.StopEndTurn {
			outRes := *res
			outRes.Steps = totalSteps
			outRes.TotalUsage = totalUsage
			if res.StopReason == runtime.StopSuspended {
				return &TypedResult[T]{
					Raw:    res.Message.Text(),
					Result: &outRes,
				}, runtime.ErrSessionSuspended
			}
			return &TypedResult[T]{
				Raw:    res.Message.Text(),
				Result: &outRes,
			}, fmt.Errorf("axle: structured output stopped early: %s", res.StopReason)
		}

		raw := extractJSONPayload(res.Message.Text())
		var val T
		if uerr := json.Unmarshal([]byte(raw), &val); uerr != nil {
			lastErr = fmt.Errorf("invalid JSON output: %w", uerr)
		} else if cfg.validator != nil {
			if verr := cfg.validator(val); verr != nil {
				lastErr = fmt.Errorf("validation failed: %w", verr)
			} else {
				lastErr = nil
			}
		} else {
			lastErr = nil
		}

		if lastErr == nil {
			outRes := *res
			outRes.Steps = totalSteps
			outRes.TotalUsage = totalUsage
			return &TypedResult[T]{
				Value:  val,
				Raw:    raw,
				Result: &outRes,
			}, nil
		}

		if attempt == cfg.retries {
			break
		}

		// Feed the exact parse/validation error back for self-repair.
		repairMsg := fmt.Sprintf(
			"Your previous output could not be parsed (%v).\nPrevious output:\n%s\n\nPlease output ONLY valid JSON strictly matching the required schema.",
			lastErr, res.Message.Text(),
		)
		runIn.SessionID = res.SessionID
		runIn.Blocks = []runtime.ContentBlock{runtime.TextBlock(repairMsg)}
	}

	outRes := *lastRes
	outRes.Steps = totalSteps
	outRes.TotalUsage = totalUsage
	return &TypedResult[T]{
		Raw:    lastRes.Message.Text(),
		Result: &outRes,
	}, fmt.Errorf("axle: structured output failed after %d repair attempt(s): %w", cfg.retries, lastErr)
}

// --- Options ---

// TypedOption configures RunTyped and RunTypedText behavior.
type TypedOption[T any] func(*typedCfg[T])

// WithTypedRetries sets how many repair turns are allowed if JSON decoding or validation fails (default 2).
func WithTypedRetries[T any](n int) TypedOption[T] {
	return func(c *typedCfg[T]) {
		if n >= 0 {
			c.retries = n
		}
	}
}

// WithTypedName sets the JSON schema name sent to providers that require one (default "output").
func WithTypedName[T any](name string) TypedOption[T] {
	return func(c *typedCfg[T]) {
		if strings.TrimSpace(name) != "" {
			c.name = strings.TrimSpace(name)
		}
	}
}

// WithTypedValidator attaches a domain validation hook; validation failures trigger automatic repair retries.
func WithTypedValidator[T any](fn func(T) error) TypedOption[T] {
	return func(c *typedCfg[T]) { c.validator = fn }
}

// --- Internal Helpers ---

type typedCfg[T any] struct {
	name      string
	retries   int
	validator func(T) error
}

func extractJSONPayload(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			inner := s[idx+1:]
			if end := strings.LastIndex(inner, "```"); end >= 0 {
				s = strings.TrimSpace(inner[:end])
			}
		}
	}
	if json.Valid([]byte(s)) {
		return s
	}
	// Fallback: locate outermost JSON object or array.
	objStart, objEnd := strings.IndexByte(s, '{'), strings.LastIndexByte(s, '}')
	arrStart, arrEnd := strings.IndexByte(s, '['), strings.LastIndexByte(s, ']')
	if objStart >= 0 && objEnd > objStart && (arrStart < 0 || objStart < arrStart) {
		cand := strings.TrimSpace(s[objStart : objEnd+1])
		if json.Valid([]byte(cand)) {
			return cand
		}
	}
	if arrStart >= 0 && arrEnd > arrStart {
		cand := strings.TrimSpace(s[arrStart : arrEnd+1])
		if json.Valid([]byte(cand)) {
			return cand
		}
	}
	return s
}
