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

// twoPartEnv is a review of two parts. With bigContext's room, each part gets
// two passes, so the model's review requests are: 1 and 2 for part 1, 3 and 4
// for part 2, and 5 for the pass over how the parts fit together.
func twoPartEnv(t *testing.T, tune func(*settings.Settings)) *reviewEnv {
	t.Helper()
	e := newReviewEnv(t, reviewOf(), func(cfg *settings.Settings) {
		bigContext(cfg)
		if tune != nil {
			tune(cfg)
		}
	})
	e.gh.extraFiles = []any{addedFile("big1.go", 400), addedFile("big2.go", 400), addedFile("big3.go", 400)}
	return e
}

func editedTo(e *reviewEnv, want string) bool {
	for _, body := range editsSince(e, 0) {
		if strings.Contains(body, want) {
			return true
		}
	}
	return false
}

// A push before half of the parts are done stops the review and posts nothing;
// the push is reviewed next.
func TestPushBeforeHalfThePartsStopsTheReview(t *testing.T) {
	for _, nth := range []int{1, 2} { // the first part's first and second pass
		e := twoPartEnv(t, nil)
		e.b.pollOnce(e.ctx)
		pushDuringNthModelCall(e, nth, "bbb222", "2026-01-01T00:10:00Z")
		drain(e.ctx, e.b)

		if len(e.gh.reviews) != 0 {
			t.Fatalf("push at request %d: a review of the old commit was posted: %+v", nth, e.gh.reviews)
		}
		if rv := lastReview(t, e.st); rv.Status != "skipped" || rv.HeadSHA != "aaa111" || !strings.Contains(rv.Error, "newer commit") {
			t.Errorf("push at request %d: the stopped review is recorded as %+v", nth, rv)
		}
		if !editedTo(e, "**Review stopped** on `aaa111`") {
			t.Errorf("push at request %d: the notice never said the review was stopped: %q", nth, e.gh.editLog)
		}
		e.b.enqueueDue(e.cfg)
		drain(e.ctx, e.b)
		if len(e.gh.reviews) != 1 || e.gh.reviews[0].CommitID != "bbb222" {
			t.Fatalf("push at request %d: expected one review, of bbb222: %+v", nth, e.gh.reviews)
		}
	}
}

// A push after half of the parts are done lets the review finish and post, under
// its own commit, and the new commit is reviewed after it as a re-review.
func TestPushAfterHalfThePartsLetsTheReviewPost(t *testing.T) {
	e := twoPartEnv(t, nil)
	e.b.pollOnce(e.ctx)
	pushDuringNthModelCall(e, 3, "bbb222", "2026-01-01T00:10:00Z") // part 1 is done
	drain(e.ctx, e.b)

	if len(e.gh.reviews) != 1 || e.gh.reviews[0].CommitID != "aaa111" {
		t.Fatalf("expected the review of aaa111 to be posted: %+v", e.gh.reviews)
	}
	pr, err := e.st.GetPR("acme/web", 7)
	if err != nil || pr == nil {
		t.Fatalf("PR: %v %v", pr, err)
	}
	if pr.HeadSHA != "bbb222" || pr.ReviewedSHA != "aaa111" || pr.Status != "pending" || pr.Attempts != 0 || pr.LastError != "" {
		t.Errorf("after the review: head=%s reviewed=%q status=%s attempts=%d error=%q; want bbb222 pending, aaa111 reviewed",
			pr.HeadSHA, pr.ReviewedSHA, pr.Status, pr.Attempts, pr.LastError)
	}
	if rv := lastReview(t, e.st); rv.Status != "posted" || rv.HeadSHA != "aaa111" {
		t.Errorf("the review is recorded as %+v", rv)
	}
	// The notice names the commit it covers and says what was pushed. It must
	// not say the review was stopped.
	inOrder(t, editsSince(e, 0),
		[]string{"**Review started** on `aaa111`"},
		[]string{"**Review posted** on `aaa111`", "pushed to `bbb222`", "covers `aaa111` only"},
	)
	if editedTo(e, "stopped") {
		t.Errorf("the notice says a finished review was stopped: %q", e.gh.editLog)
	}

	e.b.enqueueDue(e.cfg)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 2 || e.gh.reviews[1].CommitID != "bbb222" {
		t.Fatalf("expected the review of bbb222 next: %+v", e.gh.reviews)
	}
	inOrder(t, editsSince(e, 0),
		[]string{"**Review posted** on `aaa111`"},
		[]string{"**Re-review started** on `bbb222`"},
		[]string{"**Re-review posted** on `bbb222`"},
	)
	if pr, _ := e.st.GetPR("acme/web", 7); pr == nil || pr.ReviewedSHA != "bbb222" || pr.Status != "reviewed" {
		t.Errorf("after the re-review: %+v", pr)
	}
}

// A review of one part is stopped by a push until its first pass ends, and not
// after.
func TestPushStopsASinglePartReviewOnlyBeforeItsFirstPassEnds(t *testing.T) {
	for _, tc := range []struct {
		nth  int
		stop bool
	}{{1, true}, {2, false}} {
		e := newReviewEnv(t, reviewOf(), bigContext)
		e.lm.reviews = []string{reviewOf(divFinding), reviewOf(divFinding, printFinding)}
		e.b.pollOnce(e.ctx)
		pushDuringNthModelCall(e, tc.nth, "bbb222", "2026-01-01T00:10:00Z")
		drain(e.ctx, e.b)
		posted := len(e.gh.reviews) == 1 && e.gh.reviews[0].CommitID == "aaa111"
		if posted == tc.stop {
			t.Errorf("push at request %d: stopped=%v, reviews %+v", tc.nth, tc.stop, e.gh.reviews)
		}
	}
}

// supersede counts parts: under half stops, half or more doesn't, and a push
// after the decision isn't decided again.
func TestSupersedeStopsOnlyUnderHalf(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	for _, tc := range []struct {
		name        string
		parts, done int
		stop        bool
	}{
		{"not planned yet", 0, 0, true},
		{"one of one part, nothing done", 1, 0, true},
		{"one of one part, done", 1, 1, false},
		{"none of four", 4, 0, true},
		{"one of four", 4, 1, true},
		{"two of four", 4, 2, false},
		{"three of four", 4, 3, false},
		{"one of three", 3, 1, true},
		{"two of three", 3, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancelCause := context.WithCancelCause(context.Background())
			end := e.b.startRun(job{kind: jobReview, repo: "acme/web", number: 7}, cancelCause)
			defer end()
			e.b.mu.Lock()
			run := e.b.runs["acme/web#7"]
			run.head, run.parts, run.done = "aaa111", tc.parts, tc.done
			e.b.mu.Unlock()

			pr := &store.PR{Repo: "acme/web", Number: 7, HeadSHA: "bbb222"}
			if got := e.b.supersede(pr); got != tc.stop || superseded(ctx) != tc.stop {
				t.Errorf("supersede = %v, stopped = %v, want %v", got, superseded(ctx), tc.stop)
			}
			pr.HeadSHA = "ccc333"
			if e.b.supersede(pr) {
				t.Error("a second push stopped the review that the first one decided on")
			}
		})
	}
}

// Every push restarts the quiet period, from the poll and from a webhook, and
// a review asked for by hand ignores it.
func TestEveryPushRestartsTheQuietPeriod(t *testing.T) {
	const wait = 600
	e := newReviewEnv(t, reviewOf(), func(cfg *settings.Settings) {
		noApproval(cfg)
		cfg.Review.DebounceSeconds = wait
	})
	e.b.pollOnce(e.ctx)
	pr, _ := e.st.GetPR("acme/web", 7)
	if pr == nil || pr.NotBefore < time.Now().Unix()+wait-5 {
		t.Fatalf("a new PR waits %+v", pr)
	}
	e.b.enqueueDue(e.cfg)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 0 {
		t.Fatalf("reviewed inside the quiet period: %+v", e.gh.reviews)
	}

	// Part of the wait has passed; a push by the poll restarts it.
	pr.NotBefore = time.Now().Unix() + 10
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	e.push("bbb222", e.gh.patch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.b.pollOnce(e.ctx)
	if pr, _ = e.st.GetPR("acme/web", 7); pr.HeadSHA != "bbb222" || pr.NotBefore < time.Now().Unix()+wait-5 {
		t.Errorf("a push seen by the poll: head %s, waits until %d (now %d)", pr.HeadSHA, pr.NotBefore, time.Now().Unix())
	}

	// And the same through a webhook.
	pr.NotBefore = time.Now().Unix() + 10
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(), "2026-01-01T00:20:00Z")
	e.b.webhookPull(e.cfg, &github.WebhookEvent{
		Action:      "synchronize",
		Repository:  &github.Repo{ID: 100, FullName: "acme/web"},
		PullRequest: &github.PullRequest{Number: 7, State: "open", UpdatedAt: "2026-01-01T00:20:00Z", Head: github.Ref{SHA: "ccc333"}},
	})
	if pr, _ = e.st.GetPR("acme/web", 7); pr.HeadSHA != "ccc333" || pr.NotBefore < time.Now().Unix()+wait-5 {
		t.Errorf("a push seen by a webhook: head %s, waits until %d (now %d)", pr.HeadSHA, pr.NotBefore, time.Now().Unix())
	}

	// A review asked for by hand doesn't wait.
	if err := e.b.ReviewNow("acme/web", 7, 500); err != nil {
		t.Fatal(err)
	}
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 {
		t.Fatalf("a review asked for by hand waited for the quiet period: %+v", e.gh.reviews)
	}
}

// The commit that stopped a review doesn't wait out a second quiet period; the
// next push does.
func TestStoppedReviewIsNotFollowedByAnotherFullWait(t *testing.T) {
	const wait = 600
	e := twoPartEnv(t, func(cfg *settings.Settings) { cfg.Review.DebounceSeconds = wait })
	e.b.pollOnce(e.ctx)
	pr, _ := e.st.GetPR("acme/web", 7)
	pr.NotBefore = 0 // the wait is over, and the review starts
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	e.b.enqueueDue(e.cfg)
	pushDuringNthModelCall(e, 1, "bbb222", "2026-01-01T00:10:00Z")
	drain(e.ctx, e.b)

	pr, _ = e.st.GetPR("acme/web", 7)
	if pr.HeadSHA != "bbb222" || pr.Status != "pending" || pr.NotBefore > time.Now().Unix() {
		t.Fatalf("after the stop: head %s, status %s, waits until %d (now %d); want it due now", pr.HeadSHA, pr.Status, pr.NotBefore, time.Now().Unix())
	}
	e.b.enqueueDue(e.cfg)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 || e.gh.reviews[0].CommitID != "bbb222" {
		t.Fatalf("expected the review of bbb222 without a further wait: %+v", e.gh.reviews)
	}
	// A later push, with nothing running, waits as usual.
	e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(), "2026-01-01T00:20:00Z")
	e.b.pollOnce(e.ctx)
	if pr, _ = e.st.GetPR("acme/web", 7); pr.NotBefore < time.Now().Unix()+wait-5 {
		t.Errorf("a push with no review running waits until %d, want about %d", pr.NotBefore, time.Now().Unix()+wait)
	}
}
