package bot

import (
	"database/sql"
	"errors"
	"path/filepath"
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

// A request forgotten as its repository is switched off leaves the PR as it
// was: one given up on, or at its review limit, isn't due again for having been
// asked for. A new commit since is.
func TestRepoOffUndoesRequest(t *testing.T) {
	for name, c := range map[string]struct {
		was    store.PR
		pushed bool
		want   string
	}{
		"given up on":          {store.PR{Status: "error", AttemptSHA: "bbb222", Attempts: maxAttempts}, false, "error"},
		"given up on, pushed":  {store.PR{Status: "error", AttemptSHA: "bbb222", Attempts: maxAttempts}, true, "pending"},
		"at its limit":         {store.PR{Status: "limit"}, false, "limit"},
		"at its limit, pushed": {store.PR{Status: "limit"}, true, "limit"},
		"baseline":             {store.PR{Status: "baseline", ReviewedSHA: "bbb222"}, false, "baseline"},
		"failed once":          {store.PR{Status: "pending", AttemptSHA: "bbb222", Attempts: 1, NotBefore: 99}, false, "pending"},
		"held for the day":     {store.PR{Status: "daily", HeldAt: 5}, false, "pending"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newReviewEnv(t, cleanReview, func(cfg *settings.Settings) { cfg.Review.MaxRounds = settings.MinRounds })
			if err := e.st.UpsertRepo(100, 10, 500, "acme/web", true); err != nil {
				t.Fatal(err)
			}
			for i := 0; c.was.Status == "limit" && i < settings.MinRounds; i++ {
				if _, err := e.st.CreateReview(&store.Review{Repo: "acme/web", Number: 7, AccountID: 500, HeadSHA: "aaa111", Status: "posted"}); err != nil {
					t.Fatal(err)
				}
			}
			was := c.was
			was.Repo, was.Number, was.AccountID, was.Open, was.HeadSHA = "acme/web", 7, 500, true, "bbb222"
			if err := e.st.SavePR(&was); err != nil {
				t.Fatal(err)
			}
			if err := e.b.ReviewNow("acme/web", 7, 500); err != nil {
				t.Fatal(err)
			}
			waitQueued(e.b)
			if c.pushed {
				pr, _ := e.st.GetPR("acme/web", 7)
				pr.HeadSHA = "ccc333"
				if err := e.st.SavePR(pr); err != nil {
					t.Fatal(err)
				}
			}
			e.setRepoOn(t, false)
			pr, _ := e.st.GetPR("acme/web", 7)
			wantAttempts := c.was.Attempts
			if c.pushed {
				wantAttempts = 0
			}
			if pr.Status != c.want || pr.Attempts != wantAttempts || !c.pushed && pr.NotBefore != c.was.NotBefore {
				t.Errorf("PR = %+v, want it %s with %d attempts", pr, c.want, wantAttempts)
			}
			e.setRepoOn(t, true)
			if due, err := e.st.DuePRs(time.Now().Unix()); err != nil || (len(due) == 1) != (c.want == "pending") {
				t.Errorf("due once it's on again = %+v, %v", due, err)
			}
		})
	}
}

// A PR held by the daily limit has no place kept while its repository is off,
// so a review of it asked for by hand takes none from the limit's count.
func TestRepoOffKeepsDailyLimit(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	if err := e.st.UpsertRepo(100, 10, 500, "acme/web", true); err != nil {
		t.Fatal(err)
	}
	if err := e.st.UpsertOrg(500, "acme", "Organization", 10); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetOrgDailyReviews(500, 1); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SavePR(&store.PR{Repo: "acme/web", Number: 7, AccountID: 500, Open: true, HeadSHA: "aaa111", Status: "daily", HeldAt: 5}); err != nil {
		t.Fatal(err)
	}
	e.setRepoOn(t, false)
	if err := e.b.ReviewNow("acme/web", 7, 500); err != nil { // there's room as it's asked for
		t.Fatal(err)
	}
	// Another review takes the last place first.
	if _, err := e.st.CreateReview(&store.Review{Repo: "acme/api", Number: 1, AccountID: 500, Status: "posted", StartedAt: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	r, _ := e.b.startReview(e.ctx, job{kind: jobReview, repo: "acme/web", number: 7, org: 500, force: true, account: 500}, nil, nil)
	if pr, _ := e.st.GetPR("acme/web", 7); r != nil || pr.Status != "daily" {
		t.Errorf("review started = %v, PR = %+v; want it held again", r != nil, pr)
	}
}

// A review asked for by hand is queued in the same step as it's recorded, so
// its repository can't be switched off in between and miss it.
func TestReviewNowExcludesRepoOff(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	if err := e.st.SavePR(&store.PR{Repo: "acme/web", Number: 7, AccountID: 500, Open: true, HeadSHA: "aaa111", ReviewedSHA: "aaa111", Status: "reviewed"}); err != nil {
		t.Fatal(err)
	}
	e.b.mu.Lock() // holds up queuing the review, not recording it
	done := make(chan error, 1)
	go func() { done <- e.b.ReviewNow("acme/web", 7, 500) }()
	for recorded := false; !recorded; time.Sleep(time.Millisecond) {
		pr, err := e.st.GetPR("acme/web", 7)
		if err != nil {
			t.Fatal(err)
		}
		recorded = pr.Status == "pending"
	}
	time.Sleep(50 * time.Millisecond)
	if e.b.prMu.TryLock() {
		e.b.prMu.Unlock()
		t.Error("the repository could be switched off before the review was queued")
	}
	e.b.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A manual review that can't start, as its organization's policy can't be
// read, keeps its comment, so that says why if the repository is switched off
// before it's tried again.
func TestRepoOffClosesPostponedComment(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	e.b.pollOnce(e.ctx)
	waitQueued(e.b)
	j := e.b.dequeued(<-e.b.jobs)
	j.force, j.account = true, 500
	e.b.policyRetry = time.Hour
	db, err := sql.Open("sqlite", filepath.Join(e.b.dataDir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`ALTER TABLE orgs RENAME TO orgs_away`); err != nil {
		t.Fatal(err)
	}
	r, otherwise := e.b.startReview(e.ctx, j, e.b.takeQueued(e.ctx, j), nil)
	if r != nil {
		t.Fatal("the review started without its organization's policy")
	}
	otherwise()
	e.b.reviewDone(j)
	if _, err := db.Exec(`ALTER TABLE orgs_away RENAME TO orgs`); err != nil {
		t.Fatal(err)
	}
	e.setRepoOn(t, false)
	e.waitEdited(t, 9001, repoOffBeforeStart)
}
