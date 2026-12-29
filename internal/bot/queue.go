package bot

import (
	"cmp"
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
// one they were queued in, except that jobs held for an organization or a PR
// keep the order they're held in. It's only what's expected: a job that waits
// for its PR or its organization can be overtaken by those behind it.
func (b *Bot) Queue() []QueuedJob {
	b.mu.Lock()
	defer b.mu.Unlock()
	type waiting struct {
		key  string
		wait QueueWait
	}
	// Each list is in the order its jobs run in. The lists are then merged,
	// taking the one whose first job was queued earliest.
	var lists [][]waiting
	listed := map[string]bool{}
	add := func(jobs []job, wait QueueWait) {
		var l []waiting
		for _, j := range jobs {
			if _, ok := b.queued[j.key()]; ok && !listed[j.key()] {
				listed[j.key()] = true
				l = append(l, waiting{j.key(), wait})
			}
		}
		if len(l) > 0 {
			lists = append(lists, l)
		}
	}
	for _, jobs := range b.active {
		add(jobs, WaitPR)
	}
	for org, jobs := range b.orgHeld {
		wait := WaitSlot // handed back by a worker (see handBack)
		if org != 0 && b.orgBusy[org] >= b.orgLimit {
			wait = WaitShare
		}
		add(jobs, wait)
	}
	var rest []waiting // still in the channel, or taken by a worker about to start it
	for k := range b.queued {
		if !listed[k] {
			rest = append(rest, waiting{k, WaitSlot})
		}
	}
	turn := func(a, c waiting) int { return cmp.Compare(b.queuedAt[a.key].n, b.queuedAt[c.key].n) }
	slices.SortFunc(rest, turn)
	if len(rest) > 0 {
		lists = append(lists, rest)
	}
	out := make([]QueuedJob, 0, len(b.queued))
	for len(lists) > 0 {
		next := 0
		for i := range lists {
			if turn(lists[i][0], lists[next][0]) < 0 {
				next = i
			}
		}
		w := lists[next][0]
		if lists[next] = lists[next][1:]; len(lists[next]) == 0 {
			lists = slices.Delete(lists, next, next+1)
		}
		j := b.queued[w.key]
		out = append(out, QueuedJob{Review: j.kind == jobReview, Manual: j.force, Repo: j.repo, Number: j.number,
			Account: b.queuedFor[w.key], Since: b.queuedAt[w.key].at, Waits: w.wait})
	}
	return out
}
