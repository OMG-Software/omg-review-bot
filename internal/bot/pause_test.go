package bot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/llm"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// Tests for pausing a model account at its usage limit (pause.go).

// fakeClock is a clock tests move by hand.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Now()} }

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func (e *reviewEnv) setQuota(on bool, retryAfter string) {
	e.lm.mu.Lock()
	e.lm.quota, e.lm.retryAfter = on, retryAfter
	e.lm.mu.Unlock()
}

// activity counts the activity entries of a level that hold text.
func activity(t *testing.T, st *store.Store, level, text string) int {
	t.Helper()
	acts, err := st.RecentActivity(store.AllAccounts, 200, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, a := range acts {
		if a.Level == level && strings.Contains(a.Message, text) {
			n++
		}
	}
	return n
}

func TestPauseBackoff(t *testing.T) {
	clk := newFakeClock()
	p := newPauseSet()
	p.now = clk.now
	const key = "ollama-cloud|https://ollama.com|abc"

	// No reset time: 15 minutes, doubling each time the limit is hit again
	// once a pause ends, up to 2 hours.
	for i, want := range []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 2 * time.Hour} {
		until, fresh := p.limit(key, time.Time{}, pausedModel{})
		if !fresh || until.Sub(clk.now()) != want {
			t.Fatalf("limit %d: paused for %v (fresh %v), want %v", i+1, until.Sub(clk.now()), fresh, want)
		}
		if _, paused, _ := p.until(key); !paused {
			t.Fatalf("limit %d: not paused", i+1)
		}
		clk.advance(want - time.Second)
		if _, paused, _ := p.until(key); !paused {
			t.Fatalf("limit %d: the pause ended a second early", i+1)
		}
		clk.advance(time.Second)
		if _, paused, resumed := p.until(key); paused || !resumed {
			t.Fatalf("limit %d: paused %v, resumed %v after the pause", i+1, paused, resumed)
		}
		if _, _, resumed := p.until(key); resumed {
			t.Fatalf("limit %d: the end of a pause was reported twice", i+1)
		}
	}

	// A success starts the backoff over.
	p.ok(key)
	if until, _ := p.limit(key, time.Time{}, pausedModel{}); until.Sub(clk.now()) != 15*time.Minute {
		t.Errorf("after a success: paused for %v, want 15m", until.Sub(clk.now()))
	}

	// Calls already in flight fail together: the pause stands, and the
	// backoff doesn't grow for them.
	first, _ := p.limit(key, time.Time{}, pausedModel{})
	if until, fresh := p.limit(key, time.Time{}, pausedModel{}); fresh || !until.Equal(first) {
		t.Errorf("second limit while paused = %v (fresh %v), want the same pause", until, fresh)
	}
	clk.advance(16 * time.Minute)
	if until, _ := p.limit(key, time.Time{}, pausedModel{}); until.Sub(clk.now()) != 30*time.Minute {
		t.Errorf("after the pause: paused for %v, want 30m", until.Sub(clk.now()))
	}

	// A reset time from the provider is used, up to a day.
	clk.advance(time.Hour)
	if until, _ := p.limit(key, clk.now().Add(5*time.Hour), pausedModel{}); until.Sub(clk.now()) != 5*time.Hour {
		t.Errorf("given a reset in 5h: paused for %v", until.Sub(clk.now()))
	}
	clk.advance(6 * time.Hour)
	if until, _ := p.limit(key, clk.now().Add(100*time.Hour), pausedModel{}); until.Sub(clk.now()) != pauseLongest {
		t.Errorf("given a reset in 100h: paused for %v, want the %v cap", until.Sub(clk.now()), pauseLongest)
	}
	// A reset that is now or past (Retry-After: 0, a clock behind the
	// server's) lifts soon, not after the backoff, but not at once.
	for _, ago := range []time.Duration{0, time.Minute} {
		clk.advance(25 * time.Hour)
		if until, _ := p.limit(key, clk.now().Add(-ago), pausedModel{}); until.Sub(clk.now()) != pauseShortest {
			t.Errorf("given a reset %v ago: paused for %v, want %v", ago, until.Sub(clk.now()), pauseShortest)
		}
	}
}

// Each account's pause that ends is reported once, with the model it began
// with, whichever set of models that is.
func TestExpiredReportsEveryAccount(t *testing.T) {
	clk := newFakeClock()
	p := newPauseSet()
	p.now = clk.now
	a := pausedModel{label: "glm", provider: "ollama-cloud", set: 0}
	b := pausedModel{label: "theirs", provider: "openai", set: 42}
	p.limit("a", time.Time{}, a)
	p.limit("b", time.Time{}, b)
	clk.advance(time.Hour)
	got := p.expired()
	if len(got) != 2 || !slices.Contains(got, a) || !slices.Contains(got, b) {
		t.Fatalf("expired = %+v, want both accounts", got)
	}
	if again := p.expired(); len(again) != 0 {
		t.Errorf("expired reported %+v twice", again)
	}
}

// Servers whose paths differ in case are different accounts; scheme and host
// case, and a trailing slash, are not.
func TestAccountKeyKeepsThePathsCase(t *testing.T) {
	key := func(base string) string {
		return accountKey(settings.LLM{Provider: "openai", BaseURL: base, APIKey: "k"})
	}
	if key("https://gateway.example/TeamA/v1") == key("https://gateway.example/teama/v1") {
		t.Error("paths that differ in case share an account")
	}
	if key("HTTPS://Gateway.Example/TeamA/v1/") != key("https://gateway.example/TeamA/v1") {
		t.Error("the scheme's or host's case, or a trailing slash, made another account")
	}
}

func TestPauseSetIsSafeForConcurrentUse(t *testing.T) {
	p := newPauseSet()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := fmt.Sprintf("k%d", i%2)
			for range 500 {
				p.limit(key, time.Time{}, pausedModel{})
				p.until(key)
				p.expired()
				p.ok(key)
			}
		}()
	}
	wg.Wait()
}

func TestAccountKey(t *testing.T) {
	a := settings.LLM{Provider: "ollama-cloud", BaseURL: "https://ollama.com", APIKey: "secret-key-1", Model: "glm"}
	b := a
	b.Model, b.Name = "deepseek", "other name"
	b.BaseURL = "https://ollama.com/"
	if accountKey(a) != accountKey(b) {
		t.Error("two models on one account (same provider, address and key) have different keys")
	}
	c := a
	c.APIKey = "secret-key-2"
	d := a
	d.BaseURL = "https://elsewhere.example"
	e := a
	e.Provider = "openai"
	for name, other := range map[string]settings.LLM{"key": c, "address": d, "provider": e} {
		if accountKey(a) == accountKey(other) {
			t.Errorf("models whose %s differs share an account", name)
		}
	}
	if strings.Contains(accountKey(a), "secret-key-1") {
		t.Error("the account key holds the API key")
	}
	s1 := settings.LLM{Provider: settings.ProviderChatGPT, BaseURL: settings.ChatGPTBaseURL, Account: "sign-in-1"}
	s2 := s1
	s2.Account = "sign-in-2"
	if accountKey(s1) == accountKey(s2) {
		t.Error("two ChatGPT sign-ins share an account")
	}
	u1 := settings.LLM{Provider: "openai", BaseURL: "http://ann:hush-1@models.example/v1"}
	u2 := u1
	u2.BaseURL = "http://bob:hush-2@models.example/v1"
	if accountKey(u1) == accountKey(u2) {
		t.Error("two users of one server share an account")
	}
	if k := accountKey(u1); strings.Contains(k, "ann") || strings.Contains(k, "hush") {
		t.Errorf("the account key %q holds the address's user or password", k)
	}
}

func TestPauseUntil(t *testing.T) {
	soon, later := time.Now().Add(time.Minute), time.Now().Add(time.Hour)
	p1, p2 := &pauseError{until: later, label: "a"}, &pauseError{until: soon, label: "b"}
	if u, ok := pauseUntil(fmt.Errorf("part 2: %w", p1)); !ok || !u.Equal(later) {
		t.Errorf("wrapped pause = %v, %v", u, ok)
	}
	if u, ok := pauseUntil(errors.Join(fmt.Errorf("a: %w", p1), fmt.Errorf("b: %w", p2))); !ok || !u.Equal(soon) {
		t.Errorf("failover of two paused accounts = %v, %v; want the earlier end", u, ok)
	}
	if _, ok := pauseUntil(errors.Join(fmt.Errorf("a: %w", p1), errors.New("model fell over"))); ok {
		t.Error("a failure besides the pause was treated as only a pause")
	}
	if !errors.Is(p1, llm.ErrRateLimited) {
		t.Error("a pause error isn't a rate limit")
	}
}

// A review that hits a usage limit isn't an attempt: the PR waits for the
// pause to end, no request is sent on the account meanwhile, and the review
// runs once the pause is over.
func TestQuotaPausesReviewWithoutCountingAnAttempt(t *testing.T) {
	const clean = `{"summary":"Looks fine.","comments":[]}`
	e := newReviewEnv(t, clean, noApproval)
	clk := newFakeClock()
	e.b.pauses.now = clk.now
	e.setQuota(true, "")

	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	pr, err := e.st.GetPR("acme/web", 7)
	wantUntil := clk.now().Add(pauseFirst).Unix() + 1
	if err != nil || pr == nil || pr.Status != "pending" || pr.Attempts != 0 || pr.NotBefore != wantUntil || !strings.Contains(pr.LastError, "usage limit") {
		t.Fatalf("after the limit was hit: %+v (%v); want pending, no attempt, due at %d", pr, err, wantUntil)
	}
	if n := e.lm.count(); n != 1 {
		t.Fatalf("model requests = %d, want the one that was refused", n)
	}
	if r := lastReview(t, e.st); r.Status != "skipped" || !strings.Contains(r.Error, "usage limit") {
		t.Errorf("review record = %q %q; want skipped for the usage limit, not an error", r.Status, r.Error)
	}

	// Due again (a push, a poll) while paused: nothing is sent, nothing counts.
	for range 3 {
		pr.NotBefore = 0
		if err := e.st.SavePR(pr); err != nil {
			t.Fatal(err)
		}
		e.b.enqueueDue(e.cfg)
		drain(e.ctx, e.b)
		pr, _ = e.st.GetPR("acme/web", 7)
		if pr.Status != "pending" || pr.Attempts != 0 || pr.NotBefore != wantUntil {
			t.Fatalf("while paused: %+v; want pending, no attempt, still due at %d", pr, wantUntil)
		}
	}
	if n := e.lm.count(); n != 1 {
		t.Errorf("model requests while paused = %d, want none beyond the first", n)
	}
	if n := activity(t, e.st, "warn", "paused until"); n != 1 {
		t.Errorf("pause warnings = %d, want one however many jobs were blocked", n)
	}

	// The pause ends: the review runs.
	e.setQuota(false, "")
	clk.advance(pauseFirst + time.Second)
	pr.NotBefore = 0
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	e.b.enqueueDue(e.cfg)
	drain(e.ctx, e.b)
	pr, _ = e.st.GetPR("acme/web", 7)
	if pr.Status != "reviewed" || pr.Attempts != 0 || pr.LastError != "" || len(e.gh.reviews) != 1 {
		t.Fatalf("after the pause: %+v, %d reviews; want it reviewed", pr, len(e.gh.reviews))
	}
	if n := activity(t, e.st, "info", "resumed"); n != 1 {
		t.Errorf("resume lines = %d, want one", n)
	}
}

// The provider's own reset time sets the pause.
func TestQuotaPauseFollowsRetryAfter(t *testing.T) {
	e := newReviewEnv(t, `{"summary":"Looks fine.","comments":[]}`, noApproval)
	e.setQuota(true, "3600")
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	pr, _ := e.st.GetPR("acme/web", 7)
	if got := time.Until(time.Unix(pr.NotBefore, 0)); pr.Attempts != 0 || got < 59*time.Minute || got > 61*time.Minute {
		t.Errorf("PR %+v waits %v, want about the hour the provider asked for", pr, got)
	}
}

// A review asked for by hand keeps its intent while it waits.
func TestQuotaKeepsManualReviewWaiting(t *testing.T) {
	const clean = `{"summary":"Looks fine.","comments":[]}`
	e := newReviewEnv(t, clean, noApproval)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	pr, _ := e.st.GetPR("acme/web", 7)
	if pr.Status != "reviewed" {
		t.Fatalf("first review: %+v", pr)
	}
	e.setQuota(true, "")
	if err := e.b.ReviewNow(pr.Repo, pr.Number, pr.AccountID); err != nil {
		t.Fatal(err)
	}
	drain(e.ctx, e.b)
	pr, _ = e.st.GetPR("acme/web", 7)
	if pr.Status != "pending" || !pr.ForceRetry || pr.Attempts != 0 || pr.NotBefore <= time.Now().Unix() {
		t.Fatalf("after the limit: %+v; want a pending manual review, no attempt, due later", pr)
	}
	// Asked for again while paused: no request goes out.
	before := e.lm.count()
	if err := e.b.ReviewNow(pr.Repo, pr.Number, pr.AccountID); err != nil {
		t.Fatal(err)
	}
	drain(e.ctx, e.b)
	if e.lm.count() != before {
		t.Errorf("a request was sent on a paused account")
	}
	if pr, _ = e.st.GetPR("acme/web", 7); pr.Attempts != 0 || !pr.ForceRetry {
		t.Errorf("PR %+v; want the manual review kept, no attempt", pr)
	}
}

// Failover skips the models on a paused account, and goes on to one on
// another account.
func TestFailoverSkipsPausedAccount(t *testing.T) {
	limited := &fakeLLM{quota: true}
	srv := httptest.NewServer(limited.handler(t))
	t.Cleanup(srv.Close)
	e := newReviewEnv(t, `{"summary":"Looks fine.","comments":[]}`, func(cfg *settings.Settings) {
		cfg.Review.ApprovalLevel, cfg.Review.RequestChangesLevel = settings.LevelOff, settings.LevelOff
		good := cfg.LLM
		// Three models on one account (same address, no key), and one elsewhere.
		cfg.Models = settings.Models{Strategy: settings.StrategyFailover,
			Configs: []settings.LLM{modelAt("glm", srv.URL), modelAt("deepseek", srv.URL), modelAt("gemma", srv.URL), good}}
	})
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	pr, _ := e.st.GetPR("acme/web", 7)
	if pr.Status != "reviewed" || len(e.gh.reviews) != 1 {
		t.Fatalf("PR %+v, %d reviews; want it reviewed by the model on the other account", pr, len(e.gh.reviews))
	}
	if n := limited.count(); n != 1 {
		t.Errorf("the limited account was sent %d requests, want only the one that found the limit", n)
	}
	if r := lastReview(t, e.st); r.Model != "test-model" {
		t.Errorf("review recorded model %q", r.Model)
	}
	// One line, for the model that found the limit; those skipped as paused
	// are silent.
	if n := activity(t, e.st, "warn", "failing over"); n != 1 {
		t.Errorf("failover lines = %d, want 1", n)
	}

	// The next review doesn't try that account at all.
	e.push("bbb222", e.gh.patch, e.gh.content, `{"summary":"Again.","comments":[]}`, "2026-01-01T00:10:00Z")
	pr, _ = e.st.GetPR("acme/web", 7)
	pr.Status, pr.NotBefore, pr.HeadSHA = "pending", 0, "bbb222"
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	e.b.enqueueDue(e.cfg)
	drain(e.ctx, e.b)
	if n := limited.count(); n != 1 || len(e.gh.reviews) != 2 {
		t.Errorf("limited account requests = %d, reviews = %d; want 1 and 2", n, len(e.gh.reviews))
	}
}

// Thread replies are not sent on a paused account, and wait for it.
func TestThreadRepliesRespectThePause(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding), noApproval)
	clk := newFakeClock()
	e.b.pauses.now = clk.now
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 || len(e.gh.reviews[0].Comments) != 1 {
		t.Fatalf("first review = %+v", e.gh.reviews)
	}
	e.gh.mu.Lock()
	e.gh.comments = append(e.gh.comments, map[string]any{"id": int64(901), "in_reply_to_id": int64(1000),
		"user": map[string]any{"login": "alice", "type": "User"}, "body": "Why is this a problem?",
		"path": "main.go", "line": 11, "created_at": time.Now().Format(time.RFC3339)})
	e.gh.mu.Unlock()
	pr, _ := e.st.GetPR("acme/web", 7)
	replies := job{kind: jobReplies, repo: pr.Repo, number: pr.Number, org: pr.AccountID}
	posted := func() int {
		e.gh.mu.Lock()
		defer e.gh.mu.Unlock()
		return len(e.gh.replies)
	}

	// The reply request hits the limit: nothing is posted or marked handled,
	// and it isn't logged as an error.
	e.setQuota(true, "")
	before := e.lm.count()
	e.b.runJob(e.ctx, replies)
	if e.lm.count() != before+1 || posted() != 0 || e.st.IsHandled(901) {
		t.Fatalf("model requests +%d, posted %d, handled %v; want one refused request and the reply left unanswered",
			e.lm.count()-before, posted(), e.st.IsHandled(901))
	}
	if n := activity(t, e.st, "error", "replying to review threads"); n != 0 {
		t.Errorf("%d error lines for a usage limit", n)
	}

	// While paused, a reply job sends nothing.
	e.b.runJob(e.ctx, replies)
	if e.lm.count() != before+1 {
		t.Errorf("a reply job sent a request on a paused account")
	}

	// After the pause, the reply is answered.
	e.setQuota(false, "")
	clk.advance(pauseFirst + time.Second)
	e.b.runJob(e.ctx, replies)
	if posted() != 1 || !e.st.IsHandled(901) {
		t.Errorf("posted %d, handled %v after the pause; want the reply answered", posted(), e.st.IsHandled(901))
	}
}

// A model whose account was paused when the review began is still tried, last,
// by a failover: by the time the others fail, its pause may be over.
func TestFailoverReachesAnAccountWhosePauseEnded(t *testing.T) {
	clk := newFakeClock()
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clk.advance(time.Hour) // the other account's pause ends meanwhile
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"you have reached your session usage limit"}`)
	}))
	t.Cleanup(limited.Close)
	var good settings.LLM
	e := newReviewEnv(t, `{"summary":"Looks fine.","comments":[]}`, func(cfg *settings.Settings) {
		cfg.Review.ApprovalLevel, cfg.Review.RequestChangesLevel = settings.LevelOff, settings.LevelOff
		good = cfg.LLM
		cfg.Models = settings.Models{Strategy: settings.StrategyFailover,
			Configs: []settings.LLM{good, modelAt("glm", limited.URL)}}
	})
	e.b.pauses.now = clk.now
	e.b.pauses.limit(accountKey(good), clk.now().Add(30*time.Minute), pausedModel{label: good.Label()})
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 {
		pr, _ := e.st.GetPR("acme/web", 7)
		t.Fatalf("reviews = %d, PR = %+v; want the review by the model whose pause ended", len(e.gh.reviews), pr)
	}
	if r := lastReview(t, e.st); r.Model != "test-model" {
		t.Errorf("review recorded model %q", r.Model)
	}
}

// A request for a review needs no model, so a pause doesn't hold it up; a
// question to the bot waits. The review it asks for waits for the pause.
func TestReviewRequestActedOnDuringAPause(t *testing.T) {
	e := newReviewEnv(t, `{"summary":"Looks fine.","comments":[]}`, noApproval)
	e.gh.perms = map[string]string{"alice": "write"}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 {
		t.Fatalf("first review = %d", len(e.gh.reviews))
	}
	pr, _ := e.st.GetPR("acme/web", 7)
	mst, err := e.b.modelSettings(e.b.Settings(), pr.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range mst.Models.InUse() {
		e.b.pauses.limit(accountKey(c), time.Now().Add(time.Hour), pausedModel{label: c.Label()})
	}
	if _, paused := e.b.modelsPaused(mst); !paused {
		t.Fatal("the models aren't paused")
	}
	e.say("bob", "@testbot why is main.go flagged?") // 8001
	e.say("alice", "@testbot review")                // 8002
	before := e.lm.count()
	if err := e.b.CheckReplies(pr.Repo, pr.Number, pr.AccountID); err != nil {
		t.Fatal(err)
	}
	drain(e.ctx, e.b)
	if e.lm.count() != before {
		t.Errorf("%d model requests during the pause", e.lm.count()-before)
	}
	if e.st.IsHandled(8001) {
		t.Error("the question was marked answered with no model to answer it")
	}
	pr, _ = e.st.GetPR("acme/web", 7)
	if !e.st.IsHandled(8002) && !pr.ForceRetry {
		t.Errorf("alice's request wasn't acted on: PR %+v", pr)
	}
	if len(e.gh.reviews) != 1 || pr.Status != "pending" || pr.NotBefore < time.Now().Add(50*time.Minute).Unix() {
		t.Errorf("reviews = %d, PR = %+v; want the review waiting for the pause", len(e.gh.reviews), pr)
	}
}

// waits makes e's bot wait out pauses on clk, without the time passing, and
// returns the waits it makes. Read them once the bot is idle.
func (e *reviewEnv) waits(clk *fakeClock) *[]time.Duration {
	var mu sync.Mutex
	var out []time.Duration
	e.b.pauses.now = clk.now
	e.b.pauses.sleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		out = append(out, d)
		clk.advance(d)
		return nil
	}
	return &out
}

// readCall is one call of read_file, as a server returns it.
func readCall() []map[string]any {
	return []map[string]any{{"id": "c1", "type": "function", "function": map[string]any{"name": "read_file", "arguments": `{"path":"main.go"}`}}}
}

// A server that is briefly busy doesn't end a review under way: it waits as
// long as the server says, and asks again. So does every strategy.
func TestReviewWaitsOutABusyServer(t *testing.T) {
	const clean = `{"summary":"Looks fine.","comments":[]}`
	for strategy, want := range map[string]int{"": 1, settings.StrategyFailover: 1, settings.StrategyRoundRobin: 1, settings.StrategyCollate: 2} {
		t.Run("strategy "+strategy, func(t *testing.T) {
			// Every model is busy once, after its first look at a file.
			second := &fakeLLM{review: clean, toolCalls: readCall(), quotaOffer: 2, retryAfter: "45"}
			srv := httptest.NewServer(second.handler(t))
			t.Cleanup(srv.Close)
			e := newReviewEnv(t, clean, func(cfg *settings.Settings) {
				noApproval(cfg)
				if strategy != "" {
					cfg.Models = settings.Models{Strategy: strategy, Configs: []settings.LLM{cfg.LLM}}
				}
				if strategy == settings.StrategyRoundRobin || strategy == settings.StrategyCollate {
					cfg.Models.Configs = append(cfg.Models.Configs, modelAt("second", srv.URL))
				}
			})
			waited := e.waits(newFakeClock())
			e.lm.toolCalls, e.lm.quotaOffer, e.lm.retryAfter = readCall(), 2, "45"

			e.b.pollOnce(e.ctx)
			drain(e.ctx, e.b)
			pr, _ := e.st.GetPR("acme/web", 7)
			if pr.Status != "reviewed" || pr.Attempts != 0 || len(e.gh.reviews) != 1 {
				t.Fatalf("PR %+v, %d reviews; want it reviewed in one go", pr, len(e.gh.reviews))
			}
			if len(*waited) != want {
				t.Fatalf("waits = %v, want %d", *waited, want)
			}
			for _, d := range *waited {
				if d > 50*time.Second {
					t.Errorf("waits = %v, want none longer than the 45s the server asked for", *waited)
				}
			}
			if n := activity(t, e.st, "warn", "is busy or at a limit that lifts soon"); n != want {
				t.Errorf("busy lines = %d, want %d", n, want)
			}
		})
	}
}

// A server that stays busy is given up on after busyWait: the review goes back
// to wait, without counting an attempt.
func TestReviewStopsWaitingForAServerThatStaysBusy(t *testing.T) {
	clk := newFakeClock()
	// The server takes most of a minute to say that it is busy.
	busy, requests := refusing(t, http.StatusTooManyRequests, func(h http.Header) {
		clk.advance(50 * time.Second)
		h.Set("Retry-After", "60")
	})
	e := newReviewEnv(t, "{}", func(cfg *settings.Settings) {
		noApproval(cfg)
		cfg.Models = settings.Models{Configs: []settings.LLM{modelAt("busy", busy)}}
	})
	waited := e.waits(clk)
	start := clk.now()

	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	pr, _ := e.st.GetPR("acme/web", 7)
	if pr.Status != "pending" || pr.Attempts != 0 || len(e.gh.reviews) != 0 {
		t.Fatalf("PR %+v, %d reviews; want it pending, no attempt counted", pr, len(e.gh.reviews))
	}
	// The first refusal and the last come on top.
	if total := clk.now().Sub(start); total > busyWait+2*time.Minute || total < busyWait-2*time.Minute || requests() != len(*waited)+1 {
		t.Errorf("tried for %v in all, %d requests, waits %v; want about %v", total, requests(), *waited, busyWait)
	}
}

// A real usage limit isn't waited for: the slot goes to other work.
func TestReviewDoesNotWaitOutAUsageLimit(t *testing.T) {
	for _, after := range []string{"", "3600", "121"} {
		e := newReviewEnv(t, `{"summary":"Looks fine.","comments":[]}`, noApproval)
		waited := e.waits(newFakeClock())
		e.setQuota(true, after)
		e.b.pollOnce(e.ctx)
		drain(e.ctx, e.b)
		pr, _ := e.st.GetPR("acme/web", 7)
		if pr.Status != "pending" || len(*waited) != 0 || e.lm.count() != 1 {
			t.Errorf("Retry-After %q: PR %+v, waits %v, %d requests; want it put back at once", after, pr, *waited, e.lm.count())
		}
	}
}

// With failover, a busy model is gone back to when the others are at their
// usage limit.
func TestFailoverGoesBackToABusyModel(t *testing.T) {
	limited := &fakeLLM{quota: true}
	srv := httptest.NewServer(limited.handler(t))
	t.Cleanup(srv.Close)
	e := newReviewEnv(t, `{"summary":"Looks fine.","comments":[]}`, func(cfg *settings.Settings) {
		noApproval(cfg)
		cfg.Models = settings.Models{Strategy: settings.StrategyFailover,
			Configs: []settings.LLM{cfg.LLM, modelAt("glm", srv.URL)}}
	})
	waited := e.waits(newFakeClock())
	e.lm.quotaOffer, e.lm.retryAfter = 1, "30"

	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	pr, _ := e.st.GetPR("acme/web", 7)
	if pr.Status != "reviewed" || len(e.gh.reviews) != 1 || len(*waited) != 1 {
		t.Fatalf("PR %+v, %d reviews, waits %v; want it reviewed after one wait", pr, len(e.gh.reviews), *waited)
	}
	if r := lastReview(t, e.st); r.Model != "test-model" {
		t.Errorf("review recorded model %q, want the one that was busy", r.Model)
	}
	if n := limited.count(); n != 1 {
		t.Errorf("the model at its limit was sent %d requests, want 1", n)
	}
}

// Failover doesn't wait while another model can take over.
func TestFailoverPrefersAFreeModelToWaiting(t *testing.T) {
	busy := &fakeLLM{quota: true, retryAfter: "30"}
	srv := httptest.NewServer(busy.handler(t))
	t.Cleanup(srv.Close)
	e := newReviewEnv(t, `{"summary":"Looks fine.","comments":[]}`, func(cfg *settings.Settings) {
		noApproval(cfg)
		cfg.Models = settings.Models{Strategy: settings.StrategyFailover,
			Configs: []settings.LLM{modelAt("glm", srv.URL), cfg.LLM}}
	})
	waited := e.waits(newFakeClock())
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 || len(*waited) != 0 {
		t.Errorf("%d reviews, waits %v; want the free model to review at once", len(e.gh.reviews), *waited)
	}
}

// A review whose account another review's request paused waits too, rather
// than ending; a job that is stopped, or has no time left, doesn't.
func TestCallWaitsForAPauseItDidNotCause(t *testing.T) {
	e := newReviewEnv(t, `{"summary":"Looks fine.","comments":[]}`, noApproval)
	clk := newFakeClock()
	waited := e.waits(clk)
	st := e.cfg
	st.Models = settings.Models{Configs: []settings.LLM{st.LLM}}
	lc, err := e.b.chatClient(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := accountKey(e.cfg.LLM)
	req := llm.Request{Messages: []llm.Message{{Role: "system", Content: "be brief"}, {Role: "user", Content: "hello"}}}
	pause := func() { e.b.pauses.limit(key, clk.now().Add(40*time.Second), pausedModel{}) }

	pause()
	if _, err := lc.Chat(e.ctx, req); err != nil || len(*waited) != 1 {
		t.Fatalf("Chat during another's pause: %v, waits %v; want an answer after one wait", err, *waited)
	}

	pause()
	short, cancel := context.WithTimeout(e.ctx, busySpare+20*time.Second)
	defer cancel()
	if _, err := lc.Chat(short, req); !isPause(err) || len(*waited) != 1 {
		t.Errorf("with a 40s pause that leaves too little time for the request: %v, waits %v; want no wait", err, *waited)
	}

	// Stopped while it waits: it returns at once, and sends nothing.
	stopped, stop := context.WithCancel(e.ctx)
	e.b.pauses.sleep = func(ctx context.Context, d time.Duration) error {
		stop()
		return sleepFor(ctx, d)
	}
	before, start := e.lm.count(), time.Now()
	if _, err := lc.Chat(stopped, req); err == nil || e.lm.count() != before || time.Since(start) > 10*time.Second {
		t.Errorf("stopped while waiting: err %v, %d more requests, after %v", err, e.lm.count()-before, time.Since(start))
	}
}

// chatWith is the client a job gets for these models with failover.
func (e *reviewEnv) chatWith(t *testing.T, configs ...settings.LLM) *failover {
	t.Helper()
	st := e.cfg
	st.Models = settings.Models{Strategy: settings.StrategyFailover, Configs: configs}
	lc, err := e.b.chatClient(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	return lc.(*failover)
}

var hello = llm.Request{Messages: []llm.Message{{Role: "system", Content: "be brief"}, {Role: "user", Content: "hello"}}}

// refusing is a server that answers every request with status, and counts them.
func refusing(t *testing.T, status int, during func(h http.Header)) (url string, count func() int) {
	t.Helper()
	var mu sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		mu.Unlock()
		if during != nil {
			during(w.Header())
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"error":"no"}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() int { mu.Lock(); defer mu.Unlock(); return n }
}

// Waiting for a busy model doesn't try the ones that failed for good again.
func TestWaitingLeavesOutAModelThatFailed(t *testing.T) {
	broken, requests := refusing(t, http.StatusUnauthorized, nil)
	e := newReviewEnv(t, `{"summary":"Looks fine.","comments":[]}`, func(cfg *settings.Settings) {
		noApproval(cfg)
		cfg.Models = settings.Models{Strategy: settings.StrategyFailover, Configs: []settings.LLM{cfg.LLM, modelAt("broken", broken)}}
	})
	waited := e.waits(newFakeClock())
	e.setQuota(true, "30")
	wait := e.b.pauses.sleep
	e.b.pauses.sleep = func(ctx context.Context, d time.Duration) error {
		if len(*waited) == 3 {
			e.setQuota(false, "") // room at last, after the fourth wait
		}
		return wait(ctx, d)
	}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 || len(*waited) != 4 {
		t.Fatalf("%d reviews after waits %v; want one after four", len(e.gh.reviews), *waited)
	}
	if n := requests(); n != 1 {
		t.Errorf("the broken model was sent %d requests, want 1", n)
	}
	if n := activity(t, e.st, "warn", "failing over"); n != 1 {
		t.Errorf("failover lines = %d, want 1", n)
	}
}

// Nor one that was given up on because its answers couldn't be used.
func TestWaitingLeavesOutAModelThatWasGivenUpOn(t *testing.T) {
	e := newReviewEnv(t, "{}", noApproval)
	clk := newFakeClock()
	waited := e.waits(clk)
	useless, last := &fakeLLM{}, &fakeLLM{quota: true, retryAfter: "60"}
	uselessSrv, lastSrv := httptest.NewServer(useless.handler(t)), httptest.NewServer(last.handler(t))
	t.Cleanup(uselessSrv.Close)
	t.Cleanup(lastSrv.Close)
	f := e.chatWith(t, e.cfg.LLM, modelAt("useless", uselessSrv.URL), modelAt("last", lastSrv.URL))

	e.setQuota(true, "30")
	if _, err := f.Chat(e.ctx, hello); err != nil || f.Label() != "useless" {
		t.Fatalf("Chat = %v by %s, want the second model's answer", err, f.Label())
	}
	f.skip(errors.New("not JSON"))
	wait := e.b.pauses.sleep
	e.b.pauses.sleep = func(ctx context.Context, d time.Duration) error {
		if len(*waited) == 1 {
			e.setQuota(false, "") // still busy after the first wait, not after the second
		}
		return wait(ctx, d)
	}
	if _, err := f.Chat(e.ctx, hello); err != nil {
		t.Fatal(err)
	}
	if useless.count() != 1 || len(*waited) != 2 {
		t.Errorf("%d requests to the model given up on, waits %v; want 1, and two waits", useless.count(), *waited)
	}
}

// A request that fails for its own reason isn't sent again because another
// job's request has paused the account meanwhile.
func TestOwnFailureIsNotTakenForAPause(t *testing.T) {
	e := newReviewEnv(t, "{}", noApproval)
	clk := newFakeClock()
	waited := e.waits(clk)
	var cfg settings.LLM
	url, requests := refusing(t, http.StatusBadRequest, func(http.Header) {
		e.b.pauses.limit(accountKey(cfg), clk.now().Add(30*time.Second), pausedModel{})
	})
	cfg = modelAt("m", url)
	f := e.chatWith(t, cfg)
	if _, err := f.Chat(e.ctx, hello); err == nil || isPause(err) {
		t.Errorf("err = %v, want the request's own failure", err)
	}
	if requests() != 1 || len(*waited) != 0 {
		t.Errorf("%d requests, waits %v; want one request and no wait", requests(), *waited)
	}
}

// The time spent on waiting is the job's, not each request's.
func TestAJobWaitsSoLongInAll(t *testing.T) {
	e := newReviewEnv(t, "{}", noApproval)
	clk := newFakeClock()
	waited := e.waits(clk)
	f := e.chatWith(t, e.cfg.LLM)
	key := accountKey(e.cfg.LLM)
	for i := range 8 {
		e.b.pauses.limit(key, clk.now().Add(2*time.Minute), pausedModel{})
		_, err := f.Chat(e.ctx, hello)
		if i < 5 && err != nil || i >= 5 && !isPause(err) {
			t.Fatalf("request %d: %v; want 5 answers after 2 minutes each, then the pause", i+1, err)
		}
	}
	if len(*waited) != 5 {
		t.Errorf("waits = %v, want 5 of 2 minutes", *waited)
	}
}

// A model that failed once is asked again when the paused one can't be waited
// for: it may work by then, and no other is left.
func TestFailedModelIsAskedWhenThereIsNoWaiting(t *testing.T) {
	for name, spent := range map[string]time.Duration{"a usage limit": 0, "the job has waited enough": busyWait} {
		t.Run(name, func(t *testing.T) {
			e := newReviewEnv(t, "{}", noApproval)
			clk := newFakeClock()
			waited := e.waits(clk)
			var mu sync.Mutex
			requests := 0
			// Fails the first time only.
			second := &fakeLLM{}
			answer := second.handler(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests++
				first := requests == 1
				mu.Unlock()
				if first {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				answer.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			f := e.chatWith(t, e.cfg.LLM, modelAt("second", srv.URL))
			pause := time.Hour
			if spent > 0 {
				pause = 30 * time.Second
			}
			f.own.spend(clk.now(), clk.now().Add(spent))
			e.b.pauses.limit(accountKey(e.cfg.LLM), clk.now().Add(pause), pausedModel{})

			if _, err := f.Chat(e.ctx, hello); err == nil || isPause(err) {
				t.Fatalf("first request: %v, want the second model's failure", err)
			}
			mu.Lock()
			if requests != 1 {
				t.Errorf("the second model was sent the first request %d times, want once", requests)
			}
			mu.Unlock()
			if _, err := f.Chat(e.ctx, hello); err != nil || f.Label() != "second" || len(*waited) != 0 {
				t.Errorf("second request: %v by %s after waits %v; want the second model's answer at once", err, f.Label(), *waited)
			}
		})
	}
}

// All of a job's clients draw on one budget, and waits side by side count once.
func TestAJobsClientsShareTheWait(t *testing.T) {
	e := newReviewEnv(t, "{}", noApproval)
	clk := newFakeClock()
	waited := e.waits(clk)
	key := accountKey(e.cfg.LLM)
	job := context.WithValue(e.ctx, waitBudgetKey{}, &waitBudget{})
	var clients []*failover
	for range 8 {
		clients = append(clients, e.chatWith(t, e.cfg.LLM))
	}
	for i, f := range clients {
		e.b.pauses.limit(key, clk.now().Add(2*time.Minute), pausedModel{})
		_, err := f.Chat(job, hello)
		if i < 5 && err != nil || i >= 5 && !isPause(err) {
			t.Fatalf("client %d: %v; want 5 answers after 2 minutes each, then the pause", i+1, err)
		}
	}
	if len(*waited) != 5 {
		t.Errorf("waits = %v, want 5 of 2 minutes", *waited)
	}

	var b waitBudget
	start := clk.now()
	b.spend(start, start.Add(2*time.Minute))
	b.spend(start.Add(time.Minute), start.Add(3*time.Minute)) // overlaps
	b.spend(start, start.Add(time.Minute))                    // all counted already
	b.spend(start.Add(5*time.Minute), start.Add(6*time.Minute))
	if got := busyWait - b.left(); got != 4*time.Minute {
		t.Errorf("spent %v, want 4m", got)
	}
}

// The models of a review wait on the budget of its job, and the next job has
// one of its own.
func TestReviewSharesItsWaitAcrossModels(t *testing.T) {
	const clean = `{"summary":"Looks fine.","comments":[]}`
	second := &fakeLLM{review: clean, quotaOffer: 1, retryAfter: "45"}
	srv := httptest.NewServer(second.handler(t))
	t.Cleanup(srv.Close)
	e := newReviewEnv(t, clean, func(cfg *settings.Settings) {
		noApproval(cfg)
		cfg.Models = settings.Models{Strategy: settings.StrategyCollate, Configs: []settings.LLM{cfg.LLM, modelAt("second", srv.URL)}}
	})
	e.waits(newFakeClock())
	var mu sync.Mutex
	var budgets []*waitBudget
	wait := e.b.pauses.sleep
	e.b.pauses.sleep = func(ctx context.Context, d time.Duration) error {
		b, _ := ctx.Value(waitBudgetKey{}).(*waitBudget)
		mu.Lock()
		budgets = append(budgets, b)
		mu.Unlock()
		return wait(ctx, d)
	}
	e.lm.quotaOffer, e.lm.retryAfter = 1, "45"
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(budgets) != 2 || budgets[0] == nil || budgets[0] != budgets[1] || budgets[0].left() >= busyWait {
		t.Fatalf("budgets = %v, want both models to have drawn on one", budgets)
	}

	e.lm.mu.Lock()
	e.lm.quotaOffer = e.lm.toolOffers + 1
	e.lm.mu.Unlock()
	pr, _ := e.st.GetPR("acme/web", 7)
	if err := e.b.ReviewNow(pr.Repo, pr.Number, pr.AccountID); err != nil {
		t.Fatal(err)
	}
	drain(e.ctx, e.b)
	if len(budgets) != 3 || budgets[2] == nil || budgets[2] == budgets[0] {
		t.Errorf("budgets = %v, want a new one for the second review", budgets)
	}
}

// A refused request that the caller can ask in another way goes back to it at
// once, though there is a paused model to wait for: the one that refused works.
func TestRefusalWithAFallbackIsNotWaitedOn(t *testing.T) {
	e := newReviewEnv(t, "{}", noApproval)
	clk := newFakeClock()
	waited := e.waits(clk)
	url, requests := refusing(t, http.StatusBadRequest, nil)
	f := e.chatWith(t, e.cfg.LLM, modelAt("second", url))
	e.b.pauses.limit(accountKey(e.cfg.LLM), clk.now().Add(30*time.Second), pausedModel{})
	req := hello
	req.HasFallback = true
	if _, err := f.Chat(e.ctx, req); !llm.BadRequest(err) || isPause(err) {
		t.Errorf("err = %v, want the second model's refusal", err)
	}
	if requests() != 1 || len(*waited) != 0 || inUse(f) != 1 {
		t.Errorf("%d requests, waits %v, model %d in use; want one request, no wait, and the second model kept", requests(), *waited, inUse(f))
	}
}
