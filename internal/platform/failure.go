package platform

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// Read failure categories carry no request data or credential material.
var (
	ErrBranchMissing  = errors.New("branch not found")
	ErrTargetChanged  = errors.New("target history changed")
	ErrTriggerRevoked = errors.New("issue trigger revoked")
	ErrIssueClosed    = fmt.Errorf("%w: issue closed", ErrTriggerRevoked)
	ErrTransient      = errors.New("temporary platform failure")
	ErrRateLimit      = errors.New("platform rate limit reached")
	ErrCredential     = errors.New("platform credential rejected")
	ErrPermission     = errors.New("platform permission denied")
)

// HTTPFailure preserves provider status errors for optional endpoint detection.
func HTTPFailure(status int, cause error) error {
	switch status {
	case http.StatusTooManyRequests:
		return errors.Join(cause, ErrRateLimit)
	case http.StatusUnauthorized:
		return errors.Join(cause, ErrCredential)
	case http.StatusForbidden:
		return errors.Join(cause, ErrPermission)
	case 408, 500, 502, 503, 504:
		return errors.Join(cause, ErrTransient)
	}
	return cause
}

// Retryable identifies recoverable failures of read-only observations.
func Retryable(err error) bool {
	return !errors.Is(err, ErrCredential) && !errors.Is(err, ErrPermission) && !errors.Is(err, ErrTriggerRevoked) && (errors.Is(err, ErrTransient) || errors.Is(err, ErrRateLimit))
}

// retryHint carries only the earliest permitted retry time.
type retryHint struct {
	cause error
	at    time.Time
}

func (h retryHint) Error() string { return h.cause.Error() }
func (h retryHint) Unwrap() error { return h.cause }

// RetryAt returns the provider's lower bound, if supplied.
func RetryAt(err error) time.Time {
	var hint retryHint
	if errors.As(err, &hint) {
		return hint.at
	}
	return time.Time{}
}

// WithRetryHint extracts only timing metadata from a failed response.
func WithRetryHint(err error, h http.Header, now time.Time) error {
	if !Retryable(err) {
		return err
	}
	raw := h.Get("Retry-After")
	at, _ := http.ParseTime(raw)
	if seconds, e := strconv.ParseUint(raw, 10, 63); e == nil {
		at = now.Add(time.Duration(min(seconds, 86400)) * time.Second)
	}
	if errors.Is(err, ErrRateLimit) {
		for _, name := range []string{"X-RateLimit-Reset", "RateLimit-Reset"} {
			if epoch, e := strconv.ParseInt(h.Get(name), 10, 64); e == nil && epoch > 0 && time.Unix(epoch, 0).After(at) {
				at = time.Unix(epoch, 0)
			}
		}
	}
	if limit := now.Add(24 * time.Hour); at.After(limit) {
		at = limit
	}
	if at.After(now) {
		return retryHint{err, at}
	}
	return err
}
