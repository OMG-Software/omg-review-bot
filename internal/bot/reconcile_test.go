package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// restart is a start of the bot after its last run ended, with every wait over.
func (e *reviewEnv) restart(t *testing.T) {
	t.Helper()
	e.b = newTestBot(t, e.st, e.b.dataDir)
	e.b.recoverInterrupted()
	e.nowDue(t)
}

func (e *reviewEnv) nowDue(t *testing.T) *store.PR {
	t.Helper()
	pr, err := e.st.GetPR("acme/web", 7)
	if err != nil {
		t.Fatal(err)
	}
	pr.NotBefore = 0
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	return pr
}

// A review whose request broke off once GitHub had it is looked for there, not
// made and posted again.
func TestReviewPostedThoughTheAnswerWasLost(t *testing.T) {
	e := newReviewEnv(t, reviewOf(seriousNote), approvals)
	e.github(func(gh *fakeGitHub) { gh.onReview = func() { panic(http.ErrAbortHandler) } })
	e.run()
	if r := lastReview(t, e.st); r.Status != store.ReviewUnconfirmed || len(e.gh.reviews) != 1 {
		t.Fatalf("record = %s after %d reviews, want it unconfirmed", r.Status, len(e.gh.reviews))
	}
	if data, _, _ := e.st.HeldFindings(500, "acme/web", 7); !strings.Contains(data, "The lock is never released") {
		t.Errorf("held = %q, want the note that was posted", data)
	}
	calls := e.lm.count()
	e.nowDue(t)
	e.again()
	pr, _ := e.st.GetPR("acme/web", 7)
	if len(e.gh.reviews) != 1 || e.lm.count() != calls || pr.Status != "reviewed" {
		t.Fatalf("%d reviews, %d more model calls, PR %+v; want the posted review taken", len(e.gh.reviews), e.lm.count()-calls, pr)
	}

	// GitHub refusing it is a plain failure.
	e = newReviewEnv(t, cleanReview, noApproval)
	e.gh.failReview = true
	e.run()
	if r := lastReview(t, e.st); r.Status != "error" {
		t.Errorf("a refused review is recorded as %s", r.Status)
	}
}

// Findings GitHub won't take inline go in the review's text, and are saved as
// such before that's posted: nobody could resolve them there.
func TestFallbackNotesAreSavedBeforePosting(t *testing.T) {
	e := newReviewEnv(t, reviewOf(seriousFinding), approvals)
	e.github(func(gh *fakeGitHub) {
		gh.rejectInline, gh.onReview = true, func() { panic(http.ErrAbortHandler) }
	})
	e.run()
	if len(e.gh.reviews) != 1 || len(e.gh.reviews[0].Comments) != 0 {
		t.Fatalf("reviews = %+v, want one without inline comments", e.gh.reviews)
	}
	var held []finding
	data, _, _ := e.st.HeldFindings(500, "acme/web", 7)
	if _ = json.Unmarshal([]byte(data), &held); len(held) != 1 || held[0].Path != "main.go" {
		t.Errorf("held = %q, want the finding", data)
	}
}

// A review found on GitHub stays to be found until the PR has it too.
func TestFoundReviewIsLookedForUntilThePRIsSaved(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	e.run()
	r := lastReview(t, e.st)
	r.Status, r.GHReviewID = store.ReviewUnconfirmed, 0
	if err := e.st.UpdateReview(&r); err != nil {
		t.Fatal(err)
	}
	pr, _ := e.st.GetPR("acme/web", 7)
	pr.ReviewedSHA = ""
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	work := e.failWrites(t, "INSERT ON pulls", "")
	if covered, err := e.b.confirmPosted(e.ctx, e.cfg, pr); covered || err == nil {
		t.Fatalf("covered = %v, %v; want the failed write", covered, err)
	}
	if r := lastReview(t, e.st); r.Status != store.ReviewUnconfirmed {
		t.Errorf("record = %s though the PR couldn't be saved", r.Status)
	}
	work()
	if covered, err := e.b.confirmPosted(e.ctx, e.cfg, pr); !covered || err != nil {
		t.Errorf("again: covered = %v, %v", covered, err)
	}
	if pr, _ := e.st.GetPR("acme/web", 7); pr.ReviewedSHA != "aaa111" || lastReview(t, e.st).Status != "posted" {
		t.Errorf("reviewed %q, record %s", pr.ReviewedSHA, lastReview(t, e.st).Status)
	}
}

// Even if the records of an earlier run couldn't be closed at start.
func TestPostedReviewFoundThoughItsRecordIsStillOpen(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	e.run()
	r := lastReview(t, e.st)
	r.Status, r.GHReviewID = store.ReviewPosting, 0
	if err := e.st.UpdateReview(&r); err != nil {
		t.Fatal(err)
	}
	pr, _ := e.st.GetPR("acme/web", 7)
	pr.Status, pr.ReviewedSHA = "reviewing", ""
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	work := e.failWrites(t, "UPDATE ON reviews", "")
	e.restart(t)
	work()
	e.again()
	if r := lastReview(t, e.st); len(e.gh.reviews) != 1 || r.Status != "posted" {
		t.Errorf("%d reviews, the record is %s; want the one posted", len(e.gh.reviews), r.Status)
	}
}

// An approval the bot gave between reviews isn't the review that's looked for.
func TestApprovalIsNotTakenForAReview(t *testing.T) {
	e := newReviewEnv(t, cleanReview, noApproval)
	e.run()
	r := lastReview(t, e.st)
	r.Status, r.GHReviewID = store.ReviewUnconfirmed, 0
	if err := e.st.UpdateReview(&r); err != nil {
		t.Fatal(err)
	}
	e.github(func(gh *fakeGitHub) {
		gh.reviewLog[0]["id"], gh.reviewLog[0]["body"] = int64(900), "Approved\n<!-- prbot:approval -->"
	})
	pr, _ := e.st.GetPR("acme/web", 7)
	if covered, err := e.b.confirmPosted(e.ctx, e.cfg, pr); covered || err != nil {
		t.Errorf("covered = %v, %v; want the review found missing", covered, err)
	}
	if r := lastReview(t, e.st); r.Status != "error" {
		t.Errorf("record = %s", r.Status)
	}
}

// A review against another base branch doesn't cover the PR after a crash.
func TestRecoveryComparesTheBaseBranch(t *testing.T) {
	for _, status := range []string{"posted", store.ReviewPosting} {
		e := newReviewEnv(t, cleanReview, noApproval)
		e.run()
		r := lastReview(t, e.st)
		r.Status = status
		if status != "posted" {
			r.GHReviewID = 0
		}
		if err := e.st.UpdateReview(&r); err != nil {
			t.Fatal(err)
		}
		e.github(func(gh *fakeGitHub) { gh.base, gh.updatedAt = "release", "2026-01-01T00:10:00Z" })
		pr, _ := e.st.GetPR("acme/web", 7)
		pr.BaseRef, pr.ReviewedSHA, pr.Status = "release", "", "reviewing"
		if err := e.st.SavePR(pr); err != nil {
			t.Fatal(err)
		}
		e.restart(t)
		e.again()
		if pr, _ := e.st.GetPR("acme/web", 7); len(e.gh.reviews) != 2 || pr.Status != "reviewed" {
			t.Errorf("%s: %d reviews, PR %+v; want one against the new base", status, len(e.gh.reviews), pr)
		}
		if rv, err := e.st.LatestPostedReview(500, "acme/web", 7); err != nil || rv.BaseRef != "release" {
			t.Errorf("%s: latest review = %+v, %v", status, rv, err)
		}
	}
}

// A review asked for by hand of a commit reviewed before is still wanted after
// a crash or a stop, until it's posted.
func TestReviewAskedForByHandSurvivesAStop(t *testing.T) {
	for _, how := range []string{"crash", "stop", "crash once posted"} {
		t.Run(how, func(t *testing.T) {
			e := newReviewEnv(t, cleanReview, noApproval)
			e.run()
			j := job{kind: jobReview, repo: "acme/web", number: 7, force: true, account: 500, org: 500}
			if r, _ := e.b.startReview(e.ctx, j, nil, nil); r == nil {
				t.Fatal("the review didn't start")
			}
			want := 2
			switch how {
			case "stop":
				e.b.Shutdown(0)
			case "crash once posted":
				if _, err := e.st.CreateReview(&store.Review{Repo: "acme/web", Number: 7, AccountID: 500, HeadSHA: "aaa111", Status: "posted", BaseRef: "main"}); err != nil {
					t.Fatal(err)
				}
				want = 1
			}
			e.restart(t)
			e.again()
			if pr, _ := e.st.GetPR("acme/web", 7); len(e.gh.reviews) != want || pr.Status != "reviewed" || pr.ForceRetry {
				t.Errorf("%d reviews, want %d; PR %+v", len(e.gh.reviews), want, pr)
			}
		})
	}
}

// Stopping cleanly doesn't put back a review that has ended, though its result
// isn't recorded yet.
func TestShutdownKeepsAPostedReview(t *testing.T) {
	for _, healed := range []bool{true, false} {
		e := newReviewEnv(t, cleanReview, noApproval)
		work := e.failWrites(t, "INSERT ON pulls", "WHEN NEW.status='reviewed'")
		e.run()
		if healed {
			work()
		}
		e.b.Shutdown(0)
		if pr, _ := e.st.GetPR("acme/web", 7); (pr.Status == "reviewed") != healed || pr.Status == "pending" {
			t.Errorf("healed %v: PR is %s after stopping", healed, pr.Status)
		}
		if !healed {
			work()
		}
		e.restart(t)
		e.again()
		if len(e.gh.reviews) != 1 {
			t.Errorf("healed %v: %d reviews, want 1", healed, len(e.gh.reviews))
		}
	}
}

// A resolved finding whose comment wasn't read is still recorded as resolved,
// so deleting the comment doesn't open it again.
func TestResolutionRecordedWithoutTheComment(t *testing.T) {
	e := newReviewEnv(t, reviewOf(seriousFinding), approvals)
	e.run()
	e.check(t)
	e.github(func(gh *fakeGitHub) {
		gh.resolved[firstFinding], gh.resolvers = true, map[int64]string{firstFinding: "maintainer"}
		gh.hidden = map[int64]int{firstFinding: 100}
	})
	e.check(t)
	e.wantEvents(t, "resolved", "REQUEST_CHANGES", "APPROVE")
	e.github(func(gh *fakeGitHub) { gh.comments = nil })
	e.check(t)
	if len(e.gh.dismissed) != 0 {
		t.Errorf("deleting the resolved comment withdrew %v", e.gh.dismissed)
	}
}

// After a force push that can't be compared, a finding's file that isn't
// listed may have another name, whatever the listed ones' status, unless it's
// still there.
func TestFindingKeptWhenItsFileMayBeRenamed(t *testing.T) {
	for name, c := range map[string]struct {
		status, was string // of the one file listed, and its name at the base
		gone        bool   // the finding's file
	}{
		"renamed":                       {status: "added", gone: true},
		"renamed again":                 {status: "renamed", was: "first.go", gone: true},
		"renamed back to its base name": {status: "modified", gone: true},
		"there, not changed":            {status: "added"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newReviewEnv(t, reviewOf(seriousFinding), approvals)
			e.run()
			e.github(func(gh *fakeGitHub) {
				gh.compareGone, gh.noMain = true, true
				gh.missingFiles = map[string]bool{"main.go": c.gone}
				gh.extraFiles = []any{map[string]any{"filename": "other.go", "status": c.status, "previous_filename": c.was, "additions": 1, "patch": "@@ -0,0 +1 @@\n+package other"}}
			})
			e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
			e.run()
			if kept := len(e.gh.resolves) == 0; kept != c.gone {
				t.Errorf("resolved %v, want the finding kept: %v", e.gh.resolves, c.gone)
			}
		})
	}
}

// A review asked for by hand doesn't drop a finding on a file it left out.
func TestNoteOnAFileLeftOutIsKept(t *testing.T) {
	e := newReviewEnv(t, reviewOf(strings.Replace(seriousNote, "main.go", "late.go", 1)), approvals)
	e.gh.extraFiles = []any{map[string]any{"filename": "late.go", "status": "added", "additions": 1, "patch": "@@ -0,0 +1 @@\n+package late"}}
	e.run()
	e.wantEvents(t, "a note", "REQUEST_CHANGES")
	e.cfg.Review.MaxFiles = 1
	if err := settings.Save(e.st, e.cfg); err != nil {
		t.Fatal(err)
	}
	e.model(func(lm *fakeLLM) { lm.review = reviewOf() })
	if err := e.b.ReviewNow("acme/web", 7, 500); err != nil {
		t.Fatal(err)
	}
	drain(e.ctx, e.b)
	e.wantEvents(t, "its file left out", "REQUEST_CHANGES", "REQUEST_CHANGES")
	if len(e.gh.dismissed) != 0 {
		t.Errorf("lifted %v", e.gh.dismissed)
	}
}

// Nor one whose file has another name now, or may have.
func TestNoteOnARenamedFileLeftOutIsKept(t *testing.T) {
	file := func(name, was string) any {
		return map[string]any{"filename": name, "previous_filename": was, "status": "renamed", "additions": 1, "patch": "@@ -1 +1 @@\n-package a\n+package late"}
	}
	for _, c := range []struct {
		gone     bool // the commits can't be compared
		maxFiles int
		path     string // where the note is kept; "" = it isn't
	}{{false, 1, "last.go"}, {true, 1, "late.go"}, {false, 10, ""}, {true, 10, ""}} {
		t.Run(fmt.Sprintf("gone %v, %d files", c.gone, c.maxFiles), func(t *testing.T) {
			e := newReviewEnv(t, reviewOf(strings.Replace(seriousNote, "main.go", "late.go", 1)), approvals)
			e.gh.extraFiles = []any{file("late.go", "first.go")}
			e.run()
			e.wantEvents(t, "a note", "REQUEST_CHANGES")
			e.cfg.Review.MaxFiles = c.maxFiles
			if err := settings.Save(e.st, e.cfg); err != nil {
				t.Fatal(err)
			}
			e.github(func(gh *fakeGitHub) {
				gh.extraFiles = []any{file("last.go", "first.go")}
				gh.compareFiles, gh.compareGone = []any{file("last.go", "late.go")}, c.gone
			})
			e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
			if err := e.b.ReviewNow("acme/web", 7, 500); err != nil {
				t.Fatal(err)
			}
			drain(e.ctx, e.b)
			var held []finding
			data, _, _ := e.st.HeldFindings(500, "acme/web", 7)
			_ = json.Unmarshal([]byte(data), &held)
			if len(e.gh.reviews) != 2 || len(held) > 1 || (len(held) == 1) != (c.path != "") || len(held) == 1 && held[0].Path != c.path {
				t.Errorf("%d reviews, held = %s; want the note on %q", len(e.gh.reviews), data, c.path)
			}
			if lifted := len(e.gh.dismissed) != 0 || e.events()[1] == "APPROVE"; lifted != (c.path == "") {
				t.Errorf("the change request was lifted: %v (%v)", lifted, e.events())
			}
		})
	}
}

// A held finding whose line is an earlier commit's keeps the code it had there.
func TestUncheckedHeldFindingKeepsItsCode(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding), func(cfg *settings.Settings) {
		cfg.Review.MaxComments = 1
		noApproval(cfg)
	})
	seedHeld(t, e, "zzz000", finding{Path: "main.go", Line: 12, Severity: "P3", Title: "Closed twice", Body: "Once is enough.", Code: "f.Close()"})
	e.lm.held = "not JSON" // the check fails
	e.run()
	data, _, _ := e.st.HeldFindings(500, "acme/web", 7)
	var held []finding
	_ = json.Unmarshal([]byte(data), &held)
	if len(held) != 1 || held[0].Code != "f.Close()" {
		t.Errorf("held = %s, want the code it was found on", data)
	}
}

// A job of an organization with none running gets the next free slot also when
// others' backlog has been taken off the queue before it came.
func TestNewOrgGoesAheadOfAHeldBacklog(t *testing.T) {
	e := newWorkerEnv(t)
	e.setSlots(4, 50)
	of := func(org int64, n int) job {
		return job{kind: jobReview, repo: fmt.Sprintf("org%d/web", org), number: n, org: org}
	}
	var running []job
	for n := range 2 {
		e.enqueue(of(1, n), of(2, n))
		running = append(running, e.next(), e.next())
	}
	for n := range 5 {
		e.enqueue(of(1, 10+n), of(2, 10+n))
	}
	e.finish(running[0])
	held := e.next() // and the rest of the backlog is held now
	third := of(3, 1)
	e.enqueue(third)
	e.finish(held)
	if j := e.next(); j.key() != third.key() {
		t.Errorf("%s took the free slot, want %s", j.key(), third.key())
	}
}

// Mentions checked at the same time don't go past the limit together.
func TestMentionLimitHoldsForConcurrentMentions(t *testing.T) {
	e := newMentionEnv(t)
	max := outsiderMentions.org
	var wg sync.WaitGroup
	var mu sync.Mutex
	started := 0
	for n := range max * 4 {
		wg.Go(func() {
			author := fmt.Sprintf("reader%d", n)
			w := &writers{repo: "acme/web", known: map[string]bool{author: false}}
			ok, _, err := e.b.startMention(context.Background(), e.cfg, w,
				&store.ReplyTry{CommentID: int64(100 + n), Kind: "mention", AccountID: 500, Repo: "acme/web", Number: 100 + n, Author: author})
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				started++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if started != max {
		t.Errorf("%d mentions asked of the model, want the limit of %d", started, max)
	}
}

// A thread reply that the bot's stopping cut short isn't counted as a try.
func TestThreadReplyCutShortIsNotCounted(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding), noApproval)
	e.run()
	e.github(func(gh *fakeGitHub) {
		gh.failReplies = true
		gh.comments = append(gh.comments, map[string]any{"id": int64(901), "in_reply_to_id": firstFinding,
			"user": map[string]any{"login": "alice", "type": "User"}, "body": "Why?",
			"path": "main.go", "line": 11, "created_at": time.Now().Add(time.Minute).Format(time.RFC3339)})
	})
	e.check(t)
	if n, _, err := e.st.ReplyTries(901, "thread"); n != 1 || err != nil {
		t.Fatalf("%d tries counted for a failure (%v), want 1", n, err)
	}
	shortReplyRetries(t)
	ctx, cancel := context.WithCancel(e.ctx)
	e.github(func(gh *fakeGitHub) { gh.onFailReply = cancel })
	if err := e.b.CheckReplies("acme/web", 7, 500); err != nil {
		t.Fatal(err)
	}
	drain(ctx, e.b)
	if n, _, err := e.st.ReplyTries(901, "thread"); n != 1 || err != nil {
		t.Errorf("%d tries counted after one was cut short (%v), want 1", n, err)
	}
}

// A thread left resolved by the last try at a reply is still opened again once
// the reply has been given up on.
func TestOwedReopenOutlivesTheReplyTries(t *testing.T) {
	shortReplyRetries(t)
	e := newReviewEnv(t, reviewOf(divFinding), noApproval)
	e.run()
	e.github(func(gh *fakeGitHub) {
		gh.failReplies, gh.failUnresolve = true, true
		gh.comments = append(gh.comments, map[string]any{"id": int64(901), "in_reply_to_id": firstFinding,
			"user": map[string]any{"login": "alice", "type": "User"}, "body": "Why?",
			"path": "main.go", "line": 11, "created_at": time.Now().Add(time.Minute).Format(time.RFC3339)})
	})
	e.model(func(lm *fakeLLM) { lm.thread = `{"reply":"Because.","resolved":false}` })
	for range replyRetryWaits {
		e.check(t)
	}
	e.model(func(lm *fakeLLM) { lm.thread = `{"reply":"Thanks, agreed.","resolved":true}` })
	e.check(t)
	if !e.st.IsHandled(901) || !e.gh.resolved[firstFinding] {
		t.Fatalf("handled %v, resolved %v; want the last try to leave the thread resolved", e.st.IsHandled(901), e.gh.resolved)
	}
	e.github(func(gh *fakeGitHub) { gh.failReplies, gh.failUnresolve = false, false })
	e.check(t)
	if _, owed, _ := e.st.Get(reopenOwedKey(firstFinding)); owed || e.gh.resolved[firstFinding] || len(e.gh.replies) != 0 {
		t.Errorf("owed %v, resolved %v, replies %q; want the thread open again", owed, e.gh.resolved, e.gh.replies)
	}
}

// An installation that can't be listed is tried again soon, less often while
// it goes on failing.
func TestFailedListingIsRetriedSoon(t *testing.T) {
	e := newSyncEnv(t, map[int][]string{1: {"org1/web"}, 2: {"org2/web"}})
	e.b.syncGap = 20 * time.Millisecond
	e.poll()
	e.gh.refused[1] = http.StatusBadGateway
	e.gh.repos[1] = append(e.gh.repos[1], "org1/new")
	e.poll()
	select {
	case <-e.b.wake:
	case <-time.After(5 * time.Second):
		t.Fatal("no sync asked for after a listing failed")
	}
	delete(e.gh.refused, 1)
	e.b.pollOnce(context.Background())
	if !slices.Contains(e.names(), "org1/new") {
		t.Errorf("repositories = %v, want org1's listed again", e.names())
	}
}

// loseAnswer has GitHub take the next review, and the connection break before
// it says so.
func (e *reviewEnv) loseAnswer() {
	e.github(func(gh *fakeGitHub) { gh.onReview = func() { panic(http.ErrAbortHandler) } })
}

// An approval that GitHub has, though the bot didn't hear so, stands however
// little the PR had left: its last automatic review, or its last attempt.
func TestLostApprovalStandsAtALimit(t *testing.T) {
	for name, set := range map[string]func(e *reviewEnv, pr *store.PR){
		"rounds": func(e *reviewEnv, _ *store.PR) {
			e.cfg.Review.MaxRounds = settings.MinRounds
			if err := settings.Save(e.st, e.cfg); err != nil {
				t.Fatal(err)
			}
		},
		"attempts": func(_ *reviewEnv, pr *store.PR) { pr.Status, pr.Attempts = "error", maxAttempts },
	} {
		t.Run(name, func(t *testing.T) {
			e := newReviewEnv(t, cleanReview, approvals)
			for i := range settings.MinRounds - 1 { // reviews of earlier commits
				r := store.Review{AccountID: 500, Repo: "acme/web", Number: 7, HeadSHA: fmt.Sprintf("old%d", i), Status: "posted"}
				if _, err := e.st.CreateReview(&r); err != nil {
					t.Fatal(err)
				}
			}
			e.loseAnswer()
			e.run()
			pr := e.nowDue(t)
			set(e, pr)
			if err := e.st.SavePR(pr); err != nil {
				t.Fatal(err)
			}
			calls := e.lm.count()
			e.again()
			e.check(t)
			e.wantEvents(t, "after the lost answer", "APPROVE")
			pr, _ = e.st.GetPR("acme/web", 7)
			if len(e.gh.dismissed) != 0 || e.lm.count() != calls || pr.Status != "reviewed" || pr.Attempts != 0 {
				t.Errorf("dismissed %v, %d more model calls, PR %+v; want the approval to stand", e.gh.dismissed, e.lm.count()-calls, pr)
			}
		})
	}
}

// Findings a review posted inline aren't kept for the next one too once it's
// found on GitHub, and those in its text are kept as posted, just as if the
// bot had heard back.
func TestLostReviewLeavesTheSameFindingsHeld(t *testing.T) {
	outside := `{"path":"other.go","line":3,"severity":"P2","title":"The caller still passes two values","body":"It takes one now."}`
	minor := `{"path":"main.go","line":900,"severity":"P5","title":"A comment is out of date","body":"It names the old function."}`
	held := func(lose bool) (out []finding) {
		e := newReviewEnv(t, reviewOf(seriousFinding, seriousNote, outside, minor), approvals)
		if lose {
			e.loseAnswer()
		}
		e.run()
		if lose {
			e.nowDue(t)
			e.again()
		}
		if r := lastReview(t, e.st); r.Status != "posted" || len(e.gh.reviews) != 1 {
			t.Fatalf("record = %s after %d reviews", r.Status, len(e.gh.reviews))
		}
		data, _, err := e.st.HeldFindings(500, "acme/web", 7)
		if err != nil {
			t.Fatal(err)
		}
		if data != "" {
			if err := json.Unmarshal([]byte(data), &out); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	heard, lost := held(false), held(true)
	if a, b := fmt.Sprintf("%+v", heard), fmt.Sprintf("%+v", lost); a != b {
		t.Errorf("held after a lost answer:\n%s\nwant, as without one:\n%s", b, a)
	}
	if len(heard) == 0 || !heard[0].Posted {
		t.Errorf("held = %+v, want the notes, as posted", heard)
	}
}

// An approval of an earlier commit goes once a review of the next one that
// couldn't cover every file is found on GitHub, as it would have at once.
func TestLostIncompleteReviewWithdrawsTheApproval(t *testing.T) {
	withFiles := func(t *testing.T) *reviewEnv {
		e := newReviewEnv(t, cleanReview, func(cfg *settings.Settings) { cfg.Review.MaxFiles = 1 })
		e.run()
		e.wantEvents(t, "the first commit", "APPROVE")
		e.push("ccc333", e.gh.patch, e.gh.content, cleanReview, "2026-01-01T00:10:00Z")
		e.github(func(gh *fakeGitHub) {
			gh.extraFiles = []any{map[string]any{"filename": "late.go", "status": "added", "additions": 1, "patch": "@@ -0,0 +1 @@\n+package late"}}
		})
		return e
	}
	e := withFiles(t)
	e.loseAnswer()
	e.run()
	if len(e.gh.reviews) != 2 || len(e.gh.dismissed) != 0 {
		t.Fatalf("%d reviews, dismissed %v before the answer is known to be lost", len(e.gh.reviews), e.gh.dismissed)
	}
	pr := e.nowDue(t)
	if _, err := e.b.confirmPosted(e.ctx, e.cfg, pr); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(e.gh.dismissed) != "[501]" {
		t.Errorf("dismissed %v, want the first commit's approval", e.gh.dismissed)
	}

	// Should that fail, the next check does it: for a review that left files
	// out, and one that stopped early, whose commit doesn't count as reviewed.
	for _, partial := range []bool{false, true} {
		e := withFiles(t)
		e.run()
		e.github(func(gh *fakeGitHub) {
			gh.dismissed = nil
			gh.reviewLog[0]["state"] = "APPROVED"
		})
		if partial {
			r := lastReview(t, e.st)
			r.Skipped, r.Unreviewed = nil, []string{"late.go"}
			if err := e.st.UpdateReview(&r); err != nil {
				t.Fatal(err)
			}
			pr, _ := e.st.GetPR("acme/web", 7)
			pr.ReviewedSHA = "aaa111"
			if err := e.st.SavePR(pr); err != nil {
				t.Fatal(err)
			}
		}
		pr, _ := e.st.GetPR("acme/web", 7)
		app, err := e.b.getApp(e.ctx, e.cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.b.syncApproval(e.ctx, e.cfg, app.Installation(pr.InstallationID), pr, e.b.BotLogin()); err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(e.gh.dismissed) != "[501]" {
			t.Errorf("stopped early %v: dismissed %v, want the first commit's approval", partial, e.gh.dismissed)
		}
	}
}

// A thread stays resolved if the reply that says why did arrive, though the bot
// stopped before it noted so.
func TestOwedReopenIsDroppedOnceTheReplyArrived(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding), noApproval)
	e.run()
	say := func(id int64, in time.Duration) {
		e.github(func(gh *fakeGitHub) {
			gh.comments = append(gh.comments, map[string]any{"id": id, "in_reply_to_id": firstFinding,
				"user": map[string]any{"login": "alice", "type": "User"}, "body": "It's guarded above.",
				"path": "main.go", "line": 11, "created_at": time.Now().Add(in).Format(time.RFC3339)})
		})
	}
	say(901, 0)
	e.model(func(lm *fakeLLM) { lm.thread = `{"reply":"Thanks, agreed.","resolved":true}` })
	work := e.failWrites(t, "DELETE ON kv", "")
	e.check(t)
	work()
	if _, owed, _ := e.st.Get(reopenOwedKey(firstFinding)); !owed || !e.gh.resolved[firstFinding] || len(e.gh.replies) != 1 {
		t.Fatalf("owed %v, resolved %v, replies %q; want a reopen left on record", owed, e.gh.resolved, e.gh.replies)
	}
	say(5000, time.Minute)
	e.model(func(lm *fakeLLM) { lm.thread = `{"reply":"You're welcome.","resolved":false}` })
	e.check(t)
	if _, owed, _ := e.st.Get(reopenOwedKey(firstFinding)); owed || !e.gh.resolved[firstFinding] || len(e.gh.replies) != 2 {
		t.Errorf("owed %v, resolved %v, replies %q; want the thread still resolved, and answered", owed, e.gh.resolved, e.gh.replies)
	}
}

// A review's record counts what it posted, by severity too, whether or not the
// bot heard that GitHub took it; one that GitHub doesn't have counts nothing.
func TestFindingsCountedWithoutAnAnswer(t *testing.T) {
	counts := func(set func(e *reviewEnv)) string {
		e := newReviewEnv(t, reviewOf(seriousFinding, seriousNote), approvals)
		set(e)
		e.run()
		if r := lastReview(t, e.st); r.Status == store.ReviewUnconfirmed {
			if _, err := e.b.confirmPosted(e.ctx, e.cfg, e.nowDue(t)); err != nil {
				t.Fatal(err)
			}
		}
		r := lastReview(t, e.st)
		return fmt.Sprintf("%s %d %d %v", r.Status, r.Comments, r.Notes, r.Sev)
	}
	for _, c := range []struct {
		name, want string
		set        func(e *reviewEnv)
	}{
		{"heard", "posted 1 1 [0 2 0 0 0]", func(*reviewEnv) {}},
		{"lost", "posted 1 1 [0 2 0 0 0]", (*reviewEnv).loseAnswer},
		{"rejected inline", "posted 0 2 [0 2 0 0 0]", func(e *reviewEnv) { e.gh.rejectInline = true }},
		{"refused", "error 0 0 [0 0 0 0 0]", func(e *reviewEnv) { e.gh.failReview = true }},
		{"never arrived", "error 0 0 [0 0 0 0 0]", func(e *reviewEnv) {
			e.github(func(gh *fakeGitHub) {
				gh.onReview = func() {
					e.github(func(gh *fakeGitHub) { gh.reviewLog = nil })
					panic(http.ErrAbortHandler)
				}
			})
		}},
	} {
		if got := counts(c.set); got != c.want {
			t.Errorf("%s: record = %s, want %s", c.name, got, c.want)
		}
	}
}

// A finding that a discussion settled is recorded as such though the bot
// stopped once its reply was posted, so no later review raises it again. It
// takes no further comment in the thread.
func TestSettledFindingIsRecordedAfterAStop(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding), noApproval)
	e.run()
	e.check(t) // the finding is matched to its comment
	e.github(func(gh *fakeGitHub) {
		gh.comments = append(gh.comments, map[string]any{"id": int64(901), "in_reply_to_id": firstFinding,
			"user": map[string]any{"login": "alice", "type": "User"}, "body": "It's guarded above.",
			"path": "main.go", "line": 11, "created_at": time.Now().Format(time.RFC3339)})
	})
	e.model(func(lm *fakeLLM) { lm.thread = `{"reply":"Thanks, agreed.","resolved":true}` })
	recording, clearing := e.failWrites(t, "UPDATE ON posted_findings", ""), e.failWrites(t, "DELETE ON kv", "")
	e.check(t)
	state := func() string {
		fs, err := e.st.PostedFindings(500, "acme/web", 7)
		if err != nil || len(fs) != 1 {
			t.Fatal(fs, err)
		}
		_, owed, err := e.st.Get(reopenOwedKey(firstFinding))
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("settled %v, owed %v, resolved %v, %d replies", fs[0].Settled, owed, e.gh.resolved[firstFinding], len(e.gh.replies))
	}
	if got := state(); got != "settled false, owed true, resolved true, 1 replies" {
		t.Fatalf("as the bot stopped: %s", got)
	}
	clearing()
	e.check(t) // what says that it's to be recorded stays until it is
	if got := state(); got != "settled false, owed true, resolved true, 1 replies" {
		t.Errorf("while it can't be recorded: %s", got)
	}
	recording()
	e.check(t)
	if got := state(); got != "settled true, owed false, resolved true, 1 replies" {
		t.Errorf("after: %s", got)
	}
}

// What GitHub didn't dismiss as a commit with nothing to review came is tried
// again, though no review of that commit was posted, and by a later run too.
func TestFailedDismissalIsTriedAgain(t *testing.T) {
	// pushed has the bot find nothing to review in a commit that adds file, as
	// dismissing its review of the first commit fails.
	pushed := func(t *testing.T, review, file string) *reviewEnv {
		e := newReviewEnv(t, review, approvals)
		e.run()
		e.github(func(gh *fakeGitHub) {
			gh.noMain, gh.failDismiss = true, true
			gh.extraFiles = []any{map[string]any{"filename": file, "status": "added"}}
			gh.fileAt = map[string]string{"ccc333:" + file: "\x00\x01\x02"}
			gh.resolved[firstFinding] = true
			gh.resolvers = map[int64]string{firstFinding: "maintainer"}
		})
		e.push("ccc333", "", e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
		e.run()
		e.check(t)
		if len(e.gh.reviews) != 1 || len(e.gh.dismissed) != 0 {
			t.Fatalf("%d reviews, dismissed %v", len(e.gh.reviews), e.gh.dismissed)
		}
		e.b = newTestBot(t, e.st, e.b.dataDir)
		e.github(func(gh *fakeGitHub) { gh.failDismiss = false })
		return e
	}
	for _, c := range []struct{ name, review, file, want string }{
		{"approval", reviewOf(), "tool.exe", "[501]"},
		{"approval, for a file that doesn't matter", reviewOf(), "logo.png", "[]"},
		{"change request", reviewOf(seriousFinding), "logo.png", "[501]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := pushed(t, c.review, c.file)
			e.check(t)
			e.check(t) // once is enough
			if got := fmt.Sprint(e.gh.dismissed); got != c.want {
				t.Errorf("dismissed %s, want %s", got, c.want)
			}
			if owed, err := e.st.OwedDismissal(500, "acme/web", 7); err != nil || owed != (store.OwedDismissal{}) {
				t.Errorf("still owed %+v, %v", owed, err)
			}
		})
	}
	t.Run("change request, its finding opened again", func(t *testing.T) {
		e := pushed(t, reviewOf(seriousFinding), "logo.png")
		e.github(func(gh *fakeGitHub) { gh.resolved[firstFinding] = false })
		e.check(t)
		if len(e.gh.dismissed) != 0 {
			t.Errorf("dismissed %v while its finding is open", e.gh.dismissed)
		}
	})
	t.Run("approval that holds after all", func(t *testing.T) {
		e := newReviewEnv(t, reviewOf(seriousFinding), approvals)
		e.run()
		resolved := func(v bool) {
			e.github(func(gh *fakeGitHub) {
				gh.resolved[firstFinding], gh.failDismiss = v, true
				gh.resolvers = map[int64]string{firstFinding: "maintainer"}
			})
			e.check(t)
		}
		resolved(true)
		e.wantEvents(t, "resolved", "REQUEST_CHANGES", "APPROVE")
		resolved(false)
		if owed, _ := e.st.OwedDismissal(500, "acme/web", 7); owed.Withdraw == "" {
			t.Fatal("the failed withdrawal isn't recorded")
		}
		resolved(true)
		if owed, _ := e.st.OwedDismissal(500, "acme/web", 7); owed != (store.OwedDismissal{}) {
			t.Errorf("owed %+v though the approval holds again", owed)
		}
	})
}
