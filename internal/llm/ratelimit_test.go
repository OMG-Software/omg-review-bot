package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// limitedServer answers every request with HTTP 429, the given headers and
// body, as a provider does when an account's usage limit is reached.
func limitedServer(t *testing.T, headers map[string]string, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-should-retry", "false") // the Anthropic SDK's own retries
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRateLimitClassifiedForEveryClient(t *testing.T) {
	const ollamaMsg = `{"error":"you (someone) have reached your session usage limit, upgrade for higher limits"}`
	const openAIMsg = `{"error":{"message":"Rate limit reached","type":"rate_limit_error"}}`
	const claudeMsg = `{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your rate limit"}}`
	const planMsg = `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"used up"}}`
	reset := time.Now().Add(90 * time.Minute).Truncate(time.Second)
	cases := []struct {
		name, provider string
		headers        map[string]string
		body           string
		wantReset      func(time.Time) bool
		wantMsg        string
	}{
		{"openai-compatible, seconds", "openai", map[string]string{"Retry-After": "120"}, openAIMsg,
			func(got time.Time) bool { return near(got, time.Now().Add(2*time.Minute)) }, "Rate limit reached"},
		{"ollama, http date", "ollama-cloud", map[string]string{"Retry-After": reset.UTC().Format(http.TimeFormat)}, ollamaMsg,
			func(got time.Time) bool { return got.Equal(reset) }, "session usage limit"},
		{"anthropic, reset header", "anthropic", map[string]string{"anthropic-ratelimit-requests-reset": reset.UTC().Format(time.RFC3339), "anthropic-ratelimit-requests-remaining": "0"}, claudeMsg,
			func(got time.Time) bool { return got.Equal(reset) }, "rate_limit_error"},
		{"chatgpt plan, no reset given", "chatgpt", nil, planMsg,
			func(got time.Time) bool { return got.IsZero() }, "usage limit for this app is used up"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := limitedServer(t, c.headers, c.body)
			cfg := Config{Provider: c.provider, BaseURL: srv.URL + "/v1", Model: "m", APIKey: "k"}
			if c.provider == "chatgpt" {
				cfg.Tokens = &tokens{}
			}
			cl, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, err = cl.Chat(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}})
			if !errors.Is(err, ErrRateLimited) {
				t.Fatalf("error = %v; want ErrRateLimited", err)
			}
			got, msg, ok := RateLimit(err)
			if !ok || !c.wantReset(got) || !strings.Contains(msg, c.wantMsg) {
				t.Errorf("RateLimit = %v, %q, %v; want the reset time and the provider's message %q", got, msg, ok, c.wantMsg)
			}
		})
	}
}

func near(got, want time.Time) bool {
	d := got.Sub(want)
	return d > -10*time.Second && d < 10*time.Second
}

// A 429 that isn't a rate limit's kind of answer, and other failures, aren't
// quota errors.
func TestOtherFailuresAreNotRateLimits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "overloaded", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	cl, err := New(Config{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = cl.Chat(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}})
	if err == nil || errors.Is(err, ErrRateLimited) {
		t.Fatalf("error = %v; a 503 isn't a rate limit", err)
	}
	if _, _, ok := RateLimit(err); ok {
		t.Error("RateLimit reported a 503")
	}
}

// A plan's quota error that arrives inside the stream is a rate limit too.
func TestResponsesStreamQuotaErrorIsRateLimited(t *testing.T) {
	srv, _ := planServer(t, "", "event: error\ndata: {\"type\":\"error\",\"code\":\"subscription_sharing_usage_limit_exceeded\",\"message\":\"used up\"}\n\n")
	_, err := plan(t, srv, &tokens{}).Chat(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}})
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("error = %v; want ErrRateLimited", err)
	}
}

func TestResetFrom(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		h    http.Header
		want time.Time
	}{
		{"none", http.Header{}, time.Time{}},
		{"retry-after seconds", http.Header{"Retry-After": {"30"}}, now.Add(30 * time.Second)},
		{"retry-after date", http.Header{"Retry-After": {"Tue, 01 Dec 2026 11:00:00 GMT"}}, now.Add(time.Hour)},
		{"retry-after nonsense", http.Header{"Retry-After": {"soon"}}, time.Time{}},
		{"reset epoch", http.Header{"X-Ratelimit-Reset": {"1796119200"}}, time.Unix(1796119200, 0)},
		{"reset seconds", http.Header{"X-Ratelimit-Reset-Tokens": {"45"}}, now.Add(45 * time.Second)},
		{"reset duration", http.Header{"X-Ratelimit-Reset-Requests": {"6m0s"}}, now.Add(6 * time.Minute)},
		{"retry-after wins", http.Header{"Retry-After": {"10"}, "X-Ratelimit-Reset": {"1796119200"}}, now.Add(10 * time.Second)},
		{"anthropic reset", http.Header{"Anthropic-Ratelimit-Tokens-Reset": {"2026-12-01T10:05:00Z"}}, now.Add(5 * time.Minute)},
		{"the spent limit's reset", http.Header{
			"X-Ratelimit-Reset-Requests": {"1s"}, "X-Ratelimit-Remaining-Requests": {"40"},
			"X-Ratelimit-Reset-Tokens": {"6m0s"}, "X-Ratelimit-Remaining-Tokens": {"0"},
		}, now.Add(6 * time.Minute)},
		{"the spent limit's reset, though sooner", http.Header{
			"Anthropic-Ratelimit-Requests-Reset": {"2026-12-01T10:00:30Z"}, "Anthropic-Ratelimit-Requests-Remaining": {"0"},
			"Anthropic-Ratelimit-Tokens-Reset": {"2026-12-01T10:05:00Z"}, "Anthropic-Ratelimit-Tokens-Remaining": {"9000"},
		}, now.Add(30 * time.Second)},
		{"none spent: the latest", http.Header{"X-Ratelimit-Reset-Requests": {"1s"}, "X-Ratelimit-Reset-Tokens": {"6m0s"}}, now.Add(6 * time.Minute)},
	}
	for _, c := range cases {
		if got := resetFrom(c.h, now); !got.Equal(c.want) {
			t.Errorf("%s: resetFrom = %v, want %v", c.name, got, c.want)
		}
	}
}
