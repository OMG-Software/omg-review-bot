package bot

import (
	"strings"
	"testing"
	"time"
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
		[]string{"**Re-review stopped** on `ccc333`", "newer commit (`ddd444`)", "this comment will be updated when that starts"},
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
		[]string{"**Review stopped** on `aaa111`", "newer commit (`bbb222`)"},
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
		"posted":  {n.postedBody("https://github.example/r/1"), []string{"**Re-review posted** on `ccc3330`", "The re-review is posted [here](https://github.example/r/1)."}},
		"stopped": {n.supersededBody("ddd4440000"), []string{"**Re-review stopped** on `ccc3330`", "newer commit (`ddd4440`)", "this re-review was stopped"}},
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

	// Without a re-review the wording is the first review's, and a newer
	// commit that isn't known is just "a newer commit".
	n.rereview, n.since = false, ""
	if b := n.supersededBody(""); !strings.Contains(b, "**Review stopped**") || !strings.Contains(b, "A newer commit was pushed") ||
		strings.Contains(b, "Re-review") || strings.Contains(b, "Changes since") {
		t.Errorf("stopped first review:\n%s", b)
	}
	if b := queuedBody("ccc3330000", n.started, false); !strings.Contains(b, "**Queued for review**") {
		t.Errorf("queued first review:\n%s", b)
	}
}
