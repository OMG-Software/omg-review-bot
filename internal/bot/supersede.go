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
// doesn't count as an attempt.
var errSuperseded = errors.New("a newer commit was pushed")

// superseded reports whether ctx was ended by a newer commit (see supersede).
func superseded(ctx context.Context) bool { return errors.Is(context.Cause(ctx), errSuperseded) }

// reviewRun is the review job under way for one PR.
type reviewRun struct {
	head      string // the commit it reviews; "" until it has fetched the PR
	committed bool   // it's posting its review, which a push no longer stops
	cancel    context.CancelCauseFunc
}

// prNumberKey is prKey for a PR named by its repository and number.
func prNumberKey(repo string, number int) string {
	return fmt.Sprintf("%s#%d", strings.ToLower(repo), number)
}

// startRun records j, a review job, as the one under way for its PR, until
// the returned func is called. A PR never has two at once (see claimPR).
func (b *Bot) startRun(j job, cancel context.CancelCauseFunc) (end func()) {
	run, k := &reviewRun{cancel: cancel}, prKey(j)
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
// pr's head, as recorded just now by a push. The caller holds prMu. A review
// that's posting is left to finish: stopping it there could leave the
// findings it held back saved for a review that was never posted.
func (b *Bot) supersede(pr *store.PR) {
	b.mu.Lock()
	run := b.runs[prNumberKey(pr.Repo, pr.Number)]
	stop := run != nil && !run.committed && run.head != "" && run.head != pr.HeadSHA
	var old string
	if stop {
		old = run.head
		run.head = "" // so the next push doesn't stop it, or log it, again
		run.cancel(errSuperseded)
	}
	b.mu.Unlock()
	if stop {
		b.logAs(pr.AccountID, "info", pr.Repo, pr.Number, "stopping the review of %s: %s was pushed", short(old), short(pr.HeadSHA))
	}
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
