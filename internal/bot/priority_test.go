package bot

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// setPriority stores repository id of organization org, if it isn't yet, and
// sets its priority.
func setPriority(t *testing.T, b *Bot, id, org int64, name string, priority int) {
	t.Helper()
	if err := b.store.UpsertRepo(id, org, org, name, true); err != nil {
		t.Fatal(err)
	}
	if err := b.SetRepoPriority(id, priority); err != nil {
		t.Fatal(err)
	}
}

// queueKeys is the queue as Queue lists it, by repository and number.
func queueKeys(b *Bot) (out []string) {
	for _, q := range b.Queue() {
		out = append(out, fmt.Sprintf("%s#%d", q.Repo, q.Number))
	}
	return out
}

// runsInOrder finishes running and then each job as it starts, with one slot,
// and fails unless they start in the order want, which Queue must list too.
func (e *workerEnv) runsInOrder(running job, want ...string) {
	e.t.Helper()
	if got := queueKeys(e.b); !slices.Equal(got, want) {
		e.t.Errorf("Queue lists %v, want %v", got, want)
	}
	var got []string
	for range want {
		e.finish(running)
		running = e.next()
		got = append(got, fmt.Sprintf("%s#%d", running.repo, running.number))
	}
	e.finish(running)
	if !slices.Equal(got, want) {
		e.t.Errorf("ran %v, want %v", got, want)
	}
}

// Of the waiting reviews, those of the repository with the highest priority
// run first, and equals in the order queued. A repository whose priority was
// never set has 3.
func TestHighestPriorityRunsFirst(t *testing.T) {
	e := newWorkerEnv(t)
	e.setSlots(1, 100)
	setPriority(t, e.b, 1, 500, "acme/low", 1)
	setPriority(t, e.b, 2, 500, "acme/High", 10)
	setPriority(t, e.b, 3, 500, "acme/mid", 4)
	of := func(kind jobKind, repo string, n int) job { return job{kind: kind, repo: repo, number: n, org: 500} }
	first := of(jobReview, "acme/low", 1)
	e.enqueue(first)
	e.next()
	e.enqueue(of(jobReview, "acme/low", 2), of(jobReview, "acme/unset", 3), of(jobReview, "acme/mid", 4),
		of(jobReplies, "acme/high", 5), of(jobReview, "acme/high", 6), of(jobReview, "acme/unset", 7))
	e.runsInOrder(first, "acme/high#5", "acme/high#6", "acme/mid#4", "acme/unset#3", "acme/unset#7", "acme/low#2")
}

// A reply check has the highest priority whatever its repository's, or if its
// account isn't known: it runs before the reviews queued ahead of it, its own
// PR's too, and takes turns with those of a repository that has the highest.
func TestReplyChecksHaveTheHighestPriority(t *testing.T) {
	e := newWorkerEnv(t)
	e.setSlots(1, 100)
	setPriority(t, e.b, 1, 500, "acme/low", 1)
	setPriority(t, e.b, 2, 500, "acme/nine", 9)
	setPriority(t, e.b, 3, 500, "acme/top", 10)
	of := func(kind jobKind, repo string, n int) job { return job{kind: kind, repo: repo, number: n, org: 500} }
	running := of(jobReview, "acme/nine", 1)
	e.enqueue(running)
	e.next()
	e.enqueue(of(jobReview, "acme/nine", 2), of(jobReview, "acme/low", 3), of(jobReplies, "acme/low", 3),
		of(jobReview, "acme/top", 4), of(jobReplies, "acme/nine", 5))
	want := []string{"replies:acme/low#3 10", "review:acme/top#4 10", "replies:acme/nine#5 10",
		"review:acme/nine#2 9", "review:acme/low#3 1"}
	var listed, ran []string
	for _, q := range e.b.Queue() {
		kind := jobReplies
		if q.Review {
			kind = jobReview
		}
		listed = append(listed, fmt.Sprintf("%s %d", job{kind: kind, repo: q.Repo, number: q.Number}.key(), q.Priority))
	}
	if !slices.Equal(listed, want) {
		t.Errorf("Queue lists %v, want %v", listed, want)
	}
	for range want {
		e.finish(running)
		running = e.next()
		e.b.mu.Lock()
		ran = append(ran, fmt.Sprintf("%s %d", running.key(), e.b.jobPriority(running)))
		e.b.mu.Unlock()
	}
	e.finish(running)
	if !slices.Equal(ran, want) {
		t.Errorf("ran %v, want %v", ran, want)
	}
	e.b.mu.Lock()
	defer e.b.mu.Unlock()
	if p := e.b.jobPriority(replies("else/where", 6)); p != 10 {
		t.Errorf("a reply check of no known account has priority %d, want 10", p)
	}
}

// Priority counts before sharing the slots between organizations: one with a
// job running gets the free slot over one with none, if its repository's
// priority is higher.
func TestPriorityGoesBeforeTheOrgWithTheFewestRunning(t *testing.T) {
	e := newWorkerEnv(t)
	e.setSlots(3, 100)
	setPriority(t, e.b, 1, 1, "org1/web", 10)
	of := func(org int64, n int) job {
		return job{kind: jobReview, repo: fmt.Sprintf("org%d/web", org), number: n, org: org}
	}
	e.enqueue(of(1, 1), of(1, 2), of(2, 1))
	for range 3 {
		e.next()
	}
	e.enqueue(of(3, 1), of(1, 3))
	if got, want := queueKeys(e.b), []string{"org1/web#3", "org3/web#1"}; !slices.Equal(got, want) {
		t.Errorf("Queue lists %v, want %v", got, want)
	}
	e.finish(of(2, 1))
	if j := e.next(); j.repo != "org1/web" {
		t.Errorf("%s took the free slot, want org1/web", j.key())
	}
}

// An organization's share of the slots holds whatever its priorities: at its
// limit, its jobs wait, and another's of a lower priority runs.
func TestPriorityKeepsToTheOrgsShare(t *testing.T) {
	e := newWorkerEnv(t)
	e.setSlots(4, 50)
	setPriority(t, e.b, 1, 1, "org1/web", 10)
	of := func(org int64, n int) job {
		return job{kind: jobReview, repo: fmt.Sprintf("org%d/web", org), number: n, org: org}
	}
	e.enqueue(of(1, 1), of(1, 2), of(1, 3))
	e.next()
	e.next()
	e.quiet()
	e.enqueue(of(2, 1))
	if j := e.next(); j.org != 2 {
		t.Errorf("%s ran, want organization 2's", j.key())
	}
}

// A change of priority reorders the jobs that wait already.
func TestPriorityChangeReordersTheQueue(t *testing.T) {
	e := newWorkerEnv(t)
	e.setSlots(1, 100)
	of := func(repo string, n int) job { return job{kind: jobReview, repo: repo, number: n, org: 500} }
	first := of("acme/a", 1)
	e.enqueue(first)
	e.next()
	e.enqueue(of("acme/a", 2), of("acme/b", 3))
	if got, want := queueKeys(e.b), []string{"acme/a#2", "acme/b#3"}; !slices.Equal(got, want) {
		t.Fatalf("Queue lists %v, want %v", got, want)
	}
	setPriority(t, e.b, 1, 500, "acme/b", 4)
	e.runsInOrder(first, "acme/b#3", "acme/a#2")
}

// A PR's own jobs still run one after another in the order they were asked
// for, with those of other PRs of the same priority after them.
func TestPriorityKeepsAPRsJobsInOrder(t *testing.T) {
	e := newWorkerEnv(t)
	e.setSlots(1, 100)
	setPriority(t, e.b, 1, 500, "acme/high", 10)
	first := job{kind: jobReview, repo: "acme/low", number: 1, org: 500}
	e.enqueue(first)
	e.next()
	var want []string
	for _, j := range []job{{kind: jobReplies, number: 2}, {kind: jobReview, number: 2}, {kind: jobReview, number: 3}} {
		j.repo, j.org = "acme/high", 500
		e.enqueue(j)
		want = append(want, j.key())
	}
	running := first
	for _, k := range want {
		e.finish(running)
		if running = e.next(); running.key() != k {
			t.Fatalf("%s ran, want %s", running.key(), k)
		}
	}
	e.finish(running)
}

// The daily limit's free places go to the held PRs of the highest priority
// first, not the ones held longest.
func TestDailyLimitReleasesTheHighestPriorityFirst(t *testing.T) {
	b := newProgressBot(t)
	if err := b.store.UpsertOrg(500, "acme", "Organization", 10); err != nil {
		t.Fatal(err)
	}
	if err := b.store.SetOrgDailyReviews(500, 1); err != nil {
		t.Fatal(err)
	}
	setPriority(t, b, 1, 500, "acme/high", 10)
	now := time.Now().Unix()
	for i, repo := range []string{"acme/other", "acme/high"} { // the other was held first
		p := store.PR{Repo: repo, Number: 1, AccountID: 500, Open: true, Status: "daily", HeadSHA: "abc", HeldAt: now - 200 + int64(100*i)}
		if err := b.store.SavePR(&p); err != nil {
			t.Fatal(err)
		}
	}
	b.releaseDailyCapped(b.Settings())
	for repo, want := range map[string]string{"acme/high": "pending", "acme/other": "daily"} {
		if pr, _ := b.store.GetPR(repo, 1); pr.Status != want {
			t.Errorf("%s is %s, want %s", repo, pr.Status, want)
		}
	}
}

// PRs that fall due together are queued highest priority first, as an idle
// slot takes the first one there.
func TestDuePRsAreQueuedByPriority(t *testing.T) {
	b := newProgressBot(t)
	setPriority(t, b, 1, 500, "acme/high", 9)
	prs := []store.PR{{Repo: "acme/a", Number: 1}, {Repo: "acme/b", Number: 2}, {Repo: "acme/high", Number: 3}, {Repo: "acme/high", Number: 4}}
	for i := range prs {
		prs[i].AccountID = 500
	}
	b.sortByPriority(prs)
	var got []int
	for _, p := range prs {
		got = append(got, p.Number)
	}
	if want := []int{3, 4, 1, 2}; !slices.Equal(got, want) {
		t.Errorf("order %v, want %v", got, want)
	}
}

// Jobs queued while new work is stopped run by priority once it's resumed,
// and equals in the order queued: none is kept by a worker that was idle.
func TestPriorityAfterResume(t *testing.T) {
	e := newWorkerEnv(t)
	e.setSlots(2, 100)
	setPriority(t, e.b, 1, 500, "acme/high", 10)
	time.Sleep(20 * time.Millisecond) // the idle workers are waiting for a job
	if err := e.b.StopReviews(); err != nil {
		t.Fatal(err)
	}
	of := func(repo string, n int) job { return job{kind: jobReview, repo: repo, number: n, org: 500} }
	for _, j := range []job{of("acme/a", 1), of("acme/a", 2), of("acme/a", 3), of("acme/high", 4), of("acme/high", 5)} {
		e.enqueue(j)
		time.Sleep(20 * time.Millisecond)
	}
	want := []string{"acme/high#4", "acme/high#5", "acme/a#1", "acme/a#2", "acme/a#3"}
	if got := queueKeys(e.b); !slices.Equal(got, want) {
		t.Errorf("Queue lists %v, want %v", got, want)
	}
	if err := e.b.ResumeReviews(); err != nil {
		t.Fatal(err)
	}
	a, b := e.next(), e.next()
	if a.repo != "acme/high" || b.repo != "acme/high" {
		t.Fatalf("%s and %s ran first, want acme/high's", a.key(), b.key())
	}
	running := a
	for n := 1; n <= 3; n++ {
		e.finish(running)
		if running = e.next(); running.number != n {
			t.Errorf("%s ran, want #%d", running.key(), n)
		}
	}
}

// A job that comes alone is still compared with those handed back while the
// worker waited for one.
func TestLoneJobIsComparedWithHeldOnes(t *testing.T) {
	b := newProgressBot(t)
	setPriority(t, b, 1, 500, "acme/high", 10)
	high := job{kind: jobReview, repo: "acme/high", number: 1, org: 500}
	low := job{kind: jobReview, repo: "acme/low", number: 2, org: 500}
	b.enqueue(high)
	high = <-b.jobs // another worker has it
	got := make(chan job)
	go func() {
		j, _ := b.take(t.Context(), 0)
		got <- j
	}()
	for b.takeMu.TryLock() { // until the worker is taking a job
		b.takeMu.Unlock()
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // it waits for one now
	b.mu.Lock()
	b.hold([]job{high}) // handed back, with the worker not woken yet
	b.mu.Unlock()
	b.enqueue(low)
	if j := <-got; j.key() != high.key() {
		t.Errorf("took %s, want the held %s", j.key(), high.key())
	}
}

// Two accounts' repositories can be stored under one name, if the first can't
// be synced any more: each has its own priority, and a job whose account isn't
// known has neither's.
func TestPriorityIsTheAccountsOwn(t *testing.T) {
	b := newProgressBot(t)
	setPriority(t, b, 1, 500, "acme/web", 10)
	setPriority(t, b, 2, 600, "acme/web", 5)
	setPriority(t, b, 3, 700, "acme/web", 3)
	b.mu.Lock()
	defer b.mu.Unlock()
	for account, want := range map[int64]int{500: 10, 600: 5, 700: 3, 0: 3} {
		if got := b.priority(account, "Acme/Web"); got != want {
			t.Errorf("account %d's priority is %d, want %d", account, got, want)
		}
	}
}

// A job that waits for its PR while the repository moves to another account
// counts in the share of the account the PR runs for, but has its own
// account's priority.
func TestPriorityOfAJobWhoseRepoMoved(t *testing.T) {
	b := newProgressBot(t)
	setPriority(t, b, 1, 500, "acme/web", 10) // the earlier account's
	setPriority(t, b, 2, 500, "acme/mid", 5)
	running := job{kind: jobReplies, repo: "acme/web", number: 1, org: 500}
	moved := job{kind: jobReview, repo: "acme/web", number: 1, org: 600}
	unknown := job{kind: jobReview, repo: "acme/web", number: 1}
	mid := job{kind: jobReview, repo: "acme/mid", number: 2, org: 500}
	if !b.claimPR(running, 1) {
		t.Fatal("the first job was held")
	}
	b.enqueue(moved)
	b.enqueue(mid)
	b.mu.Lock()
	b.hold(b.queuedJobs())
	b.mu.Unlock()
	if got, want := queueKeys(b), []string{"acme/mid#2", "acme/web#1"}; !slices.Equal(got, want) {
		t.Errorf("Queue lists %v, want %v", got, want)
	}
	if b.claimPR(unknown, 1) { // its account isn't known at all
		t.Fatal("a second job runs for the PR")
	}
	next, _ := b.nextForPR(running)
	if next.key() != mid.key() {
		t.Fatalf("%s ran, want %s", next.key(), mid.key())
	}
	if next, _ = b.nextForPR(next); next.key() != moved.key() || next.org != 500 {
		t.Errorf("then %s for %d, want %s in 500's share", next.key(), next.org, moved.key())
	}
}

// A job whose account isn't known keeps the default priority, even once it has
// counted in another account's share and gone back on the queue.
func TestPriorityOfAJobOfNoKnownAccount(t *testing.T) {
	b := newProgressBot(t)
	setPriority(t, b, 1, 500, "acme/web", 10)
	running := job{kind: jobReplies, repo: "acme/web", number: 1, org: 500}
	unknown := job{kind: jobReview, repo: "acme/web", number: 1}
	if !b.claimPR(running, 1) || b.claimPR(unknown, 1) {
		t.Fatal("want the first job claimed and the second waiting for its PR")
	}
	got, ok := b.nextForPR(running)
	if !ok || got.key() != unknown.key() || got.org != 500 {
		t.Fatalf("next is %+v (%v), want the waiting job in 500's share", got, ok)
	}
	b.releasePR(got)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.hold(b.queuedJobs())
	if h := b.orgHeld[500]; len(h) != 1 || b.jobPriority(h[0]) != store.DefaultRepoPriority {
		t.Errorf("held %+v, want the job with the default priority", h)
	}
}

// A manual review that ran in another account's share, as its repository had
// moved, is its own account's again once it's queued to be tried again.
func TestRetriedReviewIsItsOwnAccounts(t *testing.T) {
	b := newProgressBot(t)
	b.policyRetry = time.Millisecond
	setPriority(t, b, 1, 500, "acme/web", 10) // the earlier account's
	setPriority(t, b, 2, 600, "acme/web", 4)
	running := job{kind: jobReplies, repo: "acme/web", number: 1, org: 500}
	manual := job{kind: jobReview, repo: "acme/web", number: 1, force: true, account: 600, org: 600}
	if !b.claimPR(running, 1) || b.claimPR(manual, 1) {
		t.Fatal("want the first job claimed and the review waiting for its PR")
	}
	got, ok := b.nextForPR(running)
	if !ok || got.key() != manual.key() || got.org != 500 {
		t.Fatalf("next is %+v (%v), want the review in 500's share", got, ok)
	}
	b.nextForPR(got) // it ends, before the wait to try again does
	b.retryForced(got, nil)
	deadline := time.Now().Add(5 * time.Second)
	for len(b.Queue()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the review wasn't queued again")
		}
		time.Sleep(time.Millisecond)
	}
	if q := b.Queue()[0]; q.Priority != 4 || q.Account != 600 {
		t.Errorf("listed with priority %d for account %d, want 4 for 600", q.Priority, q.Account)
	}
	if j, ok := b.take(t.Context(), 0); !ok || j.key() != manual.key() || j.org != 600 {
		t.Errorf("took %+v (%v), want the review in 600's share", j, ok)
	}
}

// The reply check queued once a review turns out to be posted already is for
// the account the PR belongs to now, not the one the review was queued for, in
// whose share it may have run, or none if that wasn't known.
func TestReplyCheckOfAPostedReviewIsForThePRsAccount(t *testing.T) {
	for _, j := range []job{
		{org: 700, owner: 600, ownerSet: true},
		{org: 700, ownerSet: true},
	} {
		e := newReviewEnv(t, cleanReview, noApproval) // the PR is 500's
		e.run()
		r := lastReview(t, e.st)
		r.Status, r.GHReviewID = store.ReviewUnconfirmed, 0
		if err := e.st.UpdateReview(&r); err != nil {
			t.Fatal(err)
		}
		j.kind, j.repo, j.number = jobReview, "acme/web", 7
		e.b.handleReview(e.ctx, j)
		if q := e.b.Queue(); len(q) != 1 || q[0].Review || q[0].Account != 500 {
			t.Errorf("after a review queued for %d: queue = %+v, want one reply check for 500", j.owner, q)
		}
	}
}

// A job is shown, as it starts, against the PR of the account it runs for, and
// has the time limit of that account's models: whose the PR is now, whichever
// account it was queued for or has the share it's in. If the PR isn't tracked,
// it's the account it was queued for.
func TestJobRunsForThePRsAccount(t *testing.T) {
	for _, c := range []struct {
		name    string
		tracked int64 // the PR's account now; 0 if it isn't tracked
		job     job
	}{
		{"in another's share", 600, job{org: 500, owner: 600, ownerSet: true}},
		{"moved since it was queued", 600, job{org: 500, owner: 500, ownerSet: true}},
		{"queued for no known account", 600, job{org: 500, ownerSet: true}},
		{"not tracked", 0, job{org: 500, owner: 600, ownerSet: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newProgressBot(t)
			if err := b.store.UpsertOrg(600, "acme", "Organization", 10); err != nil {
				t.Fatal(err)
			}
			if err := b.store.SetOrgModels(600, "sealed"); err != nil {
				t.Fatal(err)
			}
			if c.tracked != 0 {
				if err := b.store.SavePR(&store.PR{Repo: "acme/web", Number: 7, AccountID: c.tracked, Open: true}); err != nil {
					t.Fatal(err)
				}
			}
			j := c.job
			j.kind, j.repo, j.number = jobReview, "acme/web", 7
			if got := b.jobTime(j); got != ownJobLimit {
				t.Errorf("it may take %s, want the limit on 600's own models, %s", got, ownJobLimit)
			}
			if !b.admit(t.Context(), 0, j) {
				t.Fatal("it didn't start")
			}
			if _, working, _ := b.PRWork("acme/web", 7, 600); !working {
				t.Error("it isn't shown against 600's PR")
			}
			if _, working, _ := b.PRWork("acme/web", 7, 500); working {
				t.Error("it's shown against a PR of 500, whose share it's in")
			}
		})
	}
}

// A job queued again whose account isn't known doesn't become that of the
// account whose share it ran in, nor get its repository's priority.
func TestRequeuedJobOfNoKnownAccount(t *testing.T) {
	b := newProgressBot(t)
	setPriority(t, b, 1, 500, "acme/web", 10)
	b.enqueue(job{kind: jobReview, repo: "acme/web", number: 1, org: 500, ownerSet: true})
	if q := b.Queue(); len(q) != 1 || q[0].Account != 0 || q[0].Priority != store.DefaultRepoPriority {
		t.Errorf("queue = %+v, want one job of no known account with the default priority", q)
	}
}
