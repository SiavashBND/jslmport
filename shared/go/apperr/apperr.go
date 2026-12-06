// Package apperr defines the platform-wide error model and its JSON form:
//
//	{ "error": { "code": "QUOTE_EXPIRED", "message": "…", "details": {}, "request_id": "…" } }
package apperr

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

// Generic codes shared by all services. Services define their own
// domain codes (e.g. QUOTE_EXPIRED) with New.
const (
	CodeValidation            = "VALIDATION_ERROR"
	CodeUnauthorized          = "UNAUTHORIZED"
	CodeForbidden             = "FORBIDDEN"
	CodeNotFound              = "NOT_FOUND"
	CodeConflict              = "CONFLICT"
	CodeInvalidTransition     = "INVALID_TRANSITION"
	CodeIdempotencyMismatch   = "IDEMPOTENCY_KEY_MISMATCH"
	CodeIdempotencyInProgress = "IDEMPOTENCY_REQUEST_IN_PROGRESS"
	CodeBusinessRule          = "BUSINESS_RULE_VIOLATION"
	CodeRateLimited           = "RATE_LIMITED"
	CodeInternal              = "INTERNAL_ERROR"
	CodeUnavailable           = "SERVICE_UNAVAILABLE"
)

// Error is an error that knows how to render itself to clients.
type Error struct {
	Status  int            `json:"-"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
	cause   error
}

func (e *Error) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.cause)
	}
	return e.Code + ": " + e.Message
}

func (e *Error) Unwrap() error { return e.cause }

// WithDetails returns a copy of e with details attached.
func (e *Error) WithDetails(d map[string]any) *Error {
	c := *e
	c.Details = d
	return &c
}

// Wrap returns a copy of e that wraps cause (cause is never sent to clients).
func (e *Error) Wrap(cause error) *Error {
	c := *e
	c.cause = cause
	return &c
}

// Is matches errors by code so that errors.Is(err, apperr.NotFound("")) works.
func (e *Error) Is(target error) bool {
	var t *Error
	return errors.As(target, &t) && t.Code == e.Code
}

func New(status int, code, msg string) *Error {
	return &Error{Status: status, Code: code, Message: msg}
}

func Validation(msg string, details map[string]any) *Error {
	return &Error{Status: http.StatusBadRequest, Code: CodeValidation, Message: msg, Details: details}
}
func Unauthorized(msg string) *Error { return New(http.StatusUnauthorized, CodeUnauthorized, msg) }
func Forbidden(msg string) *Error    { return New(http.StatusForbidden, CodeForbidden, msg) }
func NotFound(msg string) *Error     { return New(http.StatusNotFound, CodeNotFound, msg) }
func Conflict(msg string) *Error     { return New(http.StatusConflict, CodeConflict, msg) }
func InvalidTransition(from, to string) *Error {
	return New(http.StatusConflict, CodeInvalidTransition, "transition not allowed").
		WithDetails(map[string]any{"from": from, "to": to})
}
func BusinessRule(code, msg string) *Error { return New(http.StatusUnprocessableEntity, code, msg) }
func RateLimited(msg string) *Error        { return New(http.StatusTooManyRequests, CodeRateLimited, msg) }
func Internal(cause error) *Error {
	return New(http.StatusInternalServerError, CodeInternal, "internal error").Wrap(cause)
}
func Unavailable(msg string) *Error { return New(http.StatusServiceUnavailable, CodeUnavailable, msg) }

// From converts any error into *Error (unknown errors become INTERNAL_ERROR).
func From(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return Internal(err)
}

type body struct {
	Error struct {
		*Error
		Details   map[string]any `json:"details"`
		RequestID string         `json:"request_id,omitempty"`
	} `json:"error"`
}

// Write renders err as the standard JSON error body. 5xx errors are logged
// with their cause; the cause is never exposed to the client.
func Write(w http.ResponseWriter, r *http.Request, err error) {
	e := From(err)
	if e.Status >= 500 {
		slog.Default().ErrorContext(r.Context(), "request failed", "code", e.Code, "error", err.Error())
	}
	var b body
	b.Error.Error = e
	b.Error.Details = e.Details
	if b.Error.Details == nil {
		b.Error.Details = map[string]any{}
	}
	b.Error.RequestID = reqctx.RequestID(r.Context())
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.Status)
	_ = json.NewEncoder(w).Encode(b)
}
