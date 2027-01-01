package bot

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// queueTurn is when a job was queued, and its place in the order all jobs were.
type queueTurn struct {
	n  int64
	at time.Time
}

// QueuedJob is a job waiting to run.
type QueuedJob struct {
	Review  bool // a review; else a check of the PR for replies and mentions to answer
	Manual  bool // someone asked for it (Review now, or a comment)
	Repo    string
	Number  int
	Account int64 // whose PR it is; 0 if not known
	// Priority is the repository's for a review, and the highest for a check.
	Priority int
	Since    time.Time
	Waits    QueueWait
}

// QueueWait is what a queued job waits for.
type QueueWait int

const (
	WaitSlot  QueueWait = iota // a free review slot, and the jobs ahead of it
	WaitPR                     // the job running for the same PR
	WaitShare                  // its organization, which has its share of the slots
)

// Queue returns the waiting jobs, in the order they're expected to run: those
// with the highest priority (see jobPriority) go first, then the organization with
// the fewest jobs running, or ahead in the queue (see takeHeld), and each one's
// jobs of the same priority keep the order they're held or were queued in. It's
// only what's expected: which running jobs end first isn't known, and a job that
// waits for its PR or its organization's share can be overtaken by those behind
// it.
func (b *Bot) Queue() []QueuedJob {
	b.mu.Lock()
	defer b.mu.Unlock()
	type waiting struct {
		key      string
		wait     QueueWait
		priority int
	}
	// Each list is in the order its jobs run in. The lists are then merged,
	// taking the one whose first job has the highest priority, then whose
	// organization has the fewest jobs ahead, then whose job was queued earliest.
	type list struct {
		org  int64
		jobs []waiting
	}
	var lists []list
	listed := map[string]bool{}
	byPriority := func(a, c waiting) int { return cmp.Compare(c.priority, a.priority) }
	add := func(org int64, jobs []job, wait QueueWait) {
		var l []waiting
		for _, j := range jobs {
			if _, ok := b.queued[j.key()]; ok && !listed[j.key()] {
				listed[j.key()] = true
				l = append(l, waiting{j.key(), wait, b.jobPriority(j)})
			}
		}
		if len(l) > 0 {
			slices.SortStableFunc(l, byPriority)
			lists = append(lists, list{org, l})
		}
	}
	for _, jobs := range b.active {
		if len(jobs) > 0 {
			add(jobs[0].org, jobs, WaitPR)
		}
	}
	for org, jobs := range b.orgHeld {
		wait := WaitSlot
		if org != 0 && b.orgBusy[org] >= b.orgLimit {
			wait = WaitShare
		}
		add(org, jobs, wait)
	}
	rest := map[int64][]waiting{} // still in the channel, or taken by a worker about to start it
	for k, j := range b.queued {
		if !listed[k] {
			org := b.queuedFor[k]
			j.owner = org // not settled yet (see hold)
			rest[org] = append(rest[org], waiting{k, WaitSlot, b.jobPriority(j)})
		}
	}
	turn := func(a, c waiting) int { return cmp.Compare(b.queuedAt[a.key].n, b.queuedAt[c.key].n) }
	for org, l := range rest {
		slices.SortFunc(l, func(a, c waiting) int { return cmp.Or(byPriority(a, c), turn(a, c)) })
		lists = append(lists, list{org, l})
	}
	ahead := maps.Clone(b.orgBusy)
	out := make([]QueuedJob, 0, len(b.queued))
	for len(lists) > 0 {
		next := 0
		for i := range lists {
			a, c := lists[i], lists[next]
			if cmp.Or(byPriority(a.jobs[0], c.jobs[0]), cmp.Compare(ahead[a.org], ahead[c.org]), turn(a.jobs[0], c.jobs[0])) < 0 {
				next = i
			}
		}
		l := &lists[next]
		w := l.jobs[0]
		if l.org != 0 {
			ahead[l.org]++
		}
		if l.jobs = l.jobs[1:]; len(l.jobs) == 0 {
			lists = slices.Delete(lists, next, next+1)
		}
		j := b.queued[w.key]
		out = append(out, QueuedJob{Review: j.kind == jobReview, Manual: j.force, Repo: j.repo, Number: j.number,
			Account: b.queuedFor[w.key], Since: b.queuedAt[w.key].at, Waits: w.wait,
			Priority: w.priority})
	}
	return out
}

// prClosed clears up after pr, just recorded as closed (merged or not): its
// queued review is dropped, and its clone removed.
func (b *Bot) prClosed(pr *store.PR) {
	go b.clones.drop(pr.Repo, pr.Number) // off the caller's lock: a large clone takes a while to delete
	if b.dropReview(pr.Repo, pr.Number, closedBeforeStart) {
		// Replies that waited for the review have none to wait for.
		b.mu.Lock()
		delete(b.repliesWaiting, prKey(job{repo: pr.Repo, number: pr.Number}))
		b.mu.Unlock()
		b.logAs(pr.AccountID, "info", pr.Repo, pr.Number, "dropped from the review queue: the pull request was merged or closed")
	}
}

// SetRepoEnabled switches a repository of accountID's (of any, with
// store.AllAccounts) on or off. It's false if there's none. Switched off, its
// queued reviews are dropped (see dropRepoReviews). That's one step under prMu,
// so a review that starts or is asked for by hand meanwhile does so either
// before or after it.
func (b *Bot) SetRepoEnabled(id, accountID int64, on bool) (found bool, err error) {
	b.prMu.Lock()
	defer b.prMu.Unlock()
	r, err := b.store.SetRepoEnabled(id, accountID, on)
	if err != nil || r == nil {
		return false, err
	}
	defer b.Wake()
	if on {
		return true, nil
	}
	return true, b.dropRepoReviews(*r)
}

// SetAllReposEnabled is SetRepoEnabled for every repository of one
// organization (or of all, with store.AllAccounts).
func (b *Bot) SetAllReposEnabled(accountID int64, on bool) error {
	b.prMu.Lock()
	defer b.prMu.Unlock()
	repos, err := b.store.SetAllReposEnabled(accountID, on)
	if err != nil {
		return err
	}
	defer b.Wake()
	if on {
		return nil
	}
	var errs []error
	for _, r := range repos {
		errs = append(errs, b.dropRepoReviews(r))
	}
	return errors.Join(errs...)
}

// dropRepoReviews takes the reviews of r, just switched off, off the queue,
// those asked for by hand too. Reviews under way finish, and reply checks stay
// queued. Its PRs stay due, for when it's switched on again (see
// store.DuePRs), but the store has forgotten the requests made by hand. One
// made from now on is still carried out. The caller holds prMu.
func (b *Bot) dropRepoReviews(r store.Repo) error {
	prs, err := b.store.OpenPRs(r.FullName)
	if err != nil {
		b.logAs(r.AccountID, "error", r.FullName, 0, "the repository was turned off, but its queued reviews couldn't be removed: %v", err)
		return fmt.Errorf("%s was turned off, but its queued reviews couldn't be removed: %w", r.FullName, err)
	}
	st := b.SettingsFor(r.AccountID)
	for _, pr := range prs {
		if pr.AccountID != r.AccountID {
			continue // another account's repository had the name
		}
		if pr.Status == "pending" {
			// It may only be due as someone asked: its commit has been reviewed,
			// say, or its review was given up on.
			old := pr
			b.undoRequest(&pr)
			b.recompute(&pr, st)
			if pr.Status != old.Status || pr.Attempts != old.Attempts || pr.NotBefore != old.NotBefore {
				if err := b.store.SavePR(&pr); err != nil {
					b.log.Warn("save a PR of a repository turned off", "repo", pr.Repo, "pr", pr.Number, "err", err)
				}
			}
		}
		if b.dropReview(pr.Repo, pr.Number, repoOffBeforeStart) {
			b.logAs(pr.AccountID, "info", pr.Repo, pr.Number, "dropped from the review queue: the repository was turned off")
		}
		// Replies waiting for a review that isn't coming now are answered.
		b.releaseReplies(job{kind: jobReview, repo: pr.Repo, number: pr.Number})
	}
	return nil
}

// undoRequest puts pr, due a review, back as it was before the queued one was
// asked for by hand, if it was (see ReviewNow). recompute then brings its
// status up to date with what has changed since.
func (b *Bot) undoRequest(pr *store.PR) {
	key := job{kind: jobReview, repo: pr.Repo, number: pr.Number}.key()
	var was *store.PR
	find := func(k string, j job) {
		if was == nil && strings.EqualFold(k, key) {
			was = j.was
		}
	}
	b.mu.Lock()
	for k, j := range b.queued {
		find(k, j)
	}
	for k, j := range b.after {
		find(k, j)
	}
	for k, r := range b.retrying {
		find(k, r.j)
	}
	b.mu.Unlock()
	if was == nil {
		return
	}
	if was.Status != "daily" { // it was let through, as there was room
		pr.Status = was.Status
	}
	if pr.HeadSHA == was.HeadSHA { // else they're the new commit's
		pr.Attempts, pr.NotBefore = was.Attempts, was.NotBefore
	}
}

// reviewsOff reports whether pr isn't reviewed because its repository is
// switched off: only a review asked for by hand is made then. If that can't be
// read, it's taken to be on.
func (b *Bot) reviewsOff(pr *store.PR) bool {
	if pr.ForceRetry {
		return false
	}
	off, err := b.store.RepoOff(pr.Repo, pr.AccountID)
	if err != nil {
		b.log.Warn("read whether the repository is on", "repo", pr.Repo, "err", err)
	}
	return off
}

// dropReview takes a PR's review off the queue, and closes its queued comment,
// which then gives the reason. It reports whether there was one. A review that
// has started isn't stopped, but one asked for meanwhile, to run after it, is
// forgotten. One waiting to be queued again (see requeueForced) is dropped too. A reply check stays queued: people are still answered.
func (b *Bot) dropReview(repo string, number int, reason string) (dropped bool) {
	want := job{kind: jobReview, repo: repo, number: number}
	// A job goes by the name it was asked for under, whose case may differ.
	same := func(key string) bool { return strings.EqualFold(key, want.key()) }
	b.mu.Lock()
	defer b.mu.Unlock()
	maps.DeleteFunc(b.after, func(k string, _ job) bool { return same(k) })
	for k := range b.queued {
		if !same(k) {
			continue
		}
		dropped = true
		if qn := b.notices[k]; qn != nil {
			delete(b.notices, k)
			b.closeDropped(qn, prKey(want), reason)
		}
		delete(b.queued, k)
		delete(b.queuedFor, k)
		delete(b.queuedAt, k)
		delete(b.upgrades, k)
	}
	for k, r := range b.retrying {
		if !same(k) {
			continue
		}
		dropped = true
		delete(b.retrying, k)
		if r.qn != nil {
			b.closeDropped(r.qn, prKey(want), reason)
		}
	}
	if !dropped {
		return false
	}
	// Its job is with those held, or still in the channel, or taken by a worker
	// about to start it. The last two can't be reached from here: the worker
	// finds it gone (see gone).
	held := func(j job) bool { return same(j.key()) }
	for k, jobs := range b.active { // the PR stays claimed, even with none waiting
		b.active[k] = slices.DeleteFunc(jobs, held)
	}
	for org, jobs := range b.orgHeld {
		if b.orgHeld[org] = slices.DeleteFunc(jobs, held); len(b.orgHeld[org]) == 0 {
			delete(b.orgHeld, org)
		}
	}
	return true
}

// closeDropped starts closing qn, the queued comment of a dropped review of the
// PR k (prKey), with the reason. If the PR is reopened and queued again, that review's comment
// waits for it (see postQueued). The caller holds mu.
func (b *Bot) closeDropped(qn *queuedNotice, k, reason string) {
	closed := make(chan struct{})
	b.closing[k] = closed
	go func() {
		defer func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.closing[k] == closed {
				delete(b.closing, k)
			}
			close(closed)
		}()
		<-qn.done
		if qn.id != 0 {
			b.closeQueued(qn, reason)
		}
	}()
}

// gone reports whether j was dropped from the queue (see dropReview) after it
// was put there, even if another with its key has been queued since. The caller
// holds mu.
func (b *Bot) gone(j job) bool { return j.turn != 0 && b.queuedAt[j.key()].n != j.turn }
