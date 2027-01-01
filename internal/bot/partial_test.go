package bot

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/settings"
)

// These tests cover a large review that fails after some of its parts finished:
// it posts what they found as a partial review, and the next review covers
// the files that were left out.

const part1Finding = `{"path":"big1.go","line":5,"severity":"P2","title":"Replay accepts what it refuses","body":"x"}`
const part2Finding = `{"path":"big3.go","line":7,"severity":"P2","title":"Second half drops the error","body":"x"}`

// threeFileEnv is a review of a pull request that splits into two parts, the
// first with main.go, big1.go and big2.go and the second with big3.go. Each
// part is large enough to get two passes. The default approval and
// request-changes levels apply.
func threeFileEnv(t *testing.T) *reviewEnv {
	t.Helper()
	e := newReviewEnv(t, reviewOf(), func(cfg *settings.Settings) {
		cfg.LLM.ContextTokens, cfg.LLM.MaxOutputTokens = 400_000, 4096
	})
	e.gh.extraFiles = []any{addedFile("big1.go", 400), addedFile("big2.go", 400), addedFile("big3.go", 400)}
	return e
}

func prOf(t *testing.T, e *reviewEnv) (pending bool, attempts int) {
	t.Helper()
	pr, err := e.st.GetPR("acme/web", 7)
	if err != nil || pr == nil {
		t.Fatalf("PR: %v %v", pr, err)
	}
	return pr.Status == "pending", pr.Attempts
}

// A model error in part 2 posts part 1's findings as a partial review: not
// approved, the files named, the reason given, nothing counted as a failure.
// The next review covers only the file that was left out, and doesn't post
// part 1's finding again.
func TestPartialReviewAfterAModelErrorThenFollowUp(t *testing.T) {
	e := threeFileEnv(t)
	e.lm.reviews = []string{reviewOf(part1Finding), reviewOf()} // part 1, two passes
	e.lm.failOffer = 3                                          // part 2's first request fails
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	if len(e.gh.reviews) != 1 {
		pr, _ := e.st.GetPR("acme/web", 7)
		t.Fatalf("reviews = %+v, want one partial review; PR = %+v", e.gh.reviews, pr)
	}
	rv := e.gh.reviews[0]
	if rv.Event != "REQUEST_CHANGES" || len(rv.Comments) != 1 || rv.Comments[0].Path != "big1.go" {
		t.Errorf("review = %s with %+v, want part 1's finding with changes requested", rv.Event, rv.Comments)
	}
	for _, want := range []string{"Partial review", "not reviewed", "big3.go", "the model returned an error"} {
		if !strings.Contains(rv.Body, want) {
			t.Errorf("the review body lacks %q:\n%s", want, rv.Body)
		}
	}
	if strings.Contains(rv.Body, "main.go") {
		t.Errorf("the body lists a file that was reviewed:\n%s", rv.Body)
	}
	pr, _ := e.st.GetPR("acme/web", 7)
	if pr.Status != "pending" || pr.Attempts != 0 || pr.LastError != "" || pr.ReviewedSHA == pr.HeadSHA || pr.NotBefore <= time.Now().Unix() {
		t.Errorf("PR = %+v, want pending later, no failed attempt, and the head not yet reviewed", pr)
	}
	rec := lastReview(t, e.st)
	if rec.Status != "posted" || !strings.HasPrefix(rec.Error, "Partial review: the model returned an error") || !slices.Equal(rec.Unreviewed, []string{"big3.go"}) {
		t.Errorf("the review is recorded as status %q, error %q, unreviewed %v", rec.Status, rec.Error, rec.Unreviewed)
	}
	var told bool
	for _, body := range e.gh.editLog {
		told = told || strings.Contains(body, "partly done")
	}
	if !told {
		t.Errorf("the review notice never said the review was partial: %q", e.gh.editLog)
	}

	// The follow-up: the model repeats part 1's finding and adds one in big3.go.
	before := len(e.lm.prompts["code_review"])
	e.lm.reviews = []string{reviewOf(part1Finding, part2Finding), reviewOf()}
	pr.NotBefore = time.Now().Add(-time.Second).Unix()
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	e.b.enqueueDue(e.cfg)
	drain(e.ctx, e.b)

	prompts := e.lm.prompts["code_review"][before:]
	if len(prompts) == 0 || !strings.Contains(prompts[0], "stopped before it reached the files listed below") ||
		!strings.Contains(prompts[0], "- big3.go: the whole file") || strings.Contains(prompts[0], "### File: big1.go") {
		t.Fatalf("the follow-up asked %d times, want only the part with big3.go, first as a continuation:\n%.1500s", len(prompts), strings.Join(prompts, "\n--\n"))
	}
	if len(e.gh.reviews) != 2 {
		t.Fatalf("reviews = %d, want the partial review and its follow-up", len(e.gh.reviews))
	}
	rv = e.gh.reviews[1]
	if len(rv.Comments) != 1 || rv.Comments[0].Path != "big3.go" {
		t.Errorf("the follow-up posted %+v, want only the finding in big3.go", rv.Comments)
	}
	if !strings.Contains(rv.Body, "an earlier review left out") || strings.Contains(rv.Body, "Partial review.") {
		t.Errorf("the follow-up's body = %s", rv.Body)
	}
	pr, _ = e.st.GetPR("acme/web", 7)
	if pr.Status != "reviewed" || pr.ReviewedSHA != pr.HeadSHA || pr.Attempts != 0 {
		t.Errorf("PR after the follow-up = %+v, want reviewed", pr)
	}
	if rec := lastReview(t, e.st); rec.Status != "posted" || rec.Error != "" || len(rec.Unreviewed) != 0 {
		t.Errorf("the follow-up is recorded as %+v", rec)
	}
}

// A review that would be approved, because what finished was clean, is not
// approved when files were left out.
func TestPartialReviewNeverApproves(t *testing.T) {
	whole := threeFileEnv(t)
	whole.b.pollOnce(whole.ctx)
	drain(whole.ctx, whole.b)
	if len(whole.gh.reviews) != 1 || whole.gh.reviews[0].Event != "APPROVE" {
		t.Fatalf("a clean review of the whole pull request = %+v, want an approval", whole.gh.reviews)
	}

	e := threeFileEnv(t)
	e.lm.failOffer = 2 // part 2's first request
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 || e.gh.reviews[0].Event != "COMMENT" {
		t.Fatalf("reviews = %+v, want one partial review as a comment", e.gh.reviews)
	}
	if !strings.Contains(e.gh.reviews[0].Body, "No issues found in the files that were reviewed") {
		t.Errorf("the body = %s", e.gh.reviews[0].Body)
	}
}

// The job running out of time in part 2 posts part 1's findings. The review
// isn't retried from the start.
func TestPartialReviewAfterTheDeadline(t *testing.T) {
	old := postReserve
	postReserve = 2 * time.Second
	t.Cleanup(func() { postReserve = old })

	e := threeFileEnv(t)
	e.lm.reviews = []string{reviewOf(part1Finding), reviewOf()}
	e.lm.hangAfter = 2 // part 1's two passes answer; part 2 never does
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	e.b.pollOnce(ctx)
	drain(ctx, e.b)

	if len(e.gh.reviews) != 1 || len(e.gh.reviews[0].Comments) != 1 || !strings.Contains(e.gh.reviews[0].Body, "the time limit was reached") ||
		!strings.Contains(e.gh.reviews[0].Body, "big3.go") {
		pr, _ := e.st.GetPR("acme/web", 7)
		t.Fatalf("reviews = %+v, want a partial review with part 1's finding; PR = %+v", e.gh.reviews, pr)
	}
	if pending, attempts := prOf(t, e); !pending || attempts != 0 {
		t.Errorf("pending = %v, attempts = %d, want the follow-up pending and no failure counted", pending, attempts)
	}
}

// With nothing finished there is nothing to post: the review fails and is
// retried as before, and a failed review is never recorded as a partial one.
func TestNoPartialReviewWhenNothingFinished(t *testing.T) {
	e := threeFileEnv(t)
	e.lm.failOffer = 1 // part 1's first request fails
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	if len(e.gh.reviews) != 0 {
		t.Fatalf("posted %+v", e.gh.reviews)
	}
	pr, _ := e.st.GetPR("acme/web", 7)
	if pr.Status != "pending" || pr.Attempts != 1 || pr.LastError == "" {
		t.Errorf("PR = %+v, want a failed attempt to retry", pr)
	}
	if rec := lastReview(t, e.st); rec.Status != "error" || len(rec.Unreviewed) != 0 {
		t.Errorf("the review is recorded as %+v", rec)
	}
}

// A push that stops the review leaves it as it was: nothing is posted, and the
// stop is not a partial review, though part 1's first pass had finished. (The
// push comes in part 1's second pass: from part 2 on, the review is half done
// and is let finish.)
func TestNoPartialReviewWhenSuperseded(t *testing.T) {
	e := threeFileEnv(t)
	e.lm.reviews = []string{reviewOf(part1Finding), reviewOf()}
	pushDuringNthModelCall(e, 2, "bbb222", "2026-01-01T00:10:00Z")
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	if len(e.gh.reviews) != 0 {
		t.Fatalf("posted %+v", e.gh.reviews)
	}
	pr, _ := e.st.GetPR("acme/web", 7)
	if pr.HeadSHA != "bbb222" || pr.Status != "pending" || pr.Attempts != 0 {
		t.Errorf("PR = %+v, want the new head pending", pr)
	}
	if rec := lastReview(t, e.st); rec.Status != "skipped" || len(rec.Unreviewed) != 0 || strings.Contains(rec.Error, "Partial") {
		t.Errorf("the stopped review is recorded as %+v", rec)
	}
}

// After a partial review, a push is reviewed for what changed since, and
// for the files the partial review left out.
func TestFollowUpAfterAPushCoversTheLeftOutFiles(t *testing.T) {
	e := threeFileEnv(t)
	e.lm.failOffer = 2 // part 2's first request
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if len(e.gh.reviews) != 1 {
		t.Fatalf("reviews = %+v, want the partial review", e.gh.reviews)
	}

	before := len(e.lm.prompts["code_review"])
	const changed = "@@ -2,1 +2,2 @@\n line 2\n+changed"
	e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.gh.mu.Lock()
	e.gh.compareFiles = []any{map[string]any{"filename": "big1.go", "status": "modified", "patch": changed}}
	e.gh.mu.Unlock()
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	prompts := strings.Join(e.lm.prompts["code_review"][before:], "\n--\n")
	for _, want := range []string{"- big1.go: lines", "- big3.go: the whole file"} {
		if !strings.Contains(prompts, want) {
			t.Errorf("the review after the push lacks %q:\n%.1500s", want, prompts)
		}
	}
	if pr, _ := e.st.GetPR("acme/web", 7); pr.Status != "reviewed" || pr.ReviewedSHA != "ccc333" {
		t.Errorf("PR = %+v, want ccc333 reviewed", pr)
	}
}

// A usage limit that stops part 2 posts part 1's findings as a partial review,
// and the follow-up waits for the account's pause to end, not the usual few
// minutes: a request before then would be refused anyway.
func TestPartialReviewStoppedByAUsageLimitWaitsForThePause(t *testing.T) {
	e := threeFileEnv(t)
	e.lm.reviews = []string{reviewOf(part1Finding), reviewOf()} // part 1, two passes
	e.lm.quotaOffer, e.lm.retryAfter = 3, "3600"                // part 2's first request hits the limit
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	if len(e.gh.reviews) != 1 {
		t.Fatalf("reviews = %+v, want one partial review", e.gh.reviews)
	}
	if body := e.gh.reviews[0].Body; !strings.Contains(body, "usage limit") {
		t.Errorf("the review body doesn't give the usage limit as the reason: %s", body)
	}
	pr, _ := e.st.GetPR("acme/web", 7)
	if pr.Status != "pending" || pr.Attempts != 0 {
		t.Errorf("PR = %+v, want pending with no failed attempt", pr)
	}
	if min := time.Now().Add(50 * time.Minute).Unix(); pr.NotBefore < min {
		t.Errorf("the follow-up is due in %ds, want it after the hour's pause", pr.NotBefore-time.Now().Unix())
	}
}

// A partial review asked for by hand keeps its follow-up with automatic
// reviews off, and the follow-up covers only what it left out.
func TestManualPartialReviewKeepsItsFollowUp(t *testing.T) {
	e := threeFileEnv(t)
	e.cfg.Review.Enabled = false
	if err := settings.Save(e.st, e.cfg); err != nil {
		t.Fatal(err)
	}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	e.lm.reviews = []string{reviewOf(part1Finding), reviewOf()}
	e.lm.failOffer = 3
	if err := e.b.ReviewNow("acme/web", 7, 500); err != nil {
		t.Fatal(err)
	}
	drain(e.ctx, e.b)
	pr, _ := e.st.GetPR("acme/web", 7)
	if len(e.gh.reviews) != 1 || pr.Status != "pending" || !pr.ForceRetry {
		t.Fatalf("reviews = %d, PR = %+v; want a partial review and its follow-up still asked for", len(e.gh.reviews), pr)
	}
	if body := e.gh.reviews[0].Body; strings.Contains(body, "only if someone asks") {
		t.Errorf("a review asked for by hand says its follow-up needs another request: %s", body)
	}

	before := len(e.lm.prompts["code_review"])
	e.lm.reviews = []string{reviewOf(), reviewOf()}
	pr.NotBefore = time.Now().Add(-time.Second).Unix()
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	e.b.enqueueDue(e.cfg)
	drain(e.ctx, e.b)
	prompts := e.lm.prompts["code_review"][before:]
	if len(e.gh.reviews) != 2 || len(prompts) == 0 || strings.Contains(prompts[0], "### File: big1.go") {
		t.Fatalf("reviews = %d, follow-up prompts %d; want a follow-up of only what was left out", len(e.gh.reviews), len(prompts))
	}
}

// The last automatic review, when partial, doesn't promise a follow-up that
// the round limit won't let run.
func TestFollowUpLine(t *testing.T) {
	if l := followUpLine(false, 3, 3); !strings.Contains(l, "only if someone asks") || !strings.Contains(l, "is raised") {
		t.Errorf("at the round limit: %q", l)
	}
	if l := followUpLine(true, 5, 3); strings.Contains(l, "only if someone asks") {
		t.Errorf("asked for by hand: %q", l)
	}
	if l := followUpLine(false, 1, 3); !strings.Contains(l, "follow-up review") {
		t.Errorf("under the limit: %q", l)
	}
}
