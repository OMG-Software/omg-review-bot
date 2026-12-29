package bot

import (
	"context"
	"strings"
	"testing"

	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// pushDuringModelCall makes the fake model's first review request the moment
// a new commit is pushed to the PR, as a person pushing while it reviews, and
// delivers the push's webhook.
func pushDuringModelCall(e *reviewEnv, sha, updatedAt string) {
	pushDuringNthModelCall(e, 1, sha, updatedAt)
}

// pushDuringNthModelCall is pushDuringModelCall at the review request that is
// the nth, so a review can be stopped after the passes before it.
func pushDuringNthModelCall(e *reviewEnv, nth int, sha, updatedAt string) {
	asked := 0
	e.lm.seen = func(kind string, _ bool) {
		if kind != "code_review" {
			return
		}
		if asked++; asked != nth {
			return
		}
		e.gh.mu.Lock()
		e.gh.head, e.gh.updatedAt = sha, updatedAt
		e.gh.mu.Unlock()
		e.b.webhookPull(e.cfg, &github.WebhookEvent{
			Action:      "synchronize",
			Repository:  &github.Repo{ID: 100, FullName: "acme/web"},
			PullRequest: &github.PullRequest{Number: 7, State: "open", UpdatedAt: updatedAt, Head: github.Ref{SHA: sha}},
		})
	}
}

// A push while the bot is reviewing stops that review, posting nothing for the
// old commit, and the new commit is reviewed next. A review someone asked for
// stays asked for.
func TestPushStopsTheReviewUnderWay(t *testing.T) {
	for _, manual := range []bool{false, true} {
		name := "automatic"
		if manual {
			name = "manual"
		}
		t.Run(name, func(t *testing.T) {
			e := newReviewEnv(t, reviewOf(divFinding), noApproval)
			e.b.pollOnce(e.ctx)
			if manual {
				if err := e.b.ReviewNow("acme/web", 7, 500); err != nil {
					t.Fatal(err)
				}
			}
			pushDuringModelCall(e, "bbb222", "2026-01-01T00:10:00Z")
			drain(e.ctx, e.b)

			if len(e.gh.reviews) != 0 {
				t.Fatalf("a review of the old commit was posted: %+v", e.gh.reviews)
			}
			// The fake model finishes the request the bot gave up on, under its
			// lock: taking it waits for that, and keeps the read from racing it.
			e.lm.mu.Lock()
			n := len(e.lm.prompts["code_review"])
			e.lm.mu.Unlock()
			if n != 1 {
				t.Errorf("the model was asked %d times; the stopped review should not have gone on", n)
			}
			pr, err := e.st.GetPR("acme/web", 7)
			if err != nil || pr == nil {
				t.Fatalf("PR: %v %v", pr, err)
			}
			if pr.HeadSHA != "bbb222" || pr.ReviewedSHA != "" || pr.Status != "pending" || pr.Attempts != 0 || pr.LastError != "" {
				t.Errorf("after the stop: head=%s reviewed=%q status=%s attempts=%d error=%q; want the new head pending and no failure counted",
					pr.HeadSHA, pr.ReviewedSHA, pr.Status, pr.Attempts, pr.LastError)
			}
			if pr.ForceRetry != manual {
				t.Errorf("ForceRetry = %v, want %v: a review asked for by hand stays asked for", pr.ForceRetry, manual)
			}
			if rv := lastReview(t, e.st); rv.Status != "skipped" || rv.HeadSHA != "aaa111" || !strings.Contains(rv.Error, "newer commit") {
				t.Errorf("the stopped review is recorded as %+v", rv)
			}
			var told bool
			for _, body := range e.gh.editLog {
				told = told || strings.Contains(body, "Review stopped")
			}
			if !told {
				t.Errorf("the review notice never said the review was stopped: %q", e.gh.editLog)
			}
			if got := e.b.runs["acme/web#7"]; got != nil {
				t.Errorf("the stopped review is still registered as under way: %+v", got)
			}

			// The new commit is reviewed, in the same notice comment.
			e.b.enqueueDue(e.cfg)
			drain(e.ctx, e.b)
			if len(e.gh.reviews) != 1 || e.gh.reviews[0].CommitID != "bbb222" {
				t.Fatalf("expected one review, of bbb222: %+v", e.gh.reviews)
			}
			if pr, _ := e.st.GetPR("acme/web", 7); pr == nil || pr.ReviewedSHA != "bbb222" || pr.Status != "reviewed" {
				t.Errorf("after the new commit's review: %+v", pr)
			}
			if len(e.gh.posted) != 1 {
				t.Errorf("%d notice comments posted, want the one kept current: %q", len(e.gh.posted), e.gh.posted)
			}
		})
	}
}

// A push that stops a review after one of its passes found something is not
// a review to post: reviewPass keeps what earlier passes found when a later
// one fails, so this is the case where a stopped review could look whole.
func TestPushDuringALaterPassPostsNothing(t *testing.T) {
	// Two parts: the push lands in the first, before half is done.
	e := twoPartEnv(t, nil)
	e.lm.reviews = []string{reviewOf(divFinding), reviewOf(divFinding, printFinding)}
	e.b.pollOnce(e.ctx)
	pushDuringNthModelCall(e, 2, "bbb222", "2026-01-01T00:10:00Z")
	drain(e.ctx, e.b)

	e.lm.mu.Lock()
	n := len(e.lm.prompts["code_review"])
	e.lm.mu.Unlock()
	if n != 2 {
		t.Fatalf("the model was asked %d times, want 2 (the pass that found something, and the one the push stopped)", n)
	}
	if len(e.gh.reviews) != 0 {
		t.Fatalf("a review of the old commit was posted with what the first pass found: %+v", e.gh.reviews)
	}
	if held, _, err := e.st.HeldFindings(500, "acme/web", 7); err != nil || len(held) != 0 {
		t.Errorf("the stopped review kept findings for the next one: %+v (%v)", held, err)
	}
	pr, err := e.st.GetPR("acme/web", 7)
	if err != nil || pr == nil || pr.HeadSHA != "bbb222" || pr.ReviewedSHA != "" || pr.Status != "pending" || pr.Attempts != 0 {
		t.Errorf("after the stop: %+v (%v)", pr, err)
	}
	if rv := lastReview(t, e.st); rv.Status != "skipped" || rv.HeadSHA != "aaa111" || rv.PromptTokens == 0 {
		t.Errorf("the stopped review is recorded as %+v; want skipped, with the tokens its passes used", rv)
	}

	e.b.enqueueDue(e.cfg)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 || e.gh.reviews[0].CommitID != "bbb222" {
		t.Fatalf("expected one review, of bbb222: %+v", e.gh.reviews)
	}
}

// Only a newer commit stops a review, and not one that's posting.
func TestSupersedeLeavesTheseAlone(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	for _, tc := range []struct {
		name string
		run  reviewRun
		head string // what the PR was just pushed to
		stop bool
	}{
		{"an older commit", reviewRun{head: "aaa111"}, "bbb222", true},
		{"the same commit", reviewRun{head: "bbb222"}, "bbb222", false},
		{"a review that hasn't fetched the PR yet", reviewRun{}, "bbb222", false},
		{"a review that's posting", reviewRun{head: "aaa111", committed: true}, "bbb222", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			end := e.b.startRun(job{kind: jobReview, repo: "Acme/Web", number: 7}, cancel)
			defer end()
			e.b.mu.Lock()
			run := e.b.runs["acme/web#7"]
			run.head, run.committed = tc.run.head, tc.run.committed
			e.b.mu.Unlock()

			e.b.supersede(&store.PR{Repo: "acme/web", Number: 7, HeadSHA: tc.head})
			if got := superseded(ctx); got != tc.stop {
				t.Errorf("stopped = %v, want %v", got, tc.stop)
			}
		})
	}

	// Another PR's review, and a run that has ended, aren't touched.
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	end := e.b.startRun(job{kind: jobReview, repo: "acme/web", number: 8}, cancel)
	e.b.mu.Lock()
	e.b.runs["acme/web#8"].head = "aaa111"
	e.b.mu.Unlock()
	e.b.supersede(&store.PR{Repo: "acme/web", Number: 7, HeadSHA: "bbb222"})
	if superseded(ctx) {
		t.Error("a push to PR 7 stopped the review of PR 8")
	}
	end()
	if len(e.b.runs) != 0 {
		t.Errorf("runs left after the review ended: %v", e.b.runs)
	}
	e.b.supersede(&store.PR{Repo: "acme/web", Number: 8, HeadSHA: "bbb222"}) // nothing to stop; must not panic
}

// A review that fetched the PR just before a push was recorded finds out when
// it records what it reviews, rather than reviewing an old commit.
func TestTrackHeadSeesAPushTheFetchMissed(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	e.b.pollOnce(e.ctx)
	pr, err := e.st.GetPR("acme/web", 7)
	if err != nil || pr == nil {
		t.Fatalf("PR: %v %v", pr, err)
	}
	// The tracker has a push the review's fetch didn't see.
	pr.HeadSHA, pr.GHUpdatedAt = "ccc333", "2026-01-01T00:20:00Z"
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	defer e.b.startRun(job{kind: jobReview, repo: "acme/web", number: 7}, cancel)()

	if err := e.b.trackHead(pr, "aaa111", "2026-01-01T00:00:00Z"); err != errSuperseded {
		t.Errorf("an older fetch than the tracked PR: %v, want errSuperseded", err)
	}
	// A fetch newer than the tracker (a push no webhook has reported yet) is
	// the one to review, and is what a later push is compared with.
	if err := e.b.trackHead(pr, "ddd444", "2026-01-01T00:30:00Z"); err != nil {
		t.Fatalf("a fetch newer than the tracked PR: %v", err)
	}
	e.b.mu.Lock()
	got := e.b.runs["acme/web#7"].head
	e.b.mu.Unlock()
	if got != "ddd444" {
		t.Errorf("the review's commit is %q, want ddd444", got)
	}
	e.b.supersede(&store.PR{Repo: "acme/web", Number: 7, HeadSHA: "eee555"})
	if !superseded(ctx) {
		t.Error("a push after the review's fetch didn't stop it")
	}
	if err := e.b.commitReview(ctx, pr); err != errSuperseded {
		t.Errorf("commitReview of a stopped review: %v, want errSuperseded", err)
	}
}

// Where one repository takes over another's name, each review still reports on
// itself, and a push finds the one of its own repository.
func TestRunsFollowAChainOfRenames(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	b := e.b
	start := func(repo string) (context.Context, *reviewRun) {
		ctx, cancel := context.WithCancelCause(context.Background())
		end := b.startRun(job{kind: jobReview, repo: repo, number: 1}, cancel)
		t.Cleanup(func() { end(); cancel(nil) })
		run := b.runs[repo+"#1"]
		run.head = "old"
		return ctx, run
	}
	ctxA, a := start("org/a")
	ctxB, bb := start("org/b")
	// As a sync does it: both parked, then each given its new name.
	b.renameRuns("org/a", store.ParkedName(1))
	b.renameRuns("org/b", store.ParkedName(2))
	b.renameRuns(store.ParkedName(1), "Org/B")
	b.renameRuns(store.ParkedName(2), "org/c")

	b.planParts(&store.PR{Repo: "org/b", Number: 1}, 4)
	if err := b.commitReview(ctxB, &store.PR{Repo: "org/b", Number: 1}); err != nil {
		t.Fatal(err)
	}
	if a.committed || a.parts != 0 || !bb.committed || bb.parts != 4 {
		t.Errorf("the review of org/b reported on another: %+v, %+v", a, bb)
	}
	if !b.supersede(&store.PR{Repo: "org/b", Number: 1, HeadSHA: "new"}) || !superseded(ctxA) || superseded(ctxB) {
		t.Errorf("a push to what's now org/b: stopped a %v, b %v; want only a", superseded(ctxA), superseded(ctxB))
	}
	if b.supersede(&store.PR{Repo: "org/a", Number: 1, HeadSHA: "new"}) {
		t.Error("a push to a repository that has taken the name org/a stopped a review")
	}
}
