package rpc

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Octophyn/graft/errs"
)

// toStatus converts any error into a gRPC status error. An *errs.Error keeps its
// gRPC code and message, and carries its stable code (and details) in an
// ErrorInfo detail so clients can match on it; context errors map to Canceled
// and DeadlineExceeded; anything else becomes a generic Internal error so
// internals never leak. internal reports whether the original error was
// unexpected (the caller logs it).
func toStatus(err error, domain string) (out error, internal bool) {
	if err == nil {
		return nil, false
	}
	var e *errs.Error
	if errors.As(err, &e) {
		code := codes.Code(e.GRPCCode)
		if code == codes.OK {
			code = codes.Internal
		}
		info := &errdetails.ErrorInfo{Reason: e.Code, Domain: domain, Metadata: map[string]string{}}
		for k, v := range e.Details {
			info.Metadata[k] = fmt.Sprint(v)
		}
		if e.Retryable {
			info.Metadata["retryable"] = "true"
		}
		st, derr := status.New(code, e.Message).WithDetails(info)
		if derr != nil {
			st = status.New(code, e.Message)
		}
		return st.Err(), code == codes.Internal || code == codes.Unknown || code == codes.DataLoss
	}
	if st, ok := status.FromError(err); ok {
		return st.Err(), false
	}
	switch {
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, "request canceled"), false
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, "deadline exceeded"), false
	}
	return status.Error(codes.Internal, "internal error"), true
}

// AsError converts an error returned by a gRPC call into an *errs.Error, so
// callers handle remote failures with the same errors.Is / errors.As code as
// local ones. The code is the remote's stable code when it sent one (an
// ErrorInfo detail), otherwise the gRPC code's name ("UNAVAILABLE"). Errors
// that did not come from gRPC are returned unchanged (nil for nil).
func AsError(err error) error {
	if err == nil {
		return nil
	}
	var existing *errs.Error
	if errors.As(err, &existing) {
		return err
	}
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	code, details := codeName(st.Code()), map[string]any{}
	retryable := retryableCode(st.Code())
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			if info.Reason != "" {
				code = info.Reason
			}
			for k, v := range info.Metadata {
				if k == "retryable" {
					retryable = v == "true"
					continue
				}
				details[k] = v
			}
		}
	}
	e := errs.New(code, st.Message(), httpStatus(st.Code()), int(st.Code())).Wrap(err)
	e.Retryable = retryable
	if len(details) > 0 {
		e.Details = details
	}
	return e
}

func codeName(c codes.Code) string {
	names := map[codes.Code]string{
		codes.Canceled: "CANCELED", codes.Unknown: "UNKNOWN", codes.InvalidArgument: "INVALID_ARGUMENT",
		codes.DeadlineExceeded: "DEADLINE_EXCEEDED", codes.NotFound: "NOT_FOUND", codes.AlreadyExists: "ALREADY_EXISTS",
		codes.PermissionDenied: "PERMISSION_DENIED", codes.ResourceExhausted: "RESOURCE_EXHAUSTED",
		codes.FailedPrecondition: "FAILED_PRECONDITION", codes.Aborted: "ABORTED", codes.OutOfRange: "OUT_OF_RANGE",
		codes.Unimplemented: "UNIMPLEMENTED", codes.Internal: "INTERNAL", codes.Unavailable: "UNAVAILABLE",
		codes.DataLoss: "DATA_LOSS", codes.Unauthenticated: "UNAUTHENTICATED",
	}
	if n, ok := names[c]; ok {
		return n
	}
	return "UNKNOWN"
}

func retryableCode(c codes.Code) bool {
	switch c {
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Aborted:
		return true
	}
	return false
}

// httpStatus is the conventional HTTP status of a gRPC code (as used by
// grpc-gateway), so a gRPC failure surfacing through an HTTP handler answers
// sensibly.
func httpStatus(c codes.Code) int {
	switch c {
	case codes.OK:
		return http.StatusOK
	case codes.Canceled:
		return 499
	case codes.InvalidArgument, codes.OutOfRange:
		return http.StatusBadRequest
	case codes.DeadlineExceeded:
		return http.StatusGatewayTimeout
	case codes.NotFound:
		return http.StatusNotFound
	case codes.AlreadyExists, codes.Aborted:
		return http.StatusConflict
	case codes.PermissionDenied:
		return http.StatusForbidden
	case codes.ResourceExhausted:
		return http.StatusTooManyRequests
	case codes.FailedPrecondition:
		return http.StatusUnprocessableEntity
	case codes.Unimplemented:
		return http.StatusNotImplemented
	case codes.Unavailable:
		return http.StatusServiceUnavailable
	case codes.Unauthenticated:
		return http.StatusUnauthorized
	}
	return http.StatusInternalServerError
}
