package bot

import (
	"strings"
	"testing"

	"github.com/OMG-Software/omg-review-bot/internal/settings"
)

// blastMarker is in the prompt of the pass over the code that relies on the
// change, and in no other.
const blastMarker = "you look at the code the pull request did NOT change"

// A full review of a large change ends with a pass over the code it didn't
// change. That pass is given a map of the change rather than its diff, and
// may report on any file of the repository: one outside the diff goes in the
// review's body, and one on a file the repository doesn't have is dropped.
func TestBlastPassReportsOnCodeOutsideTheDiff(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	e.gh.extraFiles = []any{addedFile("big.go", linesFor(secondLookChars+5_000))}
	e.gh.extraDocs = map[string]string{"pkg/caller.go": "package pkg\n\nfunc Caller() { Owner(1) }\n"}
	caller := `{"path":"pkg/caller.go","line":3,"severity":"P2","title":"Caller still passes the child's id","body":"It follows from the change to big.go."}`
	missing := `{"path":"pkg/nowhere.go","line":3,"severity":"P2","title":"Invented file","body":"x"}`
	e.lm.reviews = []string{reviewOf(), reviewOf(), reviewOf(caller, missing)}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	prompts := e.lm.prompts["code_review"]
	if len(prompts) != 3 {
		t.Fatalf("model asked %d times, want 3", len(prompts))
	}
	last := prompts[2]
	for _, want := range []string{blastMarker, "- big.go: 1-", "search_code covers every file", "any file of the repository"} {
		if !strings.Contains(last, want) {
			t.Errorf("the pass's prompt lacks %q:\n%.3000s", want, last)
		}
	}
	if strings.Contains(last, "+line 1 ") {
		t.Errorf("the pass's prompt carries the diff:\n%.2000s", last)
	}
	if len(e.gh.reviews) != 1 {
		t.Fatalf("reviews = %d, want 1", len(e.gh.reviews))
	}
	rv := e.gh.reviews[0]
	if len(rv.Comments) != 0 {
		t.Errorf("inline comments = %+v, want none: the finding is outside the diff", rv.Comments)
	}
	if !strings.Contains(rv.Body, "Caller still passes the child's id") || !strings.Contains(rv.Body, "`pkg/caller.go:3`") {
		t.Errorf("the finding outside the diff isn't in the review's body:\n%s", rv.Body)
	}
	if strings.Contains(rv.Body, "Invented file") {
		t.Errorf("a finding on a file the repository doesn't have was posted:\n%s", rv.Body)
	}
}

// A small change, a re-review and a review without tools don't get it.
func TestBlastPassOnlyOnLargeFullReviewsWithTools(t *testing.T) {
	small := newReviewEnv(t, reviewOf(), noApproval)
	small.b.pollOnce(small.ctx)
	drain(small.ctx, small.b)

	noTools := newReviewEnv(t, reviewOf(), func(cfg *settings.Settings) { noApproval(cfg); cfg.LLM.NoTools = true })
	noTools.gh.extraFiles = []any{addedFile("big.go", linesFor(secondLookChars+5_000))}
	noTools.b.pollOnce(noTools.ctx)
	drain(noTools.ctx, noTools.b)

	for name, e := range map[string]*reviewEnv{"small": small, "no tools": noTools} {
		for _, p := range e.lm.prompts["code_review"] {
			if strings.Contains(p, blastMarker) {
				t.Errorf("%s: the pass over the code relying on the change ran", name)
			}
		}
	}
	if blastLook(plan{batches: []batch{{text: strings.Repeat("x", secondLookChars)}}}, &reviewScope{}) {
		t.Error("a re-review gets the pass")
	}
	if !blastLook(plan{batches: []batch{{text: strings.Repeat("x", secondLookChars/2)}, {text: strings.Repeat("x", secondLookChars/2)}}}, nil) {
		t.Error("a large change split into parts doesn't get the pass")
	}
}
