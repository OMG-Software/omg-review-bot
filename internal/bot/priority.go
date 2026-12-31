package bot

import (
	"cmp"
	"slices"
	"strings"

	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// Each repository has a priority (store.Repo.Priority), which administrators
// set, and its reviews have it. A reply check always has the highest there is,
// whatever its repository's: it's short, and someone may be waiting for the
// answer. A free review slot goes to the waiting job with the highest priority,
// whichever organization it's in; only between equals do the organizations'
// running jobs and the queue's order count (see takeHeld). An organization's
// share of the slots holds whatever its jobs' priorities, and a running job is
// never stopped for another.

// SetRepoPriority saves a repository's priority. The jobs waiting now are
// reordered by it at once.
func (b *Bot) SetRepoPriority(id int64, priority int) error {
	if err := b.store.SetRepoPriority(id, priority); err != nil {
		return err
	}
	b.refreshPriorities()
	return nil
}

// refreshPriorities reads the repositories' priorities from the store, so that
// taking a job doesn't have to. If they can't be read, they stay as they are.
func (b *Bot) refreshPriorities() {
	b.priorityMu.Lock() // so an older read never replaces a newer one
	defer b.priorityMu.Unlock()
	stored, err := b.store.RepoPriorities()
	if err != nil {
		b.log.Error("read the repositories' priorities; keeping the ones known", "err", err)
		return
	}
	priorities := make(map[store.RepoTarget]int, len(stored))
	for r, p := range stored {
		r.FullName = strings.ToLower(r.FullName) // a job's name may differ in case
		priorities[r] = p
	}
	b.mu.Lock()
	b.priorities = priorities
	b.mu.Unlock()
}

// priority is the priority of account's repository of that name. The name alone
// isn't enough: a repository that can't be synced now is kept, and another
// account may have its name since. So a job whose account isn't known (0) has
// the default. The caller holds mu.
func (b *Bot) priority(account int64, repo string) int {
	if p, ok := b.priorities[store.RepoTarget{FullName: strings.ToLower(repo), AccountID: account}]; ok && account != 0 {
		return p
	}
	return store.DefaultRepoPriority
}

// jobPriority is the priority of the job j: its repository's for a review, and
// the highest for a reply check. The caller holds mu.
func (b *Bot) jobPriority(j job) int {
	if j.kind == jobReplies {
		return store.MaxRepoPriority
	}
	return b.priority(j.owner, j.repo)
}

// firstJob is the index of the job in jobs (not empty) that runs first: the
// earliest of those with the highest priority. The caller holds mu.
func (b *Bot) firstJob(jobs []job) int {
	first, top := 0, b.jobPriority(jobs[0])
	for i, j := range jobs[1:] {
		if p := b.jobPriority(j); p > top {
			first, top = i+1, p
		}
	}
	return first
}

// sortByPriority puts the PRs of the repositories with the highest priority
// first, for their reviews to be queued in that order, and otherwise leaves them in the order they're in.
func (b *Bot) sortByPriority(prs []store.PR) {
	b.mu.Lock()
	defer b.mu.Unlock()
	slices.SortStableFunc(prs, func(x, y store.PR) int {
		return cmp.Compare(b.priority(y.AccountID, y.Repo), b.priority(x.AccountID, x.Repo))
	})
}
