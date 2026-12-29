package llmprovider

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

type ErrorKind = runtime.ErrorKind

const (
	ErrKindAuth            ErrorKind = runtime.ErrKindAuth
	ErrKindRateLimit       ErrorKind = runtime.ErrKindRateLimit
	ErrKindContextOverflow ErrorKind = runtime.ErrKindContextOverflow
	ErrKindBadRequest      ErrorKind = runtime.ErrKindBadRequest
	ErrKindServer          ErrorKind = runtime.ErrKindServer
	ErrKindNetwork         ErrorKind = runtime.ErrKindNetwork
	ErrKindUnknown         ErrorKind = runtime.ErrKindUnknown
)

// APIError normalizes provider-specific HTTP and stream failures for retry/fallback policies.
type APIError struct {
	Provider   string
	StatusCode int
	Kind       ErrorKind
	Message    string
	RawBody    string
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
	return e.Kind == ErrKindRateLimit || e.Kind == ErrKindServer || e.Kind == ErrKindNetwork
}

func (e *APIError) IsContextOverflow() bool {
	return e.Kind == ErrKindContextOverflow
}

func IsErrorKind(err error, kind ErrorKind) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Kind == kind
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
	kind := ErrKindUnknown
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		kind = ErrKindAuth
	case status == http.StatusRequestTimeout:
		kind = ErrKindNetwork
	case status == http.StatusTooManyRequests:
		kind = ErrKindRateLimit
	case status >= 500:
		kind = ErrKindServer
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		if isContextOverflowMessage(lower) {
			kind = ErrKindContextOverflow
		} else {
			kind = ErrKindBadRequest
		}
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
	kind := ErrKindUnknown
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden ||
		strings.Contains(combined, "authentication") || strings.Contains(combined, "permission_denied") || strings.Contains(combined, "unauthenticated"):
		kind = ErrKindAuth
	case status == http.StatusTooManyRequests ||
		strings.Contains(combined, "rate_limit") || strings.Contains(combined, "resource_exhausted") || strings.Contains(combined, "too many requests"):
		kind = ErrKindRateLimit
	case status == http.StatusRequestTimeout || strings.Contains(combined, "timeout"):
		kind = ErrKindNetwork
	case isContextOverflowMessage(combined):
		kind = ErrKindContextOverflow
	case status >= 500 ||
		strings.Contains(combined, "overloaded") || strings.Contains(combined, "server_error") ||
		strings.Contains(combined, "internal") || strings.Contains(combined, "unavailable"):
		kind = ErrKindServer
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity ||
		strings.Contains(combined, "invalid_request") || strings.Contains(combined, "invalid_argument"):
		kind = ErrKindBadRequest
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

func readErrorBody(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 8192))
	return strings.TrimSpace(string(bytes.TrimSpace(b)))
}
