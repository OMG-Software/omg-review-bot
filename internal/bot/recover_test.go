package bot

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// crashEnv is a bot that is started again and again on one database, with PRs
// that need a review. GitHub isn't set up, so no review gets anywhere: the
// tests only start them.
type crashEnv struct {
	t  *testing.T
	st *store.Store
	b  *Bot
	// checks are the PRs whose replies and approval were queued to be checked.
	checks []int
}

func newCrashEnv(t *testing.T, prs ...int) *crashEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := settings.Defaults()
	cfg.LLM.BaseURL, cfg.LLM.Model = "http://127.0.0.1:1/v1", "m"
	if err := settings.Save(st, cfg); err != nil {
		t.Fatal(err)
	}
	for _, n := range prs {
		if err := st.SavePR(&store.PR{Repo: "acme/web", Number: n, Open: true, HeadSHA: fmt.Sprintf("sha%d", n), Status: "pending", AccountID: 500}); err != nil {
			t.Fatal(err)
		}
	}
	e := &crashEnv{t: t, st: st}
	e.start()
	return e
}

// start is what the bot does as it starts, with every wait over: it returns
// the PRs whose review is queued then.
func (e *crashEnv) start() []int {
	e.t.Helper()
	e.b = newTestBot(e.t, e.st, e.t.TempDir())
	e.b.recoverInterrupted()
	return e.due()
}

func (e *crashEnv) due() (queued []int) {
	e.t.Helper()
	for n := range 10 {
		if pr, _ := e.st.GetPR("acme/web", n); pr != nil && pr.Status == "pending" {
			pr.NotBefore = 0
			if err := e.st.SavePR(pr); err != nil {
				e.t.Fatal(err)
			}
		}
	}
	e.b.enqueueDue(e.b.Settings())
	e.checks = nil
	for _, j := range e.b.queuedJobs() {
		if j.kind == jobReview {
			queued = append(queued, j.number)
		} else {
			e.checks = append(e.checks, j.number)
		}
	}
	return queued
}

// begin starts the PR's review, up to where its work would begin.
func (e *crashEnv) begin(n int) (job, *startedReview) {
	e.t.Helper()
	j := e.b.dequeued(job{kind: jobReview, repo: "acme/web", number: n, org: 500})
	r, _ := e.b.startReview(context.Background(), j, nil, nil)
	if r == nil {
		e.t.Fatalf("the review of #%d didn't start", n)
	}
	return j, r
}

// end ends it with nothing wrong.
func (e *crashEnv) end(j job, r *startedReview) {
	e.b.settleReview(context.Background(), j, r, &github.PullRequest{Head: github.Ref{SHA: r.pr.HeadSHA}}, nil)
	e.b.reviewDone(j)
}

func (e *crashEnv) pr(n int) *store.PR {
	e.t.Helper()
	pr, err := e.st.GetPR("acme/web", n)
	if err != nil || pr == nil {
		e.t.Fatalf("#%d: %v", n, err)
	}
	return pr
}

// A review that ends the bot each time it runs is given up on after as many
// tries as one that fails.
func TestReviewThatStopsTheBotIsGivenUpOn(t *testing.T) {
	e := newCrashEnv(t, 1)
	for i := 1; i <= maxAttempts; i++ {
		if got := e.start(); i > 1 && fmt.Sprint(got) != "[1]" {
			t.Fatalf("start %d queued %v, want the review again", i, got)
		}
		e.begin(1) // and the bot is gone
	}
	if got := e.start(); len(got) != 0 {
		t.Fatalf("queued %v after %d unexpected stops", got, maxAttempts)
	}
	if fmt.Sprint(e.checks) != "[1]" {
		t.Errorf("queued %v to check for an approval that no longer stands, want [1]", e.checks)
	}
	if pr := e.pr(1); pr.Status != "error" || pr.Attempts != maxAttempts || !strings.Contains(pr.LastError, "stopped unexpectedly") {
		t.Errorf("PR = %+v, want it in error, saying why", pr)
	}
}

// With several reviews under way at an unexpected stop, none is blamed. They
// run one at a time then, so only the one that does it again is given up on,
// and PRs that had no part in it are reviewed as usual meanwhile.
func TestInterruptedReviewsRunOneAtATime(t *testing.T) {
	e := newCrashEnv(t, 1, 2, 3)
	for n := 1; n <= 3; n++ {
		e.begin(n)
	}
	reviewed := map[int]bool{}
	for starts := 0; len(reviewed) < 2 || e.pr(2).Status != "error"; starts++ {
		if starts > 10 {
			t.Fatalf("not settled: %+v %+v %+v", e.pr(1), e.pr(2), e.pr(3))
		}
		queued := e.start()
		for len(queued) > 0 {
			if len(queued) != 1 {
				t.Fatalf("%v queued together after an unexpected stop", queued)
			}
			n := queued[0]
			j, r := e.begin(n)
			stop := e.b.startRun(j, func(error) {})
			if more := e.due(); len(more) != 0 {
				t.Fatalf("%v queued while the interrupted #%d runs", more, n)
			}
			if n == 2 {
				break // the bot is gone again
			}
			stop()
			e.end(j, r)
			if pr := e.pr(n); pr.Status != "reviewed" || pr.Attempts != 0 {
				t.Fatalf("#%d = %+v after its review", n, pr)
			}
			reviewed[n] = true
			queued = e.due()
		}
	}
	if pr := e.pr(2); pr.Attempts != maxAttempts {
		t.Errorf("#2 = %+v", pr)
	}

	// Another PR isn't held up by the interrupted ones.
	e = newCrashEnv(t, 1, 2, 3)
	e.begin(1)
	e.begin(2)
	if got := e.start(); len(got) != 2 || got[0]+got[1] != 4 && got[0]+got[1] != 5 {
		t.Errorf("queued %v, want #3 and one of the interrupted ones", got)
	}
}

// Stopping the bot in the normal way puts the reviews under way back, with no
// attempt counted, however often it happens.
func TestShutdownCountsNoAttempt(t *testing.T) {
	e := newCrashEnv(t, 1, 2)
	for range maxAttempts + 2 {
		ctx, cancel := context.WithCancel(context.Background())
		j, r := e.begin(1) // its worker sees the bot stopping
		e.begin(2)         // this one's never gets the chance
		cancel()
		e.b.settleReview(ctx, j, r, nil, context.Canceled)
		e.b.Shutdown(0)
		for n := 1; n <= 2; n++ {
			if pr := e.pr(n); pr.Status != "pending" || pr.Attempts != 0 {
				t.Fatalf("#%d after a shutdown = %+v, want it due with no attempt counted", n, pr)
			}
		}
		if got := e.start(); len(got) != 2 {
			t.Fatalf("queued %v, want both at once", got)
		}
	}
	// The time limit running out is the review's own failure.
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	j, r := e.begin(1)
	e.b.settleReview(ctx, j, r, nil, context.DeadlineExceeded)
	if pr := e.pr(1); pr.Attempts != 1 {
		t.Errorf("a review that ran out of time counted %d attempts, want 1", pr.Attempts)
	}
}

// failWrites makes writes of one kind to a table fail until the returned func
// is called, as a full disk does.
func (e *reviewEnv) failWrites(t *testing.T, on, when string) (work func()) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(e.b.dataDir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	name := "fail_" + fmt.Sprint(time.Now().UnixNano())
	if _, err := db.Exec(`CREATE TRIGGER ` + name + ` BEFORE ` + on + ` ` + when + ` BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := db.Exec(`DROP TRIGGER ` + name); err != nil {
			t.Fatal(err)
		}
	}
}

func (e *reviewEnv) again() {
	e.b.enqueueDue(e.cfg)
	drain(e.ctx, e.b)
}

// A review the store won't record isn't started, and isn't queued again (with
// a comment each time) until the store works.
func TestNoReviewUnlessRecorded(t *testing.T) {
	old := storeRetry
	storeRetry = 50 * time.Millisecond
	t.Cleanup(func() { storeRetry = old })
	for name, c := range map[string]struct{ on, when string }{
		"the PR":         {"INSERT ON pulls", "WHEN NEW.status='reviewing'"},
		"the review row": {"INSERT ON reviews", ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newReviewEnv(t, cleanReview, noApproval)
			e.b.pollOnce(e.ctx) // recorded and queued before the writes fail
			work := e.failWrites(t, c.on, c.when)
			drain(e.ctx, e.b)
			full := e.failWrites(t, "UPDATE ON kv", "") // and nothing else is taken either
			_ = e.st.CheckWritable()
			for range 5 {
				e.again()
				time.Sleep(20 * time.Millisecond)
			}
			if len(e.gh.reviews) != 0 || e.lm.count() != 0 {
				t.Fatalf("%d reviews posted and %d model calls with nothing recorded", len(e.gh.reviews), e.lm.count())
			}
			if len(e.gh.posted) != 1 {
				t.Errorf("%d comments posted, want the one", len(e.gh.posted))
			}
			work()
			full()
			deadline := time.Now().Add(5 * time.Second)
			for len(e.gh.reviews) == 0 && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
				if pr, _ := e.st.GetPR("acme/web", 7); pr.Attempts != 0 || pr.Status != "pending" {
					t.Fatalf("PR = %+v, want it due with no attempt counted", pr)
				}
				e.again()
			}
			if len(e.gh.reviews) != 1 {
				t.Errorf("%d reviews once the store works, want 1", len(e.gh.reviews))
			}
		})
	}
}

// A review that was posted, but whose result the store refused, isn't done
// again: its result is recorded once the store works.
func TestPostedReviewNotRepeatedWhenResultUnsaved(t *testing.T) {
	old := storeRetry
	storeRetry = time.Millisecond
	t.Cleanup(func() { storeRetry = old })
	e := newReviewEnv(t, cleanReview, noApproval)
	work := e.failWrites(t, "INSERT ON pulls", "WHEN NEW.status='reviewed'")
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	calls := e.lm.count()
	for range 3 {
		time.Sleep(10 * time.Millisecond)
		e.again()
	}
	if len(e.gh.reviews) != 1 || e.lm.count() != calls {
		t.Fatalf("%d reviews, %d more model calls", len(e.gh.reviews), e.lm.count()-calls)
	}
	work()
	time.Sleep(20 * time.Millisecond)
	e.again()
	if pr, _ := e.st.GetPR("acme/web", 7); pr.Status != "reviewed" || pr.ReviewedSHA != "aaa111" || len(e.gh.reviews) != 1 {
		t.Errorf("PR = %+v with %d reviews, want it reviewed once", pr, len(e.gh.reviews))
	}
}

// A PR left as being reviewed, with no review running, is due again, and that
// counts as a failure, so it can't go on for ever.
func TestReviewLeftUnderWayIsSettled(t *testing.T) {
	e := newCrashEnv(t, 1)
	for i := 1; i <= maxAttempts; i++ {
		e.begin(1)
		e.b.settleLeftReviews()
		if pr := e.pr(1); pr.Attempts != i || (pr.Status == "pending") != (i < maxAttempts) {
			t.Fatalf("after %d: %+v", i, pr)
		}
	}
	if got := e.due(); len(got) != 0 || fmt.Sprint(e.checks) != "[1]" {
		t.Errorf("queued %v, and %v to check for an approval that no longer stands, want only [1]", got, e.checks)
	}
	// One that is running is left alone.
	e = newCrashEnv(t, 1)
	j, _ := e.begin(1)
	defer e.b.startRun(j, func(error) {})()
	e.b.settleLeftReviews()
	if pr := e.pr(1); pr.Status != "reviewing" {
		t.Errorf("PR with a review running = %+v", pr)
	}
}

// stopWhilePosting leaves what a bot that stops as GitHub takes its review
// leaves behind, and starts the next one.
func (e *reviewEnv) stopWhilePosting(t *testing.T, posted bool) {
	t.Helper()
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	r := lastReview(t, e.st)
	r.Status, r.GHReviewID, r.URL = store.ReviewPosting, 0, ""
	if err := e.st.UpdateReview(&r); err != nil {
		t.Fatal(err)
	}
	pr, _ := e.st.GetPR("acme/web", 7)
	pr.Status, pr.ReviewedSHA = "pending", ""
	countAttempt(pr)
	pr.Status = "reviewing"
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	if !posted {
		e.gh.reviewLog = nil
	}
	e.b = newTestBot(t, e.st, e.b.dataDir)
	e.b.recoverInterrupted()
	pr, _ = e.st.GetPR("acme/web", 7)
	pr.NotBefore = 0
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
}

// A review the bot was posting as it stopped is looked for on GitHub: there,
// it counts and isn't done again; not there, the commit is reviewed.
func TestReviewPostedAsTheBotStopped(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	e.stopWhilePosting(t, true)
	if n, err := e.st.PostedReviews(500, "acme/web", 7); n != 1 || err != nil {
		t.Errorf("%d rounds counted before it's known (%v), want 1", n, err)
	}
	calls := e.lm.count()
	e.again()
	pr, _ := e.st.GetPR("acme/web", 7)
	if len(e.gh.reviews) != 1 || e.lm.count() != calls || pr.Status != "reviewed" || pr.Attempts != 0 {
		t.Fatalf("%d reviews, %d more model calls, PR %+v; want the posted review taken", len(e.gh.reviews), e.lm.count()-calls, pr)
	}
	if r := lastReview(t, e.st); r.Status != "posted" || r.GHReviewID != 501 {
		t.Errorf("record = %s, GitHub's %d", r.Status, r.GHReviewID)
	}

	e = newReviewEnv(t, cleanReview, noApproval)
	e.stopWhilePosting(t, false)
	e.again()
	if pr, _ := e.st.GetPR("acme/web", 7); len(e.gh.reviews) != 2 || pr.Status != "reviewed" {
		t.Errorf("%d reviews, PR %+v; want the commit reviewed again", len(e.gh.reviews), pr)
	}
	if n, _ := e.st.PostedReviews(500, "acme/web", 7); n != 1 {
		t.Errorf("%d rounds counted, want only the one that was posted", n)
	}
}

// A panic in a review is that review's failure: it's counted, its notice says
// so, and the bot goes on.
func TestPanicInReviewIsAFailedAttempt(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	e.b.pollOnce(e.ctx)
	e.b.cutoffs.load = func(int64) ([]store.ModelCallStats, error) { panic("a bug") }
	drain(e.ctx, e.b)
	pr, _ := e.st.GetPR("acme/web", 7)
	if pr.Status != "pending" || pr.Attempts != 1 || !strings.Contains(pr.LastError, "internal error") {
		t.Fatalf("PR = %+v, want one failed attempt", pr)
	}
	if !e.b.prMu.TryLock() {
		t.Fatal("the PRs' lock is still held")
	}
	e.b.prMu.Unlock()
	if r := lastReview(t, e.st); r.Status != "error" {
		t.Errorf("review recorded as %s", r.Status)
	}
}

// Stop reviews holds over a restart, until someone resumes them.
func TestStopReviewsSurvivesRestart(t *testing.T) {
	e := newCrashEnv(t, 1)
	e.b.StopReviews()
	if got := e.start(); !e.b.Stopped() || len(got) != 0 {
		t.Fatalf("stopped = %v after a restart, with %v queued", e.b.Stopped(), got)
	}
	e.b.ResumeReviews()
	if got := e.start(); e.b.Stopped() || len(got) != 1 {
		t.Errorf("stopped = %v after resuming and a restart, with %v queued", e.b.Stopped(), got)
	}
}

// Work stops though that can't be recorded, but the caller hears so, and can
// try again.
func TestStopReviewsSaysWhenItIsNotRecorded(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	work := e.failWrites(t, "INSERT ON kv", "WHEN NEW.key='"+stoppedKey+"'")
	if err := e.b.StopReviews(); err == nil || !e.b.Stopped() || !e.b.Status().StopUnsaved {
		t.Fatalf("err = %v, stopped %v, unsaved %v", err, e.b.Stopped(), e.b.Status().StopUnsaved)
	}
	work()
	if err := e.b.StopReviews(); err != nil || e.b.Status().StopUnsaved {
		t.Fatalf("again: %v, unsaved %v", err, e.b.Status().StopUnsaved)
	}
	if b := newTestBot(t, e.st, e.b.dataDir); !b.Stopped() {
		t.Error("the restarted bot isn't stopped")
	}

	work = e.failWrites(t, "DELETE ON kv", "WHEN OLD.key='"+stoppedKey+"'")
	if err := e.b.ResumeReviews(); err == nil || e.b.Stopped() || !e.b.Status().StopUnsaved {
		t.Fatalf("resuming: err = %v, stopped %v, unsaved %v", err, e.b.Stopped(), e.b.Status().StopUnsaved)
	}
	work()
	if err := e.b.ResumeReviews(); err != nil || e.b.Status().StopUnsaved {
		t.Fatalf("resuming again: %v, unsaved %v", err, e.b.Status().StopUnsaved)
	}
	if b := newTestBot(t, e.st, e.b.dataDir); b.Stopped() {
		t.Error("the restarted bot is still stopped")
	}
}

// A panic in a goroutine of a review's own ends that piece of work with an
// error, and nothing else.
func TestPanicBecomesTheWorksError(t *testing.T) {
	b := newProgressBot(t)
	errs := make([]error, 3)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			defer b.recovered("acme/web", 7, "a model's review", &errs[i])
			if i == 1 {
				panic("a bug")
			}
		})
	}
	wg.Wait()
	if errs[0] != nil || errs[2] != nil || errs[1] == nil || strings.Contains(errs[1].Error(), "a bug") {
		t.Errorf("errors = %v, want only the second's, in general terms", errs)
	}
	if activity(t, b.store, "error", "a bug") != 1 {
		t.Error("the panic wasn't logged")
	}
}

// A review whose pull request can't be fetched has failed: it isn't left as
// under way.
func TestReviewOfUnreadablePullRequestFails(t *testing.T) {
	e := newCrashEnv(t, 1)
	for i := 1; i <= maxAttempts; i++ {
		e.b.runJob(context.Background(), e.b.dequeued(job{kind: jobReview, repo: "acme/web", number: 1, org: 500}))
		if pr := e.pr(1); pr.Attempts != i || pr.LastError == "" || (pr.Status == "pending") != (i < maxAttempts) {
			t.Fatalf("after %d: %+v", i, pr)
		}
	}
}
