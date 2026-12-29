package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/llm"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

func TestLearnCutoff(t *testing.T) {
	ms := func(d time.Duration) int64 { return d.Milliseconds() }
	cases := []struct {
		name     string
		in       store.ModelCallStats
		ok       bool
		tokens   int
		duration time.Duration
	}{
		{"too few calls", store.ModelCallStats{Calls: 199, CompletionP999: 32000, DurationMSP999: ms(time.Minute)}, false, 0, 0},
		{"beam", store.ModelCallStats{Calls: 5500, CompletionP999: 32373, DurationMSP999: ms(455 * time.Second)}, true, 49152, 910 * time.Second},
		// 1.5 x 20000 = 30000, rounded up to a multiple of 1024.
		{"rounds up", store.ModelCallStats{Calls: 200, CompletionP999: 20000, DurationMSP999: ms(10 * time.Minute)}, true, 30720, 20 * time.Minute},
		{"exact multiple", store.ModelCallStats{Calls: 200, CompletionP999: 20480, DurationMSP999: ms(10 * time.Minute)}, true, 30720, 20 * time.Minute},
		{"floors", store.ModelCallStats{Calls: 300, CompletionP999: 3000, DurationMSP999: ms(20 * time.Second)}, true, 16384, 5 * time.Minute},
	}
	for _, c := range cases {
		got, ok := learnCutoff(c.in)
		if ok != c.ok || got.outputTokens != c.tokens || got.duration != c.duration {
			t.Errorf("%s: got %+v, %v; want %d tokens, %s, %v", c.name, got, ok, c.tokens, c.duration, c.ok)
		}
	}
}

// TestCutoffDoesNotShrinkFeedingItsOwnCap: once calls are capped, the most a
// successful answer can use is the cap. Learning from answers that reach it
// gives a cap at least as high, so it can't ratchet down.
// The answers a cap stops leave the successful calls it's learned from, which
// can lower the next reading: 2000 answers, 1997 at 1000 tokens, one at 20000
// and two at 40000 give a cap of 30720; the two stopped at it fail, and the
// rest give 16384. The cache keeps the higher cap while the bot runs.
func TestCutoffDoesNotFallWhenCappedAnswersDropOut(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	readings := []store.ModelCallStats{
		{ConfigID: "m1", Provider: "openai", Model: "x", Calls: 2000, CompletionP999: 20000, DurationMSP999: (10 * time.Minute).Milliseconds()},
		{ConfigID: "m1", Provider: "openai", Model: "x", Calls: 1998, CompletionP999: 1000, DurationMSP999: (time.Minute).Milliseconds()},
		{ConfigID: "m1", Provider: "openai", Model: "x", Calls: 1998, CompletionP999: 40000, DurationMSP999: (time.Minute).Milliseconds()},
	}
	i := 0
	c := &cutoffCache{now: func() time.Time { return now }, load: func(int64) ([]store.ModelCallStats, error) {
		r := readings[i]
		i++
		return []store.ModelCallStats{r}, nil
	}}
	u := modelUse{cfg: settings.LLM{ID: "m1", Provider: "openai", Model: "x"}, cutoffs: c}
	first, _ := u.learned()
	if first.outputTokens != 30720 || first.duration != 20*time.Minute {
		t.Fatalf("first = %+v", first)
	}
	now = now.Add(cutoffRefresh)
	if got, _ := u.learned(); got != first {
		t.Errorf("after capped answers dropped out: %+v, want %+v kept", got, first)
	}
	now = now.Add(cutoffRefresh)
	if got, _ := u.learned(); got.outputTokens != 60416 || got.duration != 20*time.Minute {
		t.Errorf("a higher reading should raise the cap: %+v", got)
	}
}

// A spell with too few calls (or none) left in the window keeps the model's
// cut-off, and the next qualifying reading can't come back lower.
func TestCutoffOutlivesTooFewCalls(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	readings := []store.ModelCallStats{
		{ConfigID: "m1", Provider: "openai", Model: "x", Calls: 2000, CompletionP999: 20000, DurationMSP999: (10 * time.Minute).Milliseconds()},
		{ConfigID: "m1", Provider: "openai", Model: "x", Calls: cutoffMinCalls - 1, CompletionP999: 1000, DurationMSP999: time.Minute.Milliseconds()},
		{}, // no calls at all in the window
		{ConfigID: "m1", Provider: "openai", Model: "x", Calls: 2000, CompletionP999: 1000, DurationMSP999: time.Minute.Milliseconds()},
	}
	i := 0
	c := &cutoffCache{now: func() time.Time { return now }, load: func(int64) ([]store.ModelCallStats, error) {
		r := readings[i]
		i++
		if r.ConfigID == "" {
			return nil, nil
		}
		return []store.ModelCallStats{r}, nil
	}}
	u := modelUse{cfg: settings.LLM{ID: "m1", Provider: "openai", Model: "x"}, cutoffs: c}
	first, _ := u.learned()
	for _, when := range []string{"too few calls", "no calls", "a lower qualifying reading"} {
		now = now.Add(cutoffRefresh)
		if got, ok := u.learned(); !ok || got != first {
			t.Errorf("after %s: %+v (%v), want %+v kept", when, got, ok, first)
		}
	}
}

// A learned limit that stops applying (a configured one is set lower) and
// applies again, unchanged, is logged again.
func TestCutoffLoggedAgainWhenItAppliesAgain(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)
	u := openaiUse(t, srv, 16384, 1800) // the learned 49152 tokens don't apply; 15 minutes does
	var notes []string
	u.cutoffNote = func(m string) { notes = append(notes, m) }
	u.cutoffs = seeded(u, modelCutoff{outputTokens: 49152, duration: 15 * time.Minute})
	chat := func() {
		t.Helper()
		if _, err := (tuned{u}).Chat(context.Background(), llm.Request{}); err != nil {
			t.Fatal(err)
		}
	}
	chat()
	u.cfg.TimeoutSeconds = 600 // below the learned 15 minutes: nothing applies
	chat()
	u.cfg.TimeoutSeconds = 1800 // it applies again
	chat()
	if len(notes) != 2 || notes[0] != notes[1] {
		t.Errorf("notes = %q, want the same line twice", notes)
	}
}

func TestCutoffCacheRefreshesHourlyAndKeepsOldOnFailure(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var calls int
	var fail bool
	var warns int
	var sinceSeen int64
	c := &cutoffCache{
		now: func() time.Time { return now },
		load: func(since int64) ([]store.ModelCallStats, error) {
			calls++
			sinceSeen = since
			if fail {
				return nil, errors.New("db down")
			}
			return []store.ModelCallStats{{ConfigID: "m1", Provider: "p", Model: "x", Calls: 500, CompletionP999: 40000, DurationMSP999: 1000}}, nil
		},
		warn: func(error) { warns++ },
	}
	u := modelUse{cfg: settings.LLM{ID: "m1", Provider: "p", Model: "x"}}
	if v, ok := c.get(u); !ok || v.outputTokens != 60416 {
		t.Fatalf("first get = %+v, %v", v, ok)
	}
	if sinceSeen != now.Add(-14*24*time.Hour).Unix() {
		t.Errorf("window start = %d", sinceSeen)
	}
	c.get(u)
	now = now.Add(59 * time.Minute)
	c.get(u)
	if calls != 1 {
		t.Fatalf("loaded %d times within the hour, want 1", calls)
	}
	fail = true
	now = now.Add(2 * time.Minute)
	if _, ok := c.get(u); !ok {
		t.Error("a failed refresh dropped the old cut-off")
	}
	if calls != 2 || warns != 1 {
		t.Errorf("calls = %d, warns = %d, want 2 and 1", calls, warns)
	}
	c.get(u) // retried only after cutoffRetry
	if calls != 2 {
		t.Errorf("retried at once: %d loads", calls)
	}
	// A nil cache learns nothing.
	var none *cutoffCache
	if _, ok := none.get(u); ok {
		t.Error("nil cache has a cut-off")
	}
}

// seeded is a cache that already holds v for u and never reads the database.
func seeded(u modelUse, v modelCutoff) *cutoffCache {
	return &cutoffCache{
		m:    map[string]modelCutoff{cutoffKey(u): v},
		next: time.Now().Add(24 * time.Hour),
	}
}

// capServer records the max_tokens each request asked for and answers with
// the given handler's result.
type capServer struct {
	mu   sync.Mutex
	seen []int64
}

func (s *capServer) record(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, n)
}

func (s *capServer) last() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen[len(s.seen)-1]
}

func openaiUse(t *testing.T, srv *httptest.Server, configuredTokens, timeoutSeconds int) modelUse {
	t.Helper()
	cfg := modelAt("beam", srv.URL)
	cfg.ID, cfg.MaxOutputTokens, cfg.TimeoutSeconds = "m1", configuredTokens, timeoutSeconds
	lc, err := llm.New(llm.Config{Provider: cfg.Provider, BaseURL: cfg.BaseURL, Model: cfg.Model})
	if err != nil {
		t.Fatal(err)
	}
	return modelUse{cfg: cfg, lc: lc}
}

func readMaxTokens(r *http.Request) int64 {
	var req struct {
		MaxTokens int64 `json:"max_tokens"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	return req.MaxTokens
}

func TestTunedLowersMaxTokensOnlyWhenLearnedIsLower(t *testing.T) {
	cs := &capServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cs.record(readMaxTokens(r))
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)
	for _, c := range []struct {
		configured, learned int
		want                int64
	}{
		{131072, 49152, 49152},
		{16384, 49152, 16384}, // the configured cap is lower: it stays
		{49152, 49152, 49152},
	} {
		u := openaiUse(t, srv, c.configured, 600)
		u.cutoffs = seeded(u, modelCutoff{outputTokens: c.learned, duration: time.Hour})
		if _, err := (tuned{u}).Chat(context.Background(), llm.Request{}); err != nil {
			t.Fatal(err)
		}
		if got := cs.last(); got != c.want {
			t.Errorf("configured %d, learned %d: max_tokens %d, want %d", c.configured, c.learned, got, c.want)
		}
	}
}

func TestTestModelIgnoresLearnedCaps(t *testing.T) {
	cs := &capServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cs.record(readMaxTokens(r))
		fmt.Fprint(w, `{"choices":[{"message":{"content":"OK"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	b := New(st, t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	cfg := modelAt("beam", srv.URL)
	cfg.ID, cfg.MaxOutputTokens = "m1", 131072
	b.cutoffs = seeded(modelUse{cfg: cfg}, modelCutoff{outputTokens: 16384, duration: time.Millisecond})
	if _, err := b.TestModel(context.Background(), cfg, 0); err != nil {
		t.Fatal(err)
	}
	if got := cs.last(); got != 131072 {
		t.Errorf("Test model sent max_tokens %d, want the configured 131072", got)
	}
}

func TestReasoningExhaustedUnderLearnedCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"","reasoning_content":"thinking"},"finish_reason":"length"}]}`)
	}))
	t.Cleanup(srv.Close)
	u := openaiUse(t, srv, 131072, 600)
	_, plain := (tuned{u}).Chat(context.Background(), llm.Request{})
	if !errors.Is(plain, llm.ErrReasoningExhausted) || !strings.Contains(plain.Error(), "raise 'Max output tokens'") {
		t.Fatalf("with the configured cap: %v", plain)
	}
	u.cutoffs = seeded(u, modelCutoff{outputTokens: 49152, duration: time.Hour})
	_, err := (tuned{u}).Chat(context.Background(), llm.Request{})
	if !errors.Is(err, llm.ErrReasoningExhausted) {
		t.Fatalf("err = %v, want ErrReasoningExhausted kept", err)
	}
	// No advice to raise the setting, and no promise of a next model: the
	// job may have only this one.
	if msg := err.Error(); strings.Contains(msg, "raise 'Max") || !strings.Contains(msg, "49152 output tokens") || !strings.Contains(msg, "won't help") || strings.Contains(msg, "next model") {
		t.Errorf("message = %q", msg)
	}
}

func TestCutoffIsLoggedOnceWhenItChanges(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)
	u := openaiUse(t, srv, 131072, 600)
	var notes []string
	u.cutoffNote = func(m string) { notes = append(notes, m) }
	u.cutoffs = seeded(u, modelCutoff{outputTokens: 49152, duration: 15 * time.Minute})
	for i := 0; i < 3; i++ {
		if _, err := (tuned{u}).Chat(context.Background(), llm.Request{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "beam") || !strings.Contains(notes[0], "49152") || !strings.Contains(notes[0], "131072") ||
		strings.Contains(notes[0], "15m0s") { // above the configured 600 s timeout, so it doesn't apply and isn't named
		t.Fatalf("notes = %q", notes)
	}
	u.cutoffs.mu.Lock()
	u.cutoffs.m[cutoffKey(u)] = modelCutoff{outputTokens: 20480, duration: 15 * time.Minute}
	u.cutoffs.mu.Unlock()
	if _, err := (tuned{u}).Chat(context.Background(), llm.Request{}); err != nil {
		t.Fatal(err)
	}
	if len(notes) != 2 {
		t.Errorf("a changed cut-off wasn't logged: %q", notes)
	}
	// The learned values stay, but a raised Timeout lets the learned
	// 15 minutes apply: that is logged too, once.
	u.cfg.TimeoutSeconds = 1800
	for i := 0; i < 2; i++ {
		if _, err := (tuned{u}).Chat(context.Background(), llm.Request{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(notes) != 3 || !strings.Contains(notes[2], "15m0s (set: 1800s)") {
		t.Errorf("the newly applying time limit wasn't logged once: %q", notes)
	}
}

// hangingClient blocks until its context is done.
type hangingClient struct{ llm.Client }

func (hangingClient) Chat(ctx context.Context, _ llm.Request) (*llm.Response, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

type answerClient struct{ llm.Client }

// cutClient answers with a reply cut off at its output cap.
type cutClient struct{ llm.Client }

func (cutClient) Chat(_ context.Context, req llm.Request) (*llm.Response, error) {
	return &llm.Response{Content: `{"comments": [`, CompletionTokens: req.MaxTokens, Truncated: true}, nil
}

// An answer cut off at the learned cap used the cap, not what it needed. Were
// it learned from, one such answer among fewer than 1000 would be the 99.9th
// percentile, raising the cap 1.5 times each time until it no longer applied.
func TestCutOffAnswersAreNotLearnedFrom(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	b := New(st, t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	cfg := settings.LLM{ID: "a", Name: "beam", Provider: "p", Model: "beam", TimeoutSeconds: 600, MaxOutputTokens: 131072}
	cut := modelUse{cfg: cfg, lc: cutClient{}, meter: b.meterCall}
	cut.cutoffs = seeded(cut, modelCutoff{outputTokens: 49152, duration: time.Hour})
	resp, err := (tuned{cut}).Chat(context.Background(), llm.Request{})
	if err != nil || !resp.Truncated || resp.CompletionTokens != 49152 {
		t.Fatalf("got %+v, %v; want an answer cut off at the learned cap", resp, err)
	}
	whole := modelUse{cfg: cfg, lc: answerClient{}, meter: b.meterCall}
	if _, err := (tuned{whole}).Chat(context.Background(), llm.Request{}); err != nil {
		t.Fatal(err)
	}
	// Both count as answered on the metrics pages...
	us, err := st.ModelUsageSince(-1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(us) != 1 || us[0].Failed != 0 {
		t.Errorf("recorded calls = %+v", us)
	}
	// ...but only the whole answer is learned from.
	stats, err := st.ModelCallStatsSince(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 1 || stats[0].Calls != 1 || stats[0].CompletionP999 != 0 {
		t.Errorf("learned from %+v, want only the whole answer", stats)
	}
}

func (answerClient) Chat(context.Context, llm.Request) (*llm.Response, error) {
	return &llm.Response{Content: "from the second"}, nil
}

func TestTimeCutoffFailsOver(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	b := New(st, t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	slow := modelUse{cfg: settings.LLM{ID: "a", Name: "slow", Provider: "p", Model: "slow", TimeoutSeconds: 600, MaxOutputTokens: 1000}, lc: hangingClient{}}
	fast := modelUse{cfg: settings.LLM{ID: "b", Name: "fast", Provider: "p", Model: "fast", TimeoutSeconds: 600, MaxOutputTokens: 1000}, lc: answerClient{}}
	for _, u := range []*modelUse{&slow, &fast} {
		u.meter, u.bot = b.meterCall, b
	}
	slow.cutoffs = seeded(slow, modelCutoff{outputTokens: 16384, duration: 40 * time.Millisecond})
	var switched error
	f := &failover{uses: []tuned{{slow}, {fast}}, onSwitch: func(_, _ string, err error) { switched = err }}

	resp, err := f.Chat(context.Background(), llm.Request{})
	if err != nil || resp.Content != "from the second" {
		t.Fatalf("got %v, %v; want the second model's answer", resp, err)
	}
	var ce *cutoffError
	if !errors.As(switched, &ce) || !strings.Contains(switched.Error(), "was stopped after 40ms, its time limit learned from") || strings.Contains(switched.Error(), "next model") {
		t.Errorf("failover reason = %v", switched)
	}
	if isPause(switched) {
		t.Error("the cut-off was taken for a usage-limit pause")
	}
	if _, _, ok := llm.RateLimit(switched); ok {
		t.Error("the cut-off was taken for a rate limit")
	}
	// Recorded as a failed call of the slow model, then an answered one of the fast.
	us, err := st.ModelUsageSince(-1, 0)
	if err != nil {
		t.Fatal(err)
	}
	failed := map[string]int{}
	for _, m := range us {
		failed[m.Model] = m.Failed
	}
	if failed["slow"] != 1 || failed["fast"] != 0 || len(us) != 2 {
		t.Errorf("recorded calls = %+v", us)
	}
	// The slow model isn't tried again for the rest of the job.
	if _, err := f.Chat(context.Background(), llm.Request{}); err != nil {
		t.Fatal(err)
	}
}

// A job that is over (its context cancelled or out of time) isn't a cut-off,
// nor a model failure.
func TestTimeCutoffLeavesJobEndingAlone(t *testing.T) {
	u := modelUse{cfg: settings.LLM{ID: "a", Provider: "p", Model: "slow", TimeoutSeconds: 600}, lc: hangingClient{}}
	u.cutoffs = seeded(u, modelCutoff{outputTokens: 16384, duration: time.Hour})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := (tuned{u}).Chat(ctx, llm.Request{})
	var ce *cutoffError
	if err == nil || errors.As(err, &ce) {
		t.Errorf("err = %v, want the job's own deadline", err)
	}
}

func TestTimeCutoffOnlyWhenLowerThanConfiguredTimeout(t *testing.T) {
	u := modelUse{cfg: settings.LLM{TimeoutSeconds: 600}}
	if d := u.cutoffTimeout(modelCutoff{duration: 10 * time.Minute}); d != 0 {
		t.Errorf("a cut-off equal to the timeout applied: %s", d)
	}
	if d := u.cutoffTimeout(modelCutoff{duration: 9 * time.Minute}); d != 9*time.Minute {
		t.Errorf("cutoffTimeout = %s", d)
	}
}

func TestDescribeCutoffNamesOnlyLimitsThatApply(t *testing.T) {
	v := modelCutoff{outputTokens: 49152, duration: 15 * time.Minute}
	for _, c := range []struct {
		name            string
		provider        string
		output, timeout int
		want, notWant   []string
	}{
		{"both", "openai", 131072, 1800, []string{"49152 output tokens (set: 131072)", "15m0s (set: 1800s)"}, nil},
		{"time only", "openai", 16384, 1800, []string{"15m0s (set: 1800s)"}, []string{"output tokens"}},
		{"output only", "openai", 131072, 600, []string{"49152 output tokens (set: 131072)"}, []string{"600s"}},
		{"ChatGPT plan: no output cap", settings.ProviderChatGPT, 131072, 1800, []string{"15m0s (set: 1800s)"}, []string{"output tokens"}},
	} {
		u := modelUse{cfg: settings.LLM{Name: "beam", Provider: c.provider, MaxOutputTokens: c.output, TimeoutSeconds: c.timeout}}
		msg := describeCutoff(u, v)
		for _, w := range c.want {
			if !strings.Contains(msg, w) {
				t.Errorf("%s: %q lacks %q", c.name, msg, w)
			}
		}
		for _, w := range c.notWant {
			if strings.Contains(msg, w) {
				t.Errorf("%s: %q has %q", c.name, msg, w)
			}
		}
	}
}

func TestChatGPTPlanGetsNoLearnedOutputCap(t *testing.T) {
	v := modelCutoff{outputTokens: 16384, duration: time.Hour}
	plan := modelUse{cfg: settings.LLM{Provider: settings.ProviderChatGPT, MaxOutputTokens: 131072}}
	if plan.capsOutput() || plan.lowersOutput(v) {
		t.Error("a ChatGPT plan model's requests carry no output cap, so none is learned for it")
	}
	other := modelUse{cfg: settings.LLM{Provider: "openai", MaxOutputTokens: 131072}}
	if !other.lowersOutput(v) {
		t.Error("an OpenAI-compatible model should get the learned output cap")
	}
}

func TestCutoffIsKeptApartPerServer(t *testing.T) {
	c := &cutoffCache{load: func(int64) ([]store.ModelCallStats, error) {
		return []store.ModelCallStats{{ConfigID: "m1", Provider: "openai", Server: "https://fast.example.com/v1", Model: "x",
			Calls: 500, CompletionP999: 40000, DurationMSP999: 1000}}, nil
	}}
	at := func(base string) modelUse {
		return modelUse{cfg: settings.LLM{ID: "m1", Provider: "openai", BaseURL: base, Model: "x"}, cutoffs: c}
	}
	if _, ok := at("https://FAST.example.com/v1/").learned(); !ok {
		t.Error("the same server, written differently, should share its cut-off")
	}
	if _, ok := at("https://slow.example.com/v1").learned(); ok {
		t.Error("a configuration pointed at another server reused the old server's cut-off")
	}
}

// Once more jobs may run at once, the time cut-off learned before then no
// longer applies, however often it's read, and is learned afresh from the
// calls made since. The output cap stays.
func TestRaisedLoadRelearnsTimeCutoff(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	raised := now.Add(time.Minute).Unix()
	sinceRaise := store.ModelCallStats{ConfigID: "m1", Provider: "openai", Model: "x"}
	load := func(since int64) ([]store.ModelCallStats, error) {
		if since >= raised {
			return []store.ModelCallStats{sinceRaise}, nil
		}
		return []store.ModelCallStats{{ConfigID: "m1", Provider: "openai", Model: "x", Calls: 2000, CompletionP999: 20000, DurationMSP999: (3 * time.Minute).Milliseconds()}}, nil
	}
	c := &cutoffCache{now: func() time.Time { return now }, load: load}
	u := modelUse{cfg: settings.LLM{ID: "m1", Provider: "openai", Model: "x", TimeoutSeconds: 600}, cutoffs: c}
	if v, _ := u.learned(); v.duration != 6*time.Minute {
		t.Fatalf("before: %+v", v)
	}
	expect := func(when string, want time.Duration) {
		t.Helper()
		v, ok := u.learned()
		if !ok || v.duration != want || v.outputTokens != 30720 || u.cutoffTimeout(v) != want {
			t.Errorf("%s: %+v (%v), want %s and the output cap kept", when, v, ok, want)
		}
	}
	now = now.Add(time.Minute)
	c.loadRaised(raised)
	expect("at once", 0)
	now = now.Add(cutoffRefresh)
	sinceRaise.Calls, sinceRaise.DurationMSP999 = cutoffMinCalls-1, (4 * time.Minute).Milliseconds()
	expect("with too few calls since", 0)
	c.loadRaised(raised) // the settings read again, unchanged
	now = now.Add(cutoffRefresh)
	sinceRaise.Calls = cutoffMinCalls
	expect("with enough calls since", 8*time.Minute)
	c.loadRaised(raised)
	expect("with the settings read again", 8*time.Minute)

	// A restart remembers when the load was raised, so it doesn't go back to
	// the old calls.
	c = &cutoffCache{now: c.now, load: load}
	c.loadRaised(raised)
	u.cutoffs = c
	expect("after a restart", 8*time.Minute)
}

// The load raised while the cut-offs are being read: what that reading learned
// from the calls before isn't kept.
func TestLoadRaisedDuringRead(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	raised := now.Unix()
	var c *cutoffCache
	c = &cutoffCache{now: func() time.Time { return now }, load: func(since int64) ([]store.ModelCallStats, error) {
		c.loadRaised(raised)
		if since >= raised {
			return nil, nil
		}
		return []store.ModelCallStats{{ConfigID: "m1", Provider: "openai", Model: "x", Calls: 2000, CompletionP999: 20000, DurationMSP999: 1000}}, nil
	}}
	u := modelUse{cfg: settings.LLM{ID: "m1", Provider: "openai", Model: "x"}, cutoffs: c}
	if v, ok := u.learned(); ok {
		t.Errorf("kept a reading from before the load was raised: %+v", v)
	}
	if v, ok := u.learned(); !ok || v.duration != 0 || v.outputTokens != 30720 {
		t.Errorf("next reading = %+v (%v), want the output cap alone", v, ok)
	}
}

// Saving more review slots reaches the bot's learned time cut-offs.
func TestMoreSlotsDropTimeCutoffs(t *testing.T) {
	b := newProgressBot(t)
	u := modelUse{cfg: settings.LLM{ID: "m1", Provider: "openai", Model: "x"}}
	b.cutoffs = seeded(u, modelCutoff{outputTokens: 30720, duration: 5 * time.Minute})
	cfg := b.Settings()
	cfg.Limits.Slots, cfg.Limits.RaisedAt = 16, time.Now().Unix()
	if err := settings.Save(b.store, cfg); err != nil {
		t.Fatal(err)
	}
	b.SettingsSaved()
	if v, ok := b.cutoffs.get(u); !ok || v.duration != 0 || v.outputTokens != 30720 {
		t.Errorf("cut-off = %+v (%v), want the time dropped and the output cap kept", v, ok)
	}
}
