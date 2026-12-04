package bot

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/llm"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
	"github.com/OMG-Software/omg-review-bot/internal/textutil"
)

// A provider answers HTTP 429 when an account's usage limit or rate limit is
// reached. Every model on that account then fails the same way until the
// limit lifts, so the bot stops sending requests on the account: it pauses
// it. A review that can't run meanwhile waits, without counting as a failed
// attempt, and runs once the pause ends.

const (
	// pauseFirst is the pause after a quota error that says when the limit
	// lifts, when it doesn't: it doubles with each such error in a row, up to
	// pauseMax. A success starts it over.
	pauseFirst = 15 * time.Minute
	pauseMax   = 2 * time.Hour
	// pauseLongest caps a pause the provider asks for. After it the account is
	// tried again, which costs one request.
	pauseLongest = 24 * time.Hour
)

// accountKey names a provider account without holding its credential: the
// provider, the server's address and a digest of the key (or, for a ChatGPT
// plan, of the sign-in). Models that share all three share a limit.
func accountKey(cfg settings.LLM) string {
	cred := cfg.APIKey
	if cfg.Provider == settings.ProviderChatGPT {
		cred = "signin:" + cfg.Account
	}
	sum := sha256.Sum256([]byte(cred))
	return strings.ToLower(cfg.Provider) + "|" + strings.ToLower(strings.TrimRight(cfg.BaseURL, "/")) + "|" + hex.EncodeToString(sum[:8])
}

// pauseSet holds the paused accounts. It is safe for concurrent use.
type pauseSet struct {
	now func() time.Time // the clock (tests replace it)

	mu sync.Mutex
	m  map[string]*pause
}

// pause is one account's state. The streak outlives the pause, so the next
// quota error after it lifts waits longer; a success clears it.
type pause struct {
	until  time.Time // zero: not paused
	streak int
}

func newPauseSet() *pauseSet { return &pauseSet{now: time.Now, m: map[string]*pause{}} }

// until reports whether key is paused, and until when. resumed is true once
// when it finds a pause that has ended.
func (p *pauseSet) until(key string) (until time.Time, paused, resumed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.m[key]
	if s == nil || s.until.IsZero() {
		return time.Time{}, false, false
	}
	if p.now().Before(s.until) {
		return s.until, true, false
	}
	s.until = time.Time{}
	return time.Time{}, false, true
}

// limit records a quota error on key and returns the pause. reset is when the
// provider says the limit lifts (zero if it doesn't). fresh is false when
// the account was paused already (several calls in flight fail together), in
// which case the pause stands and the streak doesn't grow.
func (p *pauseSet) limit(key string, reset time.Time) (until time.Time, fresh bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	s := p.m[key]
	if s == nil {
		s = &pause{}
		p.m[key] = s
	}
	if now.Before(s.until) {
		return s.until, false
	}
	s.streak++
	wait := pauseFirst
	for i := 1; i < s.streak && wait < pauseMax; i++ {
		wait *= 2
	}
	wait = min(wait, pauseMax)
	if reset.After(now) {
		wait = min(reset.Sub(now), pauseLongest)
	}
	s.until = now.Add(wait)
	return s.until, true
}

// ok records that a request on key worked, which ends its streak.
func (p *pauseSet) ok(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.m[key]; s != nil && s.until.IsZero() {
		delete(p.m, key)
	}
}

// expired returns the keys whose pause has ended since they were last looked at.
func (p *pauseSet) expired() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for k, s := range p.m {
		if !s.until.IsZero() && !p.now().Before(s.until) {
			s.until = time.Time{}
			out = append(out, k)
		}
	}
	return out
}

// pauseError is a model call that failed, or wasn't made, because its
// account is paused for its usage limit.
type pauseError struct {
	until   time.Time
	label   string
	blocked bool  // no request was sent: the account was paused already
	cause   error // the provider's answer, if this call got one
}

func (e *pauseError) Error() string {
	msg := fmt.Sprintf("%s: usage limit reached; account paused until %s", e.label, e.until.UTC().Format("2006-01-02 15:04 UTC"))
	if e.cause != nil {
		msg += ": " + e.cause.Error()
	}
	return msg
}

func (e *pauseError) Unwrap() error { return e.cause }

func (e *pauseError) Is(target error) bool { return target == llm.ErrRateLimited }

// pauseUntil reports whether err is nothing but paused accounts (a failover
// across models that were all paused or hit their limit), and when the first
// of them resumes. An error that also holds another failure isn't a pause:
// it counts as a failed attempt.
func pauseUntil(err error) (time.Time, bool) {
	switch e := err.(type) {
	case nil:
		return time.Time{}, false
	case *pauseError:
		return e.until, true
	case interface{ Unwrap() []error }:
		var first time.Time
		for _, c := range e.Unwrap() {
			u, ok := pauseUntil(c)
			if !ok {
				return time.Time{}, false
			}
			if first.IsZero() || u.Before(first) {
				first = u
			}
		}
		return first, !first.IsZero()
	}
	if u := errors.Unwrap(err); u != nil {
		return pauseUntil(u)
	}
	return time.Time{}, false
}

func isPause(err error) bool {
	_, ok := pauseUntil(err)
	return ok
}

// accountPausedUntil reports whether cfg's account is paused. It logs the end
// of a pause the first time it finds one.
func (b *Bot) accountPausedUntil(cfg settings.LLM, set int64) (time.Time, bool) {
	until, paused, resumed := b.pauses.until(accountKey(cfg))
	if resumed {
		b.logResumed(cfg, set)
	}
	return until, paused
}

func (b *Bot) logResumed(cfg settings.LLM, set int64) {
	msg := fmt.Sprintf("model %s (%s) resumed: its account's usage limit pause has ended", cfg.Label(), cfg.Provider)
	b.store.LogAs(set, "info", "", 0, msg)
	b.log.Info(msg)
}

// expirePauses logs the pauses that have ended, though nothing asked about them.
func (b *Bot) expirePauses(st settings.Settings) {
	ended := b.pauses.expired()
	if len(ended) == 0 {
		return
	}
	for _, c := range st.Models.Configs {
		for _, k := range ended {
			if accountKey(c) == k {
				b.logResumed(c, 0)
				return // one line per account is enough; models on it share it
			}
		}
	}
}

// noteResult is what a model call's outcome means for its account: a success
// ends the backoff, a quota error pauses the account and becomes a pauseError.
func (b *Bot) noteResult(u modelUse, err error) error {
	key := accountKey(u.cfg)
	if err == nil {
		b.pauses.ok(key)
		return nil
	}
	reset, msg, limited := llm.RateLimit(err)
	if !limited {
		return err
	}
	until, fresh := b.pauses.limit(key, reset)
	if fresh {
		line := fmt.Sprintf("model %s (%s) hit its usage limit; its account is paused until %s, with no requests sent on it meanwhile: %s",
			u.cfg.Label(), u.cfg.Provider, until.UTC().Format("2006-01-02 15:04 UTC"), textutil.Truncate(msg, 200))
		b.store.LogAs(u.set, "warn", "", 0, line)
		b.log.Warn(line)
	}
	return &pauseError{until: until, label: u.cfg.Label(), cause: err}
}

// modelsPaused reports whether every model st's jobs would use is on a paused
// account, and when the first of them resumes.
func (b *Bot) modelsPaused(st settings.Settings) (time.Time, bool) {
	cfgs := st.Models.InUse()
	var first time.Time
	for _, c := range cfgs {
		until, paused := b.accountPausedUntil(c, st.OwnModels)
		if !paused {
			return time.Time{}, false
		}
		if first.IsZero() || until.Before(first) {
			first = until
		}
	}
	return first, len(cfgs) > 0
}

// Pause is one paused model account, for the models page.
type Pause struct {
	Model string
	Until time.Time
}

// PausedModels lists the models of set (0: the instance's) that are on a
// paused account.
func (b *Bot) PausedModels(set int64, cfgs []settings.LLM) []Pause {
	var out []Pause
	for _, c := range cfgs {
		if until, ok := b.accountPausedUntil(c, set); ok {
			out = append(out, Pause{Model: c.Label(), Until: until})
		}
	}
	return out
}

// pausedLine says why a review waits, for its PR's last error.
func pausedLine(until time.Time) string {
	return "Waiting for the model's usage limit to lift (until " + until.UTC().Format("2006-01-02 15:04 UTC") + "); this isn't counted as a failed attempt."
}

// deferForPause puts pr back to wait for until, without counting an attempt.
func (b *Bot) deferForPause(pr *store.PR, force bool, until time.Time) {
	pr.Status = "pending"
	pr.ForceRetry = force && pr.Open
	pr.NotBefore = until.Unix() + 1
	pr.LastError = pausedLine(until)
}

// reviewPaused is for the start of a job: whether every model it would use is paused.
func (b *Bot) reviewPaused(st settings.Settings, accountID int64) (time.Time, bool) {
	mst, err := b.modelSettings(st, accountID)
	if err != nil {
		return time.Time{}, false // reviewPR reports it
	}
	return b.modelsPaused(mst)
}
