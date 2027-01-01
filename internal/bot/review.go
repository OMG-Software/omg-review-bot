package bot

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/diff"
	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/llm"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
	"github.com/OMG-Software/omg-review-bot/internal/textutil"
)

// closedBeforeStart is what a queued comment says once its PR has closed.
const closedBeforeStart = "The pull request was closed before the review started."

// repoOffBeforeStart is what it says once its repository is switched off.
const repoOffBeforeStart = "The repository was turned off in the bot before the review started."

var errSkip = errors.New("review skipped")
var errAlreadyReviewed = errors.New("commit already reviewed")

// postReserve is the time a review's job keeps for posting what the model's
// work found: the work gives up this long before the job's own time ends.
// (A variable so a test can shorten it.)
var postReserve = 5 * time.Minute

// leaveReserve returns ctx with its deadline moved reserve earlier, for work
// that must leave time for what follows. A review that waited out several model
// timeouts is still worth posting, and a retry would pay for all of it again.
// What follows runs on ctx itself, so its deadline is the job's and the bot
// stopping reaches it. With no deadline, or no more time than the reserve, ctx
// is returned as it is: a job that short has no work to cut.
func leaveReserve(ctx context.Context, reserve time.Duration) (context.Context, context.CancelFunc) {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) > reserve {
		return context.WithDeadline(ctx, dl.Add(-reserve))
	}
	return ctx, func() {}
}

// Conservative estimate: code tokenizes denser than prose.
const charsPerToken = 3

type finding struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Severity string `json:"severity"`
	Title    string `json:"title"`
	Body     string `json:"body"`
	// Seen is the commit Line was last confirmed on, for a held finding,
	// and SeenPath the file's name there (Path may be a later name). Both
	// are stored with it, and never taken from a model's answer.
	Seen     string `json:"seen,omitempty"`
	SeenPath string `json:"seen_path,omitempty"`
	// Note: posted in the review's body, not on a line. A re-review sets it
	// on a serious finding outside the code changed since the last review
	// (see keepOutsideRank); like Seen, it's never taken from a model.
	Note bool `json:"note,omitempty"`
	// Repo: found by the pass over the code the change didn't change (see
	// blastPass), so Path is a repository path, kept as written rather than
	// matched onto a file of the diff, and the finding stands while that
	// file is in the repository, in the PR or not (see recheckHeld). Set by
	// the bot, never taken from a model.
	Repo bool `json:"repo,omitempty"`
	// Posted: already posted, in the body of an earlier review, and serious
	// enough to hold back approval. It has no thread, so it's kept with the
	// held findings and counts until a review finds it fixed.
	Posted bool `json:"posted,omitempty"`
	// Code is the line of code the finding was made on, where known, so a
	// check of a large file can tell that it's still there.
	Code string `json:"code,omitempty"`
	// OnPost is what becomes of a finding saved before the review that lists
	// it is posted, once that's known to have reached GitHub (see settleHeld).
	// "" means it stays held as it is. Set by the bot, never taken from a model.
	OnPost string `json:"on_post,omitempty"`
}

// The values of finding.OnPost.
const (
	onPostDrop    = "drop"    // it has a thread now, or doesn't hold back approval
	onPostNote    = "note"    // it's in the review's text, so it's kept as Posted
	onPostOutside = "outside" // the same, on a file the PR doesn't change (Repo)
)

// keepOutsideRank is the least severe level (as a rank) at which a
// re-review keeps a finding on code that didn't change since the last
// review, as a note in its body. Less severe ones are left out, so a push
// isn't answered with nitpicks on code it never touched; a P1 or P2 is
// worth hearing about wherever it is.
const keepOutsideRank = 2

type modelOutput struct {
	Summary  string    `json:"summary"`
	Comments []finding `json:"comments"`
}

var reviewSchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"summary", "comments"},
	"properties": map[string]any{
		"summary": map[string]any{"type": "string"},
		"comments": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"path", "line", "severity", "title", "body"},
				"properties": map[string]any{
					"path":     map[string]any{"type": "string"},
					"line":     map[string]any{"type": "integer"},
					"severity": map[string]any{"type": "string", "enum": severityIDs()},
					"title":    map[string]any{"type": "string"},
					"body":     map[string]any{"type": "string"},
				},
			},
		},
	},
}

func (b *Bot) handleReview(ctx context.Context, j job) {
	// However the job ends (reviewed, failed, or stopped by a limit), thread
	// replies that waited for it are let go, unless a review is still due.
	defer b.releaseReplies(j)
	// Before prMu: the queued comment may still be being posted.
	qn := b.takeQueued(ctx, j)
	covered, account, unsure := b.confirmLeft(ctx, j)
	if covered {
		b.closeQueued(qn, "This commit has already been reviewed.")
		// What that review found may mean an earlier approval doesn't stand.
		b.enqueue(job{kind: jobReplies, repo: j.repo, number: j.number, org: account})
		return
	}
	r, otherwise := b.startReview(ctx, j, qn, unsure)
	if r == nil {
		otherwise()
		return
	}
	b.setStep(ctx, r.pr, Progress{Phase: "Getting the diff ready"}, "Reviewing %s#%d", r.pr.Repo, r.pr.Number)
	fetchedPull, err := b.runReview(ctx, r, qn)
	var partial *partialReview
	if errors.As(err, &partial) {
		// Posted, with files left out: scheduled in settleReview, not a failure.
	} else if err != nil && superseded(ctx) {
		err = errSuperseded // whatever the cancelled calls failed with
	}
	b.settleReview(ctx, j, r, fetchedPull, err)
	if qn != nil && !qn.claimed {
		// The review stopped before it could take the comment over (GitHub
		// unreachable, say, or the PR closed); the status says whether it will
		// be retried.
		switch cur, getErr := b.store.GetPR(j.repo, j.number); {
		case errors.Is(err, errSkip):
			b.closeQueued(qn, closedBeforeStart)
		case errors.Is(err, errAlreadyReviewed):
			b.closeQueued(qn, "This commit has already been reviewed.")
		case getErr != nil:
			// Whether it will be retried isn't known, so it isn't said.
			b.closeQueued(qn, "The review couldn't start.")
		case cur != nil && cur.Status == "pending":
			b.closeQueued(qn, "The review couldn't start. It will be tried again automatically.")
		default:
			b.closeQueued(qn, "The review couldn't start. It won't be retried until the next push, or until someone asks for a review in the bot.")
		}
	}
}

// startedReview is a review recorded as under way: the PR as it was then, the
// settings that apply to it, and whether it was asked for by hand.
type startedReview struct {
	pr    *store.PR
	st    settings.Settings
	force bool
	// unsure is why it isn't known whether an earlier review reached GitHub.
	// This one then ends with it, before any of its work: the other may be the
	// review it would make.
	unsure error
}

// confirmLeft finds out, before j's review starts, whether an earlier review
// of its PR that the bot didn't hear back about reached GitHub (see
// confirmPosted): whether a limit is reached, or the PR is given up on, depends
// on it. covered reports that it's the review j is for, and account whose PR it
// is now: its name may have passed to another since j was queued.
func (b *Bot) confirmLeft(ctx context.Context, j job) (covered bool, account int64, err error) {
	defer b.recovered(j.repo, j.number, "looking for a posted review", &err)
	b.flushReviews()
	pr, err := b.store.GetPR(j.repo, j.number)
	if err != nil || pr == nil || !pr.Open || pr.Status == "reviewing" || j.force && pr.AccountID != j.account {
		return false, 0, nil // startReview says so
	}
	if rec, err := b.store.UnconfirmedReview(pr.AccountID, pr.Repo, pr.Number); err != nil || rec == nil {
		return false, 0, err
	}
	st, err := b.policySettings(b.Settings(), pr.AccountID)
	if err != nil || !allowedRepo(st, pr.Repo) {
		return false, 0, nil // so does it here
	}
	covered, err = b.confirmPosted(ctx, st, pr)
	return covered, pr.AccountID, err
}

// startReview decides whether j's review goes ahead, and records it as under
// way, with its attempt counted, before any of its work is done. With no
// review, it returns nil and what is left to do instead (comments to edit or
// post), which mustn't hold prMu. unsure is confirmLeft's error: whether the PR
// is at a limit isn't known then either.
func (b *Bot) startReview(ctx context.Context, j job, qn *queuedNotice, unsure error) (r *startedReview, otherwise func()) {
	b.prMu.Lock()
	defer b.prMu.Unlock()
	pr, err := b.store.GetPR(j.repo, j.number)
	manualRetry := pr != nil && pr.Status == "pending" && pr.ForceRetry
	force := j.force || manualRetry
	waiting := !j.force && manualRetry && pr.NotBefore > time.Now().Unix()
	var st settings.Settings
	policyErr := false
	if err == nil && pr != nil {
		if st, err = b.policySettings(b.Settings(), pr.AccountID); err != nil {
			// Not reviewed with the wrong policy. enqueueDue tries again, but
			// not a manual review if automatic ones are off: that's retried
			// here.
			policyErr = true
			b.logf("warn", pr.Repo, pr.Number, "review postponed: couldn't read the organization's policy: %v", err)
			if j.force && pr.AccountID == j.account {
				b.retryForced(j, qn)
			}
		}
	}
	// Queued just as its repository was switched off (see dropRepoReviews).
	off := err == nil && pr != nil && !force && b.reviewsOff(pr)
	if err != nil || pr == nil || !pr.Open || pr.Status == "reviewing" || waiting || off || !allowedRepo(st, pr.Repo) ||
		(j.force && pr.AccountID != j.account) || // the name passed to another account since it was asked for
		(!force && (pr.Status != "pending" || !st.Review.Enabled)) {
		// A review postponed by a policy error is queued again and edits the
		// same comment, and one already under way owns it. Every other way of
		// ending here is final for this job, so the comment says so.
		switch {
		case pr == nil:
			// Unreadable or no longer tracked. If it's due again once it can be
			// read, the new queued comment reuses this one.
			return nil, func() {
				b.closeQueued(qn, "The review couldn't start: the bot couldn't read this pull request's record.")
			}
		case pr.Status == "reviewing" || waiting:
		case policyErr && pr.Open && allowedRepo(st, pr.Repo) &&
			((j.force && pr.AccountID == j.account) || // retryForced queues it again
				(!j.force && pr.Status == "pending")): // enqueueDue does, once the policy reads
		default:
			return nil, func() { b.closeQueued(qn, notReviewedReason(st, pr, j, off)) }
		}
		return nil, func() {}
	}
	if !force && unsure == nil { // a review asked for by hand goes past the limit
		if rounds, over := b.overRoundLimit(pr, st); over {
			pr.Status = "limit"
			_ = b.store.SavePR(pr)
			b.logf("info", pr.Repo, pr.Number, "not reviewing %s: the bot has reviewed this PR %d times, its limit", short(pr.HeadSHA), rounds)
			return nil, func() {
				b.closeQueued(qn, "This pull request has reached the most reviews the bot posts automatically.")
				b.announceLimit(ctx, st, pr, rounds)
				// An approval of an earlier commit doesn't stand for this one
				// (see syncApproval).
				b.enqueue(job{kind: jobReplies, repo: pr.Repo, number: pr.Number, org: pr.AccountID})
			}
		}
	}
	if q, full := b.dailyCapped(pr); full && unsure == nil {
		if force {
			// Held, a review asked for by hand stays one: it runs once
			// released, even with automatic reviews off.
			pr.ForceRetry = true
		}
		b.holdForDailyLimit(pr, q)
		return nil, func() {
			b.closeQueued(qn, "This organization has reached its daily review limit. The review will run automatically once there's room.")
			b.announceDailyLimit(ctx, st, pr, q)
		}
	}
	if until, paused := b.reviewPaused(st, pr.AccountID); paused {
		// Every model is on an account at its usage limit: no request is sent,
		// and this isn't an attempt. It runs again once the pause ends.
		b.deferForPause(pr, force, until)
		_ = b.store.SavePR(pr)
		return nil, func() {
			b.closeQueued(qn, "The model's usage limit is reached. The review will run automatically once it lifts.")
			b.kickDue()
		}
	}
	pr.Status = "reviewing"
	pr.LastError = ""
	pr.HeldAt = 0 // any place the daily limit kept for it is taken now
	countAttempt(pr)
	// Recorded, so a review asked for by hand is still one if the bot stops.
	pr.ForceRetry = force
	if force {
		pr.ReviewAfter, err = b.store.LastReviewID(pr.AccountID, pr.Repo, pr.Number)
	}
	if err == nil {
		err = b.store.SavePR(pr)
	}
	if err != nil {
		// Unrecorded, it would be reviewed again and again, each time at the
		// model's cost. The stored PR is as it was, so it's still due.
		b.storeFailed("review start", err)
		return nil, func() {
			if j.force {
				b.closeQueued(qn, "The review couldn't start: the bot couldn't record it. Please ask again later.")
				return
			}
			b.closeQueued(qn, "The review couldn't start: the bot couldn't record it. It will be tried again automatically.")
		}
	}
	b.storeWrote()
	return &startedReview{pr: pr, st: st, force: force, unsure: unsure}, nil
}

// runReview does the work of a started review. A panic in it is the review's
// failure, so how it ended is still recorded.
func (b *Bot) runReview(ctx context.Context, r *startedReview, qn *queuedNotice) (fetched *github.PullRequest, err error) {
	defer b.recovered(r.pr.Repo, r.pr.Number, "the review", &err)
	if r.unsure != nil {
		return nil, r.unsure
	}
	return b.reviewPR(ctx, r.st, r.pr, qn, r.force)
}

// settleReview records how the review r ended: err is what it failed with (or
// how else it ended), and fetchedPull the PR as it was fetched for it.
func (b *Bot) settleReview(ctx context.Context, j job, r *startedReview, fetchedPull *github.PullRequest, err error) {
	pr, st, force := r.pr, r.st, r.force
	gaveUp := false
	defer func() { // once prMu is free
		if gaveUp {
			// An approval of an earlier commit doesn't stand for the one that
			// couldn't be reviewed (see syncApproval).
			b.enqueue(job{kind: jobReplies, repo: pr.Repo, number: pr.Number, org: pr.AccountID})
		}
	}()
	b.prMu.Lock()
	defer b.prMu.Unlock()
	cur, _ := b.store.GetPR(j.repo, j.number)
	if cur == nil || cur.AccountID != pr.AccountID {
		// Gone, or the name passed to another account while reviewing: this
		// result isn't that PR's. (If it only couldn't be read, it's still
		// "reviewing", and settleLeftReviews finds it.)
		return
	}
	var partial *partialReview
	if !errors.As(err, &partial) && err != nil && stopping(ctx) {
		// The bot is stopping. Not a failure: the review starts again when the
		// bot does, unless Shutdown has put it back already.
		if cur.Status == "reviewing" {
			b.putBack(cur)
			b.saveOutcome(cur)
		}
		return
	}
	defer b.clearInterrupted(cur)
	// Its repository was switched off meanwhile: no further review is made on
	// the strength of this request (see store.SetRepoEnabled).
	force = force && cur.ForceRetry
	closed := false
	cur.Status = "" // leave "reviewing" so recompute can decide
	cur.ForceRetry = false
	switch {
	case errors.Is(err, errSkip):
		uncountAttempt(cur)
		if closed = fetchedPull != nil && b.closedSince(j, cur, fetchedPull); closed {
			// Merged or closed, before a poll or webhook said so. Left open, it
			// would be due, and queued again, until one did.
			cur.Open, cur.GHUpdatedAt = false, fetchedPull.UpdatedAt
		}
		b.recompute(cur, st)
	case errors.Is(err, errSuperseded):
		// Not a failure: the new commit is due (after its debounce), and a
		// review asked for by hand is still asked for.
		uncountAttempt(cur)
		cur.ForceRetry = force && cur.Open
		b.recompute(cur, st)
		b.logf("info", cur.Repo, cur.Number, "review stopped: a newer commit (%s) was pushed", short(cur.HeadSHA))
	case partial != nil:
		// Posted, but not all of it reviewed. Not a failure, so no attempt is
		// counted and the PR is not in error. ReviewedSHA stays where it is (it
		// is cleared if it is this head, as for a review asked for by hand), so
		// the head is still due: the next review covers what this one left out.
		b.syncHead(cur, pr, fetchedPull)
		if cur.ReviewedSHA == fetchedPull.Head.SHA {
			cur.ReviewedSHA = ""
		}
		cur.Attempts, cur.LastError = 0, ""
		// A review asked for by hand stays one until it has covered every
		// file, even with automatic reviews off; its follow-up still covers
		// only what it left out (see reviewPR).
		cur.ForceRetry = force && cur.Open
		b.recompute(cur, st)
		// A part stopped by a usage limit: the follow-up waits for the pause.
		due := time.Now().Add(partialRetryWait)
		if until, ok := pauseUntil(partial.cause); ok && until.After(due) {
			due = until.Add(time.Second)
		}
		// A push during the review set its own quiet period: the later wins.
		if cur.Status == "pending" && due.Unix() > cur.NotBefore {
			cur.NotBefore = due.Unix()
		}
		b.logf("warn", cur.Repo, cur.Number, "partial review posted, the follow-up is due in %s: %v", time.Until(due).Round(time.Second), partial)
	case isPause(err):
		// A usage limit, not a failure of this review: no attempt is counted,
		// and the review is due again when the account's pause ends.
		until, _ := pauseUntil(err)
		uncountAttempt(cur)
		cur.ForceRetry = force && cur.Open
		b.deferForPause(cur, force, until)
	case errors.Is(err, errNotRecorded):
		// The store's failure, not this review's, and it cost no model call.
		uncountAttempt(cur)
		cur.ForceRetry = force && cur.Open
		b.recompute(cur, st)
		cur.LastError = errNotRecorded.Error()
	case err != nil && !errors.Is(err, errAlreadyReviewed):
		if failAttempt(cur, force, err.Error()) {
			b.logf("warn", cur.Repo, cur.Number, "review failed (attempt %d/%d, will retry): %v", cur.Attempts, maxAttempts, err)
		} else {
			gaveUp = true
			b.logf("error", cur.Repo, cur.Number, "review failed after %d attempts: %v", cur.Attempts, err)
		}
	default:
		head := fetchedPull.Head.SHA
		b.syncHead(cur, pr, fetchedPull)
		cur.ReviewedSHA = head
		if base := fetchedPull.Base.Ref; cur.BaseRef != "" && cur.BaseRef != base {
			if newerOnGitHub(cur.GHUpdatedAt, fetchedPull.UpdatedAt) {
				cur.ReviewedSHA = "" // moved to another base meanwhile: due again
			} else {
				cur.BaseRef = base // the tracker hasn't caught up with the review
			}
		}
		cur.Attempts = 0
		cur.LastError = ""
		cur.Status = "reviewed"
		b.recompute(cur, st) // the head may have moved while we were reviewing
	}
	if b.saveOutcome(cur) && closed {
		b.prClosed(cur) // else settleLeftReviews does, once it's saved
	}
	// The run loop may be asleep until a deadline worked out before this
	// one (a retry, say) existed.
	b.kickDue()
}

// closedSince reports whether fetched, which found the PR closed, is newer than
// cur, the PR as stored now. GitHub's times are to the second, so one equal to
// cur's only counts if no poll or webhook saved the PR during the review, j's:
// a reopen in the same second would carry it too. If that leaves a closed PR
// open, it's still due, and its next review fetches it again.
func (b *Bot) closedSince(j job, cur *store.PR, fetched *github.PullRequest) bool {
	b.mu.Lock()
	run := b.runs[prKey(j)]
	saved := run != nil && run.saved
	b.mu.Unlock()
	if saved {
		return newerOnGitHub(fetched.UpdatedAt, cur.GHUpdatedAt)
	}
	return !newerOnGitHub(cur.GHUpdatedAt, fetched.UpdatedAt)
}

// syncHead moves the stored PR cur to the head the review fetched, when the
// fetch is newer than what a poll or webhook stored meanwhile (pr is the PR as
// the review started).
func (b *Bot) syncHead(cur, pr *store.PR, fetched *github.PullRequest) {
	head := fetched.Head.SHA
	if cur.HeadSHA != head && cur.HeadSHA == pr.HeadSHA &&
		(cur.GHUpdatedAt == pr.GHUpdatedAt || newerOnGitHub(fetched.UpdatedAt, cur.GHUpdatedAt)) {
		// A poll or webhook may have updated PR metadata for the old head.
		// Only replace that head if the worker has a newer snapshot.
		cur.HeadSHA, cur.GHUpdatedAt = head, fetched.UpdatedAt
	}
}

// notReviewedReason says why a queued review didn't run, for its comment. off:
// its repository is switched off.
func notReviewedReason(st settings.Settings, pr *store.PR, j job, off bool) string {
	switch {
	case !pr.Open:
		return closedBeforeStart
	case !allowedRepo(st, pr.Repo):
		return "The repository is paused, so it isn't reviewed."
	case off:
		return repoOffBeforeStart
	case j.force && pr.AccountID != j.account:
		return "The pull request now belongs to another organization."
	case !st.Review.Enabled && !j.force:
		return "Automatic reviews were turned off before the review started."
	}
	return "This commit doesn't need a review any more."
}

// retryForced queues a manual review again once its organization's policy
// couldn't be read, waiting twice as long each time, up to half an hour. qn is
// its queued comment.
func (b *Bot) retryForced(j job, qn *queuedNotice) {
	j.tries++
	wait := b.policyRetry
	for i := 1; i < j.tries && wait < 30*time.Minute; i++ {
		wait *= 2
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requeueForced(j, min(wait, 30*time.Minute), qn)
}

// requeueForced queues manual review j after wait, and keeps trying while
// the queue is full, so the request isn't dropped, unless dropReview cancels
// it. qn is the comment that still says it's queued, if any. The caller holds mu.
func (b *Bot) requeueForced(j job, wait time.Duration, qn *queuedNotice) {
	r := &forcedRetry{j: j, qn: qn}
	b.retrying[j.key()] = r // in place of an earlier one: one review is enough
	time.AfterFunc(wait, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.retrying[j.key()] != r {
			return
		}
		delete(b.retrying, j.key())
		if b.pushLocked(j) == queueFull {
			b.requeueForced(j, wait, r.qn)
		}
	})
}

// forcedRetry is a manual review to be queued again after a wait.
type forcedRetry struct {
	j  job
	qn *queuedNotice // its queued comment; nil if it has none, or a later review has it
}

// announceReview posts the review-started notice (see announceNotice).
func (b *Bot) announceReview(ctx context.Context, cl *github.Client, pr *store.PR, n reviewNotice) int64 {
	return b.announceNotice(ctx, cl, pr, n.startedBody())
}

// announceNotice posts the PR's review notice, or, when it already has one
// (from an earlier commit's review, a retry, or a review cut short by a
// restart), edits that one to body. One comment per PR, kept current, rather
// than one per review piling up, or one left saying a review is queued or
// under way. It returns the comment's ID (0 if it couldn't be posted).
func (b *Bot) announceNotice(ctx context.Context, cl *github.Client, pr *store.PR, body string) int64 {
	cs, err := cl.IssueComments(ctx, pr.Repo, pr.Number)
	if err != nil {
		// This commit may have a notice already (from before a restart), and
		// a second would leave that one saying a review is under way. The
		// review goes ahead without one.
		b.logf("warn", pr.Repo, pr.Number, "could not check for an earlier review notice, so none is posted: %v", err)
		return 0
	}
	if id := findNotice(cs, b.BotLogin()); id != 0 {
		// Even if it can't be edited now, it's the PR's notice: a second
		// one would leave this one behind, never updated again.
		// The edit when the review ends tries again.
		if err := cl.UpdateIssueComment(ctx, pr.Repo, id, body); err != nil {
			b.logf("warn", pr.Repo, pr.Number, "could not update the review notice: %v", err)
		}
		return id
	}
	c, err := cl.CreateIssueComment(ctx, pr.Repo, pr.Number, body)
	if err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not post the review notice: %v", err)
		return 0
	}
	return c.ID
}

// overRoundLimit reports how many reviews the bot has posted on the PR, and
// whether that's as many as it may post automatically. If they can't be
// counted, it isn't over: a review too many beats a PR never reviewed.
func (b *Bot) overRoundLimit(pr *store.PR, st settings.Settings) (rounds int, over bool) {
	rounds, err := b.store.PostedReviews(pr.AccountID, pr.Repo, pr.Number)
	if err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not count the bot's reviews of this PR: %v", err)
		return 0, false
	}
	return rounds, rounds >= st.Review.MaxRounds
}

// announceLimit posts the review-limit notice, once per limit: a limit that
// is raised and reached again gets a notice of its own.
func (b *Bot) announceLimit(ctx context.Context, st settings.Settings, pr *store.PR, rounds int) {
	app, err := b.getApp(ctx, st)
	if err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not post the review-limit comment: %v", err)
		return
	}
	cl := app.Installation(pr.InstallationID)
	cs, err := cl.IssueComments(ctx, pr.Repo, pr.Number)
	if err != nil {
		// Without the list, a second notice could be posted; leave it out.
		b.logf("warn", pr.Repo, pr.Number, "could not check for an earlier review-limit comment, so none is posted: %v", err)
		return
	}
	marker := limitMarker(st.Review.MaxRounds)
	for _, c := range cs {
		if strings.EqualFold(c.User.Login, b.BotLogin()) && strings.Contains(c.Body, marker) {
			return
		}
	}
	if _, err := cl.CreateIssueComment(ctx, pr.Repo, pr.Number, limitBody(rounds, st.Review.MaxRounds)); err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not post the review-limit comment: %v", err)
	}
}

// updateNotice edits the review notice, even if the review was cancelled.
func (b *Bot) updateNotice(cl *github.Client, pr *store.PR, id int64, body string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := cl.UpdateIssueComment(ctx, pr.Repo, id, body); err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not update the review notice: %v", err)
	}
}

type batch struct {
	text  string
	paths []string
	files string            // full contents of the part's changed files, where they fit
	spans map[string][]span // the new-file lines of each file's hunks the part shows
}

type plan struct {
	files    map[string]*diff.File
	batches  []batch
	skipped  []string // for the review's text: each file left out, and why
	reviewed int
	// left is the files left out, for the record: the next review covers them,
	// and those that hold back approval are why this one can't approve.
	// Deleted files, and emptied ones, aren't in it: there's nothing to show.
	left []store.SkippedFile
}

// skip leaves path out of the plan. holds: nobody chose to leave it out, so
// the review can't approve.
func (p *plan) skip(path, why string, holds bool) {
	p.skipped = append(p.skipped, path+" ("+why+")")
	p.left = append(p.left, store.SkippedFile{Path: path, Holds: holds})
}

// maxPartChars is the most diff one part carries, however much room the model
// has. A model asked for everything wrong with 250,000 characters of diff in
// one answer looks at each piece less closely than one asked about a quarter
// of it: on a 10,000-line pull request, two parts were reviewed once each and
// came back clean. Smaller parts cost more requests, but only for a pull
// request this big. A single hunk, or a file that has to be one, can still be
// larger (up to the budget).
const maxPartChars = 120_000

// buildPlan filters the PR files and packs their annotated hunks into
// batches that each fit the model's context budget (in characters), and
// maxPartChars.
func buildPlan(st settings.Settings, files []github.PRFile, budget int) plan {
	p := plan{files: map[string]*diff.File{}}
	soft := min(budget, maxPartChars) // where a part is closed and the next one starts
	ignore := compileGlobs(st.Review.IgnorePatterns)
	type unit struct {
		path, text string
		spans      []span
	}
	var units []unit
	for _, f := range files {
		switch {
		case f.Status == "removed":
			p.skipped = append(p.skipped, f.Filename+" (deleted)")
			continue
		case matchAny(ignore, f.Filename):
			p.skip(f.Filename, "ignored by pattern", false)
			continue
		case f.Patch == "":
			why := f.NoDiff
			if why == "" {
				why = "binary or too large for a diff"
			}
			// Unchanged: renamed, or given other permissions. An image or a
			// font holds nothing a model could review.
			p.skip(f.Filename, why, why != noDiffUnchanged && !(why == noDiffBinary && isMedia(f.Filename)))
			continue
		case p.reviewed >= st.Review.MaxFiles:
			p.skip(f.Filename, noDiffLimit, true)
			continue
		}
		df := diff.Parse(f.Filename, f.Patch)
		if df.Empty() {
			// Only lines removed, with no line left beside them to comment on.
			p.skipped = append(p.skipped, f.Filename+" (only lines removed)")
			continue
		}
		p.files[f.Filename] = df
		p.reviewed++
		header := fmt.Sprintf("### File: %s (%s, +%d -%d)\n", f.Filename, f.Status, f.Additions, f.Deletions)
		if f.PreviousFilename != "" {
			header = fmt.Sprintf("### File: %s (renamed from %s, +%d -%d)\n", f.Filename, f.PreviousFilename, f.Additions, f.Deletions)
		}
		cur, has := header, false
		var spans []span
		whole := true
		const continued = "(continued)\n"
		for i := range df.Hunks {
			pieces, all := splitHunk(df.Hunks[i], budget-len(header)-len(continued))
			whole = whole && all
			for _, h := range pieces {
				ht := h.Render()
				if has && len(cur)+len(ht) > soft {
					units = append(units, unit{f.Filename, cur, spans})
					cur, has, spans = header+continued, false, nil
				}
				cur += ht
				has = true
				if sp, ok := hunkSpan(h); ok {
					spans = append(spans, sp)
				}
			}
		}
		if !whole {
			p.skip(f.Filename, "in part: a line is too long to show whole", true)
		}
		if has {
			units = append(units, unit{f.Filename, cur, spans})
		}
	}
	var cur batch
	for _, u := range units {
		if cur.text != "" && len(cur.text)+len(u.text) > soft {
			p.batches = append(p.batches, cur)
			cur = batch{}
		}
		cur.text += u.text + "\n"
		if len(cur.paths) == 0 || cur.paths[len(cur.paths)-1] != u.path {
			cur.paths = append(cur.paths, u.path)
		}
		if cur.spans == nil {
			cur.spans = map[string][]span{}
		}
		cur.spans[u.path] = append(cur.spans[u.path], u.spans...)
	}
	if cur.text != "" {
		p.batches = append(p.batches, cur)
	}
	// The files that hold back approval are named first: the list in the
	// review's text ends somewhere.
	held := map[string]bool{}
	for _, f := range p.left {
		held[f.Path] = held[f.Path] || f.Holds
	}
	sort.SliceStable(p.skipped, func(i, j int) bool {
		name := func(s string) string { return s[:strings.LastIndex(s, " (")] }
		return held[name(p.skipped[i])] && !held[name(p.skipped[j])]
	})
	return p
}

// splitHunk cuts a hunk into pieces that each render to at most room
// characters, between lines. whole is false when one line alone is longer:
// it's cut, and says so.
func splitHunk(h diff.Hunk, room int) (pieces []diff.Hunk, whole bool) {
	if len(h.Render()) <= room {
		return []diff.Hunk{h}, true
	}
	whole = true
	cur, size := diff.Hunk{Header: h.Header}, len(h.Header)+1
	for _, l := range h.Lines {
		n := len(l.Render())
		if most := room - len(h.Header) - 1; n > most {
			const note = " (the rest of this line is not shown)"
			l.Text = textutil.Truncate(l.Text, max(0, len(l.Text)-(n-most)-len(note)-len("…"))) + note
			if n = len(l.Render()); n > most { // escapes make a line longer than its text
				l.Text = note
				n = len(l.Render())
			}
			whole = false
		}
		if len(cur.Lines) > 0 && size+n > room {
			pieces = append(pieces, cur)
			cur, size = diff.Hunk{Header: h.Header}, len(h.Header)+1
		}
		cur.Lines = append(cur.Lines, l)
		size += n
	}
	return append(pieces, cur), whole
}

// addFileContents gives each part the full contents of its changed files at
// head, as far as they fit in the part's budget beside its diff, so the
// model sees the code around each hunk, not just the hunk. Added files are
// left out: their diff is the whole file. It returns the paths sent.
func (b *Bot) addFileContents(ctx context.Context, rt *repoTools, p *plan, files []github.PRFile, budget int) []string {
	added := map[string]bool{}
	for _, f := range files {
		added[f.Filename] = f.Status == "added"
	}
	var sent []string
	for i := range p.batches {
		bt := &p.batches[i]
		for _, path := range bt.paths {
			room := budget - len(bt.text) - len(bt.files)
			if room < 1000 {
				break
			}
			if added[path] {
				continue
			}
			// A clone knows each file's size, so one that can't fit isn't read.
			if size, ok := rt.knownSize(ctx, rt.head, path); ok && size >= room {
				continue
			}
			content, err := rt.file(ctx, rt.head, path)
			// Numbering only lengthens a file, so one that doesn't fit as it
			// is isn't numbered just to be thrown away.
			if err != nil || len(content) >= room || isBinary(content) {
				continue
			}
			block := fmt.Sprintf("### Full file: %s\n```\n%s```\n\n", path, numberedFile(content))
			if len(block) > room {
				continue
			}
			bt.files += block
			sent = append(sent, path)
		}
	}
	return sent
}

// maxFindPasses bounds how often one part is reviewed again for findings
// the earlier passes missed.
const maxFindPasses = 5

// findingLine names a finding for the "already reported" list.
func findingLine(f finding) string {
	return fmt.Sprintf("%s:%d [%s] %s", f.Path, f.Line, f.Severity, textutil.Truncate(f.Title, 160))
}

// reviewablePaths lists the PR files the model will actually see, which
// decides the language-specific skill references to include.
func reviewablePaths(st settings.Settings, files []github.PRFile) []string {
	ignore := compileGlobs(st.Review.IgnorePatterns)
	paths := []string{} // non-nil: an empty list means "no languages", not "all"
	for _, f := range files {
		if f.Status != "removed" && f.Patch != "" && !matchAny(ignore, f.Filename) {
			paths = append(paths, f.Filename)
		}
	}
	return paths
}

func listOrNone(ss []string) string {
	if len(ss) == 0 {
		return "(none)"
	}
	return strings.Join(ss, ", ")
}

// reviewPR fetches the current PR and reviews it. Automatic reviews skip an
// already reviewed head and return the fetch so the tracker can catch up.
// qn is the review's queued comment (nil if none): reviewPR claims it once it
// can see the review through, and turns it into the review notice.
func (b *Bot) reviewPR(ctx context.Context, st settings.Settings, pr *store.PR, qn *queuedNotice, force bool) (reviewed *github.PullRequest, err error) {
	// The work below gives up postReserve before the review's time ends (see
	// reviewTime); posting what it found uses postCtx, the job's own context.
	postCtx := ctx
	ctx, stop := reviewTime(postCtx, 1) // more once it's known how many parts there are
	defer stop()
	app, err := b.getApp(ctx, st)
	if err != nil {
		return nil, err
	}
	cl := app.Installation(pr.InstallationID)
	gp, err := cl.Pull(ctx, pr.Repo, pr.Number)
	if err != nil {
		return nil, fmt.Errorf("fetch PR: %w", err)
	}
	if gp.State != "open" {
		return gp, errSkip // with the fetch, so settleReview records it's closed
	}
	head := gp.Head.SHA
	if head == "" {
		return nil, errors.New("fetched PR has no head SHA")
	}
	if head != pr.HeadSHA && newerOnGitHub(pr.GHUpdatedAt, gp.UpdatedAt) {
		return nil, fmt.Errorf("fetched PR head %s is older than the tracked head %s", short(head), short(pr.HeadSHA))
	}
	if !force && head == pr.ReviewedSHA {
		b.logf("info", pr.Repo, pr.Number, "skipping automatic review of %s: commit already reviewed", short(head))
		return gp, errAlreadyReviewed
	}
	// From here a push to the PR stops this review (see supersede).
	if err := b.trackHead(pr, head, gp.UpdatedAt); err != nil {
		return nil, err
	}
	sk := b.loadSkill(st)
	// The organization's own models if it has them, else the instance's.
	if st, err = b.modelSettings(st, pr.AccountID); err != nil {
		return nil, err
	}
	lcs, err := b.reviewClients(st, pr)
	if err != nil {
		return nil, err
	}
	// Fix checks and the overall summary are single calls: with several
	// models reviewing, they go to the first, failing over to the next.
	aux := lcs[0]
	if len(lcs) > 1 {
		if aux, err = b.chatClient(st, pr); err != nil {
			return nil, err
		}
	}

	rec := &store.Review{Repo: pr.Repo, Number: pr.Number, HeadSHA: head, Model: labels(lcs), Skill: sk.Name,
		Status: "running", StartedAt: time.Now().Unix(), AccountID: pr.AccountID, OwnModel: st.OwnModels != 0, BaseRef: gp.Base.Ref}
	if rec.ID, err = b.store.CreateReview(rec); err != nil {
		b.storeFailed("review record", err)
		return nil, fmt.Errorf("%w: %v", errNotRecorded, err)
	}
	tag := callTag{kind: store.CallReview, accountID: pr.AccountID, reviewID: rec.ID}
	ctx = withCallTag(ctx, tag)
	notice := reviewNotice{head: head, model: rec.Model, skill: sk.Name, started: time.Unix(rec.StartedAt, 0)}
	// A re-review is any review once the bot has posted one: a stopped or failed
	// review posted nothing, so the next is still called a review, not a re-review.
	// Known before the notice goes up, so every edit of it uses the same name.
	//
	// lastPosted is the commit of that review, the one a re-review counts from.
	// It isn't pr.ReviewedSHA: that also moves on for a run with nothing to
	// review, which posts nothing, so after review A, a push B with nothing
	// reviewable and a push C, C is compared with A, not B.
	//
	// lastUnreviewed is what that review did not reach, if it was a partial
	// one (see partialReview), lastSecond what it had no time to look at again,
	// and lastLeft what it left out besides: this review covers those files too.
	//
	// A review made against another base branch looked at another change, and
	// one of a list of files that GitHub cut short doesn't know which it
	// missed. So does one from before these were recorded (its BaseRef is
	// empty). After one of those, this one covers everything: startOver.
	var lastPosted string
	var lastUnreviewed, lastSecond, lastLeft []string
	startOver := false
	if rv, err := b.store.LatestPostedReview(pr.AccountID, pr.Repo, pr.Number); err == nil && rv != nil {
		notice.rereview, lastPosted, lastUnreviewed, lastSecond = true, rv.HeadSHA, rv.Unreviewed, rv.SecondLook
		startOver = rv.BaseRef != gp.Base.Ref || slices.Contains(rv.Skipped, unlistedFiles)
		for _, f := range rv.Skipped {
			lastLeft = append(lastLeft, f.Path)
		}
	}
	var noticeID int64
	if qn != nil {
		noticeID, qn.claimed = qn.id, true // from here on, the deferred edit below keeps it current
	}
	var raw strings.Builder
	unheard := false // posting it broke off, so GitHub may have it or not
	defer func() {
		// The job's context says whether a push stopped it. ctx, the model
		// work's, may have reached its own deadline (see leaveReserve) before
		// the push cancelled the job, and then its cause is the deadline's.
		var part *partialReview
		if errors.As(err, &part) {
			// Posted, with files left out: not a failure.
		} else if err != nil && superseded(postCtx) {
			err = errSuperseded // not what the cancelled calls failed with
		}
		switch {
		case noticeID == 0:
		case part != nil:
			b.updateNotice(cl, pr, noticeID, notice.partialBody(rec.URL, part))
		case err == nil && rec.Status == "nothing to review":
			b.updateNotice(cl, pr, noticeID, notice.nothingBody())
		case err == nil:
			// So the notice doesn't go on saying a review is under way. A push
			// that came while it ran didn't stop it (see supersede); say so.
			// The PR as stored now names the commit that follows.
			newHead := ""
			if cur, _ := b.store.GetPR(pr.Repo, pr.Number); cur != nil && cur.AccountID == pr.AccountID && cur.HeadSHA != head {
				newHead = cur.HeadSHA
			}
			b.updateNotice(cl, pr, noticeID, notice.postedBody(rec.URL, newHead))
		case errors.Is(err, errSkip):
			// Not returned once the notice is up today, but if it ever is,
			// the notice shouldn't stay "under way" either.
			b.updateNotice(cl, pr, noticeID, notice.skippedBody())
		case errors.Is(err, errSuperseded):
			// The push is saved before it stops the review (see applyPull), so
			// the PR as stored now names the commit that replaces this one.
			newHead := ""
			if cur, _ := b.store.GetPR(pr.Repo, pr.Number); cur != nil && cur.AccountID == pr.AccountID {
				newHead = cur.HeadSHA
			}
			b.updateNotice(cl, pr, noticeID, notice.supersededBody(newHead))
		case isPause(err):
			until, _ := pauseUntil(err)
			b.updateNotice(cl, pr, noticeID, notice.pausedBody(until))
		default:
			// Same count handleReview uses to decide on a retry, from the PR
			// as stored now: pr is from before the fetch, and a push since
			// may have changed the head the attempts are counted against.
			// This attempt was counted as the review started.
			attempts := 1
			if cur, _ := b.store.GetPR(pr.Repo, pr.Number); cur != nil && cur.AttemptSHA == cur.HeadSHA {
				attempts = max(cur.Attempts, 1)
			}
			b.updateNotice(cl, pr, noticeID, notice.failedBody(attempts < maxAttempts))
		}
		rec.FinishedAt = time.Now().Unix()
		rec.Raw = textutil.Truncate(raw.String(), 500_000)
		switch {
		case part != nil:
			// rec is the posted review, its error and files set above.
		case unheard:
			// The next review of the PR looks for it on GitHub first.
			rec.Status, rec.Error = store.ReviewUnconfirmed, "It isn't known yet whether GitHub took this review: "+err.Error()
		case errors.Is(err, errSkip):
			rec.Status = "skipped"
		case errors.Is(err, errSuperseded):
			rec.Status, rec.Error = "skipped", "Stopped: a newer commit was pushed."
		case isPause(err):
			// Not a failure: the review waits for the limit to lift and is
			// tried again, so it isn't counted as an error.
			until, _ := pauseUntil(err)
			rec.Status, rec.Error = "skipped", pausedLine(until)
		case err != nil:
			rec.Status, rec.Error = "error", err.Error()
		}
		b.saveReview(rec)
	}()
	defer b.recovered(pr.Repo, pr.Number, "the review", &err) // before the above, which then sees the error

	files, err := b.pullFiles(ctx, cl, pr, gp)
	if err != nil {
		return nil, err
	}
	b.fillPatches(ctx, cl, st, pr, files, gp.Base.SHA, head)
	login := b.BotLogin()
	found, err := b.loadThreads(ctx, cl, pr, login)
	if err != nil {
		return nil, err
	}
	threads, threadsKnown := found.threads, found.known
	noteReplies(threads, found.comments, login)

	// Context budget: the skill gets up to 35% of the input window and the
	// diff gets what's left after the system prompt and PR header.
	totalChars := (st.LLM.ContextTokens - st.LLM.MaxOutputTokens - 256) * charsPerToken
	// The project's own docs come from the base commit: a PR can't change the rules it is judged by.
	changedPaths := make([]string, 0, len(files))
	for _, f := range files {
		changedPaths = append(changedPaths, f.Filename)
	}
	baseRef := gp.Base.SHA
	if baseRef == "" {
		baseRef = gp.Base.Ref
	}
	guide, docsUsed := b.guidelinesFor(ctx, st, cl, pr.Repo, pr.Number, baseRef,
		fmt.Sprintf("%s at %s", gp.Base.Ref, short(baseRef)), changedPaths, 15)
	header := prHeader(gp)
	// Besides the system prompt and header, each part's prompt holds the
	// findings already reported (listRoom) and, with tools, what the model
	// reads through them (toolRoom). The diff and full files get the rest.
	listRoom := min(8000, totalChars/10)
	// The skill's 35% never takes the room a part's diff needs: on a small
	// context it is cut down so that, with the tools off, the 2000 characters
	// checked below are left (and the note Prompt adds when it cuts).
	fixedCost := len(reviewSystemPrompt(sk.Name, "", false)) + len(guide) + len(header) + 3000 + listRoom
	skillRoom := max(1, min(totalChars*35/100, totalChars-fixedCost-2000-64))
	skillText, refs, truncated := sk.Prompt(reviewablePaths(st, files), skillRoom)
	if truncated {
		b.logf("warn", pr.Repo, pr.Number, "skill %q was truncated to fit a %d-token context", sk.Name, st.LLM.ContextTokens)
	}
	fmt.Fprintf(&raw, "skill references sent: %s\nproject guidelines sent: %s\n\n", listOrNone(refs), listOrNone(docsUsed))
	rt := newRepoTools(cl, st, pr.Repo, head, gp.Base.SHA)
	if st.LLM.NoTools {
		rt.disable()
	}
	// The prompt says whether the tools are there; a server that refuses
	// them turns them off for the rest of that model's review.
	system := func(tools bool) string { return reviewSystemPrompt(sk.Name, skillText, tools) + guide }
	toolRoom := 0
	if rt.on() {
		toolRoom = totalChars / 4
	}
	budget := totalChars - len(system(rt.on())) - len(header) - 3000 - listRoom - toolRoom
	if budget < 2000 && rt.on() {
		// The tools are context this model can't spare: it reviews without
		// them, as it did before they existed, rather than not at all.
		rt.disable()
		toolRoom = 0
		budget = totalChars - len(system(false)) - len(header) - 3000 - listRoom
		if budget >= 2000 {
			b.logf("warn", pr.Repo, pr.Number, "model context (%d tokens) has no room for the repository tools, so the model reviews without them", st.LLM.ContextTokens)
			fmt.Fprintf(&raw, "repository tools: off, the model's context has no room for them\n\n")
		}
	}
	if budget < 2000 {
		return nil, fmt.Errorf("model context (%d tokens) is too small for the skill and PR description; raise 'Context tokens' in Settings or shorten the skill", st.LLM.ContextTokens)
	}
	p := buildPlan(st, files, budget)
	if len(p.batches) > 0 && rt.on() {
		// A local clone lets the tools read and search the whole repository
		// (see clones.go); without one they read through the API. Without
		// the tools a review reads only a few files, which isn't worth
		// fetching the repository for.
		b.noteDoing(ctx, "fetching the repository")
		began := time.Now()
		lr, release, err := b.clones.acquire(ctx, cl, pr.Repo, pr.Number, head, gp.Base.SHA)
		switch {
		case err == nil:
			defer release()
			rt.local = lr
			fmt.Fprintf(&raw, "repository: read from a local clone (ready in %s)\n\n", time.Since(began).Round(time.Millisecond))
		case errors.Is(err, errClonesOff):
		default:
			b.logf("warn", pr.Repo, pr.Number, "couldn't fetch the repository into a local clone, so the review reads it through the API: %v", err)
			fmt.Fprintf(&raw, "repository: read through the API (no local clone: %v)\n\n", err)
		}
	}
	// The whole files beside a part's diff are context, not what is under
	// review: they don't get to grow a part back to the size the cap removed.
	if sent := b.addFileContents(ctx, rt, &p, files, min(budget, 2*maxPartChars)); len(sent) > 0 {
		fmt.Fprintf(&raw, "full files sent: %s\n\n", strings.Join(sent, ", "))
	}
	rec.Batches = len(p.batches)
	// An automatic re-review raises new findings only on what changed since
	// the bot's last review; the rest was reviewed then. A review asked for
	// by hand, or one after a review that was never posted (a baseline, say),
	// looks at everything. A review stopped by a push, or one that found
	// nothing to review, posted nothing, so the re-review that follows counts
	// from the last review that was posted (lastPosted).
	//
	// It's worked out before the notice goes up, so the notice says what the
	// review covers only if the comparison worked (see changedSince).
	// A review of the commit a partial review left unfinished covers what it
	// left out, though it was asked for by hand: the partial review's
	// findings stand.
	resuming := lastPosted == head && len(lastUnreviewed)+len(lastSecond) > 0
	var scope *reviewScope
	if len(p.batches) > 0 && (!force || resuming) && lastPosted != "" && !startOver {
		switch {
		case lastPosted != head:
			if scope = b.changedSince(ctx, cl, pr, lastPosted, head); scope != nil {
				notice.since = lastPosted
			}
		case resuming:
			// The same commit, after a partial review: only what it left out.
			scope = &reviewScope{since: head, files: map[string]*changedLines{}, resumes: true}
		}
		// What the last review left out counts whole, whatever changed since:
		// what a partial one did not reach, and what was past a limit or had no
		// diff then, or matched a pattern that is gone.
		if scope != nil {
			scope.carry(p, lastUnreviewed, lastSecond, lastLeft)
		}
	}
	// The time a review has goes by the parts it looks at.
	parts := touchedParts(p, scope)
	ctx, stopWork := reviewTime(postCtx, parts)
	defer stopWork()
	ctx = withCallTag(ctx, tag)
	if dl, ok := ctx.Deadline(); ok && len(p.batches) > 0 {
		fmt.Fprintf(&raw, "time limit: %s more for %d part(s)\n\n", time.Until(dl).Round(time.Second), parts)
	}
	if len(p.batches) > 0 {
		// Only when there's code to review, so a PR with nothing reviewable
		// doesn't get a notice that's never followed by a review. A queued
		// review's comment becomes the notice.
		if noticeID != 0 {
			b.updateNotice(cl, pr, noticeID, notice.startedBody())
		} else {
			noticeID = b.announceReview(ctx, cl, pr, notice)
		}
	}

	// First check whether earlier findings have since been fixed: confirmed
	// ones get a reply and are resolved, and no longer block approval.
	fixed := 0
	if threadsKnown {
		vu := b.verifyFixes(ctx, st, aux, cl, pr, head, threads, files, &raw)
		fixed = vu.fixed
		rec.Fixed = fixed
		rec.PromptTokens += vu.usage.PromptTokens
		rec.CompletionTokens += vu.usage.CompletionTokens
	}
	// After the fix check, so that a finding it has just closed is posted again
	// if this review still makes it.
	mine := found.reported()

	if len(p.batches) == 0 {
		rec.Status = "nothing to review"
		rec.Summary = "No reviewable changes (all files were deleted, binary or ignored)."
		b.logf("info", pr.Repo, pr.Number, "nothing to review at %s", short(head))
		// Findings held from an earlier review can't be checked without a
		// review: those on files the PR no longer changes go, the rest wait
		// for the next review (a file can be left out only because its
		// diff is too large to show, say).
		heldLeft, err := b.pruneHeld(ctx, cl, pr, head, files)
		if err != nil {
			return nil, err
		}
		if pr.ReviewedSHA == "" && !notice.rereview {
			return gp, nil // nothing of the bot's can be standing
		}
		// No review is posted, but the fix check may have resolved what the
		// bot's change request was about (say, by the PR deleting the file),
		// and nothing else would lift it: syncApproval only acts on a commit
		// the bot posted a review for. Nor would anything else withdraw an
		// approval of an earlier commit when this one has files the bot should
		// have reviewed and couldn't.
		var stand standing
		if threadsKnown {
			stand.liftRequest = found.open(st.Review.RequestChangesLevel) == 0 && countFindings(st.Review.RequestChangesLevel, heldLeft) == 0
		}
		if n := holding(p.left); st.Review.ApprovalOn() && (n > 0 || github.FilesCut(files)) {
			stand.withdrawApproval = true
			stand.why = "Commits were pushed since this approval with files that I couldn't review."
		}
		b.dismissStanding(ctx, st, cl, pr, login, stand, nil)
		return gp, nil
	}

	// Findings an earlier review held back go first, where they still apply,
	// and with them those whose comments are gone.
	if threadsKnown {
		if err := b.holdLost(pr, found); err != nil {
			return nil, err
		}
	}
	cov := coverage{whole: scope == nil, byHand: scope == nil && force}
	carried, leftToReview, hu, err := b.recheckHeld(ctx, st, aux, cl, rt, pr, head, files, cov, &raw)
	rec.PromptTokens += hu.PromptTokens
	rec.CompletionTokens += hu.CompletionTokens
	if err != nil {
		// Going on without them would post a review that drops them.
		return nil, err
	}
	// Set after the held check, which shows its own progress: with several
	// models, the passes don't set it, and this is what the bot is doing.
	if len(lcs) > 1 {
		b.setStep(ctx, pr, Progress{Phase: fmt.Sprintf("Reviewing with %d models", len(lcs))}, "Reviewing %s#%d with %d models", pr.Repo, pr.Number, len(lcs))
	}
	// Each model reviews the whole diff; with several (collate), side by side.
	passes := make([]reviewPass, len(lcs))
	var wg sync.WaitGroup
	b.planLooks(pr, dueLooks(p, scope)*len(lcs))
	for k, lc := range lcs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer b.recovered(pr.Repo, pr.Number, "a model's review", &passes[k].err)
			passes[k] = b.reviewPass(ctx, st, pr, lc, len(lcs) > 1, p, reviewInputs{rt: rt.fork(), system: system, header: header,
				mine: mine, seed: carried, scope: scope, listRoom: listRoom, toolRoom: toolRoom, mapRoom: budget})
		}()
	}
	wg.Wait()
	var lists [][]finding
	var summaries, answered []string
	var failed error
	var usable []reviewPass // failed after a part came back with something to say
	for _, ps := range passes {
		raw.WriteString(ps.raw)
		rec.PromptTokens += ps.usage.PromptTokens
		rec.CompletionTokens += ps.usage.CompletionTokens
		if ps.err != nil {
			if len(lcs) > 1 && !superseded(postCtx) {
				b.logf("warn", pr.Repo, pr.Number, "model %s couldn't review %s, so the review goes ahead without it: %v", ps.label, short(head), ps.err)
			}
			if failed == nil {
				failed = ps.err
			}
			if ps.usable() {
				usable = append(usable, ps)
			}
			continue
		}
		answered = append(answered, ps.label)
		lists = append(lists, ps.findings)
		summaries = append(summaries, ps.summaries...)
	}
	// A push that stopped the passes leaves what the earlier ones found, as a
	// pass that failed does. It's not a review of anything now: stop here,
	// without the summary and the rest of the work, and with the passes' raw
	// output and tokens kept in the record above.
	if superseded(postCtx) {
		return nil, errSuperseded
	}
	// With no model's review whole, those that failed after a part came back
	// are posted as a partial review: it has what they found, and says which
	// files none of them reached. If between them they reached every file, it
	// is a whole review.
	//
	// So is one that had no time for a second look that a part was due, unless
	// another model is done with that part.
	var partial *partialReview
	if len(answered) > 0 {
		whole := slices.DeleteFunc(slices.Clone(passes), func(ps reviewPass) bool { return ps.err != nil })
		if left := commonSecondLook(whole); len(left) > 0 {
			cause := whole[0].cut
			partial = &partialReview{reason: failureReason(cause), cause: cause, secondLook: left}
		}
	} else {
		if len(usable) == 0 {
			return nil, failed // every model failed
		}
		for _, ps := range usable {
			answered = append(answered, ps.label)
			lists = append(lists, ps.findings)
			summaries = append(summaries, ps.summaries...)
		}
		left, second := commonUnreviewed(usable), commonSecondLook(usable)
		if len(left)+len(second) > 0 {
			// What stopped the passes that are posted, not a model that
			// finished nothing: it decides when the follow-up can run.
			causes := make([]error, len(usable))
			for i, ps := range usable {
				causes[i] = ps.err
			}
			cause := causes[0]
			if len(causes) > 1 {
				cause = errors.Join(causes...)
			}
			partial = &partialReview{reason: failureReason(cause), cause: cause, unreviewed: left, secondLook: second}
		}
	}
	rec.Model = strings.Join(answered, " + ")

	posted, err := b.store.PostedReviews(pr.AccountID, pr.Repo, pr.Number)
	if err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not count the bot's reviews of this PR, so this one posts every finding: %v", err)
	}
	round, limit := commentLimit(st, posted, err)
	if partial != nil {
		partial.followUp = followUpLine(force, round, st.Review.MaxRounds)
	}
	for _, f := range leftToReview {
		if partial != nil || p.unseen(files, f) { // it may not have got to it, or it didn't look there
			carried = append(carried, f)
		}
	}
	still, all := stillOpen(p, carried, collateFindings(p, lists))
	inline, notes, held, dropped := prepareFindings(st, p, all, mine, limit)
	var summary string
	switch {
	case len(summaries) == 0 && !scope.touchesPlan(p):
		summary = fmt.Sprintf("None of the code reviewed here changed since the last review (`%s`), so there was nothing new to look at.", short(scope.since))
	case len(summaries) == 0:
		summary = "_The model did not produce a summary._"
	case len(summaries) == 1:
		summary = summaries[0]
	default:
		b.setStep(ctx, pr, doneParts(p, len(inline)+len(notes), "Writing the summary"), "Writing the summary of %s#%d", pr.Repo, pr.Number)
		summary = b.synthesizeSummary(ctx, aux, st, gp, summaries, append(append([]finding{}, inline...), notes...))
	}
	summary = sanitizeModelText(summary)
	// Until now a push to the PR stops this review. A pass the push cut short
	// leaves the findings of those before it, which would post as if whole.
	if err := b.commitReview(postCtx, pr); err != nil {
		return nil, err
	}
	b.setStep(ctx, pr, doneParts(p, len(inline)+len(notes), "Posting the review"), "Posting the review of %s#%d", pr.Repo, pr.Number)

	// Request changes while anything at or above the request-changes level is
	// open; otherwise approve when nothing at or above the approval level is:
	// no unresolved earlier thread and no new finding.
	// Held findings count too: they're real, just not posted yet.
	// So do those that an earlier review's text listed and that still apply.
	open := func(level string) int {
		return found.open(level) + countFindings(level, inline) + countFindings(level, notes) + countFindings(level, held) + countFindings(level, still)
	}
	blocking, requesting := open(st.Review.ApprovalLevel), open(st.Review.RequestChangesLevel)
	event := reviewEvent(st, blocking, requesting)
	// Nothing found isn't enough to approve: the review must have seen every
	// file, and be of the pull request as it is now.
	withheld := ""
	if event == "APPROVE" {
		switch n := holding(p.left); {
		case partial != nil && len(partial.unreviewed) == 0:
			withheld = "files are still due a second look."
		case partial != nil:
			withheld = "files were not reviewed."
		case github.FilesCut(files):
			withheld = fmt.Sprintf("GitHub lists only the first %d files of this pull request, so I couldn't review the rest.", len(files))
		case n > 0:
			withheld = fmt.Sprintf("%d changed file(s) couldn't be reviewed in full. They are the first ones listed under *Files not reviewed* below. "+
				"If files like these don't need a review, add them to the ignored files in the review settings.", n)
		case !threadsKnown:
			withheld = "I couldn't read which review threads are resolved."
		default:
			withheld = b.moved(postCtx, cl, pr, head, gp.Base.Ref)
		}
		if withheld != "" {
			event = "COMMENT"
		}
	}
	// The review is called what the notice that links to it calls it: a
	// re-review once the bot has posted one. pr.ReviewedSHA can't say so: it's
	// set for a PR first seen as a baseline, with no review posted, and equals
	// the head when a review of the same commit is asked for by hand.
	ri := reviewInfo{summary: summary, head: head, inline: inline, notes: notes, held: held, still: still, plan: p, dropped: dropped,
		model: rec.Model, skill: sk.Name, rereview: notice.rereview, fixed: fixed,
		round: round, maxRounds: st.Review.MaxRounds, maxComments: limit, partial: partial}
	var notReached []string
	if partial != nil {
		notReached = partial.unreviewed
	}
	ri.files = reviewedFiles(p, scope, notReached)
	if scope != nil {
		if !scope.resumes {
			ri.since = scope.since
		}
		ri.carried = scope.carried
	}
	// Recorded before it's posted, for a review that turns out to have reached
	// GitHub though the bot stopped before it heard so (see confirmPosted).
	rec.Skipped = p.left
	if github.FilesCut(files) {
		rec.Skipped = append(slices.Clone(rec.Skipped), unlistedFiles)
	}
	// The findings a review saves before it's posted: those it holds back, and
	// until it's posted the earlier held ones it posts (they have Seen), so a
	// bot stopped between the two doesn't lose them. So do the notes that hold
	// back approval: posted, they have no thread, and stay with the held ones.
	// OnPost says what becomes of each if the review turns out to have been
	// posted though the bot didn't hear so.
	// (A note on a file the PR doesn't change stands while the repository has
	// that file.)
	outside := func(f finding) bool {
		return p.files[f.Path] == nil && f.Path != "" && !prFileStatus(files).inPR(f.Path)
	}
	// shown is which of the review's notes its text has in full (see
	// reviewBody). The others stay held, for the next review to post.
	save := func(ri reviewInfo, shown []bool) error {
		keep := append(append([]finding{}, held...), still...)
		for i := range keep {
			keep[i].OnPost = ""
		}
		for _, f := range ri.inline {
			if f.Seen != "" {
				f.OnPost = onPostDrop
				keep = append(keep, f)
			}
		}
		for i, f := range ri.notes {
			switch {
			case !shown[i]:
				f.OnPost = ""
			case !holdsBack(st, f.Severity):
				if f.Seen == "" {
					continue
				}
				f.OnPost = onPostDrop
			case outside(f):
				f.OnPost = onPostOutside
			default:
				f.OnPost = onPostNote
			}
			keep = append(keep, f)
		}
		noteCode(p, head, keep)
		if err := b.saveHeld(pr, head, keep); err != nil {
			return fmt.Errorf("keep %d finding(s) for the next review: %w", len(keep), err)
		}
		return nil
	}
	sent := false // the last review to post was asked of GitHub
	var shown []bool
	post := func(ri reviewInfo, event string) (*github.Review, []github.DraftComment, error) {
		sent = false
		ri.verdict = verdictLine(st, event, blocking, requesting, withheld)
		var body string
		body, shown = reviewBody(ri)
		// If they can't be saved, the review that promises them isn't posted.
		if err := save(ri, shown); err != nil {
			return nil, nil, err
		}
		drafts := make([]github.DraftComment, 0, len(ri.inline))
		for _, f := range ri.inline {
			drafts = append(drafts, github.DraftComment{Path: f.Path, Line: f.Line, Side: "RIGHT", Body: commentBody(f)})
		}
		req := github.ReviewRequest{CommitID: head, Body: body, Event: event, Comments: drafts}
		if err := b.markPosting(rec, ri, shown, event); err != nil {
			return nil, nil, err
		}
		sent = true
		rv, err := cl.CreateReview(postCtx, pr.Repo, pr.Number, req)
		return rv, drafts, err
	}
	// If posting fails, the findings held before are put back for the retry.
	prevHeld, prevHead, err := b.store.HeldFindings(pr.AccountID, pr.Repo, pr.Number)
	if err != nil {
		return nil, fmt.Errorf("read the findings held for this review: %w", err)
	}
	rv, drafts, err := post(ri, event)
	if err != nil && github.IsStatus(err, 422) && len(ri.inline) > 0 {
		// GitHub rejected an inline position (e.g. the PR moved on). Post everything in the body instead.
		b.logf("warn", pr.Repo, pr.Number, "inline comments rejected (%v); posting findings in the review body", err)
		ri.notes = append(append([]finding{}, ri.inline...), ri.notes...)
		ri.inline = nil
		rv, drafts, err = post(ri, event)
	}
	if err != nil && event != "COMMENT" && (github.IsStatus(err, 422) || github.IsStatus(err, 403)) {
		// e.g. GitHub doesn't let an account approve or request changes on its own PR.
		what := map[string]string{"APPROVE": "the approval", "REQUEST_CHANGES": "the change request"}[event]
		b.logf("warn", pr.Repo, pr.Number, "GitHub refused %s (%v); posting the review as a comment", what, err)
		event = "COMMENT"
		rv, drafts, err = post(ri, event)
	}
	if unheard = sent && mayBePosted(err); unheard {
		// What it posts stays saved, as if the bot had stopped here.
		return nil, fmt.Errorf("post review: %w", err)
	}
	if err != nil {
		noFindings(rec)
		if rerr := b.store.SetHeldFindings(pr.AccountID, pr.Repo, pr.Number, prevHead, prevHeld); rerr != nil {
			b.logf("warn", pr.Repo, pr.Number, "could not put back the findings held before this review: %v", rerr)
		}
		return nil, fmt.Errorf("post review: %w", err)
	}
	b.recordPosted(pr, head, drafts)
	b.recordVerdict(pr, rv.ID, event)
	// Posted now, so only the findings this review held back stay, and the
	// serious ones in its body or an earlier one's. So do those it had no room
	// for, which nobody has seen.
	keep := append(append([]finding{}, held...), still...)
	for i, f := range ri.notes {
		if !shown[i] {
			keep = append(keep, f)
			continue
		}
		if holdsBack(st, f.Severity) {
			f.Posted, f.Repo = true, f.Repo || outside(f)
			keep = append(keep, f)
		}
	}
	noteCode(p, head, keep)
	if err := b.saveHeld(pr, head, keep); err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not drop the held findings this review posted, so the next review checks them again: %v", err)
	}
	// A change request can only be standing if the bot reviewed the PR before,
	// so a first review skips listing the reviews just to find none.
	//
	// An approval of an earlier commit doesn't stand for this one when this
	// one isn't approved.
	why := ""
	if blocking == 0 && withheld != "" {
		why = "Not approved any more: " + withheld
	}
	b.dismissStanding(postCtx, st, cl, pr, login, standing{
		withdrawApproval: st.Review.ApprovalOn() && (blocking > 0 || why != ""), blocking: blocking, why: why,
		// A partial review hasn't looked at everything, so it doesn't lift a request.
		// Nor does one that couldn't tell which threads are open.
		liftRequest: requesting == 0 && event != "APPROVE" && notice.rereview && partial == nil && threadsKnown,
	}, nil)
	rec.GHReviewID, rec.URL = rv.ID, rv.HTMLURL
	rec.Summary, rec.Status = summary, "posted" // its findings are counted: see markPosting
	rec.Event = event
	if partial != nil {
		// Still "posted": it is a review on the PR, counted as a round, and the
		// next review counts from it. Error says why it stopped, and Unreviewed
		// and SecondLook are what the next review covers.
		rec.Error = "Partial review: " + partial.reason + ": " + partial.cause.Error()
		rec.Unreviewed, rec.SecondLook = partial.unreviewed, partial.secondLook
	}
	b.logf("info", pr.Repo, pr.Number, "posted review of %s (%s): %d inline comments, %d notes, %d held for the next review, %d earlier findings resolved as fixed (%d parts, %d+%d tokens)",
		short(head), strings.ToLower(event), rec.Comments, rec.Notes, len(held)+len(ri.notes)-rec.Notes, fixed, len(p.batches), rec.PromptTokens, rec.CompletionTokens)
	if partial != nil {
		b.logf("warn", pr.Repo, pr.Number, "the review of %s is partial, %s (%s): %v", short(head), partial.leftText("not reviewed"), partial.reason, partial.cause)
		return gp, partial
	}
	return gp, nil
}

// stableReads is how often a review reads the list of files, at most, for one
// that the pull request didn't change under.
const stableReads = 4

// pullFiles lists the files of gp, the pull request as the review read it.
// GitHub lists the files of whatever the head is at that moment, not of a
// commit, so the pull request is read again afterwards: if it isn't as it was
// before, the list may be another commit's, even if the head is the same again.
// A new head or base branch ends the review, as a push does.
func (b *Bot) pullFiles(ctx context.Context, cl *github.Client, pr *store.PR, gp *github.PullRequest) ([]github.PRFile, error) {
	before := gp
	for range stableReads {
		files, err := cl.PullFiles(ctx, pr.Repo, pr.Number)
		if err != nil {
			return nil, fmt.Errorf("list PR files: %w", err)
		}
		after, err := cl.Pull(ctx, pr.Repo, pr.Number)
		if err != nil {
			return nil, fmt.Errorf("fetch PR: %w", err)
		}
		if after.Head.SHA != gp.Head.SHA || after.Base.Ref != gp.Base.Ref {
			return nil, errSuperseded
		}
		if after.UpdatedAt == before.UpdatedAt {
			return files, nil
		}
		before = after
	}
	return nil, errors.New("the pull request kept changing while its files were listed")
}

// stillOpen parts the findings carried over from earlier reviews from the ones
// to post. still are those already posted in a review's body, which aren't
// posted again; one of them that is now on a line of the diff is, since there
// it gets a thread that people can resolve. A new finding that repeats one of
// still isn't posted either, and counts at the more severe of the two levels.
func stillOpen(p plan, carried, found []finding) (still, all []finding) {
	for _, f := range carried {
		df := p.files[f.Path]
		if f.Posted && df != nil && !df.Valid(f.Line) {
			_, near := df.Nearest(f.Line, 3)
			if !near {
				df = nil
			}
		}
		if f.Posted && df == nil {
			still = append(still, f)
			continue
		}
		if f.Posted {
			f.Posted, f.Note = false, false
		}
		all = append(all, f)
	}
	for _, f := range found {
		if !seenFinding(f, still) {
			all = append(all, f)
		}
	}
	return still, all
}

// unseen reports whether the review leaves out f's file (listed under its name
// now or before), though nobody chose that, or may: the list is cut short, or
// it isn't known which file of the pull request it is.
func (p plan) unseen(files []github.PRFile, f finding) bool {
	listed := false
	for _, pf := range files {
		if pf.Filename == f.Path || f.Path != "" && pf.PreviousFilename == f.Path {
			listed = true
			if slices.Contains(p.left, store.SkippedFile{Path: pf.Filename, Holds: true}) {
				return true
			}
		}
	}
	return !listed && (github.FilesCut(files) || !f.Repo && holding(p.left) > 0)
}

// noteCode notes the code each finding is on. The line of one last seen on an
// earlier commit needn't be the same line of head, so it keeps what it has.
func noteCode(p plan, head string, fs []finding) {
	for i := range fs {
		if fs[i].Seen == "" || fs[i].Seen == head {
			fs[i].Code = codeAt(p, fs[i])
		}
	}
}

// codeAt is the line of the diff that f is on, or what f has already.
func codeAt(p plan, f finding) string {
	df := p.files[f.Path]
	if df == nil {
		return f.Code
	}
	for _, h := range df.Hunks {
		for _, l := range h.Lines {
			if l.New == f.Line && l.New > 0 {
				return textutil.Truncate(l.Text, 500)
			}
		}
	}
	return f.Code
}

// reviewInputs is what every model's review of the diff shares.
type reviewInputs struct {
	rt       *repoTools // this model's tools (see repoTools.fork)
	system   func(tools bool) string
	header   string
	mine     []github.ReviewComment // the bot's findings from earlier reviews
	seed     []finding              // found already: held from the last review
	scope    *reviewScope           // a re-review's: the changes since the last review (nil: everything)
	listRoom int                    // characters for the lists of findings so far
	mapRoom  int                    // characters for the map of what each part changed, in the pass over how they fit together: the room a part's diff has, which that request has no diff to use
	toolRoom int                    // characters for tool results
}

// passRank is the lowest level (as a rank) whose new findings send a part
// through another pass: the approval level, or the request-changes level when
// the bot doesn't approve, or else the comment level, and never past the
// comment level. Less severe findings are still posted, but don't make the
// review look again: there are always more of them to find.
func passRank(st settings.Settings) int {
	comment := settings.SeverityRank(st.Review.CommentLevel)
	for _, level := range []string{st.Review.ApprovalLevel, st.Review.RequestChangesLevel} {
		if r := settings.SeverityRank(level); r > 0 {
			return min(r, comment)
		}
	}
	return comment
}

// errEmptyReview: every part the model reviewed came back with no summary and
// no finding. That's a failed review, not a clean one: it's what a malformed
// answer reads as once the fields it lost are empty, so it's tried again and
// never approved.
var errEmptyReview = errors.New("the model's review was empty: no summary and no findings for any part")

// doneParts is the progress of a step that follows the parts' own passes:
// every part is done, so the one that came last isn't shown as under review.
func doneParts(p plan, found int, phase string) Progress {
	return Progress{Phase: phase, Parts: len(p.batches), Part: len(p.batches) + 1, Found: found}
}

// reviewPass is one model's review of the whole diff, batch by batch.
type reviewPass struct {
	label     string // the model(s) that answered
	findings  []finding
	summaries []string
	usage     llm.Response
	raw       string
	err       error
	// When err is set after parts were reviewed: how many came back (their
	// findings are in findings), whether any of them said anything, and the
	// files of the parts that were not reviewed. A review of that is posted
	// as a partial one (see partialReview).
	finished   int
	said       bool
	unreviewed []string
	// The files of the parts that were reviewed but whose next pass there was no
	// time for, and what that failed with. They may be set without err.
	secondLook []string
	cut        error
}

// usable reports whether a failed pass still has a review worth posting: a
// part came back with something to say.
func (ps reviewPass) usable() bool { return ps.err != nil && ps.finished > 0 && ps.said }

// reviewPass runs the plan's batches through lc. Each part is reviewed again
// and again, told what's been found so far, until a pass finds nothing new
// that would hold back approval (see passRank): one review should find
// everything that matters, not leave it for the next push. The passes that
// follow only lesser findings come last (see promptRank). A large part is due a
// second pass whatever the first found (see minPasses); if the first found
// nothing serious, that one waits until every part has had its first. One there
// is no time for is left to the follow-up review (see partialReview). A re-review
// (in.scope set) only looks at the parts with code changed since the last
// review, and keeps only findings on those changes. many: other models
// review the same diff alongside, so
// the output names the model.
func (b *Bot) reviewPass(ctx context.Context, st settings.Settings, pr *store.PR, lc modelClient, many bool,
	p plan, in reviewInputs) (ps reviewPass) {
	var raw strings.Builder
	defer func() { ps.label, ps.raw = lc.Label(), raw.String() }()
	all := append([]finding(nil), in.seed...)
	maxRank := passRank(st)
	outside := 0 // findings on code that didn't change since the last review, left out
	noted := 0   // the serious ones of those, kept as notes
	defer func() {
		if outside > 0 {
			fmt.Fprintf(&raw, "%d finding(s) left out: not on code changed since %s\n\n", outside, short(in.scope.since))
		}
		if noted > 0 {
			fmt.Fprintf(&raw, "%d serious finding(s) not on code changed since %s kept as notes\n\n", noted, short(in.scope.since))
		}
	}()
	reviewed, said := false, false // a part was reviewed; the model gave a summary or a finding
	defer func() {
		// Not a clean review: a reply can be valid JSON and still say nothing,
		// and posting that would approve code no one looked at.
		if ps.err == nil && reviewed && !said {
			ps.err = errEmptyReview
		}
	}()
	// take adds what a model reported to the review, and says how many of its
	// findings are new at a level that sends the part through another pass, and
	// how many of those are serious (see promptRank): that pass comes at once.
	// wide: the findings are from blastPass, which set their Repo itself.
	take := func(out modelOutput, wide bool) (fresh, serious int) {
		for _, f := range out.Comments {
			f.Seen, f.SeenPath, f.Note, f.Posted, f.Code, f.OnPost = "", "", false, false, "", "" // set by the bot, not by the model
			f.Repo = wide && f.Repo
			written := f.Path
			f, ok := normFinding(p, f)
			if !ok {
				continue
			}
			said = true // even if posted before or off the changes: the model did review
			if !wide && in.scope != nil {
				f.Path = written // normFinding matched it onto the diff
				if f, ok = reReviewPath(ctx, in.rt, p, f, &raw); !ok {
					continue
				}
			}
			if isDuplicate(st, f, in.mine) {
				continue
			}
			if !in.scope.covers(f) {
				if r := settings.SeverityRank(f.Severity); r == 0 || r > keepOutsideRank {
					outside++
					continue
				}
				f.Note = true
				noted++
			}
			if k := sameIndex(f, all); k >= 0 {
				// Found again, but more severe: passed on too, so the
				// review counts the issue at this level (see
				// prepareFindings). It's not news, so passes don't go on.
				if settings.SeverityRank(f.Severity) < settings.SeverityRank(all[k].Severity) {
					all[k].Severity = f.Severity
					ps.findings = append(ps.findings, f)
				}
				continue
			}
			all = append(all, f)
			ps.findings = append(ps.findings, f)
			switch r := settings.SeverityRank(f.Severity); {
			case r <= promptRank(maxRank):
				fresh++
				serious++
			case r <= maxRank:
				fresh++
			}
		}
		return fresh, serious
	}
	summarized := map[int]bool{} // a part's summary is the first a pass gives
	several := touchedParts(p, in.scope) > 1
	// A push lets the review finish once half the looks its parts are due are
	// done (see pastHalf). toCome is how many of each part's are not counted yet.
	toCome := make([]int, len(p.batches))
	for i, bt := range p.batches {
		toCome[i] = partLooks(bt, in.scope)
	}
	counted := func(i, n int) {
		n = min(n, toCome[i])
		toCome[i] -= n
		b.looksDone(pr, n)
	}
	// look runs part i's passes, from pass on, until one finds nothing new. Two
	// things end it sooner, with the pass to go on with in next. A first pass
	// that finds nothing serious, when a second is due anyway (due is true):
	// that one waits until every part has had its first. And a pass whose only
	// news is lesser findings: the one after it is left for when everything else
	// is done (see promptRank). last: this is then, so the part goes on while
	// there is any news. err is what a pass failed with, and next that pass.
	look := func(i, pass int, last bool) (next int, due bool, err error) {
		bt := p.batches[i]
		inPart := map[string]bool{}
		for _, path := range bt.paths {
			inPart[path] = true
		}
		start := pass
		for ; pass <= maxFindPasses; pass++ {
			label := fmt.Sprintf("part %d/%d, pass %d", i+1, len(p.batches), pass)
			switch {
			case many:
				label = lc.Label() + ", " + label
			case start > 1 && len(p.batches) > 1:
				// Every part had its first pass: this one isn't shown as the one the
				// review has got to, with those after it still waiting.
				b.setStep(ctx, pr, doneParts(p, len(all), fmt.Sprintf("Looking again at part %d of %d", i+1, len(p.batches))),
					"Reviewing %s#%d (%s)", pr.Repo, pr.Number, label)
			default:
				b.setStep(ctx, pr, Progress{Phase: "Reviewing", Parts: len(p.batches), Part: i + 1, Pass: pass, Found: len(all)},
					"Reviewing %s#%d (%s)", pr.Repo, pr.Number, label)
			}
			var found []string
			for _, f := range all {
				if inPart[f.Path] {
					found = append(found, findingLine(f))
				}
			}
			user := batchPrompt(in.header, i, len(p.batches), bt, previousFor(in.mine, bt.paths), found, pass, in.listRoom, in.scope)
			var out modelOutput
			began := time.Now()
			usage, rawOut, err := b.chatTools(ctx, lc, st, in.rt, reviewSchema, "code_review", in.system, user, in.toolRoom, &out)
			fmt.Fprintf(&raw, "%s\n%s\n\n", passHeader(label, time.Since(began), usage), rawOut)
			ps.usage.PromptTokens += usage.PromptTokens
			ps.usage.CompletionTokens += usage.CompletionTokens
			if err != nil {
				if pass > 1 {
					// What earlier passes found still stands.
					b.logf("warn", pr.Repo, pr.Number, "review pass %d of part %d/%d by %s failed, so the part's passes end there: %v", pass, i+1, len(p.batches), lc.Label(), err)
				}
				return pass, false, err
			}
			if s := strings.TrimSpace(out.Summary); s != "" {
				said = true
				if !summarized[i] {
					ps.summaries, summarized[i] = append(ps.summaries, s), true
				}
			}
			if pass == firstPass(bt, in.scope) {
				ps.finished++
			}
			counted(i, 1)
			fresh, serious := take(out, false)
			switch {
			case serious > 0:
			case pass < minPasses(bt, in.scope):
				if several {
					return pass + 1, true, nil
				}
			case fresh == 0:
				return 0, false, nil
			case !last && pass < maxFindPasses:
				return pass + 1, false, nil
			}
		}
		return 0, false, nil
	}
	type repeat struct{ part, pass int }
	var owed []repeat  // the second passes due, left until every part had its first
	var later []repeat // the passes left for the end, by part
	// putOff leaves the next pass of parts to the follow-up review.
	putOff := func(err error, parts ...repeat) {
		for _, r := range parts {
			ps.leave(p, in.scope, false, r.part)
			fmt.Fprintf(&raw, "part %d/%d: pass %d is left for the follow-up review: %v\n\n", r.part+1, len(p.batches), r.pass, err)
		}
		if len(parts) > 0 && ps.cut == nil {
			ps.cut = err
		}
	}
	// lookAgain makes the second passes that are due. With stop set, the first
	// that fails is the last tried, and the rest are put off.
	lookAgain := func(stop bool) {
		for k, r := range owed {
			if err := ctx.Err(); err != nil {
				putOff(err, owed[k:]...)
				return
			}
			next, _, err := look(r.part, r.pass, false)
			switch {
			case err != nil && (stop || isPause(err)):
				putOff(err, append([]repeat{{r.part, next}}, owed[k+1:]...)...)
				return
			case err != nil && noTimeLeft(ctx, err):
				putOff(err, repeat{r.part, next})
				continue
			case err == nil && next > 0:
				later = append(later, repeat{r.part, next})
			}
			counted(r.part, toCome[r.part]) // one that failed isn't made again
		}
	}
	// lookLater runs them. Nothing waits for them, so if the time is up they
	// are left out; and with stop set, the first that fails is the last tried.
	lookLater := func(stop bool) {
		for k, r := range later {
			if ctx.Err() != nil {
				fmt.Fprintf(&raw, "no time left for another look at %d part(s) whose last pass found only lesser issues\n\n", len(later)-k)
				return
			}
			if _, _, err := look(r.part, r.pass, true); err != nil && stop {
				return
			}
		}
	}
	// Parts nobody has looked at go before those that only need another look.
	var queue, again []int
	for i, bt := range p.batches {
		switch {
		case !in.scope.touches(bt):
			fmt.Fprintf(&raw, "===== part %d/%d: unchanged since %s, so not reviewed again =====\n\n", i+1, len(p.batches), short(in.scope.since))
		case in.scope.secondLook(bt):
			again = append(again, i)
		default:
			queue = append(queue, i)
		}
	}
	queue = append(queue, again...)
	for k, i := range queue {
		reviewed = true
		finished := ps.finished
		next, due, err := look(i, firstPass(p.batches[i], in.scope), false)
		if ps.finished == finished { // its first pass failed
			ps.err = fmt.Errorf("model (part %d/%d): %w", i+1, len(p.batches), err)
			ps.leave(p, in.scope, true, queue[k:]...)
			// The parts before it still get the looks they were promised,
			// while the model answers. Not with several models: the others
			// are waited for, and one that failed is dropped if any finished.
			if many || isPause(err) {
				putOff(err, owed...)
			} else {
				lookAgain(true)
				lookLater(true)
			}
			ps.said = said
			return ps
		}
		switch {
		case err != nil && noTimeLeft(ctx, err):
			putOff(err, repeat{i, next})
		case err != nil: // the part makes do with the passes it had
		case due:
			owed = append(owed, repeat{i, next})
			continue // it isn't done yet
		case next > 0:
			later = append(later, repeat{i, next})
		}
		counted(i, toCome[i])
	}
	lookAgain(false)
	// Each part had its own review, by a model that saw only that part. What
	// no part shows, the problems between them, is looked for here.
	if ps.err == nil && reviewed && in.scope == nil && len(p.batches) > 1 && in.rt.on() {
		b.integrationPass(ctx, st, pr, lc, many, p, in, all, &ps, &raw, take)
	}
	// What the change reaches in the code it didn't change. take has added every
	// finding so far to all.
	if ps.err == nil && reviewed && blastLook(p, in.scope) && in.rt.on() {
		b.blastPass(ctx, st, pr, lc, many, p, in, all, &ps, &raw, take)
	}
	lookLater(false)
	return ps
}

// promptRank is the least severe level whose new findings send a part through
// another pass at once, given the level that calls for one at all (maxRank,
// see passRank). The passes that follow only lesser findings wait until every
// part has been reviewed and the passes across the parts and past the diff are
// done. They seldom find a serious problem, and in a review that runs out of
// time they used to take the place of passes that often do: whole parts went
// unreviewed. Nothing is skipped to save time; only the order differs.
func promptRank(maxRank int) int {
	return min(maxRank, settings.SeverityRank("P3"))
}

// blastLook says whether a review gets the pass over the code that relies on
// what the change changed (see blastPrompt): a full review of a large change,
// one with at least secondLookChars of diff. A re-review keeps only findings
// on what changed since the last one, so it doesn't; neither does a small
// change, where the passes over the diff can follow its few callers.
func blastLook(p plan, scope *reviewScope) bool {
	if scope != nil {
		return false
	}
	n := 0
	for _, bt := range p.batches {
		n += len(bt.text)
	}
	return n >= secondLookChars
}

// blastPass looks for what the change breaks in the code it didn't change
// (see blastPrompt). Its findings may be on any file of the repository: one
// outside the diff is posted in the review's body (prepareFindings). A
// finding on a file the repository doesn't have is dropped.
func (b *Bot) blastPass(ctx context.Context, st settings.Settings, pr *store.PR, lc modelClient, many bool,
	p plan, in reviewInputs, all []finding, ps *reviewPass, raw *strings.Builder, take func(modelOutput, bool) (fresh, serious int)) {
	label := "the code that relies on the change"
	if many {
		label = lc.Label() + ", " + label
	} else {
		b.setStep(ctx, pr, doneParts(p, len(all), "Checking the code that relies on the change"),
			"Reviewing %s#%d (%s)", pr.Repo, pr.Number, label)
	}
	var found, paths []string
	for _, f := range all {
		found = append(found, findingLine(f))
	}
	for _, bt := range p.batches {
		paths = append(paths, bt.paths...)
	}
	user := blastPrompt(in.header, p, ps.summaries, previousFor(in.mine, paths), found, in.listRoom, in.mapRoom)
	var out modelOutput
	began := time.Now()
	usage, rawOut, err := b.chatTools(ctx, lc, st, in.rt, reviewSchema, "code_review", in.system, user, in.toolRoom, &out)
	fmt.Fprintf(raw, "%s\n%s\n\n", passHeader(label, time.Since(began), usage), rawOut)
	ps.usage.PromptTokens += usage.PromptTokens
	ps.usage.CompletionTokens += usage.CompletionTokens
	if err != nil {
		b.logf("warn", pr.Repo, pr.Number, "the review of the code that relies on the change by %s failed, so the review has what the earlier passes found: %v", lc.Label(), err)
		return
	}
	if !in.rt.on() {
		// The tools were turned off during this call (a model it failed
		// over to refused them), so its answer never read the repository.
		fmt.Fprintf(raw, "findings of the review of the code that relies on the change left out: it was answered without the repository tools\n")
		b.logf("warn", pr.Repo, pr.Number, "the review of the code that relies on the change was answered without the repository tools, so its findings are left out")
		return
	}
	out.Comments = b.existingPaths(ctx, in.rt, p, out.Comments, raw)
	take(out, true)
}

// existingPaths keeps the findings on a file of the diff or of the repository
// at the head commit, with the path written as the repository has it, and
// marks them Repo. A path the repository or the diff has exactly is kept as it
// is: matching by suffix would move a finding on unchanged pkg/foo.go onto a
// changed foo.go. Only a path found in neither is matched by suffix onto a
// file of the diff.
func (b *Bot) existingPaths(ctx context.Context, rt *repoTools, p plan, fs []finding, raw *strings.Builder) []finding {
	have, whole := repoListing(rt.tree(ctx, rt.head))
	var kept []finding
	for _, f := range fs {
		f, ok := placeRepoPath(have, whole, p, f)
		if !ok {
			fmt.Fprintf(raw, "finding on %s left out: the repository has no such file\n", textutil.Truncate(f.Path, 200))
			continue
		}
		f.Repo = true
		kept = append(kept, f)
	}
	return kept
}

// repoListing is the set of a listing's paths, and whether it's whole: a
// listing that failed or was cut short can't say a file is missing.
func repoListing(t toolTree) (have map[string]bool, whole bool) {
	have = make(map[string]bool, len(t.paths))
	for _, path := range t.paths {
		have[path] = true
	}
	return have, t.err == nil && !t.truncated
}

// placeRepoPath writes a finding's path as the diff or the repository (the
// paths it has at head, and whether that listing is whole) has it: exactly
// if either has it, else matched by suffix onto a file of the diff (see
// existingPaths). ok is false when neither has the file.
func placeRepoPath(have map[string]bool, whole bool, p plan, f finding) (_ finding, ok bool) {
	if p.files[f.Path] != nil || have[f.Path] {
		return f, true // exactly as written
	}
	exact := tidyPath(f.Path)
	if _, inDiff := p.files[exact]; inDiff || have[exact] {
		f.Path = exact
		return f, true
	}
	if name := sameCleaned(maps.Keys(p.files), f.Path); name != "" {
		f.Path = name
		return f, true
	}
	if name := sameCleaned(maps.Keys(have), f.Path); name != "" {
		f.Path = name
		return f, true
	}
	// A path written as a diff names it ("a/foo.go", "b/foo.go").
	for _, pre := range []string{"a/", "b/"} {
		if q := strings.TrimPrefix(exact, pre); q != exact && (p.files[q] != nil || have[q]) {
			f.Path = q
			return f, true
		}
	}
	if !whole {
		// Without a whole listing the file may well be there: it stays as
		// written, never matched by suffix onto another file of the diff.
		f.Path = exact
		return f, true
	}
	// The repository has no such file: one loosely written path of a diff
	// file ("src/foo.go" for foo.go) is that file, and anything else goes.
	if m := matchPath(p.files, f.Path); p.files[m] != nil {
		f.Path = m
		return f, true
	}
	f.Path = exact
	return f, false
}

// reReviewPath places the path of a re-review's finding, as the model wrote
// it. A serious finding is kept wherever it is (as a note: see
// keepOutsideRank), so a path the diff doesn't have is placed as blastPass
// places its findings: one the repository has stays as it is, marked Repo,
// rather than matched by suffix onto a file of the diff, and one on a file
// the repository doesn't have is left out (ok false).
func reReviewPath(ctx context.Context, rt *repoTools, p plan, f finding, raw *strings.Builder) (_ finding, ok bool) {
	if p.files[f.Path] != nil {
		return f, true // exactly as written
	}
	have, whole := repoListing(rt.tree(ctx, rt.head))
	if have[f.Path] {
		f.Repo = true
		return f, true
	}
	if exact := tidyPath(f.Path); p.files[exact] != nil {
		f.Path = exact
		return f, true
	}
	if f, ok = placeRepoPath(have, whole, p, f); !ok {
		fmt.Fprintf(raw, "finding on %s left out: the repository has no such file\n", textutil.Truncate(f.Path, 200))
		return f, false
	}
	f.Repo = p.files[f.Path] == nil
	return f, true
}

// touchedParts is how many of the plan's parts the review looks at: all, or
// for a re-review those with code changed since the last one.
func touchedParts(p plan, scope *reviewScope) int {
	n := 0
	for _, bt := range p.batches {
		if scope.touches(bt) {
			n++
		}
	}
	return n
}

// secondLookChars is how much diff a part must hold to get the deep look: a
// first pass that finds nothing is not the last, and every later pass is
// pointed at the kinds of defect a first read skips. A clean answer about a few
// lines is usually right. A clean answer about a thousand lines, in one reply,
// is what a review that skimmed looks like.
//
// It is not lower because the deep look costs whole extra passes, each with
// the tools and a long checklist, and a model that reasons spends minutes on
// every one. Below this size the extra scrutiny costs more in waiting than
// the review gains, so an ordinary pull request is reviewed once, and again
// only while the passes keep finding new problems.
const secondLookChars = 40_000

// deepLook says whether a part gets the deep look (see secondLookChars). A
// re-review only keeps findings on what changed since the last one, so it
// doesn't: the code it didn't change had its look in the first review. Unless
// that one was partial, and did not get to it.
func deepLook(bt batch, scope *reviewScope) bool {
	return len(bt.text) >= secondLookChars && (scope == nil || scope.unfinished(bt))
}

// firstPass is the number of the first pass a review makes over a part: 2 if a
// partial review made the first, and had no time for the second.
func firstPass(bt batch, scope *reviewScope) int {
	if scope.secondLook(bt) {
		return 2
	}
	return 1
}

// minPasses is how many passes a part gets even when the first finds nothing.
func minPasses(bt batch, scope *reviewScope) int {
	if deepLook(bt, scope) {
		return 2
	}
	return 1
}

// partLooks is how many of those passes this review has to make over a part:
// one less if a partial review made the first. It makes at least one, also over
// a small part, whose next pass is due only for what the first one found.
func partLooks(bt batch, scope *reviewScope) int {
	return max(minPasses(bt, scope)-firstPass(bt, scope)+1, 1)
}

// dueLooks is how many looks the parts a review covers are due between them.
func dueLooks(p plan, scope *reviewScope) int {
	n := 0
	for _, bt := range p.batches {
		if scope.touches(bt) {
			n += partLooks(bt, scope)
		}
	}
	return n
}

// passHeader opens a pass's output in the review's raw log. It says how long
// the pass took and what it cost, so that a slow review shows which pass, and
// how many of them, made it slow.
func passHeader(label string, took time.Duration, u llm.Response) string {
	return fmt.Sprintf("===== %s (%s, %d+%d tokens) =====", label, took.Round(time.Second), u.PromptTokens, u.CompletionTokens)
}

// integrationPass is one more review of a pull request that was split into
// parts. It gets a map of what each part changed and what the parts' own
// reviewers found, no diff, and the tools, to follow the changes that cross
// from one part to another: a part's reviewer can only be as good as the part
// it saw, and on a large pull request the first review's own summary named
// cross-part integration as what remained unchecked. A failed pass keeps what
// the parts found, as a failed later pass of a part does.
func (b *Bot) integrationPass(ctx context.Context, st settings.Settings, pr *store.PR, lc modelClient, many bool,
	p plan, in reviewInputs, all []finding, ps *reviewPass, raw *strings.Builder, take func(modelOutput, bool) (fresh, serious int)) {
	label := fmt.Sprintf("how the %d parts fit together", len(p.batches))
	if many {
		label = lc.Label() + ", " + label
	} else {
		b.setStep(ctx, pr, doneParts(p, len(all), "Following the changes across the parts"),
			"Reviewing %s#%d (%s)", pr.Repo, pr.Number, label)
	}
	var found, paths []string
	for _, f := range all {
		found = append(found, findingLine(f))
	}
	for _, bt := range p.batches {
		paths = append(paths, bt.paths...)
	}
	user := integrationPrompt(in.header, p, ps.summaries, previousFor(in.mine, paths), found, in.listRoom, in.mapRoom)
	var out modelOutput
	began := time.Now()
	usage, rawOut, err := b.chatTools(ctx, lc, st, in.rt, reviewSchema, "code_review", in.system, user, in.toolRoom, &out)
	fmt.Fprintf(raw, "%s\n%s\n\n", passHeader(label, time.Since(began), usage), rawOut)
	ps.usage.PromptTokens += usage.PromptTokens
	ps.usage.CompletionTokens += usage.CompletionTokens
	if err != nil {
		b.logf("warn", pr.Repo, pr.Number, "the review of how the parts fit together by %s failed, so the review has only what the parts found: %v", lc.Label(), err)
		return
	}
	take(out, false)
}

// reviewEvent picks the review's event from the open findings: blocking at
// the approval level, requesting at the request-changes level.
func reviewEvent(st settings.Settings, blocking, requesting int) string {
	switch {
	case st.Review.RequestChangesOn() && requesting > 0:
		return "REQUEST_CHANGES"
	case st.Review.ApprovalOn() && blocking == 0:
		return "APPROVE"
	}
	return "COMMENT"
}

// verdictLine explains the approval or change-request decision in the review
// body; "" when there's nothing to say.
// withheld is why nothing open wasn't enough for an approval ("" if it was).
func verdictLine(st settings.Settings, event string, blocking, requesting int, withheld string) string {
	switch {
	case event == "REQUEST_CHANGES":
		return fmt.Sprintf("🛑 **Changes requested:** %d unresolved finding(s) at %s or above. I'll withdraw this once they're fixed or resolved.",
			requesting, settings.SeverityInfo(st.Review.RequestChangesLevel).Label)
	case event == "APPROVE":
		return fmt.Sprintf("✅ **Approved:** no unresolved findings at %s or above.", settings.SeverityInfo(st.Review.ApprovalLevel).Label)
	case st.Review.ApprovalOn() && blocking > 0:
		return fmt.Sprintf("⛔ **Not approved:** %d unresolved finding(s) at %s or above. I'll approve once they're fixed or resolved.",
			blocking, settings.SeverityInfo(st.Review.ApprovalLevel).Label)
	case st.Review.ApprovalOn() && withheld != "":
		return "⛔ **Not approved:** " + withheld
	}
	return "" // nothing blocks, or GitHub refused the approval or change request (the log says why)
}

// chatJSON asks for structured output, retrying once with a nudge if the
// model's reply isn't valid JSON. If it still isn't and lc fails over, the
// next model takes over, with the same tries.
func (b *Bot) chatJSON(ctx context.Context, lc llm.Client, st settings.Settings, schema map[string]any, schemaName, system, user string, out any) (llm.Response, string, error) {
	return b.chatJSONMsgs(ctx, lc, st, schema, schemaName, []llm.Message{{Role: "system", Content: system}, {Role: "user", Content: user}}, out)
}

// chatJSONMsgs is chatJSON for a conversation already under way.
func (b *Bot) chatJSONMsgs(ctx context.Context, lc llm.Client, st settings.Settings, schema map[string]any, schemaName string, msgs []llm.Message, out any) (llm.Response, string, error) {
	var total llm.Response
	var rawAll strings.Builder
	for {
		usage, err := b.chatJSONOnce(ctx, lc, st, schema, schemaName, msgs, out, &rawAll)
		total.PromptTokens += usage.PromptTokens
		total.CompletionTokens += usage.CompletionTokens
		var bad badJSON
		if f, ok := lc.(*failover); ok && errors.As(err, &bad) && ctx.Err() == nil && f.skip(err) {
			rawAll.WriteString("\n----- next model -----\n")
			continue
		}
		return total, rawAll.String(), err
	}
}

// badJSON is a model's answers not being the JSON asked for, after its tries.
type badJSON struct{ err error }

func (e badJSON) Error() string { return "model did not return valid JSON: " + e.err.Error() }
func (e badJSON) Unwrap() error { return e.err }

// chatJSONOnce is chatJSON's tries with the model in use.
func (b *Bot) chatJSONOnce(ctx context.Context, lc llm.Client, st settings.Settings, schema map[string]any, schemaName string, start []llm.Message, out any, rawAll *strings.Builder) (llm.Response, error) {
	msgs := append([]llm.Message(nil), start...)
	var total llm.Response
	var lastErr error
	at := inUse(lc)
	for attempt := 1; attempt <= 2; attempt++ {
		resp, err := lc.Chat(ctx, llm.Request{
			// MaxTokens 0: the answering model's own output cap (see tuned).
			// The prompt was sized for the tightest model's input budget,
			// so it plus any model's own output fits that model's context.
			Messages: msgs, Schema: schema, SchemaName: schemaName,
			Temperature: st.LLM.Temperature,
		})
		if err != nil {
			return total, err
		}
		if now := inUse(lc); now != at {
			// The model in use failed and the next answered: that one gets
			// its own tries, starting from this answer.
			at, attempt, msgs = now, 1, msgs[:len(start)]
			rawAll.WriteString("\n----- next model -----\n")
		}
		total.PromptTokens += resp.PromptTokens
		total.CompletionTokens += resp.CompletionTokens
		rawAll.WriteString(resp.Content)
		// A reply cut off at the output limit isn't used even if it holds a
		// complete object: what was cut may be the rest of the answer.
		if resp.Truncated {
			lastErr = errors.New("the reply was cut off at the output token limit")
		} else if lastErr = decodeRequired(schema, resp.Content, out); lastErr == nil {
			return total, nil
		}
		hint := fmt.Sprintf("Your reply was not a valid JSON object in the required format (%v).", lastErr)
		switch {
		case resp.Truncated && schemaName == "code_review":
			// Not a cap on findings: the review asks again for what's left out.
			hint = "Your reply was cut off because it was too long. Keep every text field short, and if it still won't fit, report the most severe issues first: you will be asked for the rest afterwards."
		case resp.Truncated:
			hint = "Your reply was cut off because it was too long. Be briefer: keep every text field short."
		}
		msgs = append(msgs,
			llm.Message{Role: "assistant", Content: textutil.Truncate(resp.Content, 2000)},
			llm.Message{Role: "user", Content: hint + " Respond again with ONLY the JSON object, nothing else."})
		rawAll.WriteString("\n----- retry -----\n")
	}
	return total, badJSON{lastErr}
}

// decodeRequired decodes the JSON object in content into out if it has every
// field the schema requires, none of them null: {}, "comments": null or one
// finding on its own would otherwise
// read as an answer that found nothing. An object without them is skipped
// whole, never searched for one inside it, and a malformed one isn't passed
// over for an object inside or after it (see llm.DecodeRequired).
func decodeRequired(schema map[string]any, content string, out any) error {
	req, _ := schema["required"].([]string)
	return llm.DecodeRequired(content, req, out)
}

func (b *Bot) synthesizeSummary(ctx context.Context, lc llm.Client, st settings.Settings, gp *github.PullRequest, parts []string, fs []finding) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Pull request: %s\n\nThe review was done in %d parts (parts of the diff, or reviews by different models). Their summaries:\n", gp.Title, len(parts))
	for i, s := range parts {
		fmt.Fprintf(&sb, "\nPart %d: %s\n", i+1, s)
	}
	if len(fs) > 0 {
		sb.WriteString("\nIssues found:\n")
		for _, f := range fs {
			fmt.Fprintf(&sb, "- %s %s (%s)\n", settings.SeverityInfo(f.Severity).Label, f.Title, f.Path)
		}
	}
	sb.WriteString("\nWrite one overall summary of the pull request in 2-5 sentences: what it changes and the main risks. Plain markdown, no headings, no preamble.")
	resp, err := lc.Chat(ctx, llm.Request{
		Messages: []llm.Message{
			{Role: "system", Content: "You write the overall summary for an automated pull request review."},
			{Role: "user", Content: sb.String()},
		},
		Temperature: st.LLM.Temperature, MaxTokens: 1024,
	})
	if err == nil {
		if s := llm.StripThinking(resp.Content); s != "" {
			return s
		}
	}
	return strings.Join(parts, "\n\n")
}

// normFinding cleans up a finding as the model wrote it: its level, text and
// path. ok is false when nothing is left of it.
func normFinding(p plan, f finding) (finding, bool) {
	f.Severity = normSeverity(f.Severity)
	f.Body = sanitizeModelText(f.Body)
	if strings.TrimSpace(f.Title) == "" {
		f.Title = textutil.Truncate(textutil.FirstLine(f.Body), 100)
	}
	f.Title = sanitizeModelLine(f.Title)
	// A model's path may be loosely written; a held finding's (it has Seen)
	// is a real file's name, and stays it even if the PR no longer shows
	// that file: it's posted as a note rather than moved to a similar name.
	if f.Seen == "" && !f.Repo {
		f.Path = matchPath(p.files, f.Path)
	}
	return f, f.Title != "" || f.Body != ""
}

// sameFinding reports whether two findings are the same issue: the same
// file and line, and much the same claim. Findings on different lines are
// never merged, however alike: two queries side by side can have the same
// flaw, described in the same words, and both need fixing. The cost is the
// odd duplicate when a later pass places one a line off.
func sameFinding(a, b finding) bool {
	return a.Path == b.Path && a.Line == b.Line &&
		(strings.EqualFold(a.Title, b.Title) || similarity(a.Title, b.Title) >= 0.5)
}

// seenFinding reports whether fs already has f. If it does, at a lower
// level, that one is raised to f's: the same issue found again counts at
// its most severe.
func seenFinding(f finding, fs []finding) bool {
	k := sameIndex(f, fs)
	if k >= 0 && settings.SeverityRank(f.Severity) < settings.SeverityRank(fs[k].Severity) {
		fs[k].Severity = f.Severity
	}
	return k >= 0
}

// sameIndex is the index of the finding in fs that is the same issue as f,
// or -1.
func sameIndex(f finding, fs []finding) int {
	for k := range fs {
		if sameFinding(f, fs[k]) {
			return k
		}
	}
	return -1
}

// prepareFindings normalizes, filters, de-duplicates and places findings:
// inline ones target a commentable diff line; the rest become notes. Past
// limit (0 for none), the least severe are held for the next review
// rather than dropped.
func prepareFindings(st settings.Settings, p plan, all []finding, mine []github.ReviewComment, limit int) (inline, notes, held []finding, dropped int) {
	maxRank := settings.SeverityRank(st.Review.CommentLevel)
	var kept []finding
	for _, f := range all {
		f, ok := normFinding(p, f)
		if !ok {
			continue
		}
		if settings.SeverityRank(f.Severity) > maxRank {
			dropped++
			continue
		}
		// The same issue again keeps the first, at the more severe level.
		if seenFinding(f, kept) {
			continue
		}
		if isDuplicate(st, f, mine) {
			dropped++
			continue
		}
		kept = append(kept, f)
	}
	sort.SliceStable(kept, func(i, j int) bool {
		return settings.SeverityRank(kept[i].Severity) < settings.SeverityRank(kept[j].Severity)
	})
	if limit > 0 && len(kept) > limit {
		held = append([]finding(nil), kept[limit:]...)
		kept = kept[:limit]
	}
	for _, f := range kept {
		if f.Note {
			notes = append(notes, f)
			continue
		}
		if df := p.files[f.Path]; df != nil {
			if df.Valid(f.Line) {
				inline = append(inline, f)
				continue
			}
			if n, ok := df.Nearest(f.Line, 3); ok {
				f.Line = n
				inline = append(inline, f)
				continue
			}
		}
		notes = append(notes, f)
	}
	return inline, notes, held, dropped
}

// matchPath maps a model-provided path onto a real file in the diff.
func matchPath(files map[string]*diff.File, p string) string {
	if _, ok := files[p]; ok {
		return p // exactly as written: a name may start or end with a space or a backtick
	}
	p = strings.TrimSpace(strings.Trim(p, "`"))
	if _, ok := files[p]; ok {
		return p
	}
	if name := sameCleaned(maps.Keys(files), p); name != "" {
		return name
	}
	for _, pre := range []string{"a/", "b/", "./", "/"} {
		if q := strings.TrimPrefix(p, pre); q != p {
			if _, ok := files[q]; ok {
				return q
			}
		}
	}
	var match string
	for name := range files {
		if strings.HasSuffix(name, "/"+p) || strings.HasSuffix(p, "/"+name) {
			if match != "" {
				return p // ambiguous
			}
			match = name
		}
	}
	if match != "" {
		return match
	}
	return p
}

// tidyPath is a path as a finding's is read: without the blanks and backticks
// around it.
func tidyPath(p string) string {
	return cleanRepoPath(strings.Trim(strings.TrimSpace(p), "`"))
}

// sameCleaned finds the name that reads the same as p once both are tidied: a
// model may leave out a blank that a file's name ends with. Of several, it's
// the first in order, as a finding on the wrong one is better than none. "" if
// there is none.
func sameCleaned(names iter.Seq[string], p string) string {
	want, match := tidyPath(p), ""
	if want == "" {
		return ""
	}
	for name := range names {
		if tidyPath(name) == want && (match == "" || name < match) {
			match = name
		}
	}
	return match
}

// isDuplicate reports whether a previous bot comment already raised this
// issue. One that raised it at a level that doesn't hold back approval doesn't
// stand for a finding at a level that does.
func isDuplicate(st settings.Settings, f finding, mine []github.ReviewComment) bool {
	for _, c := range mine {
		if c.Path != f.Path {
			continue
		}
		d := c.AnyLine() - f.Line
		if d < 0 {
			d = -d
		}
		if d <= 10 && similarity(f.Title, findingTitle(c.Body)) >= 0.5 &&
			(!holdsBack(st, f.Severity) || holdsBack(st, findingSeverity(c.Body))) {
			return true
		}
	}
	return false
}

func similarity(a, b string) float64 {
	wa, wb := words(a), words(b)
	if len(wa) == 0 || len(wb) == 0 {
		return 0
	}
	inter := 0
	for w := range wa {
		if wb[w] {
			inter++
		}
	}
	return float64(inter) / float64(len(wa)+len(wb)-inter)
}

func words(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_')
	}) {
		if len(w) > 2 {
			out[w] = true
		}
	}
	return out
}

var pLevelRE = regexp.MustCompile(`\bp([1-5])\b`)

func severityIDs() []string {
	ids := make([]string, 0, len(settings.Severities))
	for _, s := range settings.Severities {
		ids = append(ids, s.ID)
	}
	return ids
}

// normSeverity maps whatever the model wrote onto P1..P5. Besides the IDs it
// accepts full labels ("[P3] MINOR (Defect)") and common words for each level.
func normSeverity(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if m := pLevelRE.FindStringSubmatch(s); m != nil {
		return "P" + m[1]
	}
	switch {
	case strings.Contains(s, "quality"):
		return "P4"
	case strings.Contains(s, "defect"):
		return "P3"
	}
	switch strings.Trim(s, "[]() ") {
	case "critical", "blocker", "severe":
		return "P1"
	case "major", "high", "error", "important":
		return "P2"
	case "maintainability", "refactor", "readability", "suggestion", "improvement", "test", "tests":
		return "P4"
	case "nit", "nitpick", "low", "info", "style", "trivial", "cosmetic":
		return "P5"
	default: // "minor", "medium", "bug", unknown
		return "P3"
	}
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// commentLimit is a review's round (0 if unknown) and how many findings it
// may post (0: all of them), given how many reviews the bot has posted on
// the PR (posted, or err if they couldn't be counted). Past its limit a
// review holds the least severe findings for the next one, except the last
// automatic review, which has no next. If the reviews can't be counted,
// this may be the last: nothing is held, since no later review might post it.
func commentLimit(st settings.Settings, posted int, err error) (round, limit int) {
	if err != nil {
		return 0, 0
	}
	round = posted + 1 // this one isn't "posted" yet
	if round >= st.Review.MaxRounds {
		return round, 0
	}
	return round, st.Review.MaxComments
}
