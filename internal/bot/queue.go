package bot

import (
	"cmp"
	"maps"
	"slices"
	"time"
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
	Since   time.Time
	Waits   QueueWait
}

// QueueWait is what a queued job waits for.
type QueueWait int

const (
	WaitSlot  QueueWait = iota // a free review slot, and the jobs ahead of it
	WaitPR                     // the job running for the same PR
	WaitShare                  // its organization, which has its share of the slots
)

// Queue returns the waiting jobs, in the order they're expected to run: the
// organization with the fewest jobs running, or ahead in the queue, goes first
// (see takeHeld), and each one's jobs keep the order they're held or were
// queued in. It's only what's expected: which running jobs end first isn't
// known, and a job that waits for its PR can be overtaken by those behind it.
func (b *Bot) Queue() []QueuedJob {
	b.mu.Lock()
	defer b.mu.Unlock()
	type waiting struct {
		key  string
		wait QueueWait
	}
	// Each list is in the order its jobs run in. The lists are then merged,
	// taking the one whose organization has the fewest jobs ahead or, between
	// equals, whose first job was queued earliest.
	type list struct {
		org  int64
		jobs []waiting
	}
	var lists []list
	listed := map[string]bool{}
	add := func(org int64, jobs []job, wait QueueWait) {
		var l []waiting
		for _, j := range jobs {
			if _, ok := b.queued[j.key()]; ok && !listed[j.key()] {
				listed[j.key()] = true
				l = append(l, waiting{j.key(), wait})
			}
		}
		if len(l) > 0 {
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
	for k := range b.queued {
		if !listed[k] {
			rest[b.queuedFor[k]] = append(rest[b.queuedFor[k]], waiting{k, WaitSlot})
		}
	}
	turn := func(a, c waiting) int { return cmp.Compare(b.queuedAt[a.key].n, b.queuedAt[c.key].n) }
	for org, l := range rest {
		slices.SortFunc(l, turn)
		lists = append(lists, list{org, l})
	}
	ahead := maps.Clone(b.orgBusy)
	out := make([]QueuedJob, 0, len(b.queued))
	for len(lists) > 0 {
		next := 0
		for i := range lists {
			if cmp.Or(cmp.Compare(ahead[lists[i].org], ahead[lists[next].org]), turn(lists[i].jobs[0], lists[next].jobs[0])) < 0 {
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
			Account: b.queuedFor[w.key], Since: b.queuedAt[w.key].at, Waits: w.wait})
	}
	return out
}
