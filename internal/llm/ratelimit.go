package llm

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrRateLimited means the provider refused a request because the account's
// quota or rate limit is used up (HTTP 429). Test for it with errors.Is; use
// RateLimit for the reset time and the provider's message.
var ErrRateLimited = errors.New("the provider's usage limit is reached")

// Is makes every HTTP 429 from any client match ErrRateLimited.
func (e *httpError) Is(target error) bool {
	return target == ErrRateLimited && e.status == http.StatusTooManyRequests
}

// RateLimit reports whether err is a quota or rate limit (HTTP 429). reset
// is when the provider says the limit lifts (zero if it doesn't say), and
// msg is the provider's own message.
func RateLimit(err error) (reset time.Time, msg string, ok bool) {
	var he *httpError
	if !errors.As(err, &he) || he.status != http.StatusTooManyRequests {
		return time.Time{}, "", false
	}
	return he.reset, he.body, true
}

// resetFrom reads when a limit lifts from a refused answer's headers:
// Retry-After (seconds or an HTTP date), else the x-ratelimit-reset family
// (seconds from now, an epoch time, a date, or a duration like "6m0s"). now
// is the time the answer arrived. Zero means unknown.
func resetFrom(h http.Header, now time.Time) time.Time {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if t := parseWait(v, now, false); !t.IsZero() {
			return t
		}
	}
	for k, vs := range h {
		if !strings.HasPrefix(strings.ToLower(k), "x-ratelimit-reset") || len(vs) == 0 {
			continue
		}
		if t := parseWait(strings.TrimSpace(vs[0]), now, true); !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}

func parseWait(v string, now time.Time, loose bool) time.Time {
	if n, err := strconv.ParseFloat(v, 64); err == nil && n >= 0 {
		if loose && n > 1e9 { // an epoch time, not a wait
			return time.Unix(int64(n), 0)
		}
		return now.Add(time.Duration(n * float64(time.Second)))
	}
	if t, err := http.ParseTime(v); err == nil {
		return t
	}
	if loose {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			return t
		}
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			return now.Add(d)
		}
	}
	return time.Time{}
}
