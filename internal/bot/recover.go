package bot

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// A review costs model calls, so the bot must know about each one it starts,
// however it ends. An attempt is therefore recorded before its work begins,
// and taken back if the review ends for a reason that isn't its own: a push,
// a usage limit, or the bot being stopped. What stops the bot itself (a crash,
// or the machine running out of memory) is then counted like any other
// failure, and a review that keeps doing it is given up on after maxAttempts.
//
// With several reviews under way at a crash, it isn't known which was to
// blame, so none is counted. They're reviewed again one at a time instead (the
// store's interrupted_reviews): the next crash then has one of them under way.

// errNotRecorded: the store took no record of the review, so it wasn't run.
var errNotRecorded = errors.New("the review couldn't be recorded, so it wasn't started")

// storeRetry is how long new reviews wait after the store failed to record
// one, twice as long each time in a row, up to storeRetryMax.
// (Variables so a test can shorten them.)
var (
	storeRetry    = time.Minute
	storeRetryMax = 30 * time.Minute
)

// storeFailed notes that the store failed to record a review or a reply about
// to start, so no more are started for a while.
func (b *Bot) storeFailed(what string, err error) {
	b.mu.Lock()
	now := time.Now()
	fresh := !now.Before(b.storeHold) // else another worker has just noted it
	if fresh {
		b.storeWait = min(max(b.storeWait*2, storeRetry), storeRetryMax)
		b.storeHold = now.Add(b.storeWait)
	}
	wait := b.storeWait
	b.mu.Unlock()
	if fresh {
		b.log.Error("the database refused a write, so no review or reply starts until it takes one (is the disk full?)", "write", what, "err", err, "next try", wait)
	}
}

// storeWrote notes that the store recorded a review about to start.
func (b *Bot) storeWrote() {
	b.mu.Lock()
	b.storeWait, b.storeHold = 0, time.Time{}
	b.mu.Unlock()
}

// storeReady reports whether reviews can be recorded, as far as is known.
// After a failure it's false until a while has passed and a small write works.
func (b *Bot) storeReady() bool {
	hold := b.storeHeldUntil()
	if hold.IsZero() {
		return true
	}
	if time.Now().Before(hold) {
		return false
	}
	if err := b.store.CheckWritable(); err != nil {
		b.storeFailed("check", err)
		return false
	}
	return true
}

func (b *Bot) storeHeldUntil() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.storeHold
}

// countAttempt counts a review of pr's head that is about to start.
func countAttempt(pr *store.PR) {
	if pr.AttemptSHA != pr.HeadSHA {
		pr.AttemptSHA, pr.Attempts = pr.HeadSHA, 0
	}
	pr.Attempts++
}

// uncountAttempt takes back the attempt counted as pr's review started.
func uncountAttempt(pr *store.PR) {
	pr.Attempts = max(pr.Attempts-1, 0)
}

// failAttempt settles pr after a review of it failed: tried again later, or
// given up on. Its attempt is counted already, unless the head has changed
// since: then the failure counts against the commit that is due now.
func failAttempt(pr *store.PR, force bool, reason string) (retry bool) {
	if pr.AttemptSHA != pr.HeadSHA || pr.Attempts == 0 {
		pr.AttemptSHA, pr.Attempts = pr.HeadSHA, 1
	}
	pr.LastError = reason
	if pr.Attempts >= maxAttempts {
		pr.Status = "error"
		return false
	}
	pr.Status = "pending"
	pr.ForceRetry = force && pr.Open
	pr.NotBefore = time.Now().Add(time.Duration(pr.Attempts*pr.Attempts) * 2 * time.Minute).Unix()
	return true
}

// stopping reports whether ctx ended because the bot is stopping, rather than
// for a push or the job's time limit.
func stopping(ctx context.Context) bool {
	return ctx.Err() != nil && errors.Is(context.Cause(ctx), context.Canceled)
}

// recovered is deferred where a panic must end one piece of work rather than
// the bot: it turns the panic into *err. what names the work.
func (b *Bot) recovered(repo string, number int, what string, err *error) {
	if r := recover(); r != nil {
		b.logPanic(repo, number, what, r)
		if err != nil {
			*err = fmt.Errorf("internal error in %s", what)
		}
	}
}

func (b *Bot) logPanic(repo string, number int, what string, r any) {
	b.logf("error", repo, number, "internal error in %s: %v", what, r)
	b.log.Error("panic", "stack", string(debug.Stack()))
}

// recoverInterrupted deals with what a run of the bot that ended without
// Shutdown left under way. It runs at start, before any job.
func (b *Bot) recoverInterrupted() {
	if err := b.store.EndInterruptedReviews(); err != nil {
		b.log.Warn("close interrupted reviews", "err", err)
	}
	marked, err := b.store.InterruptedReviews()
	if err != nil {
		b.log.Warn("read interrupted reviews", "err", err)
		marked = map[store.PRKey]bool{}
	}
	var gaveUp []*store.PR
	defer func() { b.checkGivenUp(gaveUp) }() // once prMu is free
	b.prMu.Lock()
	defer b.prMu.Unlock()
	prs, err := b.store.ReviewingPRs()
	if err != nil {
		b.log.Warn("read reviews under way", "err", err) // settleLeftReviews tries again
		return
	}
	// To blame: the only review under way, or the only one that had been
	// under way in an earlier crash too.
	suspect := -1
	for i, pr := range prs {
		if len(prs) == 1 || marked[store.PRKey{Repo: pr.Repo, Number: pr.Number}] {
			if suspect >= 0 {
				suspect = -1
				break
			}
			suspect = i
		}
	}
	for i := range prs {
		pr := &prs[i]
		switch {
		case b.reviewPosted(pr):
			// The review was done; only the PR's own record of it is missing.
			b.markReviewed(pr)
		case i == suspect:
			if failAttempt(pr, pr.ForceRetry, "The bot stopped unexpectedly while reviewing this pull request.") {
				b.logAs(pr.AccountID, "warn", pr.Repo, pr.Number, "the bot stopped unexpectedly during this review (attempt %d/%d, will retry)", pr.Attempts, maxAttempts)
			} else {
				gaveUp = append(gaveUp, pr)
				b.logAs(pr.AccountID, "error", pr.Repo, pr.Number, "giving up on this review: the bot has stopped unexpectedly during it, or it has failed, %d times", pr.Attempts)
			}
		default:
			uncountAttempt(pr)
			pr.Status, pr.NotBefore = "pending", 0
			b.logAs(pr.AccountID, "info", pr.Repo, pr.Number, "the bot stopped unexpectedly during this review; it starts again")
		}
		if pr.Status == "pending" {
			k := store.PRKey{Repo: pr.Repo, Number: pr.Number}
			if err := b.store.SetInterrupted(k.Repo, k.Number, true); err != nil {
				b.log.Warn("mark interrupted review", "err", err)
			}
			marked[k] = true
		}
		if err := b.store.SavePR(pr); err != nil {
			b.log.Warn("put back interrupted review", "repo", pr.Repo, "pr", pr.Number, "err", err)
		}
	}
	if err := b.store.ForgetSettledInterruptions(); err != nil {
		b.log.Warn("forget settled interruptions", "err", err)
	}
	b.mu.Lock()
	b.interrupted = marked
	b.mu.Unlock()
}

// checkGivenUp has the PRs whose review was given up on looked at: an approval
// of an earlier commit doesn't stand for the one that couldn't be reviewed (see
// syncApproval). The caller doesn't hold prMu.
func (b *Bot) checkGivenUp(prs []*store.PR) {
	for _, pr := range prs {
		b.enqueue(job{kind: jobReplies, repo: pr.Repo, number: pr.Number, org: pr.AccountID})
	}
}

// reviewPosted reports whether the review of pr that was under way is recorded
// as posted: a whole one of its head, against its base branch. One asked for by
// hand may repeat an earlier review of the same commit, which isn't it.
func (b *Bot) reviewPosted(pr *store.PR) bool {
	rv, err := b.store.LatestPostedReview(pr.AccountID, pr.Repo, pr.Number)
	return err == nil && rv != nil && pr.HeadSHA != "" && rv.HeadSHA == pr.HeadSHA && !rv.Unfinished() &&
		sameBase(rv, pr) && (!pr.ForceRetry || rv.ID > pr.ReviewAfter)
}

// sameBase reports whether rv was made against pr's base branch, as far as
// that was recorded.
func sameBase(rv *store.Review, pr *store.PR) bool {
	return rv.BaseRef == "" || pr.BaseRef == "" || rv.BaseRef == pr.BaseRef
}

// markReviewed settles pr as reviewed at its head.
func (b *Bot) markReviewed(pr *store.PR) {
	pr.ReviewedSHA, pr.Attempts, pr.LastError, pr.Status = pr.HeadSHA, 0, "", ""
	pr.ForceRetry = false
	b.recompute(pr, b.SettingsFor(pr.AccountID))
}

// interruptedTurn picks which of the due PRs that were interrupted by the bot
// stopping may be reviewed now: the one tried least, and only while none of
// the others is queued or under way. One is returned at most.
func (b *Bot) interruptedTurn(due []store.PR) *store.PR {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k := range b.interrupted {
		key := job{kind: jobReview, repo: k.Repo, number: k.Number}.key()
		if _, queued := b.queued[key]; queued || b.running[key] {
			return nil
		}
	}
	var next *store.PR
	for i := range due {
		if b.interrupted[store.PRKey{Repo: due[i].Repo, Number: due[i].Number}] && (next == nil || due[i].Attempts < next.Attempts) {
			next = &due[i]
		}
	}
	return next
}

func (b *Bot) wasInterrupted(pr *store.PR) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.interrupted[store.PRKey{Repo: pr.Repo, Number: pr.Number}]
}

// clearInterrupted notes that a review of pr has ended by itself, so it needn't
// be kept apart from other interrupted ones any more.
func (b *Bot) clearInterrupted(pr *store.PR) {
	if !b.wasInterrupted(pr) {
		return
	}
	if err := b.store.SetInterrupted(pr.Repo, pr.Number, false); err != nil {
		b.log.Warn("clear interrupted review", "err", err)
	}
	b.mu.Lock()
	delete(b.interrupted, store.PRKey{Repo: pr.Repo, Number: pr.Number})
	b.mu.Unlock()
}

// Shutdown puts back the reviews under way as the bot stops. Run's context has
// been cancelled, so they're ending already; Shutdown waits for that, up to
// wait, and then puts back any that hasn't ended. They count as no attempt,
// and start again at the next start. One that has ended, but whose result
// couldn't be recorded, is settled by that result instead. A PR that can't be
// saved stays recorded as being reviewed, for recoverInterrupted to deal with.
func (b *Bot) Shutdown(wait time.Duration) {
	for end := time.Now().Add(wait); b.busy() && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
	b.flushReviews()
	b.prMu.Lock()
	defer b.prMu.Unlock()
	prs, err := b.store.ReviewingPRs()
	if err != nil {
		b.log.Warn("read reviews under way", "err", err)
		return
	}
	for i := range prs {
		if !b.settleEnded(&prs[i]) {
			b.putBack(&prs[i])
		}
		if err := b.store.SavePR(&prs[i]); err != nil {
			b.log.Warn("put back review", "repo", prs[i].Repo, "pr", prs[i].Number, "err", err)
		}
	}
}

// putBack makes pr, whose review was cut short by the bot stopping, due again.
// One asked for by hand still is (see PR.ForceRetry).
func (b *Bot) putBack(pr *store.PR) {
	uncountAttempt(pr)
	pr.Status, pr.NotBefore = "", 0
	b.recompute(pr, b.SettingsFor(pr.AccountID))
}

// busy reports whether a worker is running a job.
func (b *Bot) busy() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, a := range b.working {
		if a.What != "" {
			return true
		}
	}
	return false
}

// settleLeftReviews settles the PRs that are recorded as being reviewed though
// no review of them is running: the store refused to record how one ended, or
// it couldn't be read. Left as they are, they'd never be reviewed again. How a
// review ended is remembered, so it's recorded once the store takes it;
// where that isn't known, the review counts as failed.
func (b *Bot) settleLeftReviews() {
	b.flushReviews()
	var gaveUp []*store.PR
	defer func() { b.checkGivenUp(gaveUp) }() // once prMu is free
	b.prMu.Lock()
	defer b.prMu.Unlock()
	prs, err := b.store.ReviewingPRs()
	if err != nil {
		return
	}
	for i := range prs {
		pr := &prs[i]
		k := prNumberKey(pr.Repo, pr.Number)
		b.mu.Lock()
		running := b.runOf(pr) != nil
		b.mu.Unlock()
		if running {
			continue
		}
		if !b.settleEnded(pr) {
			if failAttempt(pr, pr.ForceRetry, "The review ended without its result being recorded.") {
				b.logAs(pr.AccountID, "warn", pr.Repo, pr.Number, "the review ended without its result being recorded (attempt %d/%d, will retry)", pr.Attempts, maxAttempts)
			} else {
				b.logAs(pr.AccountID, "error", pr.Repo, pr.Number, "giving up on this review: it has failed, or ended without its result being recorded, %d times", pr.Attempts)
			}
		}
		if err := b.store.SavePR(pr); err != nil {
			b.storeFailed("review result", err)
			return
		}
		if !pr.Open {
			b.prClosed(pr)
		}
		if pr.Status == "error" {
			gaveUp = append(gaveUp, pr)
		}
		b.clearInterrupted(pr)
		b.mu.Lock()
		delete(b.unsaved, k)
		b.mu.Unlock()
	}
}

// flushReviews records the reviews whose end the store refused to take.
func (b *Bot) flushReviews() {
	b.mu.Lock()
	recs := b.unsavedReviews
	b.unsavedReviews = nil
	b.mu.Unlock()
	for _, rec := range recs {
		b.saveReview(rec)
	}
}

// settleEnded settles pr, recorded as being reviewed, by how its review ended:
// as remembered where the store refused to take it, or as the review's own
// record has it. It's false if neither says. The caller holds prMu.
func (b *Bot) settleEnded(pr *store.PR) bool {
	b.mu.Lock()
	end, known := b.unsaved[prNumberKey(pr.Repo, pr.Number)]
	b.mu.Unlock()
	switch {
	case known && end.AccountID == pr.AccountID:
		rebased := end.BaseRef != pr.BaseRef
		if !rebased { // against another base, what was reviewed doesn't count (see applyPull)
			pr.ReviewedSHA, pr.AttemptSHA, pr.Attempts = end.ReviewedSHA, end.AttemptSHA, end.Attempts
		}
		if !end.Open && !newerOnGitHub(pr.GHUpdatedAt, end.GHUpdatedAt) {
			// The review found it closed (see settleReview), and it hasn't been
			// reopened since (see pullSaved).
			pr.Open, pr.GHUpdatedAt = false, end.GHUpdatedAt
		}
		moved := rebased || end.HeadSHA != pr.HeadSHA
		pr.Status, pr.LastError, pr.NotBefore, pr.ForceRetry = end.Status, end.LastError, max(end.NotBefore, pr.NotBefore), end.ForceRetry && pr.ForceRetry
		if moved || !pr.Open {
			pr.Status = ""
		}
		b.recompute(pr, b.SettingsFor(pr.AccountID))
	case b.reviewPosted(pr):
		b.markReviewed(pr)
	default:
		return false
	}
	return true
}

// saveOutcome records pr, whose review has just ended. If it can't be, it's
// kept for settleLeftReviews, and it's false. The caller holds prMu.
func (b *Bot) saveOutcome(pr *store.PR) (saved bool) {
	err := b.store.SavePR(pr)
	b.mu.Lock()
	if k := prNumberKey(pr.Repo, pr.Number); err != nil {
		b.unsaved[k] = *pr
	} else {
		delete(b.unsaved, k)
	}
	b.mu.Unlock()
	if err != nil {
		b.storeFailed("review result", err)
	}
	return err == nil
}

// saveReview records how a review ended, or keeps it to be tried again.
func (b *Bot) saveReview(rec *store.Review) {
	if rec.ID == 0 {
		return
	}
	if err := b.store.UpdateReview(rec); err != nil {
		b.mu.Lock()
		if len(b.unsavedReviews) < 100 {
			b.unsavedReviews = append(b.unsavedReviews, rec)
		}
		b.mu.Unlock()
		b.storeFailed("review record", err)
	}
}

// markPosting records what a review is about to post. If the bot stops before
// GitHub's answer is recorded, the next run looks for the review there (see
// confirmPosted) rather than paying for it, and posting it, again. shown says
// which of its notes its text has room for.
func (b *Bot) markPosting(rec *store.Review, ri reviewInfo, shown []bool, event string) error {
	rec.Status, rec.Event, rec.Summary = store.ReviewPosting, event, ri.summary
	countPosted(rec, ri, shown)
	if ri.partial != nil {
		rec.Unreviewed, rec.SecondLook = ri.partial.unreviewed, ri.partial.secondLook
	}
	if err := b.store.UpdateReview(rec); err != nil {
		rec.Status = "error"
		return fmt.Errorf("record the review before posting it: %w", err)
	}
	return nil
}

// countPosted counts in rec the findings that ri posts: those inline, and the
// notes that shown has.
func countPosted(rec *store.Review, ri reviewInfo, shown []bool) {
	noFindings(rec)
	count := func(f finding) {
		if r := settings.SeverityRank(f.Severity); r > 0 {
			rec.Sev[r-1]++
		}
	}
	for _, f := range ri.inline {
		rec.Comments++
		count(f)
	}
	for i, f := range ri.notes {
		if shown[i] {
			rec.Notes++
			count(f)
		}
	}
}

// noFindings has rec, a review that GitHub doesn't have, count none as posted.
func noFindings(rec *store.Review) { rec.Comments, rec.Notes, rec.Sev = 0, 0, [5]int{} }

// mayBePosted reports whether GitHub may have taken a review though posting it
// ended with err: anything but its refusal.
func mayBePosted(err error) bool {
	var ae *github.APIError
	return err != nil && (!errors.As(err, &ae) || ae.Status >= 500)
}

// confirmPosted finds out whether a review of pr that was being posted as the
// bot stopped, or as the connection broke, reached GitHub, and records it. pr's
// stored row is brought up to date too, so a commit whose review did arrive
// isn't reviewed again. covered reports that it's the commit due now, against
// the base branch it has now.
func (b *Bot) confirmPosted(ctx context.Context, st settings.Settings, pr *store.PR) (covered bool, err error) {
	b.flushReviews() // so none of them replaces what's recorded here
	rec, err := b.store.UnconfirmedReview(pr.AccountID, pr.Repo, pr.Number)
	if err != nil || rec == nil {
		return false, err
	}
	app, err := b.getApp(ctx, st)
	if err != nil {
		return false, err
	}
	cl := app.Installation(pr.InstallationID)
	posted, err := cl.Reviews(ctx, pr.Repo, pr.Number)
	if err != nil {
		return false, fmt.Errorf("check whether the last review was posted: %w", err)
	}
	var found *github.Review
	for i := range posted {
		rv := &posted[i]
		if !strings.EqualFold(rv.User.Login, b.BotLogin()) || rv.CommitID != rec.HeadSHA || strings.Contains(rv.Body, approvalMarker) {
			continue // (an approval between reviews isn't one: see syncApproval)
		}
		known, err := b.store.HasGitHubReview(pr.AccountID, pr.Repo, pr.Number, rv.ID)
		if err != nil {
			return false, err
		}
		if !known {
			found = rv
		}
	}
	// Before the record: until that's saved, all of this is done again.
	if err := b.settleHeld(pr, found != nil); err != nil {
		return false, fmt.Errorf("settle the findings of the last review: %w", err)
	}
	if found == nil {
		rec.Status, rec.Error = "error", "This review didn't reach GitHub."
		noFindings(rec)
		return false, b.store.UpdateReview(rec)
	}
	// The rest, a newer commit or the change to a new base is still due.
	covered = !rec.Unfinished() && rec.HeadSHA == pr.HeadSHA && sameBase(rec, pr)
	if covered {
		// Saved before the record: if either fails, the review is still looked
		// for next time, and isn't made again.
		if err := b.saveCovered(pr, rec); err != nil {
			return false, err
		}
	}
	rec.Status, rec.Error, rec.GHReviewID, rec.URL = "posted", "", found.ID, found.HTMLURL
	if err := b.store.UpdateReview(rec); err != nil {
		return false, err
	}
	b.recordVerdict(pr, found.ID, rec.Event)
	if missed := missedFiles(rec); missed != "" {
		// As it would have done itself, had it heard back.
		b.dismissStanding(ctx, st, cl, pr, b.BotLogin(), standing{withdrawApproval: st.Review.ApprovalOn(), why: missed}, posted)
	}
	b.logf("info", pr.Repo, pr.Number, "the review of %s had reached GitHub, though the bot didn't hear so then", short(rec.HeadSHA))
	return covered, nil
}

// saveCovered records, in pr and its stored row, that rec reviewed its commit.
func (b *Bot) saveCovered(pr *store.PR, rec *store.Review) error {
	b.prMu.Lock()
	defer b.prMu.Unlock()
	cur, err := b.store.GetPR(pr.Repo, pr.Number)
	if err != nil {
		return err
	}
	pr.ReviewedSHA = rec.HeadSHA
	if cur == nil || cur.AccountID != pr.AccountID || cur.HeadSHA != pr.HeadSHA || !sameBase(rec, cur) {
		return nil // moved on since pr was read: that's due by itself
	}
	b.markReviewed(cur) // a review asked for by hand has been given too
	if err := b.store.SavePR(cur); err != nil {
		return err
	}
	b.clearInterrupted(cur)
	return nil
}
