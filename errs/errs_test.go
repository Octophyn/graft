package errs

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestIsByCodeAndFrom(t *testing.T) {
	e := NotFound("USER_NOT_FOUND", "user not found").With("id", 7)
	wrapped := fmt.Errorf("svc: %w", e)
	if !errors.Is(wrapped, NotFound("USER_NOT_FOUND", "")) {
		t.Fatal("should match by code")
	}
	if got := From(wrapped); got.HTTPStatus != 404 || got.Details["id"] != 7 {
		t.Fatalf("%+v", got)
	}
	if got := From(errors.New("db password leaked")); got.Code != "INTERNAL" || got.Message != "internal error" {
		t.Fatalf("%+v", got)
	}
	if From(nil) != nil {
		t.Fatal()
	}
}

// Every constructor maps to its HTTP and gRPC status, and the retryable ones
// say so: clients and the gRPC bridge rely on these mappings.
func TestConstructorsMapStatuses(t *testing.T) {
	for _, tc := range []struct {
		err       *Error
		http      int
		grpc      int
		retryable bool
	}{
		{BadRequest("C", "m"), 400, grpcInvalidArgument, false},
		{Unauthorized("C", "m"), 401, grpcUnauthenticated, false},
		{Forbidden("C", "m"), 403, grpcPermissionDenied, false},
		{NotFound("C", "m"), 404, grpcNotFound, false},
		{Conflict("C", "m"), 409, grpcAlreadyExists, false},
		{Unprocessable("C", "m"), 422, grpcFailedPrecondition, false},
		{TooManyRequests("C", "m"), 429, grpcResourceExhausted, true},
		{Unavailable("C", "m"), 503, grpcUnavailable, true},
		{Timeout("C", "m"), 504, grpcDeadlineExceeded, true},
		{Internal(errors.New("x")), 500, grpcInternal, false},
		{New("C", "m", 418, 2), 418, 2, false},
	} {
		if tc.err.HTTPStatus != tc.http || tc.err.GRPCCode != tc.grpc || tc.err.Retryable != tc.retryable {
			t.Errorf("%s: got %d/%d/%v, want %d/%d/%v", tc.err.Code, tc.err.HTTPStatus, tc.err.GRPCCode, tc.err.Retryable, tc.http, tc.grpc, tc.retryable)
		}
	}
}

func TestCopiesNeverShareState(t *testing.T) {
	base := Conflict("TAKEN", "already taken").With("field", "email")
	cause := errors.New("unique violation on users_email_key")
	wrapped := base.Wrap(cause)
	renamed := base.WithMessage("the e-mail address is taken")
	more := base.With("value", "a@b.c")

	if base.Unwrap() != nil || wrapped.Unwrap() != cause || !errors.Is(wrapped, cause) {
		t.Fatal("Wrap attaches the cause to the copy only")
	}
	if base.Message != "already taken" || renamed.Message != "the e-mail address is taken" || renamed.Code != "TAKEN" {
		t.Fatalf("WithMessage changes the copy only: %q %q", base.Message, renamed.Message)
	}
	if _, leaked := base.Details["value"]; leaked || more.Details["field"] != "email" || more.Details["value"] != "a@b.c" {
		t.Fatalf("With copies the details: base %v, more %v", base.Details, more.Details)
	}
	// The cause is in Error() (logs) but never in the client message.
	if !strings.Contains(wrapped.Error(), "unique violation") || strings.Contains(wrapped.Message, "unique violation") {
		t.Fatalf("Error() %q, Message %q", wrapped.Error(), wrapped.Message)
	}
	if got := base.Error(); got != "TAKEN: already taken" {
		t.Fatalf("Error() without a cause: %q", got)
	}
	if errors.Is(base, NotFound("TAKEN", "")) != true || errors.Is(base, errors.New("TAKEN")) {
		t.Fatal("Is matches *Error by code only")
	}
}
