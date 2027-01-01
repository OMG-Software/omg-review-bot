package bot

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// Each organization gets at most its daily review limit (set by an
// administrator, store.DefaultDailyReviews unless changed) of reviews in any
// 24 hours. A review counts from when it started, so the window rolls: a
// place frees up 24 hours after the review that took it.
//
// A review the limit stops leaves its PR at the "daily" status, with one
// comment saying why and when reviews resume. Nothing more is reviewed on
// that PR, pushes included, until releaseDailyCapped finds room again.
// Replies in its threads go on as usual.

// dailyWindow is the period the daily review limit covers.
const dailyWindow = 24 * time.Hour

// DailyQuota is an organization's daily review limit and how much of it is taken.
type DailyQuota struct {
	Limit int
	store.DailyUsage
	// ResetAt is when the oldest review in the window drops out of it,
	// freeing a place (zero if no review was posted in the window).
	ResetAt time.Time
	// Own: the organization uses its own models, so the limit doesn't apply
	// (and reviews run on them don't count towards it).
	Own bool
}

// Used counts the posted reviews and those under way.
func (q DailyQuota) Used() int { return q.Posted + q.Reviewing }

// Full reports whether no review can start now: the places left are taken,
// or kept for PRs the limit held and has let through.
func (q DailyQuota) Full() bool { return !q.Own && q.Used()+q.Reserved >= q.Limit }

// Free is how many held PRs can be let through now: the places left, less
// the PRs already waiting for one.
func (q DailyQuota) Free() int {
	if q.Own {
		return math.MaxInt
	}
	return q.Limit - q.Used() - q.Due
}

// DailyQuota returns accountID's daily review limit and usage at now.
func (b *Bot) DailyQuota(accountID int64, now time.Time) (DailyQuota, error) {
	limit, err := b.store.OrgDailyLimit(accountID)
	if err != nil {
		return DailyQuota{}, err
	}
	u, err := b.store.DailyReviewUsage(accountID, now.Add(-dailyWindow).Unix(), now.Unix())
	if err != nil {
		return DailyQuota{}, err
	}
	own, err := b.store.OrgHasOwnModels(accountID)
	if err != nil {
		return DailyQuota{}, err
	}
	q := DailyQuota{Limit: limit, DailyUsage: u, Own: own}
	if u.Oldest > 0 {
		q.ResetAt = time.Unix(u.Oldest, 0).Add(dailyWindow)
	}
	return q, nil
}

// dailyCapped reports whether pr's organization has no review left for now.
// The caller holds prMu, so no two workers can take the last place. If
// the usage can't be read, the review goes ahead, as with the round limit.
func (b *Bot) dailyCapped(pr *store.PR) (DailyQuota, bool) {
	q, err := b.DailyQuota(pr.AccountID, time.Now())
	if err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not count the organization's reviews today: %v", err)
		return q, false
	}
	if released(pr) && !b.reviewsOff(pr) { // none is kept while its repository is off (see store.DailyReviewUsage)
		q.Reserved-- // the place kept is this PR's own
	}
	return q, q.Full()
}

// released reports whether the daily limit held pr and has let it through:
// a place is kept for it until its review starts. (A PR the limit holds again
// keeps its HeldAt, and so its place in the release order.)
func released(pr *store.PR) bool {
	return pr.Status == "pending" && pr.HeldAt > 0 && (!pr.Skip || pr.ForceRetry)
}

// releaseDailyCapped lets PRs held by the daily review limit be reviewed
// again, as far as their organization has room: those of the repositories with
// the highest priority first, and of these the longest held. Freeing
// only as many as fit keeps the others from being queued and held again
// (and told about it again). It also notes when the next place frees up, so
// the run loop wakes then.
func (b *Bot) releaseDailyCapped(st settings.Settings) {
	prs, err := b.store.DailyCappedPRs()
	if err != nil {
		b.log.Warn("PRs at their daily review limit", "err", err)
		return
	}
	b.sortByPriority(prs)
	now := time.Now()
	var wake time.Time
	free := map[int64]int{}
	quota := map[int64]DailyQuota{}
	for _, p := range prs {
		q, ok := quota[p.AccountID]
		if !ok {
			if q, err = b.DailyQuota(p.AccountID, now); err != nil {
				b.log.Warn("daily review usage", "account", p.AccountID, "err", err)
				continue
			}
			quota[p.AccountID], free[p.AccountID] = q, q.Free()
		}
		if free[p.AccountID] <= 0 {
			if at := q.ResetAt; !at.IsZero() && (wake.IsZero() || at.Before(wake)) {
				wake = at
			}
			continue
		}
		b.prMu.Lock()
		if cur, err := b.store.GetPR(p.Repo, p.Number); err == nil && cur != nil && cur.Status == "daily" {
			cur.Status = "" // recompute keeps "daily" as it is: decide afresh
			cst := b.settingsFor(st, cur.AccountID)
			b.recompute(cur, cst)
			if cur.Status == "pending" && (cur.ForceRetry || cst.Review.Enabled) {
				free[p.AccountID]-- // HeldAt stays: the place is kept for it
			} else {
				cur.HeldAt = 0 // nothing will be reviewed, so no place is kept
			}
			if err := b.store.SavePR(cur); err == nil && cur.Status == "pending" {
				b.logf("info", cur.Repo, cur.Number, "the organization's daily review limit has room again; reviewing")
			}
		}
		b.prMu.Unlock()
	}
	b.mu.Lock()
	b.dailyWake = wake
	b.mu.Unlock()
}

// nextDailyRelease is when a PR held by the daily limit may next be let
// through (zero if none is waiting on the clock).
func (b *Bot) nextDailyRelease() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dailyWake
}

// holdForDailyLimit parks pr at the "daily" status. The caller holds prMu
// and releases it after.
func (b *Bot) holdForDailyLimit(pr *store.PR, q DailyQuota) {
	pr.Status = "daily"
	if pr.HeldAt == 0 { // held again after its release: it keeps its place
		pr.HeldAt = time.Now().Unix()
	}
	_ = b.store.SavePR(pr)
	b.logf("info", pr.Repo, pr.Number, "not reviewing %s: the organization has had %d of its %d reviews in the last 24 hours",
		short(pr.HeadSHA), q.Used(), q.Limit)
	b.mu.Lock()
	earlier := !q.ResetAt.IsZero() && (b.dailyWake.IsZero() || q.ResetAt.Before(b.dailyWake))
	if earlier {
		b.dailyWake = q.ResetAt
	}
	b.mu.Unlock()
	if earlier {
		b.kickDue() // the run loop's timer may be set for later
	}
}

// dailyMarker names one hold of pr: when it was held (HeldAt, kept while the
// PR waits, so held again after losing its place it's the same hold) and the
// commit held. A hold after the PR was reviewed, or of a newer push, is a new
// one and gets a comment of its own.
func dailyMarker(pr *store.PR) string {
	return fmt.Sprintf("<!-- prbot:daily-limit held=%d sha=%s -->", pr.HeldAt, pr.HeadSHA)
}

// dailyBody is the PR comment posted when the daily review limit stops a review.
func dailyBody(q DailyQuota, pr *store.PR) string {
	when := "once the organization's reviews from the last 24 hours start to age out"
	if !q.ResetAt.IsZero() {
		when = "from about " + q.ResetAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	return fmt.Sprintf("🛑 **Daily review limit reached.** This organization has had %d of its %d reviews for the last 24 hours%s, "+
		"so I won't review this pull request, or further pushes to it, for now. Reviews resume automatically %s. "+
		"I'll still answer replies in my review threads. The limit is set by the bot's administrator.\n%s",
		q.Used(), q.Limit, kept(q), when, dailyMarker(pr))
}

// prRef names a PR.
type prRef struct {
	repo   string
	number int
}

// announceDailyLimit posts the daily-limit comment for pr's hold, or, if
// this hold already has one, brings it up to date (the resume time may have
// moved). If GitHub fails it, it's tried again later (see retryDailyNotices).
func (b *Bot) announceDailyLimit(ctx context.Context, st settings.Settings, pr *store.PR, q DailyQuota) {
	ref := prRef{pr.Repo, pr.Number}
	done := b.postDailyNotice(ctx, st, pr, q)
	b.mu.Lock()
	if done {
		delete(b.dailyNotices, ref)
	} else {
		b.dailyNotices[ref] = time.Now().Add(b.dailyNoticeWait)
	}
	b.mu.Unlock()
}

// retryDailyNotices tries again to post the daily-limit comments GitHub
// failed, on PRs still held, with the quota as it is now. It's called from
// each wake-up; a try that's due is pushed back first, so a slow one isn't
// started twice.
func (b *Bot) retryDailyNotices(st settings.Settings) {
	defer b.recovered("", 0, "posting the daily-limit comments", nil)
	now := time.Now()
	var due []prRef
	b.mu.Lock()
	for ref, at := range b.dailyNotices {
		if !now.Before(at) {
			due = append(due, ref)
			b.dailyNotices[ref] = now.Add(b.dailyNoticeWait)
		}
	}
	b.mu.Unlock()
	for _, ref := range due {
		pr, err := b.store.GetPR(ref.repo, ref.number)
		if err != nil {
			continue // tried again later
		}
		if pr == nil || pr.Status != "daily" {
			b.mu.Lock()
			delete(b.dailyNotices, ref)
			b.mu.Unlock()
			continue
		}
		q, err := b.DailyQuota(pr.AccountID, now)
		if err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), noticePostTimeout)
		b.announceDailyLimit(ctx, b.settingsFor(st, pr.AccountID), pr, q)
		cancel()
	}
}

// postDailyNotice is announceDailyLimit's attempt. It reports whether
// nothing is left to do: posted, posted already, or no longer held.
func (b *Bot) postDailyNotice(ctx context.Context, st settings.Settings, pr *store.PR, q DailyQuota) bool {
	app, err := b.getApp(ctx, st)
	if err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not post the daily-limit comment: %v", err)
		return false
	}
	cl := app.Installation(pr.InstallationID)
	cs, err := cl.IssueComments(ctx, pr.Repo, pr.Number)
	if err != nil {
		// Without the list, a second notice could be posted; leave it out.
		b.logf("warn", pr.Repo, pr.Number, "could not check for an earlier daily-limit comment, so none is posted yet: %v", err)
		return false
	}
	body, marker := dailyBody(q, pr), dailyMarker(pr)
	var existing *github.IssueComment
	for i, c := range cs {
		if strings.EqualFold(c.User.Login, b.BotLogin()) && strings.Contains(c.Body, marker) {
			existing = &cs[i]
		}
	}
	if existing != nil && existing.Body == body {
		return true
	}
	// The lookups above take a while, and a raised limit may have let the PR
	// through meanwhile: then the comment would be wrong, and would hold back
	// the next one for a day. prMu isn't held across the post, which would
	// stall every other PR's update on GitHub.
	if !b.stillHeld(pr) {
		b.logf("info", pr.Repo, pr.Number, "the daily limit let this PR through before its comment was posted; none is")
		return true
	}
	if existing != nil {
		err = cl.UpdateIssueComment(ctx, pr.Repo, existing.ID, body)
	} else {
		_, err = cl.CreateIssueComment(ctx, pr.Repo, pr.Number, body)
	}
	if err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not post the daily-limit comment; it will be tried again: %v", err)
		return false
	}
	return true
}

// stillHeld reports whether pr is still held by the daily limit.
func (b *Bot) stillHeld(pr *store.PR) bool {
	b.prMu.Lock()
	defer b.prMu.Unlock()
	cur, err := b.store.GetPR(pr.Repo, pr.Number)
	return err == nil && cur != nil && cur.Status == "daily" && cur.AccountID == pr.AccountID
}

// kept says how many of the places left are kept for released PRs, if any.
func kept(q DailyQuota) string {
	if q.Reserved <= 0 {
		return ""
	}
	return fmt.Sprintf(" (and %d more are kept for pull requests that were waiting)", q.Reserved)
}

// dailyLimitError explains a review asked for by hand that the limit refuses.
func dailyLimitError(q DailyQuota) error {
	msg := fmt.Sprintf("this organization has had %d of its %d reviews for the last 24 hours", q.Used(), q.Limit) + kept(q)
	if !q.ResetAt.IsZero() {
		// With the date: the next place can be nearly a day away.
		msg += "; the next can start from about " + q.ResetAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	return fmt.Errorf("%s", msg)
}
