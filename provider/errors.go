package provider

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type ErrorKind string

const (
	ErrAuth            ErrorKind = "auth"
	ErrRateLimit       ErrorKind = "rate_limit"
	ErrContextOverflow ErrorKind = "context_overflow"
	ErrBadRequest      ErrorKind = "bad_request"
	ErrServer          ErrorKind = "server"
	ErrNetwork         ErrorKind = "network"
	ErrUnknown         ErrorKind = "unknown"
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

func classifyHTTPError(providerID string, status int, body string) *APIError {
	lower := strings.ToLower(body)
	kind := ErrUnknown
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		kind = ErrAuth
	case status == http.StatusTooManyRequests:
		kind = ErrRateLimit
	case status >= 500:
		kind = ErrServer
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		if strings.Contains(lower, "context length") ||
			strings.Contains(lower, "maximum context") ||
			strings.Contains(lower, "too many tokens") ||
			strings.Contains(lower, "prompt is too long") {
			kind = ErrContextOverflow
		} else {
			kind = ErrBadRequest
		}
	}
	msg := strings.TrimSpace(body)
	if len(msg) > 512 {
		msg = msg[:512] + "..."
	}
	return &APIError{
		Provider:   providerID,
		StatusCode: status,
		Kind:       kind,
		Message:    msg,
		RawBody:    body,
	}
}

func readErrorBody(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 8192))
	return strings.TrimSpace(string(bytes.TrimSpace(b)))
}
