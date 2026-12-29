package bot

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// A model call can run away: a reasoning model spends its whole output cap
// thinking and gives no answer, or a call hangs until its timeout. Either
// wastes minutes and tokens before a failover moves on. Neither can be told
// from the prompt, but both show in flight: a call far beyond what the
// model's successful calls ever needed is almost certainly failing. So each
// model configuration learns, from its own successful calls, how many output
// tokens and how much time an answer takes, and a call is stopped well past
// that, so the next model takes over early.

const (
	// cutoffWindow is how far back the successful calls learned from go.
	cutoffWindowDays = 14
	cutoffWindow     = cutoffWindowDays * 24 * time.Hour
	// cutoffMinCalls is the fewest successful calls in the window that a
	// cut-off is learned from. Below 1000 calls the 99.9th percentile
	// (nearest rank) is the largest call; with fewer than this, that one
	// call says little about what is normal.
	cutoffMinCalls = 200
	// cutoffRefresh is how long learned cut-offs are kept before they are
	// read again, and cutoffRetry the wait after a read that failed.
	cutoffRefresh = time.Hour
	cutoffRetry   = 5 * time.Minute

	// The output cap is the 99.9th percentile of the model's completion
	// tokens times cutoffTokenFactor (3/2), but at least cutoffMinTokens,
	// rounded up to a multiple of cutoffTokenStep.
	cutoffTokenFactorNum = 3
	cutoffTokenFactorDen = 2
	cutoffMinTokens      = 16384
	cutoffTokenStep      = 1024
	// The time cap is the 99.9th percentile of the model's call durations
	// times cutoffTimeFactor, but at least cutoffMinTime.
	cutoffTimeFactor = 2
	cutoffMinTime    = 5 * time.Minute
)

// modelCutoff is what a model's successful calls say a call may need.
//
// Once calls are capped, an answer that would have needed more than the cap
// is stopped, as a failed call or an answer cut off at the cap, and later
// readings leave it out along with the runaway calls (see
// store.ModelCallStatsSince). The two can't be told apart. Leaving out
// the top of the successful answers can lower the 99.9th percentile, and
// so the next cap, which stops more answers, and so on down. So the cache
// never lowers or drops a model's learned cut-off while the bot runs (see
// cutoffCache.refresh), even when too few of its calls are left in the
// window to learn from. A restart learns afresh from the window, which
// lowers it by one step at most.
//
// The time cut-off is dropped, though, when more jobs may run at once: the
// calls it was learned from didn't share the model server with as many
// others (see cutoffCache.loadRaised).
type modelCutoff struct {
	outputTokens int
	duration     time.Duration // 0: too few calls to learn it from yet
}

// learnCutoff works out a model's cut-off from its successful calls. It
// reports false when there are too few to learn from.
func learnCutoff(st store.ModelCallStats) (modelCutoff, bool) {
	if st.Calls < cutoffMinCalls {
		return modelCutoff{}, false
	}
	tokens := (st.CompletionP999*cutoffTokenFactorNum + cutoffTokenFactorDen - 1) / cutoffTokenFactorDen
	tokens = max(tokens, cutoffMinTokens)
	tokens = (tokens + cutoffTokenStep - 1) / cutoffTokenStep * cutoffTokenStep
	d := time.Duration(st.DurationMSP999) * time.Millisecond * cutoffTimeFactor
	return modelCutoff{outputTokens: tokens, duration: max(d, cutoffMinTime)}, true
}

// cutoffKey names one model configuration of one set of models on one
// server, as the model_calls table does: a configuration pointed at another
// server learns afresh, as that server may be slower or set up otherwise.
func cutoffKey(u modelUse) string {
	return statsKey(u.set, u.cfg.ID, u.cfg.Provider, normBaseURL(u.cfg.BaseURL), u.cfg.Model)
}

func statsKey(set int64, config, provider, server, model string) string {
	return fmt.Sprintf("%d/%s/%s/%s/%s", set, config, provider, server, model)
}

// capsOutput reports whether a request's MaxTokens limits what u's model
// writes. A ChatGPT plan's requests carry no output cap (the preview takes
// none; see llm/responses.go), so only the learned time cut-off stops its
// calls.
func (u modelUse) capsOutput() bool { return u.cfg.Provider != settings.ProviderChatGPT }

// lowersOutput reports whether v's output cap applies to u: its model is
// capped at all, and v is below the configured cap.
func (u modelUse) lowersOutput(v modelCutoff) bool {
	return u.capsOutput() && v.outputTokens < u.cfg.MaxOutputTokens
}

// cutoffCache holds the learned cut-offs, read from the database lazily and
// at most once an hour. It is safe for concurrent use; a nil cache learns
// nothing.
type cutoffCache struct {
	load func(since int64) ([]store.ModelCallStats, error)
	warn func(err error) // says a read failed
	now  func() time.Time

	mu        sync.Mutex
	m         map[string]modelCutoff
	next      time.Time // when to read again
	loading   bool
	raised    int64             // durations are learned only from calls since then (Unix seconds)
	announced map[string]string // the log line last written for each model
}

func (c *cutoffCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// get returns u's cut-off, if one has been learned.
func (c *cutoffCache) get(u modelUse) (modelCutoff, bool) {
	if c == nil {
		return modelCutoff{}, false
	}
	c.refresh()
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[cutoffKey(u)]
	return v, ok
}

// loadRaised says that more jobs may run at once since at (Unix seconds) than
// before. A model server that queues requests answers more slowly under a
// higher load, so the time cut-offs learned before then could stop calls that
// would have succeeded. They're dropped, and learned afresh from the calls
// made since; until there are enough of those, the configured timeout applies.
// The output caps stay: what an answer needs doesn't depend on the load.
func (c *cutoffCache) loadRaised(at int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if at <= c.raised {
		return
	}
	c.raised = at
	for k, v := range c.m {
		v.duration = 0
		c.m[k] = v
	}
}

// refresh reads the cut-offs again if they're due. The read happens with no
// lock held, so calls in the meantime go on with what was known; only one
// read runs at a time. A failed read keeps what was known and is tried again
// soon.
func (c *cutoffCache) refresh() {
	now := c.clock()
	c.mu.Lock()
	if c.loading || c.load == nil || now.Before(c.next) {
		c.mu.Unlock()
		return
	}
	c.loading = true
	raised := c.raised
	c.mu.Unlock()

	since := now.Add(-cutoffWindow).Unix()
	stats, err := c.load(since)
	// The durations come from a reading of their own if the load was raised
	// within the window.
	var durations map[string]time.Duration
	if err == nil && raised > since {
		var recent []store.ModelCallStats
		recent, err = c.load(raised)
		durations = make(map[string]time.Duration, len(recent))
		for _, st := range recent {
			if v, ok := learnCutoff(st); ok {
				durations[statsKey(st.ModelSet, st.ConfigID, st.Provider, st.Server, st.Model)] = v.duration
			}
		}
	}

	c.mu.Lock()
	c.loading = false
	if c.raised != raised {
		c.mu.Unlock() // raised meanwhile: these durations are out of date, so the next call reads again
		return
	}
	if err != nil {
		c.next = now.Add(cutoffRetry)
		c.mu.Unlock()
		if c.warn != nil {
			c.warn(err)
		}
		return
	}
	c.next = now.Add(cutoffRefresh)
	// Start from what is known, so a model with too few calls left in the
	// window keeps its cut-off, and only raise: the answers a cap stopped
	// are missing from what it is learned from (see modelCutoff).
	m := make(map[string]modelCutoff, len(c.m)+len(stats))
	for k, v := range c.m {
		m[k] = v
	}
	for _, st := range stats {
		if v, ok := learnCutoff(st); ok {
			k := statsKey(st.ModelSet, st.ConfigID, st.Provider, st.Server, st.Model)
			if durations != nil {
				v.duration = durations[k] // 0 if there are too few since
			}
			if old, ok := m[k]; ok {
				v.outputTokens = max(v.outputTokens, old.outputTokens)
				v.duration = max(v.duration, old.duration)
			}
			m[k] = v
		}
	}
	c.m = m
	c.mu.Unlock()
}

// announce reports whether msg, the log line for the limits that apply to u,
// differs from the one last written for u, and remembers it: the log says
// so once, not on every call. The line holds the configured limits too, so
// a setting changed so that another learned limit applies is logged.
func (c *cutoffCache) announce(u modelUse, msg string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	k := cutoffKey(u)
	if old, ok := c.announced[k]; ok && old == msg {
		return false
	}
	if c.announced == nil {
		c.announced = map[string]string{}
	}
	c.announced[k] = msg
	return true
}

// unannounce forgets the line last logged for u, when none of its learned
// limits apply (a configured limit is lower): if they apply again, even
// unchanged, that is logged.
func (c *cutoffCache) unannounce(u modelUse) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.announced, cutoffKey(u))
}

// learned returns u's cut-off, or false if it has none (or u doesn't use
// learned cut-offs: only models a job runs do, never a model under test).
func (u modelUse) learned() (modelCutoff, bool) {
	if u.cutoffs == nil {
		return modelCutoff{}, false
	}
	return u.cutoffs.get(u)
}

// cutoffTimeout is the time a call to u may take: the learned cut-off if it
// is lower than the configuration's timeout, else zero (also if none has been
// learned yet).
func (u modelUse) cutoffTimeout(v modelCutoff) time.Duration {
	if u.cfg.TimeoutSeconds > 0 && v.duration >= time.Duration(u.cfg.TimeoutSeconds)*time.Second {
		return 0
	}
	return v.duration
}

// describeCutoff is the activity log line for a model whose cut-off applies.
// It names only the limits that apply: those below the configured ones (and
// no output limit for a model whose requests aren't capped).
func describeCutoff(u modelUse, v modelCutoff) string {
	var limits []string
	if u.lowersOutput(v) {
		limits = append(limits, fmt.Sprintf("%d output tokens (set: %d)", v.outputTokens, u.cfg.MaxOutputTokens))
	}
	if d := u.cutoffTimeout(v); d > 0 {
		limits = append(limits, fmt.Sprintf("%s (set: %ds)", showDuration(d), u.cfg.TimeoutSeconds))
	}
	return fmt.Sprintf("model %s: calls are now stopped after %s, worked out from what its successful answers over the last %d days needed; a stopped call counts as failed",
		u.cfg.Label(), strings.Join(limits, " or "), cutoffWindowDays)
}

// cutoffError is a call stopped because it ran past the model's learned
// time cut-off. The job isn't over, so a failover moves on to the next model;
// with no failover the call fails. The message says neither: the failover
// logs its switch, and a job with one model fails.
type cutoffError struct {
	label string
	after time.Duration
	cause error
}

func (e *cutoffError) Error() string {
	return fmt.Sprintf("%s was stopped after %s, its time limit learned from how long its successful answers over the last %d days took", e.label, showDuration(e.after), cutoffWindowDays)
}

func (e *cutoffError) Unwrap() error { return e.cause }

// outputCutoffError replaces the "raise Max output tokens" advice of a model
// that spent a learned output cap on reasoning: raising the setting would
// change nothing.
type outputCutoffError struct {
	cause error
	limit int
}

func (e *outputCutoffError) Error() string {
	return fmt.Sprintf("the model used all its output tokens on reasoning and gave no answer: it was stopped at %d output tokens, its output limit learned from what its successful answers over the last %d days used, so raising 'Max output tokens' won't help", e.limit, cutoffWindowDays)
}

func (e *outputCutoffError) Unwrap() error { return e.cause }

// showDuration rounds d to the second, or to the millisecond if it is
// shorter than a second.
func showDuration(d time.Duration) time.Duration {
	if d < time.Second {
		return d.Round(time.Millisecond)
	}
	return d.Round(time.Second)
}
