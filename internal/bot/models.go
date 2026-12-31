package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/llm"
	"github.com/OMG-Software/omg-review-bot/internal/secret"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// An organization can bring its own models (and API keys). Once it has one,
// its jobs use only its own, never the instance's, and the daily review
// limit no longer applies to it: the limit shares out the instance's models.
// Removing the last one puts it back on the instance's models and the limit.
//
// Its configurations are stored sealed (see package secret) and its servers
// are reached only over https at public addresses (llm.Config.PublicOnly).

// secretBox returns the box that seals organizations' own models, loading
// (or creating) its key on first use. A failure isn't kept: the next call
// tries again, so a passing problem doesn't last until a restart.
func (b *Bot) secretBox() (*secret.Box, error) {
	b.boxMu.Lock()
	defer b.boxMu.Unlock()
	if b.box == nil {
		box, err := secret.Load(b.dataDir)
		if err != nil {
			return nil, err
		}
		b.box = box
	}
	return b.box, nil
}

// modelsContext binds an organization's sealed models to it.
func modelsContext(accountID int64) string { return "org-models:" + strconv.FormatInt(accountID, 10) }

// OrgModels returns the organization's own models (an empty set when it uses
// the instance's).
func (b *Bot) OrgModels(accountID int64) (settings.Models, error) {
	sealed, err := b.store.OrgModels(accountID)
	if err != nil {
		// Said as what it is: the organization may have no models of its own.
		return settings.Models{}, fmt.Errorf("couldn't read the database: %w", err)
	}
	if sealed == "" {
		return settings.Models{}, nil
	}
	box, err := b.secretBox()
	if err == nil {
		var raw []byte
		if raw, err = box.Open(sealed, modelsContext(accountID)); err == nil {
			var m settings.Models
			if m, err = settings.ParseModels(raw); err == nil {
				return m, nil
			}
		}
	}
	return settings.Models{}, fmt.Errorf("the organization's own models can't be read: %w", err)
}

// SetOrgModels stores the organization's own models. With none left, it
// goes back to the instance's models and its daily review limit.
func (b *Bot) SetOrgModels(accountID int64, m settings.Models) error {
	m.Normalize()
	sealed := ""
	if len(m.Configs) > 0 {
		for _, c := range m.Configs {
			if err := settings.CheckOwn(c); err != nil {
				return fmt.Errorf("%s: %w", c.Label(), err)
			}
		}
		raw, err := json.Marshal(m)
		if err != nil {
			return err
		}
		box, err := b.secretBox()
		if err != nil {
			return err
		}
		if sealed, err = box.Seal(raw, modelsContext(accountID)); err != nil {
			return err
		}
	}
	if err := b.store.SetOrgModels(accountID, sealed); err != nil {
		return err
	}
	b.Wake() // PRs the daily limit held may go ahead now
	return nil
}

// modelSettings returns st with the models accountID's jobs use: its own if
// it has any, else the instance's. st.LLM becomes the in-use model with the
// least room for input, so prompts sized by it fit whichever model runs them.
// An organization's models that can't be read are an error: the instance's
// aren't used in their place.
func (b *Bot) modelSettings(st settings.Settings, accountID int64) (settings.Settings, error) {
	if accountID != 0 {
		own, err := b.OrgModels(accountID)
		if err != nil {
			return st, fmt.Errorf("couldn't load the organization's models: %w", err)
		}
		if len(own.Configs) > 0 {
			st = st.WithOwnModels(accountID, own)
		}
	}
	if issues := st.Models.Issues(); len(issues) > 0 {
		return st, fmt.Errorf("the models aren't set up: %s", strings.Join(issues, "; "))
	}
	inUse := st.Models.InUse()
	st.LLM = settings.Tightest(inUse)
	// A review offers tools only if every model it may fail over to can
	// have them.
	for _, c := range inUse {
		st.LLM.NoTools = st.LLM.NoTools || c.NoTools
	}
	return st, nil
}

// modelsUnset reports whether accountID's jobs would use the instance's
// models while those aren't set up. They then aren't started (they'd only
// fail) until the instance's are, or the organization adds its own.
func (b *Bot) modelsUnset(st settings.Settings, accountID int64) bool {
	if len(st.Models.Configs) == 0 {
		st.Normalize() // settings not read through Load: their model is in st.LLM
	}
	if len(st.Models.Issues()) == 0 {
		return false
	}
	own, err := b.store.OrgHasOwnModels(accountID)
	return err == nil && !own
}

// modelUse is one model configuration and its client.
type modelUse struct {
	cfg settings.LLM
	lc  llm.Client
	set int64 // whose model: 0 = the instance's, else the organization's own (settings.OwnModels)
	// meter, if set, records each call (see Bot.meterCall).
	meter func(ctx context.Context, u modelUse, resp *llm.Response, err error, took time.Duration)
	// clamps remembers the output caps servers have refused, and warn says
	// so once (see tuned.Chat). Both may be nil.
	clamps *outputClamps
	warn   func(label string, configured, limit int)
	// bot, if set, holds the account's usage-limit pause (see pause.go).
	bot *Bot
	// cutoffs, if set, holds the cut-offs learned from the model's successful
	// calls, and cutoffNote says so when they first apply or change (see
	// cutoff.go). Only the models a job runs have them: a bare modelUse, as
	// Test model builds, is held to the configured limits alone.
	cutoffs    *cutoffCache
	cutoffNote func(msg string)
}

// outputClamps are the output token limits that model servers have refused as
// above the model's maximum, kept for the life of the process so later
// requests don't repeat the refusal. The saved settings aren't changed.
type outputClamps struct {
	mu sync.Mutex
	m  map[string]int
}

// clampKey names one model configuration of one set of models, on the server
// that stated the maximum: a configuration pointed at another server starts
// without it.
func clampKey(u modelUse) string {
	return fmt.Sprintf("%d/%s/%s/%s/%s", u.set, strings.ToLower(u.cfg.Provider), normBaseURL(u.cfg.BaseURL), u.cfg.ID, u.cfg.Model)
}

func (c *outputClamps) get(u modelUse) (int, bool) {
	if c == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	n, ok := c.m[clampKey(u)]
	return n, ok
}

// set remembers limit for u, and reports whether it lowered what was known.
func (c *outputClamps) set(u modelUse, limit int) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]int{}
	}
	k := clampKey(u)
	if old, ok := c.m[k]; ok && old <= limit {
		return false
	}
	c.m[k] = limit
	return true
}

// modelClient is an llm.Client that can say which model answered.
type modelClient interface {
	llm.Client
	Label() string
}

// ownPublicOnly: organizations' own models are reached only at public https
// addresses. Tests turn it off to serve them from httptest.
var ownPublicOnly = true

// newClient returns the client for one configuration of set (0: the
// instance's models, else the organization's own). Organizations' own
// models are reached only at public https addresses. A ChatGPT plan model
// uses its sign-in, which only opens for the set it was made for.
func (b *Bot) newClient(cfg settings.LLM, set int64) (llm.Client, error) {
	lc := llm.Config{
		Provider:      cfg.Provider,
		BaseURL:       cfg.BaseURL,
		APIKey:        cfg.APIKey,
		Model:         cfg.Model,
		ContextTokens: cfg.ContextTokens,
		Structured:    cfg.StructuredOutput,
		Timeout:       time.Duration(cfg.TimeoutSeconds) * time.Second,
		PublicOnly:    set != 0 && ownPublicOnly,
	}
	if cfg.Provider == settings.ProviderChatGPT && cfg.SignedIn() {
		lc.Tokens = chatgptTokens{b: b, id: cfg.Account, set: set}
	}
	return llm.New(lc)
}

// tuned calls one model with its own temperature and output cap: callers
// size prompts by st.LLM, which may be another model. A request with no
// MaxTokens gets the model's own cap; one with more is lowered to it.
//
// A server may refuse that cap as above the model's maximum and say what the
// maximum is. The request is then asked again once with it, and the maximum is
// kept for later requests. That isn't a model failure, so it doesn't fail over.
type tuned struct{ modelUse }

func (t tuned) Chat(ctx context.Context, req llm.Request) (*llm.Response, error) {
	req.Temperature = t.cfg.Temperature
	if req.MaxTokens <= 0 || req.MaxTokens > t.cfg.MaxOutputTokens {
		req.MaxTokens = t.cfg.MaxOutputTokens
	}
	if n, ok := t.clamps.get(t.modelUse); ok && n < req.MaxTokens {
		req.MaxTokens = n
	}
	// The learned cap comes last: it only ever lowers what the settings and
	// the server allow.
	learnedCap := false
	if v, ok := t.cutoff(); ok && t.capsOutput() && v.outputTokens < req.MaxTokens {
		req.MaxTokens, learnedCap = v.outputTokens, true
	}
	resp, err := t.call(ctx, req)
	if limit, ok := llm.OutputLimit(err); ok && limit < req.MaxTokens && ctx.Err() == nil {
		if t.clamps.set(t.modelUse, limit) && t.warn != nil {
			t.warn(t.cfg.Label(), t.cfg.MaxOutputTokens, limit)
		}
		req.MaxTokens, learnedCap = limit, false
		resp, err = t.call(ctx, req)
	}
	if learnedCap && errors.Is(err, llm.ErrReasoningExhausted) {
		// Raising 'Max output tokens' wouldn't help: the learned cap is what
		// stopped the call.
		err = &outputCutoffError{cause: err, limit: req.MaxTokens}
	}
	return resp, err
}

// cutoff returns the learned cut-off for the model, if it has one. It says so
// in the log when it first applies or changes, if it lowers a configured limit.
func (t tuned) cutoff() (modelCutoff, bool) {
	v, ok := t.learned()
	if !ok {
		return v, false
	}
	switch lowers := t.lowersOutput(v) || t.cutoffTimeout(v) > 0; {
	case !lowers:
		t.cutoffs.unannounce(t.modelUse)
	case t.cutoffNote != nil:
		if msg := describeCutoff(t.modelUse, v); t.cutoffs.announce(t.modelUse, msg) {
			t.cutoffNote(msg)
		}
	}
	return v, true
}

// call is one request to the model, metered.
func (t tuned) call(ctx context.Context, req llm.Request) (*llm.Response, error) {
	if t.bot != nil {
		// No request goes out on a paused account.
		if until, paused := t.bot.accountPausedUntil(t.cfg, t.set); paused {
			return nil, &pauseError{until: until, label: t.cfg.Label(), blocked: true}
		}
	}
	callCtx := ctx
	var stopAfter time.Duration
	if v, ok := t.cutoff(); ok {
		if stopAfter = t.cutoffTimeout(v); stopAfter > 0 {
			var cancel context.CancelFunc
			callCtx, cancel = context.WithTimeout(ctx, stopAfter)
			defer cancel()
		}
	}
	start := time.Now()
	resp, err := t.lc.Chat(callCtx, req)
	if err != nil && stopAfter > 0 && ctx.Err() == nil && callCtx.Err() != nil {
		// Only this call's own deadline ran out: the job goes on, so the
		// failover moves to the next model. It is recorded as a failed call.
		err = &cutoffError{label: t.cfg.Label(), after: stopAfter, cause: err}
	}
	if t.meter != nil {
		t.meter(ctx, t.modelUse, resp, err, time.Since(start))
	}
	if t.bot != nil {
		err = t.bot.noteResult(t.modelUse, t.bot.generalError(ctx, t.modelUse, err))
	}
	return resp, err
}

// instanceError is a failure of one of the instance's models. An error of a
// model call ends up on the pull request's page and in the organization's
// activity, whose readers may know nothing of the instance's servers, so its
// text is a general reason. The administrators' activity has the whole of it.
type instanceError struct {
	reason string
	cause  error
}

func (e *instanceError) Error() string { return "the instance's model failed: " + e.reason }

func (e *instanceError) Unwrap() error { return e.cause }

// generalError returns err, a failure of a call to u, as everyone may see it,
// and logs it in full for the administrators if that isn't the same. Errors
// of an organization's own models are its own to read, and stay as they are.
func (b *Bot) generalError(ctx context.Context, u modelUse, err error) error {
	if err == nil || u.set != 0 {
		return err
	}
	reason := llm.PublicReason(err)
	var ce *cutoffError
	if errors.As(err, &ce) {
		reason = ce.Error() // the bot's own words
	}
	// A usage limit has its own line (noteResult), and a job that was stopped
	// isn't the model's fault.
	if _, _, limited := llm.RateLimit(err); !limited && ctx.Err() == nil {
		what := ""
		if t, ok := ctx.Value(callTagKey{}).(callTag); ok && t.reviewID != 0 {
			what = fmt.Sprintf(" in review %d", t.reviewID)
		}
		b.logAs(0, "warn", "", 0, "the instance's model %s failed%s: %v", u.cfg.Label(), what, err)
	}
	return &instanceError{reason: reason, cause: err}
}

func (t tuned) Models(ctx context.Context) ([]string, error) { return t.lc.Models(ctx) }
func (t tuned) Label() string                                { return t.cfg.Label() }

// failover tries its models in order. Once one fails, the next takes over
// for the rest of the job: the failed one isn't tried again. One whose account
// was only paused is, when no other model is left and the pause is short (see
// busyPause): the call waits for it. A job's only model is a failover of one,
// so that it waits too.
type failover struct {
	uses     []tuned
	onSwitch func(from, to string, err error)

	mu   sync.Mutex
	cur  int
	used []string // labels of the models that answered, in order
	// failed is the last error of each model whose last request failed, and
	// paused the models among them for which that was a pause.
	paused []int
	failed map[int]error

	own waitBudget // used outside a job, whose context has the job's
}

// chatCall is the state of one Chat across its rounds of asking the models.
type chatCall struct {
	resumed time.Time    // when its last wait ended
	asked   map[int]bool // the models it has sent the request to
	// rest is set for a last round, of the models passed over so far.
	rest bool
}

func (f *failover) Chat(ctx context.Context, req llm.Request) (*llm.Response, error) {
	c := &chatCall{asked: map[int]bool{}}
	for {
		resp, passedOver, err := f.try(ctx, req, c)
		if err == nil || ctx.Err() != nil || errors.Is(err, llm.ErrToolsUnsupported) || req.HasFallback && llm.BadRequest(err) {
			return resp, err
		}
		switch {
		case f.waitForOne(ctx, c):
			c.rest = false
		case passedOver && ctx.Err() == nil:
			// Nothing to wait for after all: a model that failed earlier in
			// the job may work again by now.
			c.rest = true
		default:
			return nil, err
		}
	}
}

// waitForOne waits for the first of the paused models to resume, if that is
// soon, and makes it the one in use. It's called when every model from the one
// in use on has failed.
func (f *failover) waitForOne(ctx context.Context, c *chatCall) bool {
	f.mu.Lock()
	paused := slices.Clone(f.paused)
	f.mu.Unlock()
	if len(paused) == 0 {
		return false
	}
	next, until := -1, time.Time{}
	for _, i := range paused {
		// Zero if the pause has ended since.
		at, _ := f.uses[i].bot.accountPausedUntil(f.uses[i].cfg, f.uses[i].set)
		if next < 0 || at.Before(until) {
			next, until = i, at
		}
	}
	bot := f.uses[next].bot
	budget, ok := ctx.Value(waitBudgetKey{}).(*waitBudget)
	if !ok {
		budget = &f.own
	}
	now := bot.pauses.now()
	if !c.resumed.IsZero() {
		budget.spend(c.resumed, now) // waited, then refused again: that took time too
	}
	d, ok := bot.pauses.shortWait(ctx, until, budget.left())
	if !ok {
		return false
	}
	budget.spend(now, now.Add(d))
	bot.noteDoing(ctx, "waiting for the model's server, which is busy")
	if bot.pauses.sleep(ctx, d) != nil {
		return false
	}
	c.resumed = bot.pauses.now()
	bot.noteDoing(ctx, "thinking")
	f.mu.Lock()
	f.cur = next
	f.mu.Unlock()
	return true
}

// note keeps how model i's last request went: err is nil if it answered.
func (f *failover) note(i int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused = slices.DeleteFunc(f.paused, func(j int) bool { return j == i })
	delete(f.failed, i)
	if err == nil {
		return
	}
	if f.failed == nil {
		f.failed = map[int]error{}
	}
	f.failed[i] = err
	if isPause(err) {
		f.paused = append(f.paused, i)
	}
}

func (f *failover) lastError(i int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed[i]
}

// failedBefore is the error of model i if it is passed over: it failed for good
// earlier in the job, and there is a paused model to wait for instead.
func (f *failover) failedBefore(i int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.paused) == 0 || slices.Contains(f.paused, i) {
		return nil
	}
	return f.failed[i]
}

// try asks each model in turn, from the one in use, until one answers. It
// passes over those that failed before (see failedBefore), and says whether
// that left out any that this call hasn't asked. In c's last round it asks only
// those.
func (f *failover) try(ctx context.Context, req llm.Request, c *chatCall) (resp *llm.Response, passedOver bool, err error) {
	f.mu.Lock()
	start := f.cur
	f.mu.Unlock()
	skip := func(i int) bool {
		if c.rest {
			return c.asked[i]
		}
		return i > start && f.failedBefore(i) != nil
	}
	var errs []error
	for i := start; i < len(f.uses); i++ {
		if skip(i) {
			passedOver = passedOver || !c.asked[i]
			errs = append(errs, fmt.Errorf("%s: %w", f.uses[i].Label(), f.lastError(i)))
			continue
		}
		c.asked[i] = true
		resp, err := f.uses[i].Chat(ctx, req)
		if err == nil {
			f.note(i, nil)
			f.mu.Lock()
			f.cur = i
			if n := len(f.used); n == 0 || f.used[n-1] != f.uses[i].Label() {
				f.used = append(f.used, f.uses[i].Label())
			}
			f.mu.Unlock()
			return resp, false, nil
		}
		if ctx.Err() != nil {
			return nil, false, err // the job is over, not the model
		}
		if errors.Is(err, llm.ErrToolsUnsupported) || req.HasFallback && llm.BadRequest(err) {
			// The model works, just not with tools or with this request: the
			// caller asks again in another way, and that goes to this model,
			// not the ones that failed.
			f.note(i, nil)
			f.mu.Lock()
			f.cur = i
			f.mu.Unlock()
			return nil, false, err
		}
		f.note(i, err)
		errs = append(errs, fmt.Errorf("%s: %w", f.uses[i].Label(), err))
		// A model skipped because its account is paused is no news: the
		// pause was logged when it began.
		var pe *pauseError
		skipped := errors.As(err, &pe) && pe.blocked
		next := i + 1
		for next < len(f.uses) && skip(next) {
			next++
		}
		if next < len(f.uses) && f.onSwitch != nil && !skipped {
			f.onSwitch(f.uses[i].Label(), f.uses[next].Label(), err)
		}
	}
	if len(errs) == 1 {
		return nil, passedOver, errors.Unwrap(errs[0])
	}
	return nil, passedOver, errors.Join(errs...)
}

func (f *failover) Models(ctx context.Context) ([]string, error) {
	var errs []error
	for _, u := range f.uses {
		ms, err := u.Models(ctx)
		if err == nil {
			return ms, nil
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

// Label names the models that answered ("a → b" after a failover), or the
// first one before any has.
func (f *failover) Label() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.used) == 0 {
		return f.uses[f.cur].Label()
	}
	return strings.Join(f.used, " → ")
}

// inUse returns the index of the model lc is using: the failover's current
// one, or 0 for a client of one model.
func inUse(lc llm.Client) int {
	f, ok := lc.(*failover)
	if !ok {
		return 0
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cur
}

// skip gives up on the model in use after its answers couldn't be used
// (they weren't the JSON asked for, say), and reports whether the next one
// takes over.
func (f *failover) skip(err error) bool {
	f.mu.Lock()
	i := f.cur
	if i+1 >= len(f.uses) {
		f.mu.Unlock()
		return false
	}
	f.cur = i + 1
	f.mu.Unlock()
	f.note(i, err)
	if f.onSwitch != nil {
		f.onSwitch(f.uses[i].Label(), f.uses[i+1].Label(), err)
	}
	return true
}

// modelUses builds the clients for st's models in use, in order. One that
// can't be built (a malformed address, say) is left out, and named in
// skipped, so the others still serve: it's an error only if none can be.
func (b *Bot) modelUses(st settings.Settings) (uses []tuned, skipped, err error) {
	cfgs := st.Models.InUse()
	if len(cfgs) == 0 {
		return nil, nil, errors.New("no model is configured")
	}
	var errs []error
	for _, c := range cfgs {
		lc, err := b.newClient(c, st.OwnModels)
		if err != nil {
			if st.OwnModels == 0 { // its text may name the server
				b.logAs(0, "warn", "", 0, "the instance's model %s can't be used: %v", c.Label(), err)
				err = &instanceError{reason: "it can't be used as it's set up", cause: err}
			}
			errs = append(errs, fmt.Errorf("%s: %w", c.Label(), err))
			continue
		}
		uses = append(uses, tuned{modelUse{cfg: c, lc: lc, set: st.OwnModels}})
	}
	if len(uses) == 0 {
		return nil, nil, errors.Join(errs...)
	}
	return uses, errors.Join(errs...), nil
}

// usableModels is modelUses, logging the models left out. Models on a paused
// account come after the others when keepPaused is set (a failover, which
// reaches them only once the others fail, by when their pause may be over:
// each call checks), and are left out otherwise.
func (b *Bot) usableModels(st settings.Settings, pr *store.PR, keepPaused bool) ([]tuned, error) {
	uses, skipped, err := b.modelUses(st)
	for i := range uses {
		uses[i].meter = b.meterCall
		uses[i].clamps = &b.outClamps
		uses[i].warn = func(label string, configured, limit int) {
			const format = "model %s: its Max output tokens (%d) is above the model's maximum (%d). Requests now use %d; lower the setting on the Models page"
			if pr != nil {
				b.logf("warn", pr.Repo, pr.Number, format, label, configured, limit, limit)
			} else {
				b.log.Warn("model's max output tokens is above its maximum", "model", label, "configured", configured, "maximum", limit)
			}
		}
		uses[i].bot = b
		uses[i].cutoffs = b.cutoffs
		uses[i].cutoffNote = func(msg string) {
			if pr != nil {
				b.logf("warn", pr.Repo, pr.Number, "%s", msg)
			} else {
				b.log.Warn(msg)
			}
		}
	}
	if len(uses) > 0 { // err is set only when none could be made; skipped holds the ones that couldn't
		// Models on a paused account aren't used while others can be.
		live, held := uses[:0:0], uses[:0:0]
		var until time.Time
		for _, u := range uses {
			at, paused := b.accountPausedUntil(u.cfg, u.set)
			if !paused {
				live = append(live, u)
				continue
			}
			held = append(held, u)
			if until.IsZero() || at.Before(until) {
				until = at
			}
		}
		if len(live) == 0 {
			return nil, &pauseError{until: until, label: uses[0].cfg.Label(), blocked: true}
		}
		uses = live
		if keepPaused {
			uses = append(live, held...)
		} else {
			// Left out as a model that fails is (with collate, the review
			// goes ahead with the others): said, so it isn't silent.
			for _, u := range held {
				at, _ := b.accountPausedUntil(u.cfg, u.set)
				if pr != nil {
					b.logf("info", pr.Repo, pr.Number, "model %s left out: its account is paused until %s", u.cfg.Label(), at.UTC().Format(pauseTimeFormat))
				} else {
					b.log.Info("model left out: its account is paused", "model", u.cfg.Label(), "until", at)
				}
			}
		}
	}
	if skipped != nil {
		if pr != nil {
			b.logf("warn", pr.Repo, pr.Number, "model left out: %v", skipped)
		} else {
			b.log.Warn("model left out", "err", skipped)
		}
	}
	return uses, err
}

// nextRoundRobin returns the index of the next model in turn for the set
// st's models belong to (the instance's, or an organization's own).
func (b *Bot) nextRoundRobin(st settings.Settings, n int) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	i := b.roundRobin[st.OwnModels]
	b.roundRobin[st.OwnModels] = i + 1
	return i % n
}

// chatClient returns the client one job's model calls go through, by the
// strategy of st's models: the active model, the next in turn, or each in
// order as the one before fails (failover and collate). pr, if not nil, is
// the PR the job is for, which a failover is logged against.
func (b *Bot) chatClient(st settings.Settings, pr *store.PR) (modelClient, error) {
	inTurn := st.Models.Strategy == settings.StrategyFailover || st.Models.Strategy == settings.StrategyCollate
	uses, err := b.usableModels(st, pr, inTurn)
	if err != nil {
		return nil, err
	}
	switch st.Models.Strategy {
	case settings.StrategyRoundRobin:
		return &failover{uses: []tuned{uses[b.nextRoundRobin(st, len(uses))]}}, nil
	case settings.StrategyFailover, settings.StrategyCollate:
		if len(uses) == 1 {
			break
		}
		return &failover{uses: uses, onSwitch: func(from, to string, err error) {
			if pr != nil {
				b.logf("warn", pr.Repo, pr.Number, "model %s failed (%v); failing over to %s", from, err, to)
			} else {
				b.log.Warn("model failed; failing over", "from", from, "to", to, "err", err)
			}
		}}, nil
	}
	return &failover{uses: uses[:1]}, nil
}

// jobClient is the model client of a job that makes many separate calls (a
// reply job: one per thread and mention). It's built on first use and kept
// for the job, so a failover lasts the whole job, as it does in a review,
// and a job that calls no model doesn't take a round-robin turn.
type jobClient struct {
	b  *Bot
	st settings.Settings
	pr *store.PR

	once sync.Once
	lc   modelClient
	err  error
}

func (j *jobClient) get() (modelClient, error) {
	j.once.Do(func() { j.lc, j.err = j.b.chatClient(j.st, j.pr) })
	return j.lc, j.err
}

// reviewClients returns the clients a review runs its diff through: each
// model for StrategyCollate, otherwise the one chatClient gives.
func (b *Bot) reviewClients(st settings.Settings, pr *store.PR) ([]modelClient, error) {
	if st.Models.Strategy == settings.StrategyCollate && len(st.Models.InUse()) > 1 {
		uses, err := b.usableModels(st, pr, false)
		if err != nil {
			return nil, err
		}
		out := make([]modelClient, len(uses))
		for i, u := range uses {
			out[i] = &failover{uses: []tuned{u}}
		}
		return out, nil
	}
	lc, err := b.chatClient(st, pr)
	if err != nil {
		return nil, err
	}
	return []modelClient{lc}, nil
}

// labels names the models of a review, for its notice and record.
func labels(lcs []modelClient) string {
	names := make([]string, len(lcs))
	for i, lc := range lcs {
		names[i] = lc.Label()
	}
	return strings.Join(names, " + ")
}

// collateFindings merges the findings of reviews of the same diff by
// different models. A finding another model already raised (same file, a
// line or so apart, a similar title) is dropped, keeping the more severe of
// the two levels. One list is returned as it is.
func collateFindings(p plan, lists [][]finding) []finding {
	if len(lists) == 1 {
		return lists[0]
	}
	var out []finding
	var from []int // which list each kept finding came from
	for li, l := range lists {
	next:
		for _, f := range l {
			if !f.Repo { // a repository path stays as it is (see existingPaths)
				f.Path = matchPath(p.files, f.Path)
			}
			f.Severity = normSeverity(f.Severity)
			for k := range out {
				g := &out[k]
				if from[k] == li || g.Path != f.Path || abs(g.Line-f.Line) > 3 || similarity(g.Title, f.Title) < 0.5 {
					continue
				}
				if settings.SeverityRank(f.Severity) < settings.SeverityRank(g.Severity) {
					g.Severity = f.Severity
				}
				continue next
			}
			out = append(out, f)
			from = append(from, li)
		}
	}
	return out
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// TestModel sends a tiny prompt to one model configuration of set (0: the
// instance's, else an organization's own, reached only at public https
// addresses). It goes as a review's requests do: an output cap the server
// refuses as above the model's maximum is lowered to it, and the result says
// so. It is sent even while the account is paused.
func (b *Bot) TestModel(ctx context.Context, cfg settings.LLM, set int64) (string, error) {
	lc, err := b.newClient(cfg, set)
	if err != nil {
		return "", err
	}
	u := modelUse{cfg: cfg, lc: lc, set: set, clamps: &b.outClamps}
	resp, err := tuned{u}.Chat(ctx, llm.Request{
		Messages: []llm.Message{
			{Role: "system", Content: "You are a connectivity check. Follow instructions exactly."},
			{Role: "user", Content: "Reply with exactly the word: OK"},
		},
		MaxTokens: cfg.MaxOutputTokens, // same budget as reviews, so reasoning models are tested realistically
	})
	if err != nil {
		return "", err
	}
	reply := llm.StripThinking(resp.Content)
	if len(reply) > 80 {
		reply = reply[:80] + "…"
	}
	msg := fmt.Sprintf("%s replied %q in %s (%d prompt / %d completion tokens).",
		cfg.Model, reply, resp.Duration.Round(time.Millisecond), resp.PromptTokens, resp.CompletionTokens)
	if n, ok := b.outClamps.get(u); ok && n < cfg.MaxOutputTokens {
		msg += fmt.Sprintf(" Its Max output tokens (%d) is above the model's maximum (%d), so requests use %d: lower the setting.", cfg.MaxOutputTokens, n, n)
	}
	return msg, nil
}

// ListModels lists the models one configuration's server offers.
func (b *Bot) ListModels(ctx context.Context, cfg settings.LLM, set int64) ([]string, error) {
	lc, err := b.newClient(cfg, set)
	if err != nil {
		return nil, err
	}
	return lc.Models(ctx)
}

// ModelLimits asks one configuration's server for its model's token limits.
func (b *Bot) ModelLimits(ctx context.Context, cfg settings.LLM, set int64) (llm.Limits, error) {
	lc, err := b.newClient(cfg, set)
	if err != nil {
		return llm.Limits{}, err
	}
	lr, ok := lc.(llm.LimitReader)
	if !ok {
		return llm.Limits{}, errors.New("this kind of server can't report its models' token limits")
	}
	return lr.Limits(ctx)
}
