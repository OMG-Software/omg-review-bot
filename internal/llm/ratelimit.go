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
// Retry-After (seconds or an HTTP date), else the reset headers of each limit
// (x-ratelimit-reset-requests, anthropic-ratelimit-tokens-reset and the like:
// seconds from now, an epoch time, a date, or a duration like "6m0s"). An
// answer can carry several limits' resets. The latest of those whose
// remaining count is 0 is the one that refused the request; with none at 0,
// the latest of all, so the next request doesn't hit a limit still in force.
// now is the time the answer arrived. Zero means unknown.
func resetFrom(h http.Header, now time.Time) time.Time {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if t := parseWait(v, now, false); !t.IsZero() {
			return t
		}
	}
	var spent, any time.Time
	for k, vs := range h {
		remaining, ok := remainingHeader(strings.ToLower(k))
		if !ok || len(vs) == 0 {
			continue
		}
		t := parseWait(strings.TrimSpace(vs[0]), now, true)
		if t.IsZero() {
			continue
		}
		if t.After(any) {
			any = t
		}
		if strings.TrimSpace(h.Get(remaining)) == "0" && t.After(spent) {
			spent = t
		}
	}
	if !spent.IsZero() {
		return spent
	}
	return any
}

// remainingHeader is, for a limit's reset header (lower case), the header
// that counts what is left of that limit.
func remainingHeader(k string) (string, bool) {
	switch {
	case strings.HasPrefix(k, "x-ratelimit-reset"): // OpenAI and most others
		return "x-ratelimit-remaining" + strings.TrimPrefix(k, "x-ratelimit-reset"), true
	case strings.HasPrefix(k, "anthropic-ratelimit-") && strings.HasSuffix(k, "-reset"):
		return strings.TrimSuffix(k, "-reset") + "-remaining", true
	}
	return "", false
}

func parseWait(v string, now time.Time, loose bool) time.Time {
	if n, err := strconv.ParseFloat(v, 64); err == nil && n >= 0 {
		if loose && n > 1e9 { // an epoch time, not a wait
			return time.Unix(int64(min(n, 1e11)), 0)
		}
		n = min(n, 1e9) // decades: more wouldn't fit a Duration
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
