package bot

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// setRepoOn switches acme/web (repository 100) on or off.
func (e *reviewEnv) setRepoOn(t *testing.T, on bool) {
	t.Helper()
	if _, err := e.b.SetRepoEnabled(100, 500, on); err != nil {
		t.Fatal(err)
	}
}

// Switching a repository off takes its queued reviews off the queue, held ones
// and those asked for by hand too. Its running review, its reply checks and
// other repositories' jobs still run.
func TestRepoOffDropsQueuedReviews(t *testing.T) {
	for name, off := range map[string]func(*Bot) error{
		"one": func(b *Bot) error { _, err := b.SetRepoEnabled(100, 500, false); return err },
		"all": func(b *Bot) error { return b.SetAllReposEnabled(500, false) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newWorkerEnv(t)
			e.setSlots(1, 100)
			repos := map[string]int64{"acme/web": 500, "other/web": 600}
			for id, r := range map[int64]string{100: "acme/web", 200: "other/web"} {
				if err := e.b.store.UpsertRepo(id, 10, repos[r], r, true); err != nil {
					t.Fatal(err)
				}
			}
			for n := 1; n <= 4; n++ {
				for r, account := range repos {
					pr := &store.PR{Repo: r, Number: n, Open: true, HeadSHA: "sha1", Status: "pending", AccountID: account}
					if n == 1 && r == "acme/web" {
						pr.Status = "reviewing"
					}
					if err := e.b.store.SavePR(pr); err != nil {
						t.Fatal(err)
					}
				}
			}
			acme := func(n int, kind jobKind) job { return job{kind: kind, repo: "acme/web", number: n, org: 500} }
			running := acme(1, jobReview)
			e.enqueue(running)
			e.next()
			manual := acme(3, jobReview)
			manual.force, manual.account = true, 500
			other := job{kind: jobReview, repo: "other/web", number: 4, org: 600}
			e.enqueue(acme(1, jobReplies), acme(2, jobReview), acme(2, jobReplies), manual, other)

			if err := off(e.b); err != nil {
				t.Fatal(err)
			}
			for _, q := range e.b.Queue() {
				if q.Review && q.Repo == "acme/web" {
					t.Errorf("#%d's review is still queued", q.Number)
				}
			}
			if got := len(e.b.Queue()); got != 3 {
				t.Errorf("queue = %s, want both reply checks and the other repository's review", queueNames(e.b))
			}
			if _, working, _ := e.b.PRWork("acme/web", 1, 0); !working { // the fake runner names no account
				t.Error("the running review was stopped")
			}
			e.finish(running)
			ran := map[string]bool{}
			for range 3 {
				j := e.next()
				ran[j.key()] = true
				e.finish(j)
			}
			for _, want := range []job{acme(1, jobReplies), acme(2, jobReplies), other} {
				if !ran[want.key()] {
					t.Errorf("%s didn't run", want.key())
				}
			}
			e.waitWorking(0)
			e.quiet()
		})
	}
}

// A dropped review's comment says why, and the review isn't queued again until
// the repository is switched on.
func TestRepoOffThenOn(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	e.b.pollOnce(e.ctx)
	waitQueued(e.b)
	if got := queueNames(e.b); got != "#7 review 0" {
		t.Fatalf("queue = %s, want the review", got)
	}
	e.setRepoOn(t, false)
	e.waitEdited(t, 9001, repoOffBeforeStart)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if got := queueNames(e.b); got != "" || len(e.gh.reviews) != 0 {
		t.Fatalf("queue = %q with %d reviews, want nothing while the repository is off", got, len(e.gh.reviews))
	}

	e.setRepoOn(t, true)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 {
		t.Errorf("%d reviews once it's on again, want 1", len(e.gh.reviews))
	}
}

// A review queued just as the repository is switched off, from a list of due
// PRs read before, doesn't start, and its comment says why.
func TestRepoOffAsReviewIsQueued(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	e.b.pollOnce(e.ctx)
	waitQueued(e.b)
	e.setRepoOn(t, false)
	e.waitEdited(t, 9001, repoOffBeforeStart)
	e.b.enqueue(job{kind: jobReview, repo: "acme/web", number: 7, org: 500})
	drain(e.ctx, e.b)
	if pr, _ := e.st.GetPR("acme/web", 7); len(e.gh.reviews) != 0 || pr.Status != "pending" || pr.Attempts != 0 {
		t.Errorf("%d reviews, PR = %+v; want it not started", len(e.gh.reviews), pr)
	}
	if got := e.gh.edited[9001]; !strings.Contains(got, repoOffBeforeStart) {
		t.Errorf("notice = %q, want it closed", got)
	}
}

// A review asked for by hand before the repository was switched off is
// forgotten, even one recorded to be tried again. One asked for since is made.
func TestRepoOffManualReview(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 {
		t.Fatalf("%d reviews, want 1", len(e.gh.reviews))
	}
	pr, _ := e.st.GetPR("acme/web", 7)
	pr.Status, pr.ForceRetry, pr.HeldAt = "pending", true, time.Now().Unix()
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	e.b.enqueueDue(e.cfg)
	if got := queueNames(e.b); got != "#7 review 0" {
		t.Fatalf("queue = %s, want the review asked for", got)
	}
	e.setRepoOn(t, false)
	e.b.enqueueDue(e.cfg)
	if got := queueNames(e.b); got != "" {
		t.Errorf("queue = %s, want it empty", got)
	}
	// Its commit has been reviewed, so switching it on makes no review due.
	if pr, _ = e.st.GetPR("acme/web", 7); pr.Status != "reviewed" || pr.ForceRetry || pr.HeldAt != 0 {
		t.Errorf("PR = %+v, want the request forgotten", pr)
	}
	drain(e.ctx, e.b)

	if err := e.b.ReviewNow("acme/web", 7, 500); err != nil {
		t.Fatal(err)
	}
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 2 {
		t.Errorf("%d reviews, want the one asked for while the repository is off too", len(e.gh.reviews))
	}
}

// Thread replies waiting for a review that the switch drops are answered
// instead of waiting on. Those waiting for a review under way still do.
func TestRepoOffReleasesReplies(t *testing.T) {
	for status, released := range map[string]bool{"pending": true, "reviewing": false} {
		t.Run(status, func(t *testing.T) {
			e := newReviewEnv(t, cleanReview, func(cfg *settings.Settings) { cfg.Review.Enabled = true })
			if err := e.st.UpsertRepo(100, 10, 500, "acme/web", true); err != nil {
				t.Fatal(err)
			}
			pr := &store.PR{Repo: "acme/web", Number: 7, AccountID: 500, Open: true, HeadSHA: "bbb222", ReviewedSHA: "aaa111", Status: status}
			if err := e.st.SavePR(pr); err != nil {
				t.Fatal(err)
			}
			if !e.b.reviewComing(e.cfg, pr) {
				t.Fatal("no review is coming before the switch")
			}
			e.b.repliesWaiting[prKey(job{repo: "acme/web", number: 7})] = true
			e.setRepoOn(t, false)
			want := ""
			if released {
				want = "#7 replies 0"
			}
			if got := queueNames(e.b); got != want {
				t.Errorf("queue = %q, want %q", got, want)
			}
			if got := e.b.reviewComing(e.cfg, pr); got == released {
				t.Errorf("review coming = %v", got)
			}
		})
	}
}

// A manual review put off, as its organization's policy couldn't be read, is
// dropped with the queued ones, and its comment says why. One asked for after
// the switch is still made.
func TestRepoOffCancelsPostponedReview(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	e.b.pollOnce(e.ctx)
	j := e.b.dequeued(<-e.b.jobs)
	j.force, j.account = true, 500
	e.b.policyRetry = 200 * time.Millisecond
	e.b.retryForced(j, e.b.takeQueued(e.ctx, j))
	e.b.reviewDone(j)

	e.setRepoOn(t, false)
	e.waitEdited(t, 9001, repoOffBeforeStart)
	time.Sleep(3 * e.b.policyRetry)
	if got := queueNames(e.b); got != "" {
		t.Errorf("queue = %s, want it empty", got)
	}

	// A later request has the PR's comment: dropping the earlier one's retry
	// leaves that as it is.
	e.b.policyRetry = time.Hour
	e.b.retryForced(j, &queuedNotice{done: make(chan struct{})})
	if err := e.b.ReviewNow("acme/web", 7, 500); err != nil {
		t.Fatal(err)
	}
	if r := e.b.retrying[j.key()]; r == nil || r.qn != nil {
		t.Errorf("retry = %+v, want it without the comment", r)
	}
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 {
		t.Errorf("%d reviews, want the one asked for after the switch", len(e.gh.reviews))
	}
}

// Switching a repository off and dropping its reviews is one step for a review
// asked for by hand, which can't be taken on, and then dropped, in between.
func TestRepoOffExcludesRequests(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	e.b.pollOnce(e.ctx)
	waitQueued(e.b)
	e.b.mu.Lock() // holds up dropping the review, not the switch itself
	done := make(chan error, 1)
	go func() { _, err := e.b.SetRepoEnabled(100, 500, false); done <- err }()
	for off := false; !off; time.Sleep(time.Millisecond) {
		r, err := e.st.GetRepo(100)
		if err != nil {
			t.Fatal(err)
		}
		off = !r.Enabled
	}
	time.Sleep(50 * time.Millisecond)
	if e.b.prMu.TryLock() {
		e.b.prMu.Unlock()
		t.Error("a review could be asked for between the switch and dropping the queued ones")
	}
	e.b.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := queueNames(e.b); got != "" {
		t.Errorf("queue = %s, want it empty", got)
	}
}

// A manual review under way as its repository is switched off finishes, but
// isn't tried again if it fails, or if the bot stops during it. One asked for
// while the repository is off is.
func TestRepoOffManualReviewUnderWay(t *testing.T) {
	failed := errors.New("model unreachable")
	for name, c := range map[string]struct {
		offFirst, restart bool // switched off before the review; the bot stops during it
		again             bool
	}{
		"fails":                       {false, false, false},
		"bot stops":                   {false, true, false},
		"fails, asked for while off":  {true, false, true},
		"bot stops, asked for it off": {true, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newReviewEnv(t, cleanReview, noApproval)
			if err := e.st.UpsertRepo(100, 10, 500, "acme/web", true); err != nil {
				t.Fatal(err)
			}
			if err := e.st.SavePR(&store.PR{Repo: "acme/web", Number: 7, AccountID: 500, Open: true, HeadSHA: "aaa111", Status: "pending"}); err != nil {
				t.Fatal(err)
			}
			if c.offFirst {
				e.setRepoOn(t, false)
			}
			j := job{kind: jobReview, repo: "acme/web", number: 7, org: 500, force: true, account: 500}
			r, _ := e.b.startReview(e.ctx, j, nil, nil)
			if r == nil {
				t.Fatal("the review didn't start")
			}
			if !c.offFirst {
				e.setRepoOn(t, false)
			}
			if pr, _ := e.st.GetPR("acme/web", 7); pr.Status != "reviewing" {
				t.Fatalf("PR = %+v, want its review still under way", pr)
			}
			if c.restart {
				e.b.recoverInterrupted()
			} else {
				e.b.settleReview(e.ctx, j, r, nil, failed)
			}
			pr, _ := e.st.GetPR("acme/web", 7)
			if pr.Status != "pending" || pr.ForceRetry != c.again {
				t.Errorf("PR = %+v, want it asked for = %v", pr, c.again)
			}
			if due, err := e.st.DuePRs(time.Now().Add(time.Hour).Unix()); err != nil || (len(due) == 1) != c.again {
				t.Errorf("due = %+v (%v), want it due = %v", due, err, c.again)
			}
		})
	}
}
