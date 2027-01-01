package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// errSuperseded ends a review that a newer commit made pointless: the PR was
// pushed to while it ran, so the review is stopped (nothing is posted for the
// old commit) and the new one is reviewed instead. It's not a failure, so it
// doesn't count as an attempt. Only a review that has done less than half of
// its looks is stopped (see reviewRun.pastHalf); a later one finishes and posts
// its own commit, and the push is reviewed after it.
var errSuperseded = errors.New("a newer commit was pushed")

// superseded reports whether ctx was ended by a newer commit (see supersede).
func superseded(ctx context.Context) bool { return errors.Is(context.Cause(ctx), errSuperseded) }

// reviewRun is the review job under way for one PR.
type reviewRun struct {
	key       string // its PR's prNumberKey, under the name its repository is stored by now (see runOf)
	head      string // the commit it reviews; "" until it has fetched the PR
	committed bool   // it's posting its review, which a push no longer stops
	looks     int    // the looks its parts are due, over all its models (see dueLooks); 0 until planned
	done      int    // how many of them are done
	saved     bool   // a poll or webhook has saved the PR since it started (see pullSaved)
	cancel    context.CancelCauseFunc
}

// pastHalf reports whether the review has done at least half of its looks, so
// a push should let it finish rather than throw the work away. Before they are
// planned it hasn't. It goes by looks, not by parts: a large part is due two,
// and no part gets its second before all had their first, so a review that has
// read everything once may not be done with a single part. It counts as half
// done. Passes beyond those due, which follow new findings, don't count.
func (r *reviewRun) pastHalf() bool { return r.looks > 0 && r.done*2 >= r.looks }

// planLooks records how many looks the review of pr under way will make.
func (b *Bot) planLooks(pr *store.PR, looks int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if run := b.runs[prNumberKey(pr.Repo, pr.Number)]; run != nil {
		run.looks = looks
	}
}

// looksDone records that n more of those looks are done.
func (b *Bot) looksDone(pr *store.PR, n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if run := b.runs[prNumberKey(pr.Repo, pr.Number)]; run != nil {
		run.done += n
	}
}

// prNumberKey is prKey for a PR named by its repository and number.
func prNumberKey(repo string, number int) string {
	return fmt.Sprintf("%s#%d", strings.ToLower(repo), number)
}

// startRun records j, a review job, as the one under way for its PR, until
// the returned func is called. A PR never has two at once (see claimHeld). It's
// kept in runs under the name the job has for its repository, which is how the
// review itself finds it, whatever the repository is called meanwhile.
func (b *Bot) startRun(j job, cancel context.CancelCauseFunc) (end func()) {
	k := prKey(j)
	run := &reviewRun{key: k, cancel: cancel}
	b.mu.Lock()
	b.runs[k] = run
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		if b.runs[k] == run {
			delete(b.runs, k)
		}
		b.mu.Unlock()
	}
}

// runOf returns the review under way for pr, as it's stored now, or nil. It's
// for those outside the review: its own calls go by the name it started with.
// The caller holds mu.
func (b *Bot) runOf(pr *store.PR) *reviewRun {
	k := prNumberKey(pr.Repo, pr.Number)
	for _, run := range b.runs {
		if run.key == k {
			return run
		}
	}
	return nil
}

// renameRuns has runOf find the reviews under way in the repository stored as
// from under to, its name in the store from now on.
func (b *Bot) renameRuns(from, to string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, run := range b.runs {
		if repo, number, _ := strings.Cut(run.key, "#"); strings.EqualFold(repo, from) {
			run.key = strings.ToLower(to) + "#" + number
		}
	}
}

// trackHead records head, which the review of pr under way has just fetched
// (updatedAt is the fetched PR's), as the commit it reviews, so a later push
// stops it (see supersede). If a push the fetch missed is recorded already,
// that commit is the newer one and the review is superseded now.
//
// It takes prMu, as applyPull's callers hold it: a push is either recorded
// before this looks, and seen here, or after, and stops the review then.
//
// The tracker's PR counts as newer only if its updated_at is strictly later
// than the fetch's. GitHub's are to the second, so a push in the very second of
// the fetch isn't seen here, and the review goes on to post its commit, as
// every review did before a push could stop one; the new commit follows it.
// Treating a tie as newer would stop a review whose fetch is the newer one
// (the tracker is behind GitHub until a webhook or poll catches up), and that
// happens, so the head alone can't decide either.
func (b *Bot) trackHead(pr *store.PR, head, updatedAt string) error {
	b.prMu.Lock()
	defer b.prMu.Unlock()
	cur, err := b.store.GetPR(pr.Repo, pr.Number)
	if err == nil && cur != nil && cur.AccountID == pr.AccountID && cur.HeadSHA != head && newerOnGitHub(cur.GHUpdatedAt, updatedAt) {
		return errSuperseded
	}
	b.mu.Lock()
	if run := b.runs[prNumberKey(pr.Repo, pr.Number)]; run != nil {
		run.head = head
	}
	b.mu.Unlock()
	return nil
}

// supersede stops the review under way for pr if it's of a commit other than
// pr's head, as recorded just now by a push, and has done less than half of its
// looks (see reviewRun.pastHalf). It reports whether it stopped one. The caller
// holds prMu. A review that's posting is left to finish: stopping it there
// could leave the findings it held back saved for a review that was never
// posted. So is one that's past half: it posts a review that names its own
// commit, and the push is reviewed after it as a re-review.
func (b *Bot) supersede(pr *store.PR) (stopped bool) {
	b.mu.Lock()
	run := b.runOf(pr)
	if run == nil || run.committed || run.head == "" || run.head == pr.HeadSHA {
		b.mu.Unlock()
		return false
	}
	old, finish := run.head, run.pastHalf()
	run.head = "" // so the next push doesn't stop it, or log it, again
	if !finish {
		run.cancel(errSuperseded)
	}
	b.mu.Unlock()
	if finish {
		b.logAs(pr.AccountID, "info", pr.Repo, pr.Number, "letting the review of %s finish: %s was pushed, but half of it or more is done", short(old), short(pr.HeadSHA))
		return false
	}
	b.logAs(pr.AccountID, "info", pr.Repo, pr.Number, "stopping the review of %s: %s was pushed", short(old), short(pr.HeadSHA))
	return true
}

// commitReview is the review's point of no return, just before it posts. It
// fails with errSuperseded if a push has stopped the review already, and
// otherwise a push no longer does (see supersede).
func (b *Bot) commitReview(ctx context.Context, pr *store.PR) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if superseded(ctx) {
		return errSuperseded
	}
	if run := b.runs[prNumberKey(pr.Repo, pr.Number)]; run != nil {
		run.committed = true
	}
	return nil
}
