package platform

import (
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestProviderGuidance(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	for _, tc := range []struct {
		status      int
		name, value string
		wait        time.Duration
	}{
		{502, "Retry-After", "90", 90 * time.Second},
		{503, "Retry-After", now.Add(time.Minute).Format(http.TimeFormat), time.Minute},
		{429, "X-RateLimit-Reset", strconv.FormatInt(now.Unix()+180, 10), 3 * time.Minute},
		{429, "RateLimit-Reset", strconv.FormatInt(now.Unix()+120, 10), 2 * time.Minute},
		{429, "Retry-After", "malformed", 0},
		{503, "Retry-After", "9999999999", 24 * time.Hour},
	} {
		h := make(http.Header)
		h.Set(tc.name, tc.value)
		err := WithRetryHint(HTTPFailure(tc.status, nil), h, now)
		if !Retryable(err) || max(0, RetryAt(err).Sub(now)) != tc.wait {
			t.Fatal(tc, err, RetryAt(err))
		}
	}
	for _, err := range []error{ErrCredential, ErrPermission, ErrTriggerRevoked} {
		if Retryable(errors.Join(err, ErrTransient)) {
			t.Fatal(err)
		}
	}
}
