package provider

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/skoowoo/axle/runtime"
)

type ErrorKind = runtime.ErrorKind

const (
	ErrAuth            ErrorKind = runtime.ErrKindAuth
	ErrRateLimit       ErrorKind = runtime.ErrKindRateLimit
	ErrContextOverflow ErrorKind = runtime.ErrKindContextOverflow
	ErrBadRequest      ErrorKind = runtime.ErrKindBadRequest
	ErrServer          ErrorKind = runtime.ErrKindServer
	ErrNetwork         ErrorKind = runtime.ErrKindNetwork
	ErrUnknown         ErrorKind = runtime.ErrKindUnknown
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
	return e.Kind == ErrRateLimit || e.Kind == ErrServer || e.Kind == ErrNetwork
}

func (e *APIError) IsContextOverflow() bool {
	return e.Kind == ErrContextOverflow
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
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

func classifyHTTPError(providerID string, status int, body string) *APIError {
	lower := strings.ToLower(body)
	kind := ErrUnknown
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		kind = ErrAuth
	case status == http.StatusRequestTimeout:
		kind = ErrNetwork
	case status == http.StatusTooManyRequests:
		kind = ErrRateLimit
	case status >= 500:
		kind = ErrServer
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		if isContextOverflowMessage(lower) {
			kind = ErrContextOverflow
		} else {
			kind = ErrBadRequest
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
	kind := ErrUnknown
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden ||
		strings.Contains(combined, "authentication") || strings.Contains(combined, "permission_denied") || strings.Contains(combined, "unauthenticated"):
		kind = ErrAuth
	case status == http.StatusTooManyRequests ||
		strings.Contains(combined, "rate_limit") || strings.Contains(combined, "resource_exhausted") || strings.Contains(combined, "too many requests"):
		kind = ErrRateLimit
	case status == http.StatusRequestTimeout || strings.Contains(combined, "timeout"):
		kind = ErrNetwork
	case isContextOverflowMessage(combined):
		kind = ErrContextOverflow
	case status >= 500 ||
		strings.Contains(combined, "overloaded") || strings.Contains(combined, "server_error") ||
		strings.Contains(combined, "internal") || strings.Contains(combined, "unavailable"):
		kind = ErrServer
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity ||
		strings.Contains(combined, "invalid_request") || strings.Contains(combined, "invalid_argument"):
		kind = ErrBadRequest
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
