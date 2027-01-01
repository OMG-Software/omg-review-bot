package bot

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/diff"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// These tests cover the second look a large part is due: every part has its
// first before any has its second, and one there is no time for is made by the
// follow-up review, not dropped. They also cover the time a review has, and how
// many files it says it reviewed.

// cutShort runs the PR's review with the model answering only its first n
// requests, and the time up soon after.
func cutShort(t *testing.T, e *reviewEnv, n int) {
	t.Helper()
	old := postReserve
	postReserve = 2 * time.Second
	defer func() { postReserve = old }()
	e.lm.hangAfter = n
	ctx, cancel := context.WithTimeout(e.ctx, 4*time.Second)
	defer cancel()
	e.b.pollOnce(ctx)
	drain(ctx, e.b)
	e.lm.hangAfter = 0
}

// followUp runs the PR's follow-up review now, and returns what it asked.
func followUp(t *testing.T, e *reviewEnv) []string {
	t.Helper()
	before := len(e.lm.prompts["code_review"])
	pr, err := e.st.GetPR("acme/web", 7)
	if err != nil || pr == nil || pr.Status != "pending" {
		t.Fatalf("PR = %+v (%v), want its follow-up pending", pr, err)
	}
	pr.NotBefore = time.Now().Add(-time.Second).Unix()
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	e.b.enqueueDue(e.cfg)
	drain(e.ctx, e.b)
	return e.lm.prompts["code_review"][before:]
}

// Time runs out in the second looks. Every file was reviewed, but the review
// doesn't approve; the follow-up makes only the looks that are left, as second
// looks, and then the pull request is approved.
func TestSecondLooksWithNoTimeLeftAreMadeByTheFollowUp(t *testing.T) {
	e := threeFileEnv(t)
	cutShort(t, e, 3) // both parts, and part 1's second look
	if len(e.gh.reviews) != 1 || e.gh.reviews[0].Event != "COMMENT" {
		t.Fatalf("reviews = %+v, want one that doesn't approve", e.gh.reviews)
	}
	body := e.gh.reviews[0].Body
	for _, want := range []string{"Partial review", "the time limit was reached", "1 file(s) were looked at but are still due a second look", "4 files reviewed"} {
		if !strings.Contains(body, want) {
			t.Errorf("the body lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "**not reviewed**") {
		t.Errorf("the body says files were not reviewed:\n%s", body)
	}
	if rec := lastReview(t, e.st); len(rec.Unreviewed) != 0 || !slices.Equal(rec.SecondLook, []string{"big3.go"}) {
		t.Errorf("unreviewed %v, second look %v; want only big3.go's second look left", rec.Unreviewed, rec.SecondLook)
	}

	e.lm.reviews = []string{reviewOf(part2Finding), reviewOf()}
	asked := followUp(t, e)
	if len(asked) != 2 || !strings.Contains(asked[0], "This is pass 2 over") || !strings.Contains(asked[0], "stopped before it looked at them again") ||
		!strings.Contains(asked[0], "ask of each:") || strings.Contains(asked[0], "### File: big1.go") || !strings.Contains(asked[1], "This is pass 3 over") {
		t.Fatalf("the follow-up asked %d times, want big3.go's second look, and a third for what it found:\n%.1500s", len(asked), strings.Join(asked, "\n--\n"))
	}
	if len(e.gh.reviews) != 2 || !hasComment(&reviewEnv{gh: &fakeGitHub{reviews: e.gh.reviews[1:]}}, "Second half drops the error") {
		t.Fatalf("reviews = %+v, want what the second look found", e.gh.reviews)
	}
	if body := e.gh.reviews[1].Body; !strings.Contains(body, "1 files reviewed") {
		t.Errorf("the follow-up covered one file, but says:\n%s", body)
	}
	if pr, _ := e.st.GetPR("acme/web", 7); pr.Status != "reviewed" {
		t.Errorf("PR = %+v, want reviewed", pr)
	}
}

// A large part the review did not reach gets both its looks in the follow-up,
// before the second look that another part is still due.
func TestFollowUpGivesALargePartBothLooks(t *testing.T) {
	e := threeFileEnv(t)
	cutShort(t, e, 1) // part 1's first pass
	rec := lastReview(t, e.st)
	if !slices.Equal(rec.Unreviewed, []string{"big3.go"}) || !slices.Equal(rec.SecondLook, []string{"main.go", "big1.go", "big2.go"}) {
		t.Fatalf("unreviewed %v, second look %v", rec.Unreviewed, rec.SecondLook)
	}
	if body := e.gh.reviews[0].Body; !strings.Contains(body, "1 file(s) were **not reviewed** and 3 file(s) were looked at") || !strings.Contains(body, "3 files reviewed") {
		t.Errorf("the body = %s", body)
	}
	before := len(e.lm.prompts["code_review"])
	followUp(t, e)
	got := order(e)[before:]
	if want := "2.1, 1.2, 2.2"; strings.Join(got, ", ") != want {
		t.Errorf("the follow-up's passes = %v, want %s", got, want)
	}
	if n := len(e.gh.reviews); n != 2 || e.gh.reviews[1].Event != "APPROVE" {
		t.Errorf("reviews = %+v, want the follow-up to approve", e.gh.reviews)
	}
}

// After a push, a part still due a second look starts over, as its code may
// have changed, and gets both looks.
func TestSecondLookLeftBeforeAPushStartsOver(t *testing.T) {
	e := threeFileEnv(t)
	cutShort(t, e, 3)
	before := len(e.lm.prompts["code_review"])
	e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if got := strings.Join(order(e)[before:], ", "); got != "1.1, 2.1, 2.2" {
		t.Errorf("passes after the push = %s, want one over part 1, which the push changed, and both of part 2's", got)
	}
}

// A re-review whose second pass is cut off leaves only the files that changed
// for its follow-up, not the ones that share a part with them: those were
// reviewed before.
func TestSecondLookLeftByAReReviewCoversOnlyWhatChanged(t *testing.T) {
	e := threeFileEnv(t)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b) // the whole review
	e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.gh.mu.Lock()
	e.gh.compareFiles = []any{map[string]any{"filename": "big1.go", "status": "modified", "patch": "@@ -2,1 +2,2 @@\n line 2\n+changed"}}
	e.gh.mu.Unlock()
	e.lm.reviews = []string{reviewOf(`{"path":"big1.go","line":3,"severity":"P2","title":"The change drops the error","body":"x"}`)}
	e.lm.quotaOffer, e.lm.retryAfter = e.lm.toolOffers+2, "3600" // the pass after that finding
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	rec := lastReview(t, e.st)
	if rec.HeadSHA != "ccc333" || rec.Status != "posted" || len(rec.Unreviewed) != 0 || !slices.Equal(rec.SecondLook, []string{"big1.go"}) {
		t.Fatalf("review = %+v, want big1.go alone due a second look", rec)
	}
	if body := e.gh.reviews[len(e.gh.reviews)-1].Body; !strings.Contains(body, "1 files reviewed") {
		t.Errorf("the re-review covered one file, but says:\n%s", body)
	}
}

// What a re-review leaves, and counts, is what it set out to review: not the
// other files of the same parts.
func TestLeaveKeepsToTheScope(t *testing.T) {
	p := plan{batches: []batch{{paths: []string{"a", "b"}}, {paths: []string{"b", "c"}}}}
	scope := &reviewScope{files: map[string]*changedLines{"a": {whole: true}, "c": {whole: true}}}
	var ps reviewPass
	ps.leave(p, scope, false, 0)
	ps.leave(p, scope, true, 1)
	if !slices.Equal(ps.secondLook, []string{"a"}) || !slices.Equal(ps.unreviewed, []string{"c"}) {
		t.Errorf("second look %v, unreviewed %v; want a, and c", ps.secondLook, ps.unreviewed)
	}
	if got := reviewedFiles(p, scope, ps.unreviewed); got != 1 {
		t.Errorf("%d files reviewed, want a alone", got)
	}
	ps = reviewPass{}
	ps.leave(p, nil, true, 0, 1)
	if !slices.Equal(ps.unreviewed, []string{"a", "b", "c"}) {
		t.Errorf("unreviewed = %v, want every file of a whole review", ps.unreviewed)
	}
}

// Large parts are due two looks and small ones one. A review that made them all
// once is at least half done, so a push lets it finish.
func TestDueLooks(t *testing.T) {
	big := strings.Repeat("x", secondLookChars)
	p := plan{batches: []batch{{paths: []string{"a"}, text: big}, {paths: []string{"b"}, text: big}, {paths: []string{"c"}, text: "x"}}}
	if got := dueLooks(p, nil); got != 5 {
		t.Errorf("whole review: %d looks, want 5", got)
	}
	// A follow-up: a is due its second look, b both, and c is done.
	scope := &reviewScope{resumes: true, files: map[string]*changedLines{}}
	scope.carry(plan{files: map[string]*diff.File{"a": nil, "b": nil, "c": nil}}, []string{"b"}, []string{"a"}, nil)
	if got := dueLooks(p, scope); got != 3 {
		t.Errorf("follow-up: %d looks, want 3", got)
	}
	// One of c, a small part, whose pass after a serious finding was cut off.
	scope = &reviewScope{resumes: true, files: map[string]*changedLines{}}
	scope.carry(plan{files: map[string]*diff.File{"c": nil}}, nil, []string{"c"}, nil)
	if got := dueLooks(p, scope); got != 1 {
		t.Errorf("follow-up of a small part: %d looks, want 1", got)
	}
	// A re-review looks at a changed part once.
	scope = &reviewScope{files: map[string]*changedLines{"a": {whole: true}}}
	if got := dueLooks(p, scope); got != 1 {
		t.Errorf("re-review: %d looks, want 1", got)
	}
}

// A follow-up that can't make the look either is a failed attempt, so it isn't
// tried without end, and the pull request isn't approved meanwhile.
func TestFollowUpThatMakesNoProgressIsAFailedAttempt(t *testing.T) {
	e := threeFileEnv(t)
	cutShort(t, e, 3)
	e.lm.failOffer = e.lm.toolOffers + 1
	followUp(t, e)
	if _, attempts := prOf(t, e); attempts != 1 || len(e.gh.reviews) != 1 {
		t.Errorf("attempts = %d, reviews = %d; want one failed attempt and nothing posted", attempts, len(e.gh.reviews))
	}
	if asked := followUp(t, e); len(asked) != 1 || e.gh.reviews[len(e.gh.reviews)-1].Event != "APPROVE" {
		t.Errorf("the retry asked %d times, reviews = %+v; want the one look left, then an approval", len(asked), e.gh.reviews)
	}
}

// A usage limit puts off the second looks too.
func TestSecondLooksStoppedByAUsageLimit(t *testing.T) {
	e := threeFileEnv(t)
	e.lm.quotaOffer, e.lm.retryAfter = 3, "3600" // part 1's second look
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	rec := lastReview(t, e.st)
	if len(rec.Unreviewed) != 0 || len(rec.SecondLook) != 4 || !strings.Contains(rec.Error, "usage limit") {
		t.Errorf("unreviewed %v, second look %v, error %q; want both parts' second looks left", rec.Unreviewed, rec.SecondLook, rec.Error)
	}
	if pr, _ := e.st.GetPR("acme/web", 7); pr.NotBefore < time.Now().Add(50*time.Minute).Unix() {
		t.Errorf("the follow-up is due in %ds, want it after the pause", pr.NotBefore-time.Now().Unix())
	}
}

// With several models, a file needs a second look only if none is done with it.
func TestCommonSecondLook(t *testing.T) {
	a := reviewPass{secondLook: []string{"a", "b", "a"}, unreviewed: []string{"c", "d"}}
	b := reviewPass{secondLook: []string{"a", "c"}, unreviewed: []string{"d"}}
	if got := commonSecondLook([]reviewPass{a, b}); !slices.Equal(got, []string{"a", "c"}) {
		t.Errorf("second look = %v, want a and c", got)
	}
	if got := commonUnreviewed([]reviewPass{a, b}); !slices.Equal(got, []string{"d"}) {
		t.Errorf("unreviewed = %v, want d", got)
	}
	if got := commonSecondLook([]reviewPass{a, {}}); len(got) != 0 {
		t.Errorf("second look = %v, want none: one model is done", got)
	}
}

// A review's time goes by its parts, up to a limit, and counts from when its
// job started.
func TestReviewTimeGoesByParts(t *testing.T) {
	start := time.Now().Add(-10 * time.Minute)
	l := reviewLimit{start: start, each: 45 * time.Minute}
	job, cancel := context.WithDeadline(context.WithValue(context.Background(), reviewLimitKey{}, l), start.Add(l.forParts(maxTimedParts)))
	defer cancel()
	for parts, want := range map[int]time.Duration{0: 40, 1: 40, 2: 85, 5: 220, 9: 220} {
		ctx, stop := reviewTime(job, parts)
		dl, ok := ctx.Deadline()
		if got := dl.Sub(start).Round(time.Second); !ok || got != want*time.Minute {
			t.Errorf("%d parts: the work may take %s, want %dm", parts, got, want)
		}
		stop()
	}
	if job.Err() != nil {
		t.Error("ending the work ended the job, which still has to post")
	}
}

// runJob gives a review the time for its parts, and a reply check one job's.
func TestReviewOfSeveralPartsOutlastsOneJobsTime(t *testing.T) {
	oldReserve, oldLimit := postReserve, jobLimit
	postReserve, jobLimit = 500*time.Millisecond, 2*time.Second
	t.Cleanup(func() { postReserve, jobLimit = oldReserve, oldLimit })
	e := threeFileEnv(t)
	e.lm.hangAfter = 3
	began := time.Now()
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	// Two parts: 4 seconds, less the reserve. With one job's time it would end
	// after 1.5.
	if took := time.Since(began); took < 3*time.Second || took > 8*time.Second {
		t.Errorf("the review took %s, want about 3.5s", took)
	}
	if rec := lastReview(t, e.st); rec.Status != "posted" || len(rec.SecondLook) == 0 {
		t.Errorf("review = %+v, want a partial one posted", rec)
	}
}

func TestReviewedFiles(t *testing.T) {
	p := plan{reviewed: 4, batches: []batch{{paths: []string{"a", "b"}}, {paths: []string{"b", "c"}}, {paths: []string{"d"}}}}
	if got := reviewedFiles(p, nil, nil); got != 4 {
		t.Errorf("whole review: %d files, want 4", got)
	}
	if got := reviewedFiles(p, nil, []string{"b", "c", "d"}); got != 1 {
		t.Errorf("partial review: %d files, want 1", got)
	}
	scope := &reviewScope{files: map[string]*changedLines{"d": {whole: true}}}
	if got := reviewedFiles(p, scope, nil); got != 1 {
		t.Errorf("re-review of one part: %d files, want 1", got)
	}
}

func TestPartialReviewTextSaysWhatIsLeft(t *testing.T) {
	p := &partialReview{reason: "the time limit was reached", cause: errors.New("x"), unreviewed: []string{"a"}}
	if got := p.leftText("not reviewed"); got != "1 file(s) were not reviewed" {
		t.Errorf("got %q", got)
	}
	if (&store.Review{SecondLook: []string{"a"}}).Unfinished() == false {
		t.Error("a review with a second look left is finished")
	}
}
