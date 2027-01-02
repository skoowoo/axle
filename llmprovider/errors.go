package llmprovider

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// APIError normalizes provider-specific HTTP and stream failures for retry/fallback policies.
type APIError struct {
	Provider   string
	StatusCode int
	Kind       runtime.ErrorKind
	Message    string
	RawBody    string
	Cause      error
}

func (e *APIError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *APIError) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("%s HTTP %d (%s): %s", e.Provider, e.StatusCode, e.Kind, e.Message)
	}
	return fmt.Sprintf("%s (%s): %s", e.Provider, e.Kind, e.Message)
}

func (e *APIError) ErrorKind() runtime.ErrorKind {
	if e == nil || e.Kind == "" {
		return runtime.ErrKindUnknown
	}
	return e.Kind
}

func (e *APIError) Retryable() bool {
	if e == nil || errors.Is(e.Cause, context.Canceled) {
		return false
	}
	return e.Kind == runtime.ErrKindRateLimit || e.Kind == runtime.ErrKindServer || e.Kind == runtime.ErrKindNetwork
}

func (e *APIError) IsContextOverflow() bool {
	return e.Kind == runtime.ErrKindContextOverflow
}

func isContextOverflowMessage(lower string) bool {
	return strings.Contains(lower, "context length") ||
		strings.Contains(lower, "context_length_exceeded") ||
		strings.Contains(lower, "maximum context") ||
		strings.Contains(lower, "exceeds the context window") ||
		strings.Contains(lower, "too many tokens") ||
		strings.Contains(lower, "prompt is too long") ||
		strings.Contains(lower, "input is too long") ||
		strings.Contains(lower, "exceeds the maximum number of tokens") ||
		strings.Contains(lower, "token limit")
}

func truncateErrorMessage(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxBytes {
		return s
	}
	return s[:runtime.AlignUTF8End(s, maxBytes)] + "..."
}

func classifyHTTPError(providerID string, status int, body string) *APIError {
	lower := strings.ToLower(body)
	kind := runtime.ErrKindUnknown
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		kind = runtime.ErrKindAuth
	case status == http.StatusRequestTimeout:
		kind = runtime.ErrKindNetwork
	case status == http.StatusTooManyRequests:
		kind = runtime.ErrKindRateLimit
	case isContextOverflowMessage(lower) && (status == http.StatusBadRequest || status == http.StatusRequestEntityTooLarge || status == http.StatusUnprocessableEntity || status >= 500):
		kind = runtime.ErrKindContextOverflow
	case status >= 500:
		kind = runtime.ErrKindServer
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity || status == http.StatusRequestEntityTooLarge:
		kind = runtime.ErrKindBadRequest
	}
	return &APIError{
		Provider:   providerID,
		StatusCode: status,
		Kind:       kind,
		Message:    truncateErrorMessage(body, 512),
		RawBody:    body,
	}
}

// classifyStreamError turns an in-band SSE error payload (emitted after HTTP 200)
// into a structured *APIError so retry and context-overflow policies work uniformly.
func classifyStreamError(providerID string, status int, errType, msg string) *APIError {
	combined := strings.ToLower(errType + " " + msg)
	kind := runtime.ErrKindUnknown
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden ||
		strings.Contains(combined, "authentication") || strings.Contains(combined, "permission_denied") || strings.Contains(combined, "unauthenticated"):
		kind = runtime.ErrKindAuth
	case status == http.StatusTooManyRequests ||
		strings.Contains(combined, "rate_limit") || strings.Contains(combined, "resource_exhausted") || strings.Contains(combined, "too many requests"):
		kind = runtime.ErrKindRateLimit
	case status == http.StatusRequestTimeout || strings.Contains(combined, "timeout"):
		kind = runtime.ErrKindNetwork
	case isContextOverflowMessage(combined):
		kind = runtime.ErrKindContextOverflow
	case status >= 500 ||
		strings.Contains(combined, "overloaded") || strings.Contains(combined, "server_error") ||
		strings.Contains(combined, "internal") || strings.Contains(combined, "unavailable"):
		kind = runtime.ErrKindServer
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity ||
		strings.Contains(combined, "invalid_request") || strings.Contains(combined, "invalid_argument"):
		kind = runtime.ErrKindBadRequest
	}
	text := strings.TrimSpace(msg)
	if text == "" {
		text = strings.TrimSpace(errType)
	}
	if text == "" {
		text = "stream error"
	}
	return &APIError{
		Provider:   providerID,
		StatusCode: status,
		Kind:       kind,
		Message:    truncateErrorMessage(text, 512),
	}
}

// classifyStreamReadError wraps mid-stream transport read failures into
// structured *APIError values while preserving io.EOF, context.Canceled, and
// underlying error chains via Unwrap.
func classifyStreamReadError(providerID string, err error) error {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, bufio.ErrTooLong) {
		return &APIError{
			Provider: providerID,
			Kind:     runtime.ErrKindUnknown,
			Message:  truncateErrorMessage(err.Error(), 512),
			Cause:    err,
		}
	}
	return &APIError{
		Provider: providerID,
		Kind:     runtime.ErrKindNetwork,
		Message:  truncateErrorMessage(err.Error(), 512),
		Cause:    err,
	}
}

func readErrorBody(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 8192))
	return strings.TrimSpace(string(bytes.TrimSpace(b)))
}
