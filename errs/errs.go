// Package errs is Graft's single error model. An *Error carries a stable
// machine-readable code plus the HTTP and gRPC status it maps to, and works
// with errors.Is / errors.As / wrapping.
package errs

import (
	"errors"
	"fmt"
	"net/http"
)

// gRPC status codes (numeric values of google.golang.org/grpc/codes), kept as
// ints so this package has no dependencies.
const (
	grpcInvalidArgument    = 3
	grpcNotFound           = 5
	grpcAlreadyExists      = 6
	grpcPermissionDenied   = 7
	grpcResourceExhausted  = 8
	grpcFailedPrecondition = 9
	grpcInternal           = 13
	grpcUnavailable        = 14
	grpcUnauthenticated    = 16
	grpcDeadlineExceeded   = 4
)

// Error is a structured application error.
type Error struct {
	Code       string         // stable, e.g. "USER_NOT_FOUND"
	Message    string         // safe to show to clients
	Details    map[string]any // optional structured context (safe to show)
	HTTPStatus int
	GRPCCode   int
	Retryable  bool
	cause      error
}

func (e *Error) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.cause)
	}
	return e.Code + ": " + e.Message
}

func (e *Error) Unwrap() error { return e.cause }

// Is matches on Code, so errors.Is(err, errs.NotFound("X","")) works for any
// error with code X.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code
}

// Wrap returns a copy of e with cause attached (the cause is never shown to clients).
func (e *Error) Wrap(cause error) *Error { c := *e; c.cause = cause; return &c }

// With returns a copy of e with a detail added.
func (e *Error) With(key string, value any) *Error {
	c := *e
	c.Details = make(map[string]any, len(e.Details)+1)
	for k, v := range e.Details {
		c.Details[k] = v
	}
	c.Details[key] = value
	return &c
}

// WithMessage returns a copy of e with a different message.
func (e *Error) WithMessage(msg string) *Error { c := *e; c.Message = msg; return &c }

// New builds an error with explicit mappings.
func New(code, message string, httpStatus, grpcCode int) *Error {
	return &Error{Code: code, Message: message, HTTPStatus: httpStatus, GRPCCode: grpcCode}
}

// BadRequest is a 400 for input the caller must fix.
func BadRequest(code, msg string) *Error {
	return New(code, msg, http.StatusBadRequest, grpcInvalidArgument)
}

// Unauthorized is a 401: the caller is not authenticated.
func Unauthorized(code, msg string) *Error {
	return New(code, msg, http.StatusUnauthorized, grpcUnauthenticated)
}

// Forbidden is a 403: the caller is authenticated but not allowed.
func Forbidden(code, msg string) *Error {
	return New(code, msg, http.StatusForbidden, grpcPermissionDenied)
}

// NotFound is a 404.
func NotFound(code, msg string) *Error {
	return New(code, msg, http.StatusNotFound, grpcNotFound)
}

// Conflict is a 409: the request clashes with the current state.
func Conflict(code, msg string) *Error {
	return New(code, msg, http.StatusConflict, grpcAlreadyExists)
}

// Unprocessable is a 422: well-formed, but not acceptable.
func Unprocessable(code, msg string) *Error {
	return New(code, msg, http.StatusUnprocessableEntity, grpcFailedPrecondition)
}

// TooManyRequests is a 429, marked retryable.
func TooManyRequests(code, msg string) *Error {
	e := New(code, msg, http.StatusTooManyRequests, grpcResourceExhausted)
	e.Retryable = true
	return e
}

// Unavailable is a 503, marked retryable.
func Unavailable(code, msg string) *Error {
	e := New(code, msg, http.StatusServiceUnavailable, grpcUnavailable)
	e.Retryable = true
	return e
}

// Timeout is a 504, marked retryable.
func Timeout(code, msg string) *Error {
	e := New(code, msg, http.StatusGatewayTimeout, grpcDeadlineExceeded)
	e.Retryable = true
	return e
}

// Internal is the fallback for unexpected failures; its message is generic.
func Internal(cause error) *Error {
	return New("INTERNAL", "internal error", http.StatusInternalServerError, grpcInternal).Wrap(cause)
}

// From converts any error to *Error. Unknown errors become Internal so
// internal details never reach clients.
func From(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return Internal(err)
}
