package platform

import (
	"errors"
	"fmt"
	"net/http"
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
	return !errors.Is(err, ErrTriggerRevoked) && (errors.Is(err, ErrTransient) || errors.Is(err, ErrRateLimit))
}
