// Package apperr defines the single error model shared by every V2 module.
//
// Each error carries a stable machine code, an HTTP status and a message that
// is safe to show to the caller. The wrapped cause is kept for logs only and is
// never serialised to clients.
package apperr

import (
	"errors"
	"fmt"
	"net/http"
)

// Code is a stable, documented error identifier (see api/openapi).
type Code string

const (
	CodeBadRequest      Code = "bad_request"
	CodeUnauthenticated Code = "unauthenticated"
	CodeForbidden       Code = "forbidden"
	CodeNotFound        Code = "not_found"
	CodeConflict        Code = "conflict"
	CodeRateLimited     Code = "rate_limited"
	CodeUnavailable     Code = "unavailable"
	CodeSchemaTooNew    Code = "schema_too_new"
	CodeIntegrity       Code = "integrity_failed"
	CodeInternal        Code = "internal"
)

var statusByCode = map[Code]int{
	CodeBadRequest:      http.StatusBadRequest,
	CodeUnauthenticated: http.StatusUnauthorized,
	CodeForbidden:       http.StatusForbidden,
	CodeNotFound:        http.StatusNotFound,
	CodeConflict:        http.StatusConflict,
	CodeRateLimited:     http.StatusTooManyRequests,
	CodeUnavailable:     http.StatusServiceUnavailable,
	CodeSchemaTooNew:    http.StatusServiceUnavailable,
	CodeIntegrity:       http.StatusInternalServerError,
	CodeInternal:        http.StatusInternalServerError,
}

// Error is the application error type.
type Error struct {
	Code    Code
	Message string
	Cause   error
	// Reason is an optional stable, language-neutral sub-code the UI maps
	// to a translated text (FRONTEND-CONTRACT 4.4); Params are its
	// structured arguments and Detail an optional structured payload (e.g.
	// the redacted diff of a revision conflict). None of them carries a
	// secret.
	Reason string
	Params map[string]any
	Detail any
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// Status returns the HTTP status for the error code.
func (e *Error) Status() int {
	if status, ok := statusByCode[e.Code]; ok {
		return status
	}
	return http.StatusInternalServerError
}

// New creates an error without a cause.
func New(code Code, message string) *Error { return &Error{Code: code, Message: message} }

// Reasoned creates an error with a stable reason sub-code and parameters.
func Reasoned(code Code, reason, message string, params map[string]any) *Error {
	return &Error{Code: code, Message: message, Reason: reason, Params: params}
}

// WithDetail returns a copy of e carrying detail.
func (e *Error) WithDetail(detail any) *Error {
	c := *e
	c.Detail = detail
	return &c
}

// ReasonOf returns the reason sub-code of err ("" when none).
func ReasonOf(err error) string {
	var appErr *Error
	if errors.As(err, &appErr) {
		return appErr.Reason
	}
	return ""
}

// Wrap creates an error that keeps cause for diagnostics.
func Wrap(code Code, message string, cause error) *Error {
	return &Error{Code: code, Message: message, Cause: cause}
}

// As extracts an *Error. Unknown errors become CodeInternal with a generic
// message so internal details never leak to callers.
func As(err error) *Error {
	if err == nil {
		return nil
	}
	var appErr *Error
	if errors.As(err, &appErr) {
		return appErr
	}
	return &Error{Code: CodeInternal, Message: "internal error", Cause: err}
}

// Is reports whether err carries code.
func Is(err error, code Code) bool {
	var appErr *Error
	return errors.As(err, &appErr) && appErr.Code == code
}
