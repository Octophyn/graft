package resilience

import (
	"context"
	"errors"

	"github.com/Octophyn/graft/errs"
)

// The errors policies produce. They are *errs.Error values, so a handler that
// returns one answers with the right HTTP status (and gRPC code), and
// errors.Is(err, ErrCircuitOpen) works through any wrapping.
var (
	ErrCircuitOpen  = errs.Unavailable("CIRCUIT_OPEN", "the dependency is failing; calls are being rejected for a while")
	ErrBulkheadFull = errs.Unavailable("BULKHEAD_FULL", "too many concurrent calls to this dependency")
	ErrRateLimited  = errs.TooManyRequests("RATE_LIMITED", "rate limit exceeded")
	ErrOverloaded   = errs.Unavailable("OVERLOADED", "the service is overloaded; try again shortly")
	ErrTimeout      = errs.Timeout("OPERATION_TIMEOUT", "the operation took too long")
)

type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }

// Permanent marks err as not worth retrying (a validation failure, a 404...).
// Retry policies return it immediately.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanent{err}
}

// IsPermanent reports whether err was marked with Permanent.
func IsPermanent(err error) bool {
	var p permanent
	return errors.As(err, &p)
}

// localLimits are rejections a policy produced to protect a dependency or this
// process. Retrying them immediately only adds load, so Retry skips them.
var localLimits = []*errs.Error{ErrCircuitOpen, ErrBulkheadFull, ErrRateLimited, ErrOverloaded}

// DefaultRetryable is the retry decision when RetryConfig.Retryable is nil: any
// error except caller cancellation, Permanent errors, rejections by this
// process's own limits, and *errs.Error values that say they are not retryable.
func DefaultRetryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || IsPermanent(err) {
		return false
	}
	for _, l := range localLimits {
		if errors.Is(err, l) {
			return false
		}
	}
	var e *errs.Error
	if errors.As(err, &e) {
		return e.Retryable
	}
	return true
}
