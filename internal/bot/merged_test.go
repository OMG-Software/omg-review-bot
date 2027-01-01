package bot

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// mergedPayload is GitHub's pull_request event for merging PR 7, abridged.
const mergedPayload = `{"action":"closed",
  "pull_request":{"number":7,"state":"closed","merged":true,"title":"Add division","updated_at":"2026-01-01T01:00:00Z",
    "user":{"login":"alice"},"head":{"ref":"feat","sha":"aaa111"},"base":{"ref":"main"}},
  "repository":{"id":100,"full_name":"acme/web","owner":{"id":500,"login":"acme"}},
  "installation":{"id":10},"sender":{"login":"alice"}}`

// merge merges the PR on GitHub, without telling the bot.
func (e *reviewEnv) merge() {
	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	e.gh.merged, e.gh.updatedAt = true, "2026-01-01T01:00:00Z"
}

// waitEdited waits for a comment's edit, made in the background.
func (e *reviewEnv) waitEdited(t *testing.T, id int64, want string) {
	t.Helper()
	for range 500 {
		e.gh.mu.Lock()
		got := e.gh.edited[id]
		e.gh.mu.Unlock()
		if strings.Contains(got, want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	t.Errorf("comment %d = %q, want it to say %q", id, e.gh.edited[id], want)
}

// A merged PR's review leaves the queue as soon as the bot hears of the merge,
// from a webhook or a poll, and before any worker gets to it.
func TestMergedPRLeavesQueue(t *testing.T) {
	for name, tell := range map[string]func(*testing.T, *reviewEnv){
		"webhook": func(t *testing.T, e *reviewEnv) {
			if _, got, err := e.b.HandleWebhook("pull_request", []byte(mergedPayload)); err != nil || got != "acme/web#7 closed: closed" {
				t.Fatalf("webhook = %q, %v", got, err)
			}
		},
		"poll": func(t *testing.T, e *reviewEnv) {
			// A poll leaves a PR saved in the second it fetched for the next.
			pr, _ := e.st.GetPR("acme/web", 7)
			for time.Now().Unix() <= pr.UpdatedAt {
				time.Sleep(20 * time.Millisecond)
			}
			e.b.pollOnce(e.ctx)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newReviewEnv(t, `{"summary":"x","comments":[]}`, func(*settings.Settings) {})
			e.b.pollOnce(e.ctx)
			waitQueued(e.b)
			if got := queueNames(e.b); got != "#7 review 0" {
				t.Fatalf("queue = %s, want the review", got)
			}
			e.merge()
			tell(t, e)
			if got := queueNames(e.b); got != "" {
				t.Errorf("queue after the merge = %s, want it empty", got)
			}
			if s := e.b.Status(); s.QueueLen != 0 || s.QueueReviews != 0 {
				t.Errorf("status = %+v, want nothing queued", s)
			}
			e.waitEdited(t, 9001, closedBeforeStart)
			if pr, _ := e.st.GetPR("acme/web", 7); pr.Open || pr.Status != "closed" {
				t.Errorf("PR = %+v, want it closed", pr)
			}
			if _, ok := e.b.begin(<-e.b.jobs); ok {
				t.Error("the dropped review still ran")
			}
			if len(e.gh.reviews) != 0 || len(e.gh.posted) != 1 {
				t.Errorf("%d reviews, posted = %q; want only the queued notice", len(e.gh.reviews), e.gh.posted)
			}
		})
	}
}

// A merge first seen as the review fetches the PR is recorded, so the review
// isn't queued again until a poll or webhook says the same.
func TestMergeSeenByReviewIsRecorded(t *testing.T) {
	e := newReviewEnv(t, `{"summary":"x","comments":[]}`, func(*settings.Settings) {})
	e.b.pollOnce(e.ctx)
	waitQueued(e.b)
	e.merge()
	drain(e.ctx, e.b)
	if pr, _ := e.st.GetPR("acme/web", 7); pr.Open || pr.Status != "closed" || pr.Attempts != 0 {
		t.Errorf("PR = %+v, want it closed with no attempt counted", pr)
	}
	if got := e.gh.edited[9001]; !strings.Contains(got, closedBeforeStart) {
		t.Errorf("notice = %q, want it closed", got)
	}
	e.b.enqueueDue(e.cfg)
	if got := queueNames(e.b); got != "" {
		t.Errorf("queue = %s, want it empty", got)
	}
}

// A PR reopened at once keeps its one comment, which ends up saying the new
// review is queued: that's only posted once the dropped one's is closed.
func TestReopenedPRNoticeOrder(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	e.b.pollOnce(e.ctx)
	waitQueued(e.b)
	j := job{kind: jobReview, repo: "acme/web", number: 7, org: 500}
	// Its queued comment is still being posted, as far as the bot knows.
	e.b.mu.Lock()
	posting := *e.b.notices[j.key()]
	posting.done = make(chan struct{})
	e.b.notices[j.key()] = &posting
	e.b.mu.Unlock()

	if !e.b.dropReview("acme/web", 7, closedBeforeStart) || !e.b.enqueue(j) {
		t.Fatal("the review wasn't dropped and queued again")
	}
	time.Sleep(100 * time.Millisecond)
	e.gh.mu.Lock()
	early := len(e.gh.editLog)
	e.gh.mu.Unlock()
	if early != 0 {
		t.Error("the new review's comment went ahead of the dropped one's")
	}
	close(posting.done)
	waitQueued(e.b)
	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	if len(e.gh.posted) != 1 || len(e.gh.editLog) != 2 || !strings.Contains(e.gh.editLog[0], closedBeforeStart) ||
		!strings.Contains(e.gh.editLog[1], "**Queued for review**") {
		t.Errorf("posted %q, edits %q; want one comment, closed and then queued again", e.gh.posted, e.gh.editLog)
	}
}

// Dropping a review takes it from the jobs held for their PR or their
// organization too. Other PRs' jobs, and the PR's reply check, still run.
func TestDropReviewHeld(t *testing.T) {
	e := newWorkerEnv(t)
	e.setSlots(2, 50)
	acme := func(n int, kind jobKind) job { return job{kind: kind, repo: "acme/web", number: n, org: 500} }
	running := acme(1, jobReplies)
	e.enqueue(running)
	e.next()
	e.enqueue(acme(1, jobReview), acme(2, jobReview), acme(2, jobReplies), acme(3, jobReview))
	want := "#2 replies 2, #1 review 1, #2 review 2, #3 review 2"
	for range 500 {
		if queueNames(e.b) == want {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if got := queueNames(e.b); got != want {
		t.Fatalf("queue = %s, want %s", got, want)
	}
	if !e.b.dropReview("acme/web", 1, closedBeforeStart) || !e.b.dropReview("Acme/Web", 2, closedBeforeStart) {
		t.Fatal("a queued review wasn't found")
	}
	if e.b.dropReview("acme/web", 2, closedBeforeStart) {
		t.Error("a review was dropped twice")
	}
	if got, want := queueNames(e.b), "#2 replies 2, #3 review 2"; got != want {
		t.Errorf("queue = %s, want %s", got, want)
	}
	e.finish(running)
	for _, want := range []job{acme(2, jobReplies), acme(3, jobReview)} {
		j := e.next()
		if j.key() != want.key() {
			t.Fatalf("%s ran, want %s", j.key(), want.key())
		}
		e.finish(j)
	}
	e.waitWorking(0)
	e.quiet()
}

// A review dropped while its job is out of reach (still in the channel) never
// runs, even if the PR is reopened and another review of it queued: that one
// runs, once, as it was asked for.
func TestDroppedReviewQueuedAgain(t *testing.T) {
	e := newWorkerEnv(t)
	if err := e.b.StopReviews(); err != nil {
		t.Fatal(err)
	}
	auto := job{kind: jobReview, repo: "acme/web", number: 7, org: 500}
	manual := auto
	manual.force, manual.account = true, 500
	e.enqueue(auto)
	if !e.b.dropReview("acme/web", 7, closedBeforeStart) {
		t.Fatal("the queued review wasn't found")
	}
	e.enqueue(manual)
	if err := e.b.ResumeReviews(); err != nil {
		t.Fatal(err)
	}
	j := e.next()
	if !j.force || j.account != 500 {
		t.Errorf("%+v ran, want the manual review", j)
	}
	e.finish(j)
	e.waitWorking(0)
	e.quiet()
	if len(e.b.queued) != 0 || len(e.b.queuedAt) != 0 || len(e.b.orgBusy) != 0 {
		t.Errorf("left behind: queued %v, turns %v, busy %v", e.b.queued, e.b.queuedAt, e.b.orgBusy)
	}
}

// A manual review asked for while one runs is forgotten if the PR closes
// meanwhile, rather than queued as the first ends.
func TestDropReviewWaitingForRunning(t *testing.T) {
	b := newProgressBot(t)
	j := job{kind: jobReview, repo: "acme/web", number: 7, org: 500}
	b.enqueue(j)
	taken := b.dequeued(<-b.jobs)
	j.force, j.account = true, 500
	b.enqueue(j)
	if b.dropReview("acme/web", 7, closedBeforeStart) {
		t.Error("the running review was reported as dropped from the queue")
	}
	b.reviewDone(taken)
	if got := queueNames(b); got != "" {
		t.Errorf("queue = %s, want it empty", got)
	}
}

// A review that fetched a closed PR records it as closed only if the fetch is
// the newer state. GitHub's times are to the second, so a reopen saved during
// the review can carry the fetch's own: it's kept, and the next review fetches
// the PR again.
func TestClosedFetchKeepsReopen(t *testing.T) {
	const before, closed, after = "2026-01-01T00:59:00Z", "2026-01-01T01:00:00Z", "2026-01-01T01:00:01Z"
	for name, c := range map[string]struct {
		start, saved string // the stored PR's time as the review starts, and as saved during it ("" = not)
		open         bool
	}{
		"nothing saved meanwhile":               {before, "", false},
		"closed in the second it was saved":     {closed, "", false},
		"older state saved meanwhile":           {before, "2026-01-01T00:59:30Z", false},
		"reopened in the same second":           {before, closed, true},
		"saved, closed and reopened in one":     {closed, closed, true},
		"reopened later":                        {before, after, true},
		"reopened after a close in that second": {closed, after, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCrashEnv(t, 1)
			e.setGHTime(1, c.start)
			j, r := e.begin(1)
			defer e.b.startRun(j, func(error) {})()
			if c.saved != "" {
				e.webhookOpen(1, c.saved)
			}
			e.b.settleReview(context.Background(), j, r, &github.PullRequest{State: "closed", UpdatedAt: closed}, errSkip)
			want := "closed"
			if c.open {
				want = "pending"
			}
			if pr := e.pr(1); pr.Open != c.open || pr.Status != want || pr.Attempts != 0 {
				t.Errorf("PR = %+v, want open %v, %s", pr, c.open, want)
			}
		})
	}
}

// A close the store refused to record is recorded once it takes it, unless the
// PR has been reopened since. Until then, nothing is cleared up for it.
func TestClosedFetchSurvivesFailedSave(t *testing.T) {
	const before, closed, after = "2026-01-01T00:59:00Z", "2026-01-01T01:00:00Z", "2026-01-01T02:00:00Z"
	for name, c := range map[string]struct {
		start, saved string // the stored PR's time as the review starts, and as saved after it ("" = not)
		open         bool
	}{
		"still closed":                      {before, "", false},
		"closed in the second it was saved": {closed, "", false},
		"older state saved since":           {before, "2026-01-01T00:59:30Z", false},
		"reopened":                          {before, after, true},
		"reopened in the same second":       {before, closed, true},
		"saved, closed and reopened in one": {closed, closed, true},
	} {
		t.Run(name, func(t *testing.T) {
			env := newReviewEnv(t, cleanReview, noApproval)
			if err := env.st.SavePR(&store.PR{Repo: "acme/web", Number: 1, Open: true, HeadSHA: "sha1", Status: "pending", AccountID: 500}); err != nil {
				t.Fatal(err)
			}
			e := &crashEnv{t: t, st: env.st, b: env.b}
			e.setGHTime(1, c.start)
			j, r := e.begin(1)
			end := e.b.startRun(j, func(error) {})
			manual := job{kind: jobReview, repo: "acme/web", number: 1, org: 500, force: true, account: 500}
			e.b.mu.Lock()
			e.b.after[j.key()] = manual // asked for meanwhile
			e.b.mu.Unlock()

			work := env.failWrites(t, "INSERT ON pulls", "")
			e.b.settleReview(context.Background(), j, r, &github.PullRequest{State: "closed", UpdatedAt: closed}, errSkip)
			end()
			if _, kept := e.b.after[j.key()]; !kept {
				t.Error("cleared up after a close that wasn't saved")
			}
			work()
			if c.saved != "" {
				e.webhookOpen(1, c.saved)
			}

			e.b.settleLeftReviews()
			want := "closed"
			if c.open {
				want = "pending"
			}
			if pr := e.pr(1); pr.Open != c.open || pr.Status != want {
				t.Errorf("PR = %+v, want %s", pr, want)
			}
			if _, kept := e.b.after[j.key()]; kept != c.open {
				t.Errorf("review asked for meanwhile kept = %v", kept)
			}
		})
	}
}

// setGHTime sets GitHub's time for the stored PR.
func (e *crashEnv) setGHTime(n int, at string) {
	e.t.Helper()
	pr := e.pr(n)
	pr.GHUpdatedAt = at
	if err := e.st.SavePR(pr); err != nil {
		e.t.Fatal(err)
	}
}

// webhookOpen applies a webhook saying the PR is open, with GitHub's time for it.
func (e *crashEnv) webhookOpen(n int, at string) {
	e.t.Helper()
	pr := e.pr(n)
	e.b.prMu.Lock()
	defer e.b.prMu.Unlock()
	u, err := e.b.applyPull(e.b.Settings(), store.Repo{FullName: pr.Repo, AccountID: pr.AccountID},
		&github.PullRequest{Number: n, State: "open", UpdatedAt: at, Head: github.Ref{SHA: pr.HeadSHA}}, false, 0)
	if err != nil || u.stale {
		e.t.Fatalf("webhook not applied: %+v, %v", u, err)
	}
}
