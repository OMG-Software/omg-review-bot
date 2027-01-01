package bot

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/settings"
)

// These tests cover the order of a review's passes: a pass that follows only
// lesser findings waits until everything likelier to find a serious problem is
// done, and is still made. And they cover how a pass that has used all its tool
// calls is asked for its answer.

const (
	nameNit    = `{"path":"big1.go","line":5,"severity":"P4","title":"Name could be clearer","body":"x"}`
	commentNit = `{"path":"big1.go","line":90,"severity":"P4","title":"Comment repeats the code","body":"x"}`
	lateP2     = `{"path":"big1.go","line":200,"severity":"P2","title":"Retry loses the queued item","body":"x"}`
	midP3      = `{"path":"big1.go","line":300,"severity":"P3","title":"Limit is off by one","body":"x"}`
)

// order names each code review request the model got.
func order(e *reviewEnv) []string {
	var out []string
	for _, p := range e.lm.prompts["code_review"] {
		part, pass := 0, 1
		for i := 1; i <= 9; i++ {
			if strings.Contains(p, fmt.Sprintf("This is part %d of ", i)) {
				part = i
			}
			if strings.Contains(p, fmt.Sprintf("This is pass %d over", i)) {
				pass = i
			}
		}
		switch {
		case strings.Contains(p, blastMarker):
			out = append(out, "past the diff")
		case strings.Contains(p, "how the parts fit together"):
			out = append(out, "across")
		default:
			out = append(out, fmt.Sprintf("%d.%d", part, pass))
		}
	}
	return out
}

func wantOrder(t *testing.T, e *reviewEnv, want string) {
	t.Helper()
	if got := strings.Join(order(e), ", "); got != want {
		t.Fatalf("passes = %s\nwant     %s", got, want)
	}
}

// A pass whose only news is a P4 doesn't put off the other parts, nor the
// passes across the parts and past the diff. Its repeat still comes, and a
// serious problem that only the repeat finds is posted.
func TestRepeatsAfterLesserFindingsComeLast(t *testing.T) {
	e := threeFileEnvP4(t)
	e.lm.reviews = []string{
		reviewOf(nameNit), reviewOf(), // part 1, part 2
		reviewOf(commentNit), reviewOf(), // their second looks
		reviewOf(), reviewOf(), // across the parts, past the diff
		reviewOf(lateP2), // part 1's third pass
		reviewOf(),       // its fourth, for the P2
	}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	wantOrder(t, e, "1.1, 2.1, 1.2, 2.2, across, past the diff, 1.3, 1.4")
	if len(e.gh.reviews) != 1 || e.gh.reviews[0].Event != "REQUEST_CHANGES" || !hasComment(e, "Retry loses the queued item") {
		t.Errorf("reviews = %+v, want the late P2 posted with changes requested", e.gh.reviews)
	}
}

// A P3 or worse still sends its part through another pass at once.
func TestRepeatsAfterSeriousFindingsStayWhereTheyWere(t *testing.T) {
	e := threeFileEnvP4(t)
	e.lm.reviews = []string{reviewOf(midP3, commentNit), reviewOf(lateP2)}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	wantOrder(t, e, "1.1, 1.2, 1.3, 2.1, 2.2, across, past the diff")
}

// So does one that a second look finds.
func TestRepeatsAfterASecondLookFindsSomethingSerious(t *testing.T) {
	e := threeFileEnvP4(t)
	e.lm.reviews = []string{reviewOf(nameNit), reviewOf(), reviewOf(midP3, commentNit), reviewOf(lateP2)}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	wantOrder(t, e, "1.1, 2.1, 1.2, 1.3, 1.4, 2.2, across, past the diff")
}

// A part has at most maxFindPasses, however they are spread.
func TestRepeatsLeftForLastKeepTheLimit(t *testing.T) {
	e := threeFileEnvP4(t)
	nit := func(line int) string {
		return reviewOf(fmt.Sprintf(`{"path":"big1.go","line":%d,"severity":"P4","title":"Nit number %d here","body":"x"}`, line, line))
	}
	e.lm.reviews = []string{nit(10), reviewOf(), nit(60), reviewOf(), reviewOf(), reviewOf(), nit(110), nit(160), nit(210), nit(260)}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	wantOrder(t, e, "1.1, 2.1, 1.2, 2.2, across, past the diff, 1.3, 1.4, 1.5")
}

// When a later part fails, the parts before it still get their second look and
// the pass left for last, and the partial review has what it found.
func TestRepeatsLeftForLastRunAfterAPartFails(t *testing.T) {
	e := threeFileEnvP4(t)
	e.lm.reviews = []string{reviewOf(nameNit), reviewOf(commentNit), reviewOf(lateP2), reviewOf()}
	e.lm.failOffer = 2 // part 2's first request
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	wantOrder(t, e, "1.1, 1.2, 1.3, 1.4")
	if len(e.gh.reviews) != 1 || !strings.Contains(e.gh.reviews[0].Body, "Partial review") || !hasComment(e, "Retry loses the queued item") {
		t.Errorf("reviews = %+v, want a partial review with the late P2", e.gh.reviews)
	}
}

// Running out of time in a pass left for last costs the review nothing: every
// part was reviewed, so it isn't a partial one.
func TestOutOfTimeInARepeatLeftForLast(t *testing.T) {
	old := postReserve
	postReserve = 2 * time.Second
	t.Cleanup(func() { postReserve = old })
	e := threeFileEnvP4(t)
	e.lm.reviews = []string{reviewOf(nameNit), reviewOf(part2Finding), reviewOf(), reviewOf(commentNit)}
	e.lm.hangAfter = 6
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	e.b.pollOnce(ctx)
	drain(ctx, e.b)
	if len(e.gh.reviews) != 1 || strings.Contains(e.gh.reviews[0].Body, "Partial review") || !hasComment(e, "Second half drops the error") {
		t.Fatalf("reviews = %+v, want one whole review with part 2's finding", e.gh.reviews)
	}
}

func threeFileEnvP4(t *testing.T) *reviewEnv {
	t.Helper()
	e := newReviewEnv(t, reviewOf(), func(cfg *settings.Settings) {
		cfg.LLM.ContextTokens, cfg.LLM.MaxOutputTokens = 400_000, 4096
		cfg.Review.CommentLevel, cfg.Review.ApprovalLevel, cfg.Review.RequestChangesLevel = "P5", "P4", "P3"
	})
	e.gh.extraFiles = []any{addedFile("big1.go", 400), addedFile("big2.go", 400), addedFile("big3.go", 400)}
	return e
}

func hasComment(e *reviewEnv, title string) bool {
	for _, c := range e.gh.reviews[0].Comments {
		if strings.Contains(c.Body, title) {
			return true
		}
	}
	return false
}

func readCalls(n int) (calls []map[string]any) {
	for i := range n {
		calls = append(calls, map[string]any{"id": fmt.Sprintf("c%d", i), "type": "function",
			"function": map[string]any{"name": "read_file", "arguments": `{"path":"main.go"}`}})
	}
	return calls
}

// A pass that used all its tool calls is asked for its answer in the same
// conversation, with the reasoning that led there, not in a new one.
func TestFinalAnswerKeepsTheReasoning(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	e.lm.toolCalls, e.lm.reasoning = readCalls(maxToolSteps), "The divisor is a constant."
	e.lm.reviews = []string{reviewOf(divFinding), reviewOf()}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	lasts := e.lm.lasts["code_review"]
	if len(lasts) != 2 || !strings.Contains(lasts[0], "used all the tool calls") {
		t.Fatalf("answers were asked for with %q, want the first pass's in its own conversation, and a second pass", lasts)
	}
	if got := e.lm.reasoned[maxToolSteps]; got != maxToolSteps {
		t.Errorf("the request for the answer brought back the reasoning of %d turns, want %d", got, maxToolSteps)
	}
	if len(e.gh.reviews) != 1 || !hasComment(e, "Division by zero panics") {
		t.Errorf("reviews = %+v, want the finding", e.gh.reviews)
	}
}

// If that gives no answer (the model goes on calling tools, or the server
// refuses the request), it's asked for in plain messages, with the schema.
func TestFinalAnswerFallsBackToPlainMessages(t *testing.T) {
	for name, set := range map[string]func(*fakeLLM){
		"more tool calls":             func(l *fakeLLM) { l.toolCalls = readCalls(maxToolSteps + 1) },
		"the server refuses tools":    func(l *fakeLLM) { l.toolCalls, l.refuseFrom = readCalls(maxToolSteps), maxToolSteps+1 },
		"the server refuses with 400": func(l *fakeLLM) { l.toolCalls, l.refuseLast = readCalls(maxToolSteps), 400 },
		"the server refuses with 500": func(l *fakeLLM) { l.toolCalls, l.refuseLast = readCalls(maxToolSteps), 500 },
	} {
		t.Run(name, func(t *testing.T) {
			e := newReviewEnv(t, reviewOf(), noApproval)
			set(e.lm)
			e.lm.reviews = []string{reviewOf(divFinding), reviewOf()}
			e.b.pollOnce(e.ctx)
			drain(e.ctx, e.b)
			lasts := e.lm.lasts["code_review"]
			if len(lasts) == 0 || !strings.Contains(lasts[0], "Now reply with ONLY the JSON object") || !strings.Contains(lasts[0], "Result of read_file") {
				t.Fatalf("the answer was asked for with %q, want the whole investigation in plain messages", lasts)
			}
			if len(e.gh.reviews) != 1 || !hasComment(e, "Division by zero panics") {
				t.Errorf("reviews = %+v, want the finding", e.gh.reviews)
			}
		})
	}
}

// With failover, a model that refuses that request is asked in plain messages
// too: it hasn't failed, so the next model doesn't take over.
func TestRefusedFinalAnswerDoesNotSwitchModels(t *testing.T) {
	for _, status := range []int{400, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			first := &fakeLLM{review: reviewOf(), reviews: []string{reviewOf(divFinding), reviewOf()}, toolCalls: readCalls(maxToolSteps), refuseLast: status}
			srv := httptest.NewServer(first.handler(t))
			t.Cleanup(srv.Close)
			e := newReviewEnv(t, reviewOf(), func(cfg *settings.Settings) {
				noApproval(cfg)
				cfg.Models = settings.Models{Strategy: settings.StrategyFailover, Configs: []settings.LLM{modelAt("first", srv.URL), cfg.LLM}}
			})
			e.b.pollOnce(e.ctx)
			drain(e.ctx, e.b)
			if len(e.gh.reviews) != 1 || !hasComment(e, "Division by zero panics") {
				t.Fatalf("reviews = %+v, want the first model's finding", e.gh.reviews)
			}
			if r := lastReview(t, e.st); r.Model != "first" || e.lm.count() != 0 {
				t.Errorf("reviewed by %q, with %d requests to the second model; want the first alone", r.Model, e.lm.count())
			}
		})
	}
}

// With several models side by side, one that fails doesn't go on to the looks
// it left for last: its findings are dropped if another model finishes.
func TestFailedModelAmongSeveralStopsAtOnce(t *testing.T) {
	failing := &fakeLLM{review: reviewOf(), reviews: []string{reviewOf(nameNit)}, failOffer: 2}
	srv := httptest.NewServer(failing.handler(t))
	t.Cleanup(srv.Close)
	e := newReviewEnv(t, reviewOf(), func(cfg *settings.Settings) {
		cfg.LLM.ContextTokens, cfg.LLM.MaxOutputTokens = 400_000, 4096
		cfg.Review.CommentLevel, cfg.Review.ApprovalLevel, cfg.Review.RequestChangesLevel = "P5", "P4", "P3"
		bad := cfg.LLM
		bad.Model, bad.BaseURL = "failing", modelAt("failing", srv.URL).BaseURL
		cfg.Models = settings.Models{Strategy: settings.StrategyCollate, Configs: []settings.LLM{bad, cfg.LLM}}
	})
	e.gh.extraFiles = []any{addedFile("big1.go", 400), addedFile("big2.go", 400), addedFile("big3.go", 400)}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	wantOrder(t, &reviewEnv{lm: failing}, "1.1")
	if len(e.gh.reviews) != 1 {
		t.Errorf("reviews = %+v, want the other model's", e.gh.reviews)
	}
}
