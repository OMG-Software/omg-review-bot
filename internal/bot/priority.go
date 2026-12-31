package bot

import (
	"cmp"
	"slices"
	"strings"

	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// Each repository has a priority (store.Repo.Priority), which administrators
// set. A free review slot goes to the waiting job, review or reply check, of
// the repository with the highest one, whichever organization it's in; only
// between equals do the organizations' running jobs and the queue's order
// count (see takeHeld). An organization's share of the slots holds whatever
// its priorities, and a running job is never stopped for another.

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
	priorities := make(map[string]int, len(stored))
	for name, p := range stored {
		priorities[strings.ToLower(name)] = p // a job's name may differ in case
	}
	b.mu.Lock()
	b.priorities = priorities
	b.mu.Unlock()
}

// priority is a repository's priority. The caller holds mu.
func (b *Bot) priority(repo string) int {
	if p, ok := b.priorities[strings.ToLower(repo)]; ok {
		return p
	}
	return store.DefaultRepoPriority
}

// firstJob is the index of the job in jobs (not empty) that runs first: the
// earliest of those with the highest priority. The caller holds mu.
func (b *Bot) firstJob(jobs []job) int {
	first, top := 0, b.priority(jobs[0].repo)
	for i, j := range jobs[1:] {
		if p := b.priority(j.repo); p > top {
			first, top = i+1, p
		}
	}
	return first
}

// sortByPriority puts the PRs of the repositories with the highest priority
// first, and otherwise leaves them in the order they're in.
func (b *Bot) sortByPriority(prs []store.PR) {
	b.mu.Lock()
	defer b.mu.Unlock()
	slices.SortStableFunc(prs, func(x, y store.PR) int { return cmp.Compare(b.priority(y.Repo), b.priority(x.Repo)) })
}
