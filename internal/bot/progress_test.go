package bot

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/llm"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

func newProgressBot(t *testing.T) *Bot {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return newTestBot(t, st, t.TempDir())
}

// newTestBot is New for a test. The queued comments are posted in the
// background, so as the test ends it waits for those under way: one that is
// still reading the database then would write to the test's directory while
// it's being removed.
func newTestBot(t *testing.T, st *store.Store, dir string) *Bot {
	t.Helper()
	b := New(st, dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() {
		b.mu.Lock()
		notices := slices.Collect(maps.Values(b.notices))
		b.mu.Unlock()
		timeout := time.After(10 * time.Second)
		for _, qn := range notices {
			select {
			case <-qn.done:
			case <-timeout:
				return
			}
		}
	})
	return b
}

func slotCtx(slot int) context.Context {
	return context.WithValue(context.Background(), workerSlot{}, slot)
}

// PRWork finds the worker on one pull request, or a job for it that is
// waiting, and nothing for another PR, another account's PR of the same
// name, or an idle bot.
func TestPRWork(t *testing.T) {
	b := newProgressBot(t)
	pr := &store.PR{Repo: "acme/web", Number: 7, AccountID: 3}
	want := Progress{Phase: "Reviewing", Parts: 3, Part: 2, Pass: 2, Found: 4, Doing: "thinking"}

	if _, working, queued := b.PRWork("acme/web", 7, 3); working || queued {
		t.Fatalf("an idle bot reports work: working=%v queued=%v", working, queued)
	}

	// Queued, whichever kind of job and however the repository's name is cased.
	key := job{kind: jobReplies, repo: "Acme/Web", number: 7}.key()
	b.mu.Lock()
	b.queued[key] = job{}
	b.mu.Unlock()
	if _, working, queued := b.PRWork("acme/web", 7, 3); working || !queued {
		t.Errorf("a queued job: working=%v queued=%v, want queued only", working, queued)
	}
	if _, _, queued := b.PRWork("acme/web", 8, 3); queued {
		t.Errorf("another PR's queued job was reported")
	}
	b.mu.Lock()
	delete(b.queued, key)
	b.mu.Unlock()

	// A job queued for an account is shown against that account's PR only: the
	// name may since have passed to another one. Once the worker takes it, it's
	// no longer queued for anyone.
	if got := b.push(job{kind: jobReplies, repo: "Acme/Web", number: 7, org: 3}); got != pushed {
		t.Fatalf("push = %v", got)
	}
	if _, _, queued := b.PRWork("acme/web", 7, 3); !queued {
		t.Errorf("a job queued for account 3 isn't shown against its PR")
	}
	if _, _, queued := b.PRWork("acme/web", 7, 4); queued {
		t.Errorf("a job queued for account 3 was shown against account 4's PR of that name")
	}
	b.dequeued(<-b.jobs)
	if _, _, queued := b.PRWork("acme/web", 7, 3); queued {
		t.Errorf("a job the worker has taken is still shown as queued")
	}
	if n := len(b.queuedFor); n != 0 {
		t.Errorf("%d owners kept for jobs no longer queued", n)
	}

	b.admit(context.Background(), 2, job{repo: "acme/web", number: 7, org: 3})
	b.setStep(slotCtx(2), pr, want, "Reviewing acme/web#7 (part 2/3, pass 2)")
	act, working, queued := b.PRWork("ACME/web", 7, 3)
	if !working || queued || act.Progress != want || act.What != "Reviewing acme/web#7 (part 2/3, pass 2)" {
		t.Errorf("a running review: working=%v queued=%v act=%+v", working, queued, act)
	}
	if _, working, _ := b.PRWork("acme/web", 8, 3); working {
		t.Errorf("another PR's work was reported")
	}
	if _, working, _ := b.PRWork("acme/web", 7, 4); working {
		t.Errorf("another account's PR of the same name was reported")
	}
}

// noteDoing changes what the model is at, not when the step began; it has
// nothing to say about a step that has no parts, and the next step starts
// with none of the last one's progress.
func TestNoteDoing(t *testing.T) {
	b := newProgressBot(t)
	pr := &store.PR{Repo: "acme/web", Number: 7}
	current := func() Activity { return b.Status().Slots[1] }

	b.admit(context.Background(), 1, job{repo: "acme/web", number: 7})
	b.setStep(slotCtx(1), pr, Progress{Phase: "Reviewing", Parts: 2, Part: 1, Pass: 1, Found: 2}, "Reviewing")
	before := current()
	time.Sleep(5 * time.Millisecond)
	b.noteDoing(slotCtx(1), "reading main.go")
	after := current()
	if after.Progress.Doing != "reading main.go" || after.Progress.Part != 1 || after.Progress.Found != 2 {
		t.Errorf("progress after noting = %+v", after.Progress)
	}
	if !after.Since.Equal(before.Since) || !after.Started.Equal(before.Started) {
		t.Errorf("noting what the model is at restarted a clock: %v → %v", before.Since, after.Since)
	}

	b.setStep(slotCtx(1), pr, Progress{Phase: "Reviewing with 2 models"}, "Reviewing with 2 models")
	b.noteDoing(slotCtx(1), "reading main.go")
	if d := current().Progress.Doing; d != "" {
		t.Errorf("a step without parts took a note: %q", d)
	}

	b.setStep(slotCtx(1), pr, Progress{Phase: "Reviewing", Parts: 2, Part: 2, Doing: "thinking"}, "Reviewing")
	b.setCurrent(slotCtx(1), pr, "Checking fixes in main.go")
	if p := current().Progress; p != (Progress{}) {
		t.Errorf("the next step began with the last one's progress: %+v", p)
	}

	b.noteDoing(context.Background(), "not a worker's") // must not panic or show anywhere
}

func TestToolDoing(t *testing.T) {
	for _, c := range []struct {
		name, args, want string
	}{
		{"read_file", `{"path":"internal/bot/review.go","start_line":10}`, "reading internal/bot/review.go"},
		{"read_file", `{}`, "reading a file"},
		{"read_file", `not json`, "reading a file"},
		{"search_code", `{"pattern":"func \\(b \\*Bot\\)"}`, `searching for func \(b \*Bot\)`},
		{"search_code", `{}`, "searching for a pattern"},
		{"list_files", `{"dir":"internal"}`, "listing internal"},
		{"list_files", `{}`, "listing the files"},
		{"run_it", `{}`, "using run_it"},
	} {
		if got := toolDoing(llm.ToolCall{Name: c.name, Arguments: c.args}); got != c.want {
			t.Errorf("%s %s: %q, want %q", c.name, c.args, got, c.want)
		}
	}
	long := toolDoing(llm.ToolCall{Name: "read_file", Arguments: `{"path":"` + strings.Repeat("a/", 200) + `"}`})
	if len(long) > 110 {
		t.Errorf("a long path was not cut: %d characters", len(long))
	}
}

// snapshot is what PRWork said as a request reached the fake model or GitHub.
type snapshot struct {
	kind    string
	tools   bool
	read    string
	act     Activity
	working bool
}

// watchReview records PRWork each time the fake model gets a request and
// each time the model's tools read a file, so a test can see what the PR's
// page would have shown while the review waited.
func watchReview(e *reviewEnv, repo string, number int) (snaps func() []snapshot) {
	var mu sync.Mutex
	var out []snapshot
	pr, _ := e.st.GetPR(repo, number)
	var account int64
	if pr != nil {
		account = pr.AccountID
	}
	record := func(s snapshot) {
		s.act, s.working, _ = e.b.PRWork(repo, number, account)
		mu.Lock()
		out = append(out, s)
		mu.Unlock()
	}
	e.lm.seen = func(kind string, tools bool) { record(snapshot{kind: kind, tools: tools}) }
	e.gh.onFileRead = func(name string) { record(snapshot{read: name}) }
	return func() []snapshot {
		mu.Lock()
		defer mu.Unlock()
		return append([]snapshot(nil), out...)
	}
}

// drainInSlot runs the queued jobs as worker 0 would, so the review has a
// slot to report its progress to.
func drainInSlot(ctx context.Context, b *Bot) {
	ctx = context.WithValue(ctx, workerSlot{}, 0)
	for {
		select {
		case j := <-b.jobs:
			if j, ok := b.begin(j); ok {
				b.runJob(ctx, j)
			}
		default:
			return
		}
	}
}

func modelRequests(snaps []snapshot) (out []snapshot) {
	for _, s := range snaps {
		if s.kind == "code_review" {
			out = append(out, s)
		}
	}
	return out
}

// A review reports where it is: the part and pass, the findings so far and
// what the model is at while it reads, and ends on posting.
func TestReviewShowsItsProgress(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	e.lm.toolCalls = []map[string]any{
		{"id": "c1", "type": "function", "function": map[string]any{"name": "read_file", "arguments": `{"path":"util.go"}`}},
	}
	e.lm.reviews = []string{reviewOf(divFinding), reviewOf()}
	e.b.pollOnce(e.ctx)
	snaps := watchReview(e, "acme/web", 7)
	drainInSlot(e.ctx, e.b)

	reqs := modelRequests(snaps())
	if len(reqs) != 3 {
		t.Fatalf("model asked %d times, want 3 (a tool call, the review, a second pass)", len(reqs))
	}
	first, last := reqs[0], reqs[2]
	if !first.working || first.act.Progress != (Progress{Phase: "Reviewing", Parts: 1, Part: 1, Pass: 1, Doing: "thinking"}) {
		t.Errorf("first request: working=%v progress=%+v", first.working, first.act.Progress)
	}
	if want := (Progress{Phase: "Reviewing", Parts: 1, Part: 1, Pass: 2, Found: 1, Doing: "thinking"}); last.act.Progress != want {
		t.Errorf("second pass: progress=%+v, want %+v", last.act.Progress, want)
	}
	if !strings.Contains(last.act.What, "part 1/1, pass 2") {
		t.Errorf("the dashboard's text lost its pass: %q", last.act.What)
	}

	var reading bool
	for _, s := range snaps() {
		if s.read == "util.go" && s.act.Progress.Phase == "Reviewing" && s.act.Progress.Doing == "reading util.go" {
			reading = true
		}
	}
	if !reading {
		t.Errorf("no snapshot showed the model reading util.go: %+v", snaps())
	}

	pr, _ := e.st.GetPR("acme/web", 7)
	act, working, _ := e.b.PRWork("acme/web", 7, pr.AccountID)
	if want := (Progress{Phase: "Posting the review", Parts: 1, Part: 2, Found: 1}); !working || act.Progress != want {
		t.Errorf("last step: working=%v progress=%+v, want %+v", working, act.Progress, want)
	}
}

// A reply check the poll queues is for the repository's account, like every
// other queued job, so it isn't shown against another account's PR that has
// since taken the name.
func TestPolledReplyCheckIsForTheRepositorysAccount(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b) // the first review

	// Activity on the PR: a new comment moves its updated_at.
	e.gh.mu.Lock()
	e.gh.updatedAt = "2026-01-01T00:30:00Z"
	e.gh.mu.Unlock()
	e.b.pollOnce(e.ctx)

	if _, _, queued := e.b.PRWork("acme/web", 7, 500); !queued {
		t.Fatalf("the poll queued no reply check for the PR's account (queue: %v)", e.b.queued)
	}
	if _, _, queued := e.b.PRWork("acme/web", 7, 501); queued {
		t.Errorf("a reply check queued for account 500 was shown against account 501's PR of that name")
	}
}

// When the model answers in prose and is asked again for the JSON, that is
// what the page says it is doing.
func TestReviewShowsWritingUp(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	e.lm.prose = 1
	e.b.pollOnce(e.ctx)
	snaps := watchReview(e, "acme/web", 7)
	drainInSlot(e.ctx, e.b)

	reqs := modelRequests(snaps())
	if len(reqs) != 2 || reqs[1].tools {
		t.Fatalf("requests = %+v, want a tool-offering one then the one asking for the JSON", reqs)
	}
	if d := reqs[1].act.Progress.Doing; d != "writing up the findings" {
		t.Errorf("while asked for the JSON the model was shown as %q", d)
	}
}

// A diff split into parts shows each part as the review reaches it, and the
// pass over how the parts fit together after all of them.
func TestReviewShowsPartsAndTheCrossPartPass(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), bigContext)
	e.gh.extraFiles = []any{addedFile("big1.go", 400), addedFile("big2.go", 400), addedFile("big3.go", 400)}
	e.b.pollOnce(e.ctx)
	snaps := watchReview(e, "acme/web", 7)
	drainInSlot(e.ctx, e.b)

	reqs := modelRequests(snaps())
	if len(reqs) < 3 {
		t.Fatalf("model asked %d times", len(reqs))
	}
	if p := reqs[0].act.Progress; p.Parts < 2 || p.Part != 1 {
		t.Errorf("first request: %+v, want part 1 of several", p)
	}
	var second, across bool
	for _, r := range reqs {
		p := r.act.Progress
		second = second || (p.Phase == "Reviewing" && p.Part == 2)
		across = across || (p.Phase == "Following the changes across the parts" && p.Part == p.Parts+1)
	}
	if !second || !across {
		t.Errorf("a request in part 2 seen: %v; one across the parts seen: %v", second, across)
	}
}
