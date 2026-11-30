package bot

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// When GitHub won't let the App resolve threads, every review of the pull
// request that checks the fixes meets the same refusal. It must not answer
// the thread with another "Confirmed fixed" each time (a PR on the live bot
// had four in one thread), and it should say so once for the job, not for
// each thread.
func TestRefusedResolveIsNotRepeated(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding, printFinding), noApproval)
	e.gh.mu.Lock()
	e.gh.denyResolve = true
	e.gh.mu.Unlock()
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	e.gh.mu.Lock()
	var ids []int64
	for _, c := range e.gh.comments {
		if c["in_reply_to_id"] == nil {
			ids = append(ids, c["id"].(int64))
		}
	}
	e.gh.mu.Unlock()
	if len(ids) != 2 {
		t.Fatalf("first review left %d findings, want 2", len(ids))
	}

	// A push after which the model finds both findings fixed.
	pushFixed := func(sha, at string) {
		results := make([]string, len(ids))
		for i, id := range ids {
			results[i] = fmt.Sprintf(`{"id":%d,"fixed":true,"reason":"Checked."}`, id)
		}
		e.push(sha, e.gh.patch, e.gh.content, reviewOf(), at)
		e.lm.mu.Lock()
		e.lm.verify = `{"results":[` + strings.Join(results, ",") + `]}`
		e.lm.mu.Unlock()
		e.b.pollOnce(e.ctx)
		drain(e.ctx, e.b)
	}
	refusals := func() int {
		acts, _ := e.st.RecentActivity(store.AllAccounts, 100, "", 0)
		n := 0
		for _, a := range acts {
			if strings.Contains(a.Message, "could not close the finding") {
				n++
			}
		}
		return n
	}
	counts := func() (replies, tries, resolved int) {
		e.gh.mu.Lock()
		defer e.gh.mu.Unlock()
		return len(e.gh.replies), e.gh.resolveTries, len(e.gh.resolves)
	}

	pushFixed("ccc333", "2026-01-01T00:10:00Z")
	replies, tries, resolved := counts()
	if replies != 2 || resolved != 0 {
		t.Fatalf("after the first fix check: %d replies %q, %d resolved; want each thread answered once and none resolved", replies, e.gh.replies, resolved)
	}
	for _, r := range e.gh.replies {
		if !strings.HasPrefix(r, "✅ Confirmed fixed in `ccc333`") {
			t.Errorf("reply = %q", r)
		}
	}
	if tries != 1 {
		t.Errorf("resolve requests = %d, want 1: after the refusal the job's other threads aren't tried", tries)
	}
	if n := refusals(); n != 1 {
		t.Errorf("refusals logged = %d, want 1 for the job", n)
	}

	// The threads are still open, so the next push checks them again. A new
	// job asks again (the permission may have been granted since), but doesn't
	// answer the threads a second time.
	pushFixed("ddd444", "2026-01-01T00:20:00Z")
	replies, tries, resolved = counts()
	if replies != 2 {
		t.Errorf("replies = %d %q, want 2: the threads were answered again", replies, e.gh.replies)
	}
	if tries != 2 || resolved != 0 {
		t.Errorf("resolve requests = %d, resolved = %d; want one more request, refused", tries, resolved)
	}
	if n := refusals(); n != 2 {
		t.Errorf("refusals logged = %d, want 2 (one per job)", n)
	}

	// Once the permission is granted the same threads close, with no new answer.
	e.gh.mu.Lock()
	e.gh.denyResolve = false
	e.gh.mu.Unlock()
	pushFixed("eee555", "2026-01-01T00:30:00Z")
	replies, _, resolved = counts()
	if replies != 2 || resolved != 2 {
		t.Errorf("after the permission came: %d replies, %d resolved; want 2 and 2", replies, resolved)
	}
}

func TestWithReserve(t *testing.T) {
	bg := context.Background()
	if got, release := withReserve(bg, time.Minute); got != bg {
		t.Error("a context with no deadline was replaced")
	} else {
		release()
	}

	roomy, cancel := context.WithTimeout(bg, time.Hour)
	defer cancel()
	if got, release := withReserve(roomy, time.Minute); got != roomy {
		t.Error("a context with time to spare was replaced")
	} else {
		release()
	}

	// Time is nearly or wholly spent: posting gets the reserve, whatever the
	// job's deadline says.
	for name, d := range map[string]time.Duration{"nearly spent": time.Second, "spent": time.Nanosecond} {
		short, cancel := context.WithTimeout(bg, d)
		<-time.After(2 * time.Millisecond)
		got, release := withReserve(short, time.Minute)
		if got.Err() != nil {
			t.Errorf("%s: the reserve context is already over: %v", name, got.Err())
		}
		if dl, ok := got.Deadline(); !ok || time.Until(dl) < 50*time.Second {
			t.Errorf("%s: deadline = %v, want about a minute away", name, dl)
		}
		release()
		cancel()
	}

	// Stopped on purpose (the bot shutting down): no more time.
	stopped, stop := context.WithTimeout(bg, time.Hour)
	stop()
	got, release := withReserve(stopped, time.Minute)
	defer release()
	if got.Err() == nil {
		t.Error("a cancelled context got time to carry on")
	}
}
