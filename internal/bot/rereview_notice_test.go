package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/settings"
)

// inOrder fails the test unless each of wants is found, in order, in the
// bodies the review notice was edited to (a body may hold more than one).
func inOrder(t *testing.T, edits []string, wants ...[]string) {
	t.Helper()
	i := 0
	for _, group := range wants {
		found := false
		for ; i < len(edits) && !found; i++ {
			found = true
			for _, w := range group {
				if !strings.Contains(edits[i], w) {
					found = false
					break
				}
			}
		}
		if !found {
			t.Fatalf("the notice never went on to say %q, in this order; its edits were:\n%s", group, strings.Join(edits, "\n-----\n"))
		}
	}
}

// editsSince copies what the notice was edited to after the first n edits.
func editsSince(e *reviewEnv, n int) []string {
	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	return append([]string(nil), e.gh.editLog[n:]...)
}

// A re-review says it has started, on which commit, and that the comment will
// be updated. A push that stops it is followed, in the same comment, by the
// re-review of the new commit, counted from the last review that was completed
// (the stopped one posted nothing), and the finished re-review is posted into
// the comment with its commit.
func TestReReviewNoticeFollowsAStoppedReReview(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding), noApproval)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 || len(e.gh.posted) != 1 {
		t.Fatalf("first review: %d reviews, notices %q", len(e.gh.reviews), e.gh.posted)
	}
	// The first review of a PR is a review, not a re-review.
	if got := e.gh.edited[9001]; !strings.Contains(got, "**Review posted** on `aaa111`") || strings.Contains(got, "Re-review") {
		t.Fatalf("after the first review the notice says:\n%s", got)
	}
	before := len(e.gh.editLog)

	// A push, and the re-review it starts; another push lands while it runs.
	e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(divFinding), "2026-01-01T00:10:00Z")
	pushDuringModelCall(e, "ddd444", "2026-01-01T00:20:00Z")
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 {
		t.Fatalf("the stopped re-review posted a review: %+v", e.gh.reviews)
	}
	stopped := editsSince(e, before)
	inOrder(t, stopped,
		[]string{"**Queued for re-review** on `ccc333`"},
		[]string{"**Re-review started** on `ccc333`", "- **Changes since:** `aaa111`", "this comment will be updated"},
		[]string{"**Re-review stopped** on `ccc333`", "pushed to `ddd444`", "If the new commit is due for review, this comment will be updated when that starts"},
	)

	// The new commit's re-review starts, in that comment, and ends there.
	e.b.enqueueDue(e.cfg)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 2 || e.gh.reviews[1].CommitID != "ddd444" {
		t.Fatalf("expected the re-review of ddd444: %+v", e.gh.reviews)
	}
	inOrder(t, editsSince(e, before),
		[]string{"**Re-review stopped** on `ccc333`"},
		[]string{"**Queued for re-review** on `ddd444`"},
		// Since the last review that was completed, not the one that was stopped.
		[]string{"**Re-review started** on `ddd444`", "- **Changes since:** `aaa111`"},
		[]string{"**Re-review posted** on `ddd444`", "The re-review is posted [here]("},
	)
	if len(e.gh.posted) != 1 {
		t.Errorf("%d notice comments posted, want the one kept current: %q", len(e.gh.posted), e.gh.posted)
	}
	prompts := e.lm.prompts["code_review"]
	if last := prompts[len(prompts)-1]; !strings.Contains(last, "This is a re-review after new commits") || !strings.Contains(last, "at commit aaa111") {
		t.Errorf("the re-review wasn't of what changed since the last completed review:\n%s", last)
	}
}

// The notice says what a re-review covers only if it does: when the comparison
// with the last review fails, the whole pull request is reviewed, and the
// notice mustn't say otherwise.
func TestReReviewNoticeDoesNotClaimWhatItDidNotCover(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding), noApproval)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	before := len(e.gh.editLog)

	e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(divFinding), "2026-01-01T00:10:00Z")
	e.gh.mu.Lock()
	e.gh.compareGone = true
	e.gh.mu.Unlock()
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	edits := editsSince(e, before)
	inOrder(t, edits, []string{"**Re-review started** on `ccc333`"}, []string{"**Re-review posted** on `ccc333`"})
	for _, body := range edits {
		if strings.Contains(body, "Changes since") {
			t.Errorf("the notice claims a narrower review than was done:\n%s", body)
		}
	}
}

// A review that's stopped before any review was posted is not a re-review, and
// neither is the one that replaces it.
func TestStoppedFirstReviewIsNotCalledAReReview(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding), noApproval)
	e.b.pollOnce(e.ctx)
	pushDuringModelCall(e, "bbb222", "2026-01-01T00:10:00Z")
	drain(e.ctx, e.b)
	e.b.enqueueDue(e.cfg)
	drain(e.ctx, e.b)

	if len(e.gh.reviews) != 1 || e.gh.reviews[0].CommitID != "bbb222" {
		t.Fatalf("expected one review, of bbb222: %+v", e.gh.reviews)
	}
	edits := editsSince(e, 0)
	inOrder(t, edits,
		[]string{"**Review started** on `aaa111`"},
		[]string{"**Review stopped** on `aaa111`", "pushed to `bbb222`"},
		[]string{"**Review started** on `bbb222`"},
		[]string{"**Review posted** on `bbb222`"},
	)
	for _, body := range edits {
		if strings.Contains(body, "Re-review") || strings.Contains(body, "Changes since") {
			t.Errorf("a first review is called a re-review:\n%s", body)
		}
	}
}

// What each notice says, and that every one carries the commit and the marker
// a later review finds the comment by.
func TestReviewNoticeNamesAReReview(t *testing.T) {
	n := reviewNotice{head: "ccc3330000", model: "m", skill: "s", started: time.Date(2026, 11, 20, 14, 3, 5, 0, time.UTC),
		rereview: true, since: "aaa1110000"}
	for name, c := range map[string]struct {
		body  string
		wants []string
	}{
		"started": {n.startedBody(), []string{"**Re-review started** on `ccc3330`", "- **Changes since:** `aaa1110`", "this comment will be updated"}},
		"posted":  {n.postedBody("https://github.example/r/1", ""), []string{"**Re-review posted** on `ccc3330`", "The re-review is posted [here](https://github.example/r/1)."}},
		"stopped": {n.supersededBody("ddd4440000"), []string{"**Re-review stopped** on `ccc3330`", "pushed to `ddd4440`", "this re-review was stopped"}},
		"skipped": {n.skippedBody(), []string{"**Re-review skipped** on `ccc3330`"}},
		"failed":  {n.failedBody(true), []string{"**Re-review didn't finish** on `ccc3330`"}},
		"queued":  {queuedBody("ccc3330000", n.started, true), []string{"**Queued for re-review** on `ccc3330`", "The re-review starts"}},
	} {
		for _, w := range append(c.wants, noticeMarker(n.head)) {
			if !strings.Contains(c.body, w) {
				t.Errorf("%s notice missing %q:\n%s", name, w, c.body)
			}
		}
	}

	// Without a re-review the wording is the first review's, and a commit that
	// isn't known isn't named.
	n.rereview, n.since = false, ""
	if b := n.supersededBody(""); !strings.Contains(b, "**Review stopped**") || !strings.Contains(b, "The branch was pushed, so this review") ||
		strings.Contains(b, "Re-review") || strings.Contains(b, "Changes since") {
		t.Errorf("stopped first review:\n%s", b)
	}
	// The stopped notice promises no review (the commit may not be due one,
	// and nothing edits the comment then) and doesn't call the commit newer: a
	// push back to the last reviewed commit is a different commit, not a newer one.
	for _, head := range []string{"", "ddd4440000", n.head} {
		if b := n.supersededBody(head); strings.Contains(b, "newer") || strings.Contains(b, "reviewed next") ||
			!strings.Contains(b, "If the new commit is due for review") || !strings.Contains(b, "nothing was posted for this commit") {
			t.Errorf("stopped notice for %q:\n%s", head, b)
		}
	}
	if b := queuedBody("ccc3330000", n.started, false); !strings.Contains(b, "**Queued for review**") {
		t.Errorf("queued first review:\n%s", b)
	}
}

// A push with nothing to review posts no review, though the PR's ReviewedSHA
// moves on to it. The re-review after that counts from the last review that was
// posted, and its notice, prompt and review say so.
func TestReReviewCountsFromTheLastPostedReview(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding), noApproval)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b) // review A, of aaa111
	if len(e.gh.reviews) != 1 {
		t.Fatalf("first review: %d reviews", len(e.gh.reviews))
	}
	before := len(e.gh.editLog)

	// B: every changed file is deleted, so there is nothing to review.
	e.push("bbb222", e.gh.patch, e.gh.content, reviewOf(divFinding), "2026-01-01T00:10:00Z")
	e.gh.mu.Lock()
	e.gh.mainStatus = "removed"
	e.gh.mu.Unlock()
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 {
		t.Fatalf("a review was posted with nothing to review: %+v", e.gh.reviews)
	}
	if pr, _ := e.st.GetPR("acme/web", 7); pr == nil || pr.ReviewedSHA != "bbb222" {
		t.Fatalf("after the run with nothing to review: %+v; the premise is that ReviewedSHA moves to bbb222", pr)
	}
	inOrder(t, editsSince(e, before), []string{"**Nothing to review** on `bbb222`"})

	// C: reviewable again.
	e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(divFinding), "2026-01-01T00:20:00Z")
	e.gh.mu.Lock()
	e.gh.mainStatus = ""
	e.gh.mu.Unlock()
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	if len(e.gh.reviews) != 2 || e.gh.reviews[1].CommitID != "ccc333" {
		t.Fatalf("expected the re-review of ccc333: %+v", e.gh.reviews)
	}
	edits := editsSince(e, before)
	inOrder(t, edits,
		[]string{"**Re-review started** on `ccc333`", "- **Changes since:** `aaa111`"},
		[]string{"**Re-review posted** on `ccc333`"},
	)
	for _, body := range edits[len(edits)-2:] {
		if strings.Contains(body, "`bbb222`") {
			t.Errorf("the re-review's notice counts from the run that posted nothing:\n%s", body)
		}
	}
	if !strings.Contains(e.gh.reviews[1].Body, "since the last review (`aaa111`)") || strings.Contains(e.gh.reviews[1].Body, "bbb222") {
		t.Errorf("the review doesn't count from aaa111:\n%s", e.gh.reviews[1].Body)
	}
	prompts := e.lm.prompts["code_review"]
	if last := prompts[len(prompts)-1]; !strings.Contains(last, "at commit aaa111") || strings.Contains(last, "bbb222") {
		t.Errorf("the re-review prompt doesn't count from aaa111:\n%s", last)
	}
}

// A queued re-review that never starts says "Re-review skipped", as its queued
// comment said "re-review", while a first review's is still a review.
func TestQueuedReReviewClosedIsCalledAReReview(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding), noApproval)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 {
		t.Fatalf("first review: %d reviews", len(e.gh.reviews))
	}

	e.push("bbb222", e.gh.patch, e.gh.content, reviewOf(divFinding), "2026-01-01T00:10:00Z")
	e.b.pollOnce(e.ctx) // queues the re-review, and its comment
	waitQueued(e.b)
	pr, err := e.st.GetPR("acme/web", 7)
	if err != nil || pr == nil {
		t.Fatalf("PR not tracked: %v", err)
	}
	pr.Open = false
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	drain(e.ctx, e.b)

	inOrder(t, editsSince(e, 0), []string{"**Queued for re-review** on `bbb222`"},
		[]string{"**Re-review skipped** on `bbb222`", "closed before the review started", noticeMarker("bbb222")})
	if len(e.gh.reviews) != 1 {
		t.Errorf("%d reviews posted, want only the first", len(e.gh.reviews))
	}
}

// The notice and the review it links to call the review the same thing. A PR
// first seen as a baseline has ReviewedSHA set but no review posted: its first
// review is a review, in the notice and in the review.
func TestFirstReviewAfterABaselineIsAReviewEverywhere(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), func(cfg *settings.Settings) {
		noApproval(cfg)
		cfg.Review.ReviewExisting = false // the first sync records the PR without reviewing it
	})
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 0 {
		t.Fatalf("the baseline was reviewed: %+v", e.gh.reviews)
	}
	if pr, _ := e.st.GetPR("acme/web", 7); pr == nil || pr.ReviewedSHA == "" {
		t.Fatalf("after the baseline: %+v; the premise is that ReviewedSHA is set", pr)
	}

	e.push("bbb222", e.gh.patch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 {
		t.Fatalf("expected the push reviewed: %+v", e.gh.reviews)
	}
	body := e.gh.reviews[0].Body
	if !strings.Contains(body, "Automated review of `bbb222`") || strings.Contains(body, "re-review") || !strings.Contains(body, "No issues found.") {
		t.Errorf("the first review posted is called a re-review:\n%s", body)
	}
	for _, edit := range editsSince(e, 0) {
		if strings.Contains(edit, "Re-review") || strings.Contains(edit, "Changes since") {
			t.Errorf("the notice calls the first review a re-review:\n%s", edit)
		}
	}
	inOrder(t, editsSince(e, 0), []string{"**Review started** on `bbb222`"}, []string{"**Review posted** on `bbb222`"})
}

// A review asked for by hand on a commit the bot already reviewed is a
// re-review, in the notice and in the review, and covers the whole pull
// request: the notice has no "Changes since", and the review doesn't claim an
// update.
func TestManualReviewOfAReviewedCommitIsAReReviewEverywhere(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 {
		t.Fatalf("first review: %d reviews", len(e.gh.reviews))
	}
	before := len(e.gh.editLog)

	if err := e.b.ReviewNow("acme/web", 7, 500); err != nil {
		t.Fatal(err)
	}
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 2 || e.gh.reviews[1].CommitID != "aaa111" {
		t.Fatalf("expected a second review of aaa111: %+v", e.gh.reviews)
	}
	body := e.gh.reviews[1].Body
	if !strings.Contains(body, "Automated re-review of `aaa111`") || !strings.Contains(body, "No new issues found.") ||
		strings.Contains(body, "in this update") || strings.Contains(body, "only on code changed since") {
		t.Errorf("the manual review's body:\n%s", body)
	}
	edits := editsSince(e, before)
	inOrder(t, edits, []string{"**Re-review started** on `aaa111`"}, []string{"**Re-review posted** on `aaa111`"})
	for _, edit := range edits {
		if strings.Contains(edit, "Changes since") {
			t.Errorf("a review of the whole pull request claims changes since:\n%s", edit)
		}
	}
}
