package bot

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// A reply that agrees a finding is settled says what happened to its thread,
// and that comes from GitHub's answer, not from the model. On the live bot,
// replies ending "resolving this comment" left their threads open, because
// the App's installation wasn't allowed to resolve them, and the PR kept its
// change request with nothing in the thread to say why.
func TestThreadReplySaysWhatHappenedToTheThread(t *testing.T) {
	const settled = `{"reply":"Thanks, that invariant answers the concern.","resolved":true}`
	cases := []struct {
		name        string
		model       string // the model's thread_reply
		deny        bool   // GitHub refuses to resolve threads
		wantNote    string // the reply's closing line; "" = none
		wantResolve bool
	}{
		{"resolved", settled, false, resolveNote(resolveDone), true},
		{"refused", settled, true, resolveNote(resolveDenied), false},
		{"not settled", "", false, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newReviewEnv(t, reviewOf(divFinding), noApproval)
			e.b.pollOnce(e.ctx)
			drain(e.ctx, e.b)
			if len(e.gh.reviews) != 1 || len(e.gh.reviews[0].Comments) != 1 {
				t.Fatalf("first review = %+v", e.gh.reviews)
			}
			const findingID = int64(1000)

			e.gh.mu.Lock()
			e.gh.denyResolve = tc.deny
			e.gh.comments = append(e.gh.comments, map[string]any{"id": int64(901), "in_reply_to_id": findingID,
				"user": map[string]any{"login": "alice", "type": "User"}, "body": "Not changed, by design: no request starts while paused.",
				"path": "main.go", "line": 11, "created_at": time.Now().Add(time.Minute).Format(time.RFC3339)})
			e.gh.mu.Unlock()
			e.lm.mu.Lock()
			e.lm.thread = tc.model
			e.lm.mu.Unlock()
			pr, _ := e.st.GetPR("acme/web", 7)
			if err := e.b.CheckReplies("acme/web", 7, pr.AccountID); err != nil {
				t.Fatal(err)
			}
			drain(e.ctx, e.b)

			e.gh.mu.Lock()
			replies, resolves := append([]string(nil), e.gh.replies...), append([]string(nil), e.gh.resolves...)
			e.gh.mu.Unlock()
			if len(replies) != 1 {
				t.Fatalf("replies = %q, want one", replies)
			}
			reply := replies[0]
			if tc.wantNote == "" {
				for _, note := range []string{resolveNote(resolveDone), resolveNote(resolveAlready), resolveNote(resolveDenied), resolveNote(resolveFailed)} {
					if strings.Contains(reply, note) {
						t.Errorf("reply to an open finding says %q:\n%s", note, reply)
					}
				}
			} else if !strings.HasSuffix(reply, "\n\n"+tc.wantNote) {
				t.Errorf("reply doesn't end with %q:\n%s", tc.wantNote, reply)
			}
			if got := len(resolves) == 1; got != tc.wantResolve || len(resolves) > 1 {
				t.Errorf("resolved threads = %v, want resolved %v", resolves, tc.wantResolve)
			}
			if tc.deny {
				acts, _ := e.st.RecentActivity(store.AllAccounts, 100, "", 0)
				logged := false
				for _, a := range acts {
					logged = logged || strings.Contains(a.Message, "Contents: Read and write")
				}
				if !logged {
					t.Error("the refusal's log doesn't name the permission GitHub asks for")
				}
			}
			if sys := e.lm.systems["thread_reply"][0]; !strings.Contains(sys, "Never say that you are resolving") {
				t.Errorf("thread prompt doesn't keep the model from claiming to resolve:\n%s", sys)
			}
		})
	}
}

// A thread resolved for a reply that then fails to post is opened again, so
// it isn't left closed with nothing saying why. The person's message stays
// unanswered, and the next check answers it: here the model no longer agrees,
// and the thread stays open.
func TestThreadReopenedWhenItsReplyFails(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding), noApproval)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	const findingID = int64(1000)
	thread := fmt.Sprintf("T%d", findingID)

	e.gh.mu.Lock()
	e.gh.failReplies = true
	e.gh.comments = append(e.gh.comments, map[string]any{"id": int64(901), "in_reply_to_id": findingID,
		"user": map[string]any{"login": "alice", "type": "User"}, "body": "This can't happen: the divisor is a constant.",
		"path": "main.go", "line": 11, "created_at": time.Now().Add(time.Minute).Format(time.RFC3339)})
	e.gh.mu.Unlock()
	e.lm.mu.Lock()
	e.lm.thread = `{"reply":"Thanks, agreed.","resolved":true}`
	e.lm.mu.Unlock()
	pr, _ := e.st.GetPR("acme/web", 7)
	if err := e.b.CheckReplies("acme/web", 7, pr.AccountID); err != nil {
		t.Fatal(err)
	}
	drain(e.ctx, e.b)

	e.gh.mu.Lock()
	resolves, unresolves, open := e.gh.resolves, e.gh.unresolves, !e.gh.resolved[findingID]
	e.gh.mu.Unlock()
	if len(resolves) != 1 || len(unresolves) != 1 || unresolves[0] != thread || !open {
		t.Fatalf("resolved %v, opened again %v, open now %v; want %s resolved, then opened again", resolves, unresolves, open, thread)
	}
	if e.st.IsHandled(901) {
		t.Fatal("the message was marked handled although no reply was posted")
	}

	// The next check answers it. The model doesn't agree this time.
	e.gh.mu.Lock()
	e.gh.failReplies = false
	e.gh.mu.Unlock()
	e.lm.mu.Lock()
	e.lm.thread = ""
	e.lm.mu.Unlock()
	if err := e.b.CheckReplies("acme/web", 7, pr.AccountID); err != nil {
		t.Fatal(err)
	}
	drain(e.ctx, e.b)
	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	if len(e.gh.replies) != 1 || e.gh.resolved[findingID] || len(e.gh.resolves) != 1 {
		t.Errorf("replies %q, resolved %v (requests %v); want one reply and the thread open", e.gh.replies, e.gh.resolved[findingID], e.gh.resolves)
	}
	if !e.st.IsHandled(901) {
		t.Error("the message wasn't marked handled after the reply posted")
	}
}

// A reply can fail because the job's context ended, and opening the thread
// again must still go out then.
func TestReopenThreadOutlivesTheJobsContext(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding), noApproval)
	e.b.pollOnce(e.ctx) // sets up the App and posts the finding
	drain(e.ctx, e.b)
	const findingID = int64(1000)
	e.gh.mu.Lock()
	e.gh.resolved[findingID] = true
	e.gh.mu.Unlock()

	ctx, cancel := context.WithCancel(e.ctx)
	cancel()
	pr, _ := e.st.GetPR("acme/web", 7)
	root := &github.ReviewComment{ID: findingID, Path: "main.go"}
	e.b.reopenThread(ctx, e.b.app.Installation(10), pr, root, fmt.Sprintf("T%d", findingID))

	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	if len(e.gh.unresolves) != 1 || e.gh.resolved[findingID] {
		t.Errorf("opened again %v, resolved now %v; want the thread opened again despite the cancelled job", e.gh.unresolves, e.gh.resolved[findingID])
	}
}

// Each outcome has its own closing line, so the reply says what GitHub did.
func TestResolveNotesDiffer(t *testing.T) {
	seen := map[string]resolveOutcome{}
	for _, o := range []resolveOutcome{resolveDone, resolveAlready, resolveDenied, resolveFailed} {
		n := resolveNote(o)
		if prev, ok := seen[n]; ok {
			t.Errorf("outcomes %d and %d share the note %q", prev, o, n)
		}
		seen[n] = o
	}
}

// twoSettledReplies posts two findings, has a person answer both, and has the
// model agree with both. It returns the findings' IDs in posting order.
func twoSettledReplies(t *testing.T, e *reviewEnv) []int64 {
	t.Helper()
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	var ids []int64
	for _, c := range e.gh.comments {
		if c["in_reply_to_id"] == nil {
			ids = append(ids, c["id"].(int64))
		}
	}
	if len(ids) != 2 {
		t.Fatalf("first review left %d findings, want 2", len(ids))
	}
	for i, id := range ids {
		e.gh.comments = append(e.gh.comments, map[string]any{"id": int64(901 + i), "in_reply_to_id": id,
			"user": map[string]any{"login": "alice", "type": "User"}, "body": "Not a problem, by design.",
			"path": "main.go", "line": 11, "created_at": time.Now().Add(time.Minute).Format(time.RFC3339)})
	}
	e.lm.mu.Lock()
	e.lm.thread = `{"reply":"Thanks, agreed.","resolved":true}`
	e.lm.mu.Unlock()
	return ids
}

func (e *reviewEnv) checkReplies(t *testing.T) {
	t.Helper()
	pr, _ := e.st.GetPR("acme/web", 7)
	if err := e.b.CheckReplies("acme/web", 7, pr.AccountID); err != nil {
		t.Fatal(err)
	}
	drain(e.ctx, e.b)
}

// After GitHub refuses to resolve one thread, a thread that is already
// resolved is still said to be resolved, not left to the person.
func TestAlreadyResolvedThreadAfterARefusal(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding, printFinding), noApproval)
	ids := twoSettledReplies(t, e)
	e.gh.mu.Lock()
	e.gh.denyResolve = true
	e.gh.resolved[ids[1]] = true
	e.gh.mu.Unlock()
	e.checkReplies(t)

	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	if len(e.gh.replies) != 2 {
		t.Fatalf("replies = %q, want two", e.gh.replies)
	}
	if !strings.HasSuffix(e.gh.replies[0], resolveNote(resolveDenied)) || !strings.HasSuffix(e.gh.replies[1], resolveNote(resolveAlready)) {
		t.Errorf("replies = %q; want the first refused and the second already resolved", e.gh.replies)
	}
	if e.gh.resolveTries != 1 {
		t.Errorf("resolve requests = %d, want 1", e.gh.resolveTries)
	}
}

// A thread someone opens again while the model writes its reply is resolved
// then, not taken as resolved from what GitHub said earlier in the job.
func TestThreadStateIsReadWhenResolving(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding, printFinding), noApproval)
	ids := twoSettledReplies(t, e)
	e.gh.mu.Lock()
	e.gh.resolved[ids[1]] = true
	e.gh.mu.Unlock()
	replies := 0
	e.lm.mu.Lock()
	e.lm.seen = func(kind string, _ bool) {
		if kind != "thread_reply" {
			return
		}
		if replies++; replies == 2 { // the second thread's reply is being written
			e.gh.mu.Lock()
			e.gh.resolved[ids[1]] = false
			e.gh.mu.Unlock()
		}
	}
	e.lm.mu.Unlock()
	e.checkReplies(t)

	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	if len(e.gh.replies) != 2 || !strings.HasSuffix(e.gh.replies[1], resolveNote(resolveDone)) {
		t.Fatalf("replies = %q; want the second thread resolved now", e.gh.replies)
	}
	if !e.gh.resolved[ids[0]] || !e.gh.resolved[ids[1]] || len(e.gh.resolves) != 2 {
		t.Errorf("resolved %v, requests %v; want both threads resolved by the bot", e.gh.resolved, e.gh.resolves)
	}
}

// When the reply fails and opening the thread again fails too, the thread is
// owed a reopen, which a restart keeps. It isn't answered until that reopen works, so a later reply
// that disagrees never sits in a thread left resolved.
func TestOwedReopenComesBeforeTheNextReply(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding), noApproval)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	const findingID = int64(1000)
	e.gh.mu.Lock()
	e.gh.failReplies, e.gh.failUnresolve = true, true
	e.gh.comments = append(e.gh.comments, map[string]any{"id": int64(901), "in_reply_to_id": findingID,
		"user": map[string]any{"login": "alice", "type": "User"}, "body": "This can't happen: the divisor is a constant.",
		"path": "main.go", "line": 11, "created_at": time.Now().Add(time.Minute).Format(time.RFC3339)})
	e.gh.mu.Unlock()
	e.lm.mu.Lock()
	e.lm.thread = `{"reply":"Thanks, agreed.","resolved":true}`
	e.lm.mu.Unlock()
	e.checkReplies(t)
	state := func() (resolved bool, replies int, modelReplies int) {
		e.gh.mu.Lock()
		resolved, replies = e.gh.resolved[findingID], len(e.gh.replies)
		e.gh.mu.Unlock()
		e.lm.mu.Lock()
		modelReplies = len(e.lm.prompts["thread_reply"])
		e.lm.mu.Unlock()
		return
	}
	if resolved, _, _ := state(); !resolved {
		t.Fatal("the thread isn't resolved: the case under test didn't happen")
	}

	// The bot restarts: what it owes the thread is kept in the store.
	e.b = New(e.st, t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))

	// Replies post again, and the model no longer agrees, but the reopen
	// still fails: the thread isn't answered.
	e.gh.mu.Lock()
	e.gh.failReplies = false
	e.gh.mu.Unlock()
	e.lm.mu.Lock()
	e.lm.thread = ""
	e.lm.mu.Unlock()
	e.checkReplies(t)
	if resolved, replies, asked := state(); !resolved || replies != 0 || asked != 1 {
		t.Fatalf("resolved %v, replies %d, model asked %d times; want the thread left unanswered while it can't be opened", resolved, replies, asked)
	}
	if e.st.IsHandled(901) {
		t.Fatal("the message was marked handled although it wasn't answered")
	}

	// The reopen works now: the thread is opened, then answered, and stays open.
	e.gh.mu.Lock()
	e.gh.failUnresolve = false
	e.gh.mu.Unlock()
	e.checkReplies(t)
	if resolved, replies, _ := state(); resolved || replies != 1 {
		t.Errorf("resolved %v, replies %d; want the thread opened and answered once", resolved, replies)
	}
	if _, owed, _ := e.st.Get(reopenOwedKey(findingID)); owed {
		t.Error("the reopen is still owed after the thread was opened")
	}
}
