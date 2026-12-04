package bot

import (
	"strings"
	"testing"
	"time"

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
				for _, note := range []string{resolveNote(resolveDone), resolveNote(resolveDenied), resolveNote(resolveFailed)} {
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
