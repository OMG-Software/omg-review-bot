// Package bot is the engine: it polls GitHub, queues reviews and replies, and
// runs them against the configured model, several at a time (never two for
// the same PR).
package bot

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/chatgpt"
	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/secret"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/skill"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// Status is a snapshot shown on the dashboard.
type Status struct {
	Configured   bool
	ConfigIssues []string
	BotLogin     string
	AppName      string
	LastPoll     time.Time
	LastPollDur  time.Duration
	LastPollErr  string
	// Working is what the workers are doing, longest-running first (empty
	// when idle).
	Working []Activity
	// Slots has one entry per review slot, in worker order; an idle slot's
	// entry has no What. After the number of slots is lowered, there are more
	// entries while more jobs than that are still running.
	Slots    []Activity
	QueueLen int // jobs waiting for a worker
	// QueueReviews and QueueReplies split QueueLen by kind of job: reviews,
	// and checks of a PR for replies and mentions to answer. Only
	// administrators are given them, so they're left out of JSON when 0.
	QueueReviews int `json:",omitempty"`
	QueueReplies int `json:",omitempty"`
	// Stopped: an administrator stopped new work (StopReviews); the jobs in
	// Working still run to the end.
	Stopped       bool
	StopUnsaved   bool // whether it's stopped couldn't be recorded, so a restart would undo that
	RateRemaining int64
	LastWebhook   time.Time
	// WebhooksActive: deliveries arrived recently, so polling has slowed to a safety net.
	WebhooksActive bool
}

// Activity is the job one worker is running.
type Activity struct {
	What   string
	Repo   string // repository of the job
	Number int    // the job's PR
	Title  string // the PR's title when the job started this step
	// Account owns the job's PR, so org views can hide others' work. It's
	// recorded with the job, not looked up from Repo: the name can pass to
	// another account while the job runs.
	Account int64
	Since   time.Time // when What started (each step of a job restarts it)
	Started time.Time // when the job started, which orders Working
	// Progress is how far a review has got, for the steps that can say.
	Progress Progress
}

// Progress is how far a review has got, as far as the bot can tell. What it
// can't know isn't here: how many passes a part takes depends on what the model
// finds, so there is no total for them, and so no percentage.
type Progress struct {
	Phase string // the step in a few words; "" for a step that has only What
	Parts int    // how many parts the diff was split into; 0 until that's known
	Part  int    // the part being reviewed, from 1; Parts+1 once every part is done
	Pass  int    // that part's pass, from 1
	Found int    // findings so far in this review
	Doing string // what the model is at: "thinking", "reading a file", ...
}

// workers is how many workers there are. Only the first Bot.slots of them take
// jobs, so that many run at once and the number can change while the bot runs;
// the rest wait (see hasRoom). Jobs for the same PR still run one after another (see
// claimHeld).
const workers = settings.MaxSlots

// workerSlot is the context key of the running worker's index, so a job's
// progress (setCurrent) is shown against the worker running it.
type workerSlot struct{}

type jobKind string

const (
	jobReview  jobKind = "review"
	jobReplies jobKind = "replies"
)

type job struct {
	kind   jobKind
	repo   string
	number int
	force  bool
	// account a manual review was requested for: if the PR's name and
	// number pass to another account first, it isn't reviewed there.
	account int64
	// was is the PR as it was when a manual review was requested, to put back
	// if the request is forgotten (see dropRepoReviews).
	was   *store.PR
	tries int // policy reads failed so far (manual reviews; see retryForced)
	// org is the account whose share of the workers the job counts against
	// (0 = none: its PR isn't tracked). Set as a worker takes the job.
	org int64
	// owner is the account whose repository's priority a review has (0 = not
	// known). It's org as the job was taken off the queue, and stays so if org
	// becomes that of the job its PR runs for (see holdWaiting). ownerSet says
	// it was settled, even as not known, so it's never taken from org again.
	owner    int64
	ownerSet bool
	// turn is the job's queueTurn, set as it's queued, which tells it from
	// another queued later under the same key (see gone).
	turn int64
}

// ownOrg is the account j is for, even while j counts in another's share.
func (j job) ownOrg() int64 {
	if j.ownerSet {
		return j.owner
	}
	return j.org
}

func (j job) key() string { return fmt.Sprintf("%s:%s#%d", j.kind, j.repo, j.number) }

const (
	maxAttempts   = 3
	sweepInterval = 15 * time.Minute
)

type Bot struct {
	store   *store.Store
	dataDir string
	log     *slog.Logger

	// prMu serializes read-modify-write of PR rows between the poller, the
	// worker and web actions.
	prMu sync.Mutex

	mu           sync.Mutex
	app          *github.App
	appKey       string
	appInfo      *github.AppInfo
	status       Status
	lastRepoSync time.Time // the last successful repository sync
	// syncAsked counts requests for a repository sync; syncDone is the count
	// the last successful sync started after. A sync only answers requests
	// made before it started, so one made during it isn't lost.
	syncAsked, syncDone uint64
	syncGap             time.Duration // the least time between sync attempts (a minute; tests shorten it)
	// policyRetry is the first wait before a manual review whose policy couldn't
	// be read is tried again (tests shorten it).
	policyRetry time.Duration
	syncTried   time.Time // the last repository sync started, successful or not
	// syncFails counts, for each installation, the syncs in a row that
	// couldn't list its repositories, and syncRetry asks for the next one.
	syncFails   map[int64]int
	syncRetry   *time.Timer
	syncPending bool // a repository sync is scheduled for when the minute since the last one ends
	lastSweep   time.Time
	// dailyNotices holds the held PRs whose daily-limit comment couldn't be
	// posted, with when to try again; dailyNoticeWait is the wait between
	// tries (tests shorten it).
	dailyNotices    map[prRef]time.Time
	dailyNoticeWait time.Duration
	// dailyWake is when a PR held by its organization's daily review limit
	// may next be let through (zero if none waits on the clock).
	dailyWake   time.Time
	lastPoll    time.Time
	lastWebhook time.Time
	queued      map[string]job // the queued jobs by key; force is set once one is to run as a manual review
	// queuedFor holds the account each queued job (by key) is for, if known,
	// so PRWork doesn't show it against another account's PR of that name.
	queuedFor map[string]int64
	// queuedAt holds when each queued job (by key) was queued, and its turn
	// (queueTurn, counted up), for Queue.
	queuedAt  map[string]queueTurn
	queueTurn int64
	// upgrades holds a manual review asked for while an automatic one for
	// the same PR was queued: that queue entry is run as the manual review.
	upgrades map[string]job
	// notices holds the "Queued for review" comment of each queued review
	// job, until the worker takes it (see queued.go).
	notices map[string]*queuedNotice
	// retrying holds the manual reviews (by key) to be queued again after a
	// wait (see requeueForced).
	retrying map[string]*forcedRetry
	// closing holds, for each PR (prKey) whose queued review was dropped, a
	// channel closed once that review's comment says so (see dropReview).
	closing map[string]chan struct{}
	// running holds the review jobs the worker has taken, until they finish.
	// A review asked for meanwhile waits in after (a manual one wins), so it
	// can't take over the running review's comment.
	running map[string]bool
	after   map[string]job
	// runs holds the review under way for each PR (prKey), so a push to the PR
	// can stop it (see supersede).
	runs map[string]*reviewRun
	// repliesWaiting holds the PRs (prKey) whose thread replies wait for the
	// review of a new push (see replyThreads), so that review's end answers them.
	repliesWaiting map[string]bool
	// commandsTaken holds the review-request comments (by ID) whose review
	// was queued but that couldn't be recorded as handled: a later scan
	// records them instead of queuing the review again (see markCommand).
	commandsTaken map[int64]bool
	// active holds each PR (prKey) a worker is running a job for, with the
	// jobs for that PR taken off the queue meanwhile. Those run next on the
	// same worker, in order, so no two jobs for one PR ever overlap.
	active map[string][]job
	takeMu sync.Mutex // held by the worker taking a job off the queue
	// working is what each worker is doing (zero when idle).
	working [workers]Activity
	// stopped holds back new jobs (StopReviews) until resumed is closed. It's
	// saved, so work stays stopped over a restart until it's resumed.
	stopMu  sync.Mutex
	stopped bool
	// stopUnsaved: the store may not have it right whether work is stopped.
	stopUnsaved bool
	resumed     chan struct{}

	// pauses holds the model accounts paused for their usage limit.
	pauses *pauseSet

	docsMu    sync.Mutex
	docsCache map[string]docsEntry // project guideline docs by repo@ref

	// clones are the pull requests' local clones the review tools read
	// (see clones.go).
	clones *cloneManager

	// box seals organizations' own models (see secretBox; tests may set it).
	boxMu sync.Mutex
	box   *secret.Box
	// chatgptAuth signs ChatGPT accounts in (see chatgptClient; tests may
	// set it). chatgptLocks holds a lock for each sign-in, whose rotating
	// refresh token mustn't be used twice at once; chatgptUnsaved holds the
	// renewals that couldn't be saved (unsavedSignIn), by sign-in ID;
	// chatgptEnded marks the sign-ins dropped (by key), which never renew
	// again, even if their stored copy couldn't be deleted. chatgptMu guards
	// making the host ID. chatgptRetry replaces chatgptRevokeRetry (tests
	// shorten it).
	chatgptAuth    *chatgpt.Client
	chatgptOnce    sync.Once
	chatgptLocks   sync.Map
	chatgptUnsaved sync.Map
	chatgptEnded   sync.Map
	chatgptMu      sync.Mutex
	chatgptRetry   []time.Duration
	// roundRobin counts the jobs each set of models has started (key: the
	// organization whose own set it is, 0 for the instance's).
	roundRobin map[int64]int
	// outClamps are the output caps model servers refused as too high.
	outClamps outputClamps
	// cutoffs are the call cut-offs learned from each model's successful calls.
	cutoffs *cutoffCache
	// orgBusy counts the workers running each organization's jobs, and
	// orgHeld holds the jobs taken off the queue that wait for a worker, by
	// organization and oldest first (see takeHeld).
	orgBusy map[int64]int
	orgHeld map[int64][]job
	// slots is how many jobs may run at once (see hasRoom), and orgLimit how many of them
	// one organization may hold, kept from the settings so a worker taking a
	// job reads them without the database. They're refreshed as soon as
	// settings are saved (SettingsSaved) and on each pass of the run loop;
	// slotMu makes each refresh's read and store one step, so an older read
	// can't replace a newer one. slotsChanged is closed, and replaced, when
	// waiting workers should look again: either number changed, or a worker
	// gave up its slot (see handBack).
	slots        int
	orgLimit     int
	slotsChanged chan struct{}
	slotMu       sync.Mutex

	// storeHold holds back new reviews until then after the store refused to
	// record one, and storeWait is how long that was for (see storeFailed).
	storeHold time.Time
	storeWait time.Duration
	// unsaved holds how reviews ended (by prKey), and unsavedReviews their
	// records, where the store refused to take them (see settleLeftReviews).
	unsaved        map[string]store.PR
	unsavedReviews []*store.Review
	// interrupted holds the PRs whose review was under way when the bot last
	// stopped unexpectedly (see interruptedTurn).
	interrupted map[store.PRKey]bool
	// answered holds the mentions (by comment ID) whose answer is posted but
	// not recorded, with the answer's ID (see markAnswered).
	answered map[int64]int64
	// mentionMu makes checking a mention against the limits and counting it
	// one step (see startMention).
	mentionMu sync.Mutex

	// suspended holds the installations GitHub says are suspended, and
	// instTrouble what was last logged about each that can't be read (see
	// syncRepos).
	suspended   map[int64]bool
	instTrouble map[int64]string
	// priorities holds the repositories' priorities by account and lower-case
	// name, for those with another than the default (see priority.go).
	// priorityMu serializes reading them from the store; it's taken before mu.
	priorities map[store.RepoTarget]int
	priorityMu sync.Mutex
	// lostNoted is how many findings that can't be found on GitHub were last
	// logged for each PR (prNumberKey), so it's said once, not at every check.
	lostNoted map[string]int

	jobs chan job
	wake chan struct{} // poll GitHub now
	kick chan struct{} // re-check due reviews without polling
}

func New(st *store.Store, dataDir string, log *slog.Logger) *Bot {
	limits := settings.Defaults().Limits // until Run reads the saved ones
	b := &Bot{
		store:   st,
		dataDir: dataDir,
		log:     log,
		pauses:  newPauseSet(),
		cutoffs: &cutoffCache{load: st.ModelCallStatsSince, warn: func(err error) {
			log.Warn("couldn't read the model calls to learn cut-offs from; keeping the old ones", "err", err)
		}},
		queued:          map[string]job{},
		queuedFor:       map[string]int64{},
		queuedAt:        map[string]queueTurn{},
		upgrades:        map[string]job{},
		notices:         map[string]*queuedNotice{},
		closing:         map[string]chan struct{}{},
		retrying:        map[string]*forcedRetry{},
		running:         map[string]bool{},
		after:           map[string]job{},
		runs:            map[string]*reviewRun{},
		repliesWaiting:  map[string]bool{},
		commandsTaken:   map[int64]bool{},
		active:          map[string][]job{},
		roundRobin:      map[int64]int{},
		orgBusy:         map[int64]int{},
		orgHeld:         map[int64][]job{},
		slots:           limits.Slots,
		orgLimit:        limits.OrgSlots(),
		slotsChanged:    make(chan struct{}),
		jobs:            make(chan job, 4096),
		wake:            make(chan struct{}, 1),
		kick:            make(chan struct{}, 1),
		status:          Status{RateRemaining: -1},
		syncGap:         time.Minute,
		policyRetry:     time.Minute,
		dailyNotices:    map[prRef]time.Time{},
		unsaved:         map[string]store.PR{},
		interrupted:     map[store.PRKey]bool{},
		answered:        map[int64]int64{},
		instTrouble:     map[int64]string{},
		syncFails:       map[int64]int{},
		lostNoted:       map[string]int{},
		dailyNoticeWait: 5 * time.Minute,
		// Deliveries are stored (only signed ones), so whether webhooks are
		// arriving doesn't start over at every restart.
		lastWebhook: st.LastDeliveryAt(),
	}
	b.clones = newCloneManager(dataDir)
	b.clones.logf = b.logf
	b.loadStopped()
	return b
}

// Run polls until ctx is cancelled. The workers process the queue, as many
// jobs at a time as there are review slots (settings.Limits.Slots).
func (b *Bot) Run(ctx context.Context) {
	go b.clones.janitor(ctx)
	b.recoverInterrupted()
	b.refreshSlots()
	b.refreshPriorities()
	for i := range workers {
		go b.worker(ctx, i)
	}
	pollNow := true
	for {
		st := b.Settings()
		b.refreshSlots()
		b.refreshPriorities()
		b.expirePauses()
		interval := b.pollInterval(st)
		if pollNow || time.Since(b.lastPollTime()) >= interval {
			b.pollOnce(ctx)
			b.mu.Lock()
			b.lastPoll = time.Now()
			b.mu.Unlock()
		} else if len(st.GitHubIssues()) == 0 {
			b.enqueueDue(st)
			b.maybeSweep(st)
		}
		// Sleep until the next poll, or sooner when a debounced review falls due.
		wait := interval - time.Since(b.lastPollTime())
		if due := b.store.NextDue(time.Now().Unix()); due > 0 {
			wait = min(wait, time.Until(time.Unix(due, 0))+time.Second)
		}
		if at := b.nextDailyRelease(); !at.IsZero() {
			wait = min(wait, time.Until(at)+time.Second)
		}
		if at := b.storeHeldUntil(); time.Now().Before(at) {
			wait = min(wait, time.Until(at)+time.Second)
		}
		t := time.NewTimer(max(wait, time.Second))
		pollNow = false
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-b.wake:
			t.Stop()
			pollNow = true
		case <-b.kick:
			t.Stop()
		case <-t.C:
		}
	}
}

func (b *Bot) lastPollTime() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastPoll
}

// pollInterval is how often GitHub is polled: the configured interval, or the
// slower webhook interval while webhook deliveries are arriving.
func (b *Bot) pollInterval(st settings.Settings) time.Duration {
	if b.webhooksActive(st) {
		return time.Duration(st.Poll.WebhookIntervalSeconds) * time.Second
	}
	return time.Duration(st.Poll.IntervalSeconds) * time.Second
}

// webhooksActive reports whether a verified delivery arrived in the last 24 hours.
func (b *Bot) webhooksActive(st settings.Settings) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return st.GitHub.WebhookSecret != "" && !b.lastWebhook.IsZero() && time.Since(b.lastWebhook) < 24*time.Hour
}

// Wake triggers a poll now (e.g. after settings change).
func (b *Bot) Wake() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// kickDue re-checks for due reviews without polling GitHub.
func (b *Bot) kickDue() {
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

// settingsFor returns the settings with an organization's own review policy
// applied, if it has one. If the policy can't be read, the organization's
// automatic reviews and replies are off until it can: falling back to the
// instance's settings could review an organization that turned them off.
func (b *Bot) settingsFor(st settings.Settings, accountID int64) settings.Settings {
	out, err := b.policySettings(st, accountID)
	if err != nil {
		b.log.Warn("read organization policy; skipping its automatic work", "account", accountID, "err", err)
		out.Review.Enabled, out.Review.ApprovalLevel, out.Review.RequestChangesLevel = false, "", ""
		out.Replies.Enabled, out.Replies.Mentions = false, false
	}
	return out
}

// policySettings is settingsFor without the fallback: an error means the
// organization's policy couldn't be read.
func (b *Bot) policySettings(st settings.Settings, accountID int64) (settings.Settings, error) {
	if accountID == 0 {
		return st, nil
	}
	raw, err := b.store.OrgPolicy(accountID)
	if err != nil {
		return st, err
	}
	if p, ok := settings.ParsePolicy(raw); ok {
		return st.WithPolicy(p), nil
	}
	return st, nil
}

// SettingsFor returns the settings that apply to an organization's repositories.
func (b *Bot) SettingsFor(accountID int64) settings.Settings {
	return b.settingsFor(b.Settings(), accountID)
}

// ReadSettings returns the instance's settings, or the error that kept them
// from being read. Whoever changes and saves settings, or decides access by
// them, uses this one: the defaults Settings falls back to would be saved
// over what's stored, or allow what the stored ones don't.
func (b *Bot) ReadSettings() (settings.Settings, error) { return settings.Load(b.store) }

// Settings is ReadSettings with the defaults when they can't be read, for
// showing a page or work that does nothing without the App's credentials.
func (b *Bot) Settings() settings.Settings {
	st, err := b.ReadSettings()
	if err != nil {
		b.log.Error("load settings", "err", err)
	}
	return st
}

func (b *Bot) Status() Status {
	active := b.webhooksActive(b.Settings())
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.status
	s.Slots = make([]Activity, b.slots, workers)
	for i, a := range b.working {
		if a.What == "" {
			continue
		}
		s.Working = append(s.Working, a)
		if i >= b.slots { // running since there were more: it takes up a slot too
			i = slices.IndexFunc(s.Slots, func(a Activity) bool { return a.What == "" })
		}
		if i >= 0 {
			s.Slots[i] = a
		} else {
			s.Slots = append(s.Slots, a)
		}
	}
	sort.SliceStable(s.Working, func(i, j int) bool { return s.Working[i].Started.Before(s.Working[j].Started) })
	s.QueueLen = len(b.queued)
	for _, j := range b.queued {
		switch j.kind {
		case jobReview:
			s.QueueReviews++
		case jobReplies:
			s.QueueReplies++
		}
	}
	s.Stopped, s.StopUnsaved = b.stopState()
	if b.app != nil {
		s.RateRemaining = b.app.RateRemaining()
	}
	s.LastWebhook = b.lastWebhook
	s.WebhooksActive = active
	return s
}

// setCurrent records what the worker running ctx's job is doing.
func (b *Bot) setCurrent(ctx context.Context, pr *store.PR, format string, args ...any) {
	b.setStep(ctx, pr, Progress{}, format, args...)
}

// setStep is setCurrent for a step that has progress to show. A step's
// progress is its own: the next step starts without it.
func (b *Bot) setStep(ctx context.Context, pr *store.PR, p Progress, format string, args ...any) {
	slot, ok := ctx.Value(workerSlot{}).(int)
	if !ok || slot < 0 || slot >= workers {
		return // not run by a worker, so there's no worker's progress to show
	}
	now := time.Now()
	b.mu.Lock()
	started := b.working[slot].Started
	if started.IsZero() {
		started = now
	}
	b.working[slot] = Activity{What: fmt.Sprintf(format, args...), Repo: pr.Repo, Number: pr.Number, Title: pr.Title,
		Account: pr.AccountID, Since: now, Started: started, Progress: p}
	b.mu.Unlock()
}

// noteDoing says what the model in the review this worker is on is doing,
// without restarting the step's clock. It does nothing unless the step shows
// parts: with several models reviewing at once there is no one thing to show.
func (b *Bot) noteDoing(ctx context.Context, doing string) {
	slot, ok := ctx.Value(workerSlot{}).(int)
	if !ok || slot < 0 || slot >= workers {
		return
	}
	b.mu.Lock()
	if b.working[slot].Progress.Parts > 0 {
		b.working[slot].Progress.Doing = doing
	}
	b.mu.Unlock()
}

// PRWork is what the bot is doing for one pull request right now: the step
// of the worker on it, or that a job for it is waiting for a worker. account
// is the PR's own, so work for a PR that has since passed to another account
// under the same name isn't shown against it.
func (b *Bot) PRWork(repo string, number int, account int64) (act Activity, working, queued bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, a := range b.working {
		if a.What != "" && a.Number == number && a.Account == account && strings.EqualFold(a.Repo, repo) {
			return a, true, false
		}
	}
	for _, kind := range []jobKind{jobReview, jobReplies} {
		want := job{kind: kind, repo: repo, number: number}.key()
		for k := range b.queued {
			// A job whose account isn't known (0) is shown, as it was before.
			if owner := b.queuedFor[k]; strings.EqualFold(k, want) && (owner == 0 || owner == account) {
				return Activity{}, false, true
			}
		}
	}
	return Activity{}, false, false
}

// admit starts j in worker slot, and reports whether it did: not if ctx ended,
// new work is stopped or the number of slots was lowered (see hasRoom). The
// check and marking the slot busy are one step under both locks (b.mu first, as
// in Status), so once StopReviews returns no job starts, and every job that did
// shows as running until it's done.
func (b *Bot) admit(ctx context.Context, slot int, j job) bool {
	if ctx.Err() != nil {
		return false
	}
	account := b.accountNow(j) // it reads the store, so before the locks
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasRoom(slot) {
		return false
	}
	b.stopMu.Lock()
	defer b.stopMu.Unlock()
	if b.stopped {
		return false
	}
	now := time.Now()
	b.working[slot] = Activity{What: "Starting", Repo: j.repo, Number: j.number, Account: account, Since: now, Started: now}
	return true
}

// logf writes to both the process log and the activity log shown in the UI.
// The entry's organization is worked out from the PR, then the repository.
func (b *Bot) logf(level, repo string, number int, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	b.store.Log(level, repo, number, msg)
	b.processLog(level, repo, number, msg)
}

// logAs is logf for an entry whose organization the caller knows: it's
// filed under exactly accountID, and 0 (not known) leaves it unassigned.
func (b *Bot) logAs(accountID int64, level, repo string, number int, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	b.store.LogAs(accountID, level, repo, number, msg)
	b.processLog(level, repo, number, msg)
}

func (b *Bot) processLog(level, repo string, number int, msg string) {
	attrs := []any{"repo", repo, "pr", number}
	switch level {
	case "error":
		b.log.Error(msg, attrs...)
	case "warn":
		b.log.Warn(msg, attrs...)
	default:
		b.log.Info(msg, attrs...)
	}
}

func (b *Bot) enqueue(j job) bool { return b.push(j) == pushed }

type pushResult int

const (
	pushed        pushResult = iota // queued (or folded into the PR's queued job)
	alreadyQueued                   // an equivalent job is queued already
	queueFull
)

func (b *Bot) push(j job) pushResult {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pushLocked(j)
}

// pushLocked is push for a caller that holds mu.
func (b *Bot) pushLocked(j job) pushResult {
	// One queued again starts over: it may have run in another account's share.
	j.org, j.owner, j.ownerSet = j.ownOrg(), 0, false
	if j.kind == jobReview && b.running[j.key()] {
		// Until the PR's review has finished, its status may still say it's
		// due, so an automatic review is asked for again. Queued now, it would
		// edit the running review's comment and then close it as skipped.
		if prev, ok := b.after[j.key()]; !ok || !prev.force {
			b.after[j.key()] = j
		}
		return pushed
	}
	if q, ok := b.queued[j.key()]; ok {
		if j.force && !q.force {
			// An automatic review of this PR is queued: it runs as this
			// manual one instead, so the request isn't lost to it.
			b.upgrades[j.key()] = j
			b.queued[j.key()] = j
			return pushed
		}
		return alreadyQueued
	}
	j.turn = b.queueTurn + 1
	select {
	case b.jobs <- j:
		b.queued[j.key()] = j
		b.queueTurn++
		b.queuedAt[j.key()] = queueTurn{n: b.queueTurn, at: time.Now()}
		if j.org != 0 {
			b.queuedFor[j.key()] = j.org
		}
		if j.kind == jobReview {
			if r := b.retrying[j.key()]; r != nil {
				r.qn = nil // the PR's comment is this review's now
			}
			b.queueNotice(j)
		}
		return pushed
	default:
		b.log.Warn("job queue full, dropping", "job", j.key())
		return queueFull
	}
}

// begin returns j, a job the worker has taken off the queue, as it is to run.
// It's false if j was dropped from the queue meanwhile, and isn't to.
func (b *Bot) begin(j job) (job, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.gone(j) {
		return job{}, false
	}
	return b.dequeue(j), true
}

// dequeue takes j out of the record of queued jobs, and returns it as it is to
// run. The caller holds mu.
func (b *Bot) dequeue(j job) job {
	delete(b.queued, j.key())
	delete(b.queuedFor, j.key())
	delete(b.queuedAt, j.key())
	if j.kind == jobReview {
		b.running[j.key()] = true // in the same step, so nothing slips in between
	}
	if u, ok := b.upgrades[j.key()]; ok {
		delete(b.upgrades, j.key())
		return u
	}
	return j
}

// reviewDone ends a running review job, and queues what was asked for
// meanwhile: a manual review as asked, while an automatic one only goes
// ahead if the PR is still due once its status is up to date.
func (b *Bot) reviewDone(j job) {
	b.mu.Lock()
	defer b.mu.Unlock() // in one step, so dropReview finds next somewhere
	delete(b.running, j.key())
	next, ok := b.after[j.key()]
	delete(b.after, j.key())
	switch {
	case !ok:
	case next.force:
		if b.pushLocked(next) == queueFull {
			b.requeueForced(next, b.policyRetry, nil)
		}
	default:
		b.kickDue()
	}
}

// stoppedKey is the store key that's set while new work is stopped.
const stoppedKey = "reviews_stopped"

// loadStopped stops new work if it was stopped when the bot last ran. If that
// can't be read, it's stopped too: an administrator stopped it for a reason,
// and can see it's stopped and resume it.
func (b *Bot) loadStopped() {
	_, stopped, err := b.store.Get(stoppedKey)
	if err != nil {
		b.log.Error("couldn't read whether reviews are stopped, so they are", "err", err)
	}
	if stopped || err != nil {
		b.stopped, b.resumed = true, make(chan struct{})
		b.log.Info("reviews are still stopped; an administrator can resume them on the dashboard")
	}
}

// StopReviews lets the jobs under way finish but starts no more, so the bot
// can be upgraded or restarted without cutting a review short. Due reviews
// aren't queued meanwhile; they stay pending, and are queued once work
// resumes (ResumeReviews). A restart doesn't resume it, unless there's an
// error: then work is stopped, but that couldn't be recorded. Calling it again
// tries to.
func (b *Bot) StopReviews() error {
	b.stopMu.Lock()
	defer b.stopMu.Unlock()
	if !b.stopped {
		b.stopped, b.stopUnsaved, b.resumed = true, true, make(chan struct{})
		b.log.Info("new reviews stopped; the ones under way will finish")
	}
	if b.stopUnsaved {
		if err := b.store.Set(stoppedKey, "1"); err != nil {
			b.log.Warn("couldn't record that reviews are stopped; a restart would start them again", "err", err)
			return fmt.Errorf("new reviews are stopped, but that couldn't be recorded, so a restart would start them again: %w", err)
		}
		b.stopUnsaved = false
	}
	return nil
}

// ResumeReviews undoes StopReviews. After an error, work goes on, but a
// restart would stop it again. Calling it again tries to record it.
func (b *Bot) ResumeReviews() error {
	defer b.kickDue()
	b.stopMu.Lock()
	defer b.stopMu.Unlock()
	if b.stopped {
		b.stopped, b.stopUnsaved = false, true
		close(b.resumed)
		b.log.Info("reviews resumed")
	}
	if b.stopUnsaved {
		if err := b.store.Delete(stoppedKey); err != nil {
			b.log.Warn("couldn't record that reviews are resumed; a restart would stop them again", "err", err)
			return fmt.Errorf("reviews are resumed, but that couldn't be recorded, so a restart would stop them again: %w", err)
		}
		b.stopUnsaved = false
	}
	return nil
}

// Stopped reports whether new work is stopped.
func (b *Bot) Stopped() bool {
	stopped, _ := b.stopState()
	return stopped
}

func (b *Bot) stopState() (stopped, unsaved bool) {
	b.stopMu.Lock()
	defer b.stopMu.Unlock()
	return b.stopped, b.stopUnsaved
}

// waitResumed waits while new work is stopped. It's false if ctx ended first.
func (b *Bot) waitResumed(ctx context.Context) bool {
	for {
		b.stopMu.Lock()
		stopped, ch := b.stopped, b.resumed
		b.stopMu.Unlock()
		if !stopped {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ch:
		}
	}
}

// worker runs queued jobs as worker slot. A job for a PR another worker is
// busy with is handed to that worker instead, to run after its current one.
func (b *Bot) worker(ctx context.Context, slot int) { b.work(ctx, slot, b.runJob) }

// work is worker with the job runner given (tests pass their own).
func (b *Bot) work(ctx context.Context, slot int, run func(context.Context, job)) {
	ctx = context.WithValue(ctx, workerSlot{}, slot)
	for {
		// While work is stopped, or there's no slot free, jobs stay queued.
		if !b.waitResumed(ctx) || !b.waitSlot(ctx, slot) {
			return
		}
		j, ok := b.take(ctx, slot)
		for ok {
			// A job taken by a worker that was waiting for one as work stopped,
			// or the PR's next one, goes back rather than starting: one of a
			// higher priority may be queued before work resumes.
			if !b.admit(ctx, slot, j) {
				if ctx.Err() != nil {
					b.releasePR(j)
					return
				}
				b.handBack(j, j)
				break
			}
			if next, ok := b.begin(j); ok {
				run(ctx, next)
			}
			b.mu.Lock()
			b.working[slot] = Activity{}
			room := b.hasRoom(slot)
			b.mu.Unlock()
			if !room {
				b.handBack(j)
				break
			}
			j, ok = b.nextForPR(j)
		}
	}
}

// hasRoom reports whether worker slot may run a job: it's one of the first
// b.slots, and fewer than b.slots other workers are busy. The second only
// fails after the number was lowered, while jobs started before that still
// run on workers past it. The caller holds mu.
func (b *Bot) hasRoom(slot int) bool {
	others := 0
	for i, a := range b.working {
		if i != slot && a.What != "" {
			others++
		}
	}
	return slot < b.slots && others < b.slots
}

// waitSlot waits until worker slot has room to run a job. It's false if ctx
// ended first.
func (b *Bot) waitSlot(ctx context.Context, slot int) bool {
	for ctx.Err() == nil {
		b.mu.Lock()
		room, changed := b.hasRoom(slot), b.slotsChanged
		b.mu.Unlock()
		if room {
			return true
		}
		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
	return false
}

// take waits for a job that worker slot may run now and claims its PR: of the
// jobs waiting, one with the highest priority (see takeHeld).
// It's false if there is none to run yet and the worker should look again (or
// ctx ended). A job is taken and its PR claimed in one step, so a PR's jobs
// of the same priority are claimed in queue order and run in it. Its organization is normally
// stamped when it was queued, so the take is in memory only.
func (b *Bot) take(ctx context.Context, slot int) (job, bool) {
	b.takeMu.Lock()
	defer b.takeMu.Unlock()
	b.mu.Lock()
	room, changed := b.hasRoom(slot), b.slotsChanged
	b.mu.Unlock()
	if !room {
		return job{}, false
	}
	if j, ok := b.holdAndTake(b.queuedJobs()); ok {
		return j, true
	}
	var j job
	select {
	case <-ctx.Done():
		return job{}, false
	case <-changed:
		return job{}, false
	case j = <-b.jobs:
	}
	b.stampOrg(&j)
	// Even a job that came alone goes with those held: one handed back while
	// this worker waited may have a higher priority.
	return b.holdAndTake(append([]job{j}, b.queuedJobs()...))
}

// queuedJobs takes every job off the queue without waiting for one. The caller
// holds takeMu.
func (b *Bot) queuedJobs() (jobs []job) {
	for {
		select {
		case j := <-b.jobs:
			b.stampOrg(&j)
			jobs = append(jobs, j)
		default:
			return jobs
		}
	}
}

// stampOrg fills in j's organization, if it wasn't when j was queued.
func (b *Bot) stampOrg(j *job) {
	if j.org == 0 {
		j.org = b.jobOrg(*j)
	}
}

// holdAndTake puts jobs, taken off the queue, with those held for their PR or
// their organization, and then takes the one to run now, if there is one.
func (b *Bot) holdAndTake(jobs []job) (job, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.hold(jobs)
	return b.takeHeld()
}

// hold puts jobs, taken off the queue, with those held for their PR or their
// organization. The caller holds takeMu and mu.
func (b *Bot) hold(jobs []job) {
	for _, j := range jobs {
		if b.gone(j) {
			continue
		}
		if !j.ownerSet {
			j.owner, j.ownerSet = j.org, true
		}
		if waiting, busy := b.active[prKey(j)]; busy {
			b.active[prKey(j)] = append(waiting, j)
		} else {
			b.orgHeld[j.org] = append(b.orgHeld[j.org], j)
		}
	}
}

// prKey names the PR a job is for, whatever its kind.
func prKey(j job) string { return prNumberKey(j.repo, j.number) }

// jobOrg returns the account j's PR belongs to (0 if it isn't tracked).
func (b *Bot) jobOrg(j job) int64 {
	if j.account != 0 {
		return j.account
	}
	if pr, err := b.store.GetPR(j.repo, j.number); err == nil && pr != nil {
		return pr.AccountID
	}
	return 0
}

// accountNow returns the account whose settings and models j runs with: the one
// its PR belongs to now, whose name may have passed to it since j was queued.
// If the PR isn't tracked, it's the one j was queued for.
func (b *Bot) accountNow(j job) int64 {
	if account := b.jobOrg(j); account != 0 {
		return account
	}
	return j.ownOrg()
}

// refreshSlots reads the number of review slots, and one organization's share
// of them, from the stored settings. With more, waiting jobs start at once.
// With fewer, no job is cut short: those running finish, and no more start
// until fewer than the new number are left. If the settings can't be read, the
// numbers stay as they are.
func (b *Bot) refreshSlots() {
	b.slotMu.Lock()
	defer b.slotMu.Unlock()
	st, err := settings.Load(b.store)
	if err != nil {
		b.log.Error("load settings; keeping the number of review slots", "err", err)
		return
	}
	b.cutoffs.loadRaised(st.Limits.RaisedAt) // before the first job of the higher load
	b.mu.Lock()
	defer b.mu.Unlock()
	slots, share := st.Limits.Slots, st.Limits.OrgSlots()
	if slots == b.slots && share == b.orgLimit {
		return
	}
	b.slots, b.orgLimit = slots, share
	b.wakeWorkers()
}

// wakeWorkers makes the waiting workers look again for a job they may run.
// The caller holds mu.
func (b *Bot) wakeWorkers() {
	close(b.slotsChanged)
	b.slotsChanged = make(chan struct{})
}

// SettingsSaved is called once the settings are saved. What the bot keeps
// of them in memory (the review slots and an organization's share of them)
// takes effect at once, even while the run loop is busy polling; then the
// loop is woken for the rest.
func (b *Bot) SettingsSaved() {
	b.refreshSlots()
	b.Wake()
}

// nextForPR gives up j's PR as j ends, and returns the job its worker runs
// next, if one is waiting: one with the highest priority (see priority.go), and
// between equals of the organization with the fewest running, so one that keeps
// its slots full doesn't keep the others waiting. The jobs that waited for j's
// PR go ahead of its organization's others of the same priority.
//
// They count in the share of j.org, the account the PR was claimed for, even
// if the PR has since moved to another account (a transferred repository).
func (b *Bot) nextForPR(j job) (job, bool) {
	// Jobs still on the queue have their turn too, or one with a higher
	// priority, or of an organization with none running, would wait there
	// behind those held already. If another
	// worker is taking a job, or waits for one, it sees to them.
	var queued []job
	if b.takeMu.TryLock() {
		defer b.takeMu.Unlock() // once they're held, so they're taken in order
		queued = b.queuedJobs()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.hold(queued)
	b.holdWaiting(j)
	b.orgDone(j.org)
	next, ok := b.takeHeld()
	if len(b.orgHeld) > 0 {
		b.wakeWorkers() // the slot j's organization gave back may let one of these run
	}
	return next, ok
}

// holdWaiting gives up j's PR, and holds first and then the jobs waiting for
// the PR ahead of its organization's others. The caller holds mu.
func (b *Bot) holdWaiting(j job, first ...job) {
	k := prKey(j)
	left := append(first, b.active[k]...)
	delete(b.active, k)
	for i := range left {
		left[i].org = j.org // see nextForPR; owner stays
	}
	if len(left) > 0 {
		b.orgHeld[j.org] = append(left, b.orgHeld[j.org]...)
	}
}

// takeHeld claims a held job for a worker that has none. Of the organizations
// with room in their share, the one with the job of the highest priority goes
// first (see priority.go). Between equals it's the one with the fewest jobs
// running, so one with none running gets the next free slot; then the one whose
// job was queued first. The caller holds mu.
func (b *Bot) takeHeld() (job, bool) {
	for {
		best, at, found := int64(0), 0, false // job at of organization best
		for org, jobs := range b.orgHeld {
			if len(jobs) == 0 || org != 0 && b.orgBusy[org] >= b.orgLimit {
				continue
			}
			i := b.firstJob(jobs)
			if !found {
				best, at, found = org, i, true
				continue
			}
			j, first := jobs[i], b.orgHeld[best][at]
			if cmp.Or(cmp.Compare(b.jobPriority(first), b.jobPriority(j)), cmp.Compare(b.orgBusy[org], b.orgBusy[best]),
				cmp.Compare(b.queuedAt[j.key()].n, b.queuedAt[first.key()].n)) < 0 {
				best, at = org, i
			}
		}
		if !found {
			return job{}, false
		}
		h, ok := b.claimHeld(best, at)
		if len(b.orgHeld[best]) == 0 {
			delete(b.orgHeld, best)
		}
		if ok {
			if best != 0 {
				b.orgBusy[best]++
			}
			return h, true
		}
	}
}

// claimHeld takes job at of org's held jobs, claims its PR and returns it. It's
// false if another worker has the PR: that one runs the job next. The caller
// holds mu, and counts the worker in org's share.
func (b *Bot) claimHeld(org int64, at int) (job, bool) {
	h := b.orgHeld[org][at]
	hk := prKey(h)
	left := slices.Delete(b.orgHeld[org], at, at+1)
	if waiting, busy := b.active[hk]; busy {
		b.orgHeld[org] = left
		b.active[hk] = append(waiting, h)
		return job{}, false
	}
	// The PR's other held jobs wait for this worker now, ahead of any
	// that come later, so they run in the order they were taken.
	var rest, same []job
	for _, o := range left {
		if prKey(o) == hk {
			same = append(same, o)
		} else {
			rest = append(rest, o)
		}
	}
	b.orgHeld[org] = rest
	b.active[hk] = same
	return h, true
}

// handBack gives up j's PR as its worker may not go on (see admit). The jobs
// left for the PR (first, if any, which hasn't run, then those waiting for it)
// are held, for the next worker with room for them.
func (b *Bot) handBack(j job, first ...job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.holdWaiting(j, first...)
	if len(first) > 0 {
		// Its place is the one it was queued in, not ahead of others that were
		// handed back before it.
		slices.SortStableFunc(b.orgHeld[j.org], func(x, y job) int {
			return cmp.Compare(b.queuedAt[x.key()].n, b.queuedAt[y.key()].n)
		})
	}
	b.orgDone(j.org)
	b.wakeWorkers()
}

// orgDone gives back a worker org's jobs held. The caller holds mu.
func (b *Bot) orgDone(org int64) {
	if len(b.orgHeld[org]) == 0 {
		delete(b.orgHeld, org)
	}
	if org == 0 {
		return
	}
	if b.orgBusy[org]--; b.orgBusy[org] <= 0 {
		delete(b.orgBusy, org)
	}
}

// releasePR gives up j's PR without running j or the jobs waiting for it,
// as a worker stops. j hasn't been run, so it and the waiting jobs go back on
// the queue, where they're still counted: nothing is left claimed or lost.
func (b *Bot) releasePR(j job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := prKey(j)
	b.orgDone(j.org)
	back := append([]job{j}, b.active[k]...)
	delete(b.active, k)
	// With none of its jobs left running, nothing would hand on the jobs its
	// share held back (see nextForPR): they go back on the queue too.
	if j.org != 0 && b.orgBusy[j.org] == 0 {
		back = append(back, b.orgHeld[j.org]...)
		delete(b.orgHeld, j.org)
	}
	for _, w := range back {
		if b.gone(w) {
			continue
		}
		select {
		case b.jobs <- w:
		default:
			// No room: forgotten, so asking for it again queues it.
			delete(b.queued, w.key())
			delete(b.queuedFor, w.key())
			delete(b.queuedAt, w.key())
			delete(b.upgrades, w.key())
			b.log.Warn("job queue full, dropping", "job", w.key())
		}
	}
}

func (b *Bot) runJob(ctx context.Context, j job) {
	defer b.recovered(j.repo, j.number, string(j.kind)+" job", nil)
	// The cause lets a newer push stop a review (see supersede) apart from a
	// shutdown or the time limit.
	jctx, cancelCause := context.WithCancelCause(ctx)
	defer cancelCause(nil)
	limit := reviewLimit{start: time.Now(), each: b.jobTime(j)}
	most := limit.each
	if j.kind == jobReview {
		most = limit.forParts(maxTimedParts)
		jctx = context.WithValue(jctx, reviewLimitKey{}, limit)
	}
	jctx, cancel := context.WithDeadline(jctx, limit.start.Add(most))
	defer cancel()
	jctx = context.WithValue(jctx, waitBudgetKey{}, &waitBudget{})
	switch j.kind {
	case jobReview:
		defer b.reviewDone(j)
		defer b.startRun(j, cancelCause)() // ends first, so reviewDone sees no run
		b.handleReview(jctx, j)
	case jobReplies:
		b.handleReplies(jctx, j)
	}
}

// jobLimit is the most time one job may take (a review: for each part of its
// diff, see reviewLimit), and ownJobLimit one that runs on
// an organization's own models: those may be as slow as their owner likes,
// while the slot they hold is everyone's. (Variables so a test can shorten them.)
var (
	jobLimit    = 45 * time.Minute
	ownJobLimit = 30 * time.Minute
)

// maxTimedParts is the most parts of a diff a review gets time for. One with
// more leaves the rest to a follow-up review.
const maxTimedParts = 5

// reviewLimit is the time a review's job has: each, the limit of any job, for
// every part of its diff. That's room for a part's first pass and its second
// one. With one limit whatever the size, a review of five parts spent it on
// the first and left the other four unread. It's only a limit: a review ends
// when its passes are done.
type reviewLimit struct {
	start time.Time
	each  time.Duration
}

type reviewLimitKey struct{}

// forParts is how long a review of that many parts may take.
func (l reviewLimit) forParts(parts int) time.Duration {
	return l.each * time.Duration(min(max(parts, 1), maxTimedParts))
}

// reviewTime returns ctx, a review job's, for the model work of a review of
// that many parts: it ends with the time the review has for them, less the
// reserve for posting (see leaveReserve).
func reviewTime(ctx context.Context, parts int) (context.Context, context.CancelFunc) {
	stop := func() {}
	if l, ok := ctx.Value(reviewLimitKey{}).(reviewLimit); ok {
		ctx, stop = context.WithDeadline(ctx, l.start.Add(l.forParts(parts)))
	}
	ctx, cancel := leaveReserve(ctx, postReserve)
	return ctx, func() { cancel(); stop() }
}

// jobTime is how long j may take. A review may take that long for each part of
// its diff (see reviewLimit).
func (b *Bot) jobTime(j job) time.Duration {
	if own, err := b.store.OrgHasOwnModels(b.accountNow(j)); err == nil && own {
		return ownJobLimit
	}
	return jobLimit
}

// getApp returns a cached GitHub App client, rebuilding it when credentials change.
func (b *Bot) getApp(ctx context.Context, st settings.Settings) (*github.App, error) {
	key := fmt.Sprintf("%d|%s|%x", st.GitHub.AppID, st.GitHub.APIBaseURL, sha256.Sum256([]byte(st.GitHub.PrivateKey)))
	b.mu.Lock()
	if b.app != nil && b.appKey == key {
		a := b.app
		b.mu.Unlock()
		return a, nil
	}
	b.mu.Unlock()

	app, err := github.NewApp(st.GitHub.AppID, st.GitHub.PrivateKey, st.GitHub.APIBaseURL)
	if err != nil {
		return nil, err
	}
	info, err := app.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("GitHub App authentication failed: %w", err)
	}
	b.mu.Lock()
	b.app, b.appKey, b.appInfo = app, key, info
	b.syncAsked++ // with the new App
	b.status.BotLogin = info.Slug + "[bot]"
	b.status.AppName = info.Name
	b.mu.Unlock()
	return app, nil
}

// BotLogin is the login the bot's comments are posted under ("<slug>[bot]").
func (b *Bot) BotLogin() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.appInfo == nil {
		return ""
	}
	return b.appInfo.Slug + "[bot]"
}

// InstallURL is where an organization owner installs the App on GitHub
// ("" until the App's credentials have been checked).
func (b *Bot) InstallURL() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.appInfo == nil || b.appInfo.HTMLURL == "" {
		return ""
	}
	return b.appInfo.HTMLURL + "/installations/new"
}

// LookupUser finds a GitHub user by login, as an organization's installation.
func (b *Bot) LookupUser(ctx context.Context, installationID int64, login string) (*github.User, error) {
	app, err := b.getApp(ctx, b.Settings())
	if err != nil {
		return nil, err
	}
	return app.Installation(installationID).UserByLogin(ctx, login)
}

func (b *Bot) botSlug() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.appInfo == nil {
		return ""
	}
	return b.appInfo.Slug
}

// DataDir is the directory the bot keeps its files in.
func (b *Bot) DataDir() string { return b.dataDir }

// SkillDir is where the active review skill lives.
func (b *Bot) SkillDir(st settings.Settings) string {
	if st.Review.SkillDir != "" {
		return st.Review.SkillDir
	}
	return filepath.Join(b.dataDir, "skill")
}

func (b *Bot) loadSkill(st settings.Settings) *skill.Skill {
	sk, err := skill.Load(b.SkillDir(st))
	if err != nil {
		return skill.Default()
	}
	return sk
}

// ---------- actions used by the web UI ----------

// refusal is a reason ReviewNow turned a request down, written for the person
// who asked. Any other error it returns is a failure (the database's, say),
// which isn't for showing on a pull request.
type refusal struct{ msg string }

func (r refusal) Error() string { return r.msg }

func refusef(format string, args ...any) error { return refusal{fmt.Sprintf(format, args...)} }

// ReviewNow queues an immediate review, ignoring debounce, drafts and skip flags.
// ReviewNow queues a manual review of a PR of accountID's (the account the
// caller checked the person may act for).
func (b *Bot) ReviewNow(repo string, number int, accountID int64) error {
	if b.Stopped() {
		return refusef("reviews are stopped for now (an administrator is about to restart the bot); ask again once they're back")
	}
	b.prMu.Lock()
	pr, err := b.store.GetPR(repo, number)
	if err != nil {
		b.prMu.Unlock()
		return err
	}
	if pr == nil || pr.AccountID != accountID {
		b.prMu.Unlock()
		return refusef("PR %s#%d is not tracked", repo, number)
	}
	if !pr.Open {
		// Its review would only be skipped as it starts.
		b.prMu.Unlock()
		return refusef("%s#%d is closed", repo, number)
	}
	if pr.Status == "reviewing" {
		b.prMu.Unlock()
		return refusef("a review of %s#%d is already in progress", repo, number)
	}
	if !allowedRepo(b.Settings(), repo) {
		b.prMu.Unlock()
		return refusef("%s is paused: the \"Only these orgs\" setting excludes its owner", repo)
	}
	// Unlike the per-PR round limit, the daily limit binds reviews asked for
	// by hand too: it's the administrator's, not the organization's.
	if q, full := b.dailyCapped(pr); full {
		b.prMu.Unlock()
		return refusal{dailyLimitError(q).Error()}
	}
	was := *pr
	pr.Status = "pending"
	pr.NotBefore = 0
	pr.Attempts = 0
	if err = b.store.SavePR(pr); err != nil {
		b.prMu.Unlock()
		return err
	}
	// Still under prMu: a request is made either before its repository is
	// switched off, and dropped, or after, and kept (see SetRepoEnabled).
	res := b.push(job{kind: jobReview, repo: repo, number: number, force: true, account: accountID, org: accountID, was: &was})
	b.prMu.Unlock()
	switch res {
	case alreadyQueued:
		return refusef("a review of %s#%d is already queued", repo, number)
	case queueFull:
		// The bot's state, not a reason to turn the request down: one from a
		// PR comment is tried again.
		return fmt.Errorf("the review queue is full; ask again in a moment")
	}
	b.logf("info", repo, number, "manual review requested")
	return nil
}

// baselines returns the PRs of accountID (or everyone, with
// store.AllAccounts) that were already open when their repository was first
// watched, where automatic reviews are on. They're as ReviewBaselines saves
// them: due for a review, unless the draft and skip label settings hold them.
func (b *Bot) baselines(accountID int64) ([]store.PR, error) {
	prs, err := b.store.BaselinePRs(accountID)
	if err != nil {
		return nil, err
	}
	st := b.Settings()
	orgs := map[int64]settings.Settings{} // read once each, as a backlog can be long
	var out []store.PR
	for _, pr := range prs {
		own, ok := orgs[pr.AccountID]
		if !ok {
			own = b.settingsFor(st, pr.AccountID)
			orgs[pr.AccountID] = own
		}
		if !allowedRepo(st, pr.Repo) || !own.Review.Enabled {
			continue
		}
		pr.ReviewedSHA, pr.NotBefore = "", 0
		b.recompute(&pr, own)
		out = append(out, pr)
	}
	return out, nil
}

// BaselineCount returns how many reviews ReviewBaselines would queue.
func (b *Bot) BaselineCount(accountID int64) (int, error) {
	prs, err := b.baselines(accountID)
	n := 0
	for _, pr := range prs {
		if pr.Status == "pending" {
			n++
		}
	}
	return n, err
}

// ReviewBaselines makes accountID's (or everyone's) baseline PRs due for an
// automatic review, as if Review.ReviewExisting had been on when their
// repository was first watched, and returns how many. Unlike ReviewNow, that
// keeps to the draft and skip label settings, and a PR past the daily limit
// waits for room.
func (b *Bot) ReviewBaselines(accountID int64) (int, error) {
	prs, err := b.queueBaselines(accountID)
	if err != nil {
		return 0, err
	}
	// Logged without prMu: a backlog can be long, and each entry is a write.
	// So under the account it was saved with, as the PR may have changed since.
	n := 0
	for _, pr := range prs {
		if pr.Status == "pending" {
			n++
			b.logAs(pr.AccountID, "info", pr.Repo, pr.Number, "review requested for a PR that was open before the repository was watched")
		}
	}
	b.kickDue()
	return n, nil
}

// queueBaselines saves, in one go, what ReviewBaselines changes.
func (b *Bot) queueBaselines(accountID int64) ([]store.PR, error) {
	b.prMu.Lock()
	defer b.prMu.Unlock()
	prs, err := b.baselines(accountID)
	if err != nil {
		return nil, err
	}
	return prs, b.store.SavePRs(prs)
}

// CheckReplies queues an immediate scan for replies/mentions on a PR of
// accountID's.
func (b *Bot) CheckReplies(repo string, number int, accountID int64) error {
	b.prMu.Lock()
	pr, err := b.store.GetPR(repo, number)
	b.prMu.Unlock()
	if err != nil || pr == nil || pr.AccountID != accountID {
		return fmt.Errorf("PR %s#%d is not tracked", repo, number)
	}
	b.enqueue(job{kind: jobReplies, repo: repo, number: number, org: pr.AccountID})
	return nil
}

// SetSkip stops or resumes automatic reviews of a PR of accountID's.
func (b *Bot) SetSkip(repo string, number int, accountID int64, skip bool) error {
	b.prMu.Lock()
	defer b.prMu.Unlock()
	pr, err := b.store.GetPR(repo, number)
	if err != nil || pr == nil || pr.AccountID != accountID {
		return fmt.Errorf("PR %s#%d is not tracked", repo, number)
	}
	pr.Skip = skip
	b.recompute(pr, b.SettingsFor(pr.AccountID))
	return b.store.SavePR(pr)
}

// SyncRepos refreshes the repository list from the App installations now.
func (b *Bot) SyncRepos(ctx context.Context) (int, error) {
	st := b.Settings()
	app, err := b.getApp(ctx, st)
	if err != nil {
		return 0, err
	}
	return b.syncRepos(ctx, st, app)
}

// TestGitHub checks App credentials and lists installations.
func (b *Bot) TestGitHub(ctx context.Context, st settings.Settings) (string, error) {
	app, err := github.NewApp(st.GitHub.AppID, st.GitHub.PrivateKey, st.GitHub.APIBaseURL)
	if err != nil {
		return "", err
	}
	info, err := app.Info(ctx)
	if err != nil {
		return "", err
	}
	insts, err := app.Installations(ctx)
	if err != nil {
		return "", err
	}
	if len(insts) == 0 {
		return fmt.Sprintf("Authenticated as %q (%s[bot]), but the App isn't installed anywhere yet. Install it on your org.", info.Name, info.Slug), nil
	}
	var parts []string
	for _, in := range insts {
		n := "?"
		if repos, err := app.Installation(in.ID).Repos(ctx); err == nil {
			n = fmt.Sprint(len(repos))
		}
		parts = append(parts, fmt.Sprintf("%s (%s repos)", in.Account.Login, n))
	}
	return fmt.Sprintf("Authenticated as %q (%s[bot]). Installed on: %s.", info.Name, info.Slug, strings.Join(parts, ", ")), nil
}
