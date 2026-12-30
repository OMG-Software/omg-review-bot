package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OMG-Software/omg-review-bot/internal/diff"
	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// These tests are about when the bot may approve: only a commit whose every
// change was reviewed, that is still the pull request's, and on which none of
// its findings is open, whatever has become of the comments they were posted as.

const (
	seriousFinding = `{"path":"main.go","line":11,"severity":"P2","title":"Division by zero crashes the program","body":"The divisor is a constant zero."}`
	seriousNote    = `{"path":"main.go","line":900,"severity":"P2","title":"The lock is never released","body":"Every later call waits."}`
	fixedPatch     = "@@ -10,3 +10,4 @@ func main() {\n \ta := 1\n+\tb := a / 2\n \treturn"
	firstFinding   = int64(1000) // the ID of the first inline comment the bot posts
)

func approvals(cfg *settings.Settings) {}

// run lets the bot see the PR as it is on GitHub, and does what that makes due.
func (e *reviewEnv) run() {
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
}

// check runs the reply check, which also brings the approval up to date.
func (e *reviewEnv) check(t *testing.T) {
	t.Helper()
	if err := e.b.CheckReplies("acme/web", 7, 500); err != nil {
		t.Fatal(err)
	}
	drain(e.ctx, e.b)
}

// github runs f on the fake GitHub, under its lock.
func (e *reviewEnv) github(f func(gh *fakeGitHub)) {
	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	f(e.gh)
}

// model runs f on the fake model, under its lock.
func (e *reviewEnv) model(f func(lm *fakeLLM)) {
	e.lm.mu.Lock()
	defer e.lm.mu.Unlock()
	f(e.lm)
}

// events lists the events of the reviews posted so far.
func (e *reviewEnv) events() []string {
	var out []string
	e.github(func(gh *fakeGitHub) {
		for _, r := range gh.reviews {
			out = append(out, r.Event)
		}
	})
	return out
}

func (e *reviewEnv) wantEvents(t *testing.T, what string, want ...string) {
	t.Helper()
	if got := e.events(); !slices.Equal(got, want) {
		last := ""
		e.github(func(gh *fakeGitHub) {
			if n := len(gh.reviews); n > 0 {
				last = gh.reviews[n-1].Body
			}
		})
		t.Fatalf("%s: reviews posted = %v, want %v; the last says:\n%s", what, got, want, last)
	}
}

func dropComment(gh *fakeGitHub, id int64) {
	gh.comments = slices.DeleteFunc(gh.comments, func(c map[string]any) bool { return c["id"] == id })
}

func TestDeletedCommentKeepsItsFindingOpen(t *testing.T) {
	e := newReviewEnv(t, reviewOf(seriousFinding), approvals)
	e.run()
	e.wantEvents(t, "first review", "REQUEST_CHANGES")
	e.github(func(gh *fakeGitHub) { dropComment(gh, firstFinding) })
	e.check(t)
	e.wantEvents(t, "after deleting the comment", "REQUEST_CHANGES")
	if len(e.gh.dismissed) != 0 {
		t.Errorf("the change request was lifted: %v", e.gh.dismissed)
	}

	// The next review looks at it again, and posts it again as it still applies.
	e.model(func(lm *fakeLLM) { lm.held = `{"results":[{"id":1,"present":true,"line":11}]}` })
	e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.run()
	e.wantEvents(t, "second review", "REQUEST_CHANGES", "REQUEST_CHANGES")
	if c := e.gh.reviews[1].Comments; len(c) != 1 || !strings.Contains(c[0].Body, "Division by zero crashes the program") || !strings.Contains(c[0].Body, "The divisor is a constant zero.") {
		t.Fatalf("the finding wasn't posted again: %+v", c)
	}

	// Deleted once more, and fixed: nothing is left of it.
	e.github(func(gh *fakeGitHub) { gh.comments = nil })
	e.model(func(lm *fakeLLM) { lm.held = `{"results":[{"id":1,"present":false,"line":0}]}` })
	e.push("ddd444", fixedPatch, e.gh.content, reviewOf(), "2026-01-01T00:20:00Z")
	e.run()
	e.wantEvents(t, "third review", "REQUEST_CHANGES", "REQUEST_CHANGES", "APPROVE")
}

// A finding resolved before its comment was deleted stays resolved.
func TestDeletedCommentOfAResolvedFinding(t *testing.T) {
	e := newReviewEnv(t, reviewOf(seriousFinding, divFinding), approvals)
	e.run()
	n := len(e.gh.comments)
	e.github(func(gh *fakeGitHub) {
		gh.resolvers = map[int64]string{}
		for i := range n {
			gh.resolved[firstFinding+int64(i)] = true
			gh.resolvers[firstFinding+int64(i)] = "maintainer"
		}
	})
	e.check(t)
	e.wantEvents(t, "all resolved", "REQUEST_CHANGES", "APPROVE")
	e.github(func(gh *fakeGitHub) { gh.comments = nil })
	e.check(t)
	if len(e.gh.dismissed) != 0 {
		t.Errorf("deleting resolved comments withdrew %v", e.gh.dismissed)
	}
}

func TestEditedCommentKeepsItsLevel(t *testing.T) {
	e := newReviewEnv(t, reviewOf(seriousFinding), approvals)
	e.run()
	e.check(t) // reads the comment as posted
	e.github(func(gh *fakeGitHub) {
		gh.comments[0]["body"] = "**[P5] NIT** Never mind\n<!-- prbot:finding sev=P5 -->"
	})
	e.check(t)
	e.wantEvents(t, "after editing the comment", "REQUEST_CHANGES")
}

// The same for the text of the bot's review: what it lists is on record.
func TestEditedReviewBodyKeepsItsNotes(t *testing.T) {
	e := newReviewEnv(t, reviewOf(seriousNote), approvals)
	e.run()
	e.github(func(gh *fakeGitHub) { gh.reviewLog[0]["body"] = "<!-- prbot:review notes= -->" })
	e.check(t)
	e.wantEvents(t, "after editing the review", "REQUEST_CHANGES")
}

// A comment missing from a read of the list, while its thread is open, is read
// again, and if it stays missing it counts as open.
func TestCommentMissingFromTheList(t *testing.T) {
	for _, reads := range []int{1, 100} {
		e := newReviewEnv(t, reviewOf(seriousFinding), approvals)
		e.run()
		e.check(t)
		e.github(func(gh *fakeGitHub) { gh.hidden = map[int64]int{firstFinding: reads} })
		e.check(t)
		e.wantEvents(t, fmt.Sprintf("hidden for %d reads", reads), "REQUEST_CHANGES")
		if len(e.gh.dismissed) != 0 {
			t.Errorf("hidden for %d reads: withdrew %v", reads, e.gh.dismissed)
		}
	}
	// Nor does it matter whether the bot had it on record.
	ts := []github.ReviewThread{
		{RootCommentID: 5, RootAuthor: "testbot"}, {RootCommentID: 6, RootAuthor: "alice"},
		{RootCommentID: 7}, {RootCommentID: 8, RootAuthor: "testbot", IsResolved: true},
	}
	if missing, open := unread(nil, nil, ts, botLogin); missing != 0 || open != 2 {
		t.Errorf("unread = %d missing, %d open; want the bot's open thread and the one by nobody", missing, open)
	}
}

func TestNoApprovalWithoutThreadStates(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), approvals)
	e.gh.failThreads = true
	e.run()
	e.wantEvents(t, "threads unreadable", "COMMENT")
	if b := e.gh.reviews[0].Body; !strings.Contains(b, "**Not approved:** I couldn't read which review threads are resolved.") {
		t.Errorf("the review doesn't say why:\n%s", b)
	}
	e.github(func(gh *fakeGitHub) { gh.failThreads = false })
	e.check(t)
	e.wantEvents(t, "threads readable again", "COMMENT", "APPROVE")
}

func TestDismissedApprovalIsNotGivenAgain(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), approvals)
	e.run()
	e.wantEvents(t, "clean review", "APPROVE")
	e.github(func(gh *fakeGitHub) { gh.reviewLog[0]["state"] = "DISMISSED" })
	e.check(t)
	e.check(t)
	e.wantEvents(t, "after the dismissal", "APPROVE")

	// A new review decides anew.
	e.push("ccc333", fixedPatch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.run()
	e.wantEvents(t, "after a push", "APPROVE", "APPROVE")
}

func TestFilesLeftOutHoldBackApproval(t *testing.T) {
	added := func(name string) map[string]any {
		return map[string]any{"filename": name, "status": "added", "additions": 1, "patch": "@@ -0,0 +1 @@\n+package late // " + name}
	}
	e := newReviewEnv(t, reviewOf(), func(cfg *settings.Settings) { cfg.Review.MaxFiles = 1 })
	e.gh.extraFiles = []any{added("late.go")}
	e.run()
	e.wantEvents(t, "past the file limit", "COMMENT")
	b := e.gh.reviews[0].Body
	if !strings.Contains(b, "**Not approved:** 1 changed file(s)") || !strings.Contains(b, "- `late.go (file limit reached)`\n- `go.sum") {
		t.Errorf("the review doesn't name the file first:\n%s", b)
	}
	e.check(t)
	e.wantEvents(t, "a later check", "COMMENT")

	// With room for it, the next review looks at the file, though it didn't change.
	e.cfg.Review.MaxFiles = 10
	if err := settings.Save(e.st, e.cfg); err != nil {
		t.Fatal(err)
	}
	e.push("ccc333", fixedPatch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.model(func(lm *fakeLLM) { lm.prompts = nil })
	e.run()
	e.wantEvents(t, "with the limit raised", "COMMENT", "APPROVE")
	if p := e.lm.prompts["code_review"]; len(p) == 0 || !strings.Contains(p[0], "- late.go: the whole file") {
		t.Errorf("late.go isn't in the scope of the re-review:\n%s", strings.Join(p, "\n"))
	}
}

func TestWhichSkippedFilesHoldBackApproval(t *testing.T) {
	st := settings.Defaults()
	p := buildPlan(st, []github.PRFile{
		{Filename: "old.go", Status: "removed", Patch: "@@ -1 +0,0 @@\n-x"},
		{Filename: "go.sum", Status: "modified", Patch: "@@ -1 +1 @@\n-x\n+y"},
		{Filename: "logo.png", Status: "added", NoDiff: noDiffBinary},
		{Filename: "moved.go", Status: "renamed", NoDiff: noDiffUnchanged},
		{Filename: "tool.exe", Status: "added", NoDiff: noDiffBinary},
		{Filename: "huge.go", Status: "modified", NoDiff: "too large for a diff"},
		{Filename: "huge.png", Status: "modified", NoDiff: "too large for a diff"},
		{Filename: "lost.go", Status: "modified"},
	}, 100_000)
	want := []store.SkippedFile{{Path: "go.sum"}, {Path: "logo.png"}, {Path: "moved.go"},
		{Path: "tool.exe", Holds: true}, {Path: "huge.go", Holds: true}, {Path: "huge.png", Holds: true}, {Path: "lost.go", Holds: true}}
	if !slices.Equal(p.left, want) {
		t.Errorf("left out = %+v\nwant %+v", p.left, want)
	}
	if !strings.HasPrefix(p.skipped[0], "tool.exe") || len(p.skipped) != 8 {
		t.Errorf("listed as %q; want those that hold back approval first", p.skipped)
	}
}

// A hunk too large for one part is split between lines: the model is shown
// every one. A single line that doesn't fit is cut, which the plan says.
func TestLargeHunkIsSplit(t *testing.T) {
	var patch strings.Builder
	patch.WriteString("@@ -0,0 +1,200 @@\n")
	for i := range 200 {
		fmt.Fprintf(&patch, "+line %d of the file\n", i+1)
	}
	st := settings.Defaults()
	p := buildPlan(st, []github.PRFile{{Filename: "big.go", Status: "added", Patch: strings.TrimSuffix(patch.String(), "\n")}}, 1500)
	var text strings.Builder
	for _, bt := range p.batches {
		if len(bt.text) > 1500+1 {
			t.Errorf("a part has %d characters, over the budget", len(bt.text))
		}
		text.WriteString(bt.text)
	}
	for i := range 200 {
		if !strings.Contains(text.String(), fmt.Sprintf("%6d + line %d of the file\n", i+1, i+1)) {
			t.Fatalf("line %d isn't shown", i+1)
		}
	}
	if len(p.left) != 0 {
		t.Errorf("left out: %+v", p.left)
	}

	p = buildPlan(st, []github.PRFile{{Filename: "min.go", Status: "added", Patch: "@@ -0,0 +1,2 @@\n+" + strings.Repeat("x", 5000) + "\n+last"}}, 1500)
	if len(p.left) != 1 || !p.left[0].Holds || p.reviewed != 1 {
		t.Errorf("a line cut short: left out = %+v, reviewed %d", p.left, p.reviewed)
	}
	if len(p.batches) == 0 || !strings.Contains(p.batches[0].text, "the rest of this line is not shown") || !strings.Contains(p.batches[len(p.batches)-1].text, "2 + last") {
		t.Errorf("parts = %+v", p.batches)
	}
}

func TestSerialNotesStayOpenAcrossPushes(t *testing.T) {
	e := newReviewEnv(t, reviewOf(seriousNote), approvals)
	e.run()
	e.wantEvents(t, "a note", "REQUEST_CHANGES")
	e.model(func(lm *fakeLLM) { lm.held = `{"results":[{"id":1,"present":true,"line":900}]}` })
	e.push("ccc333", fixedPatch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.run()
	e.wantEvents(t, "still there", "REQUEST_CHANGES", "REQUEST_CHANGES")
	b := e.gh.reviews[1].Body
	if !strings.Contains(b, "**Still open from an earlier review:**") || !strings.Contains(b, "The lock is never released") || strings.Contains(b, "Every later call waits.") {
		t.Errorf("want the note named, not posted again:\n%s", b)
	}
	e.model(func(lm *fakeLLM) { lm.held = `{"results":[{"id":1,"present":false,"line":0}]}` })
	e.push("ddd444", fixedPatch, e.gh.content, reviewOf(), "2026-01-01T00:20:00Z")
	e.run()
	e.wantEvents(t, "fixed", "REQUEST_CHANGES", "REQUEST_CHANGES", "APPROVE")
}

// A finding made again is posted again if the bot had closed it as fixed, and
// not if someone closed it by hand.
func TestFindingMadeAgain(t *testing.T) {
	for _, by := range []string{"", "maintainer"} {
		e := newReviewEnv(t, reviewOf(seriousFinding), approvals)
		e.run()
		e.github(func(gh *fakeGitHub) {
			gh.resolved[firstFinding] = true
			gh.resolvers = map[int64]string{firstFinding: by}
		})
		e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(seriousFinding), "2026-01-01T00:10:00Z")
		e.run()
		want := []string{"REQUEST_CHANGES", "REQUEST_CHANGES"}
		if by != "" {
			want[1] = "APPROVE"
		}
		e.wantEvents(t, fmt.Sprintf("resolved by %q", by), want...)
	}
}

func TestDuplicateAtAMoreSevereLevel(t *testing.T) {
	st := settings.Defaults() // P3 holds back approval
	line := 11
	mine := func(sev string) []github.ReviewComment {
		return []github.ReviewComment{{Path: "a.go", Line: &line, Body: commentBody(finding{Severity: sev, Title: "Unchecked error from Close", Body: "x"})}}
	}
	for _, c := range []struct {
		posted, again string
		want          bool
	}{{"P2", "P2", true}, {"P5", "P1", false}, {"P5", "P4", true}, {"P3", "P1", true}, {"P2", "P5", true}} {
		f := finding{Path: "a.go", Line: 12, Severity: c.again, Title: "Unchecked error from Close"}
		if got := isDuplicate(st, f, mine(c.posted)); got != c.want {
			t.Errorf("%s made again at %s: duplicate = %v, want %v", c.posted, c.again, got, c.want)
		}
	}
}

func TestPathsWithBlanksAndBackticks(t *testing.T) {
	files := map[string]*diff.File{"a.go ": {}, "`b.go`": {}, "c.go": {}, "c.go ": {}, "dir/d.go": {}}
	for in, want := range map[string]string{
		"a.go ": "a.go ", "a.go": "a.go ", "`a.go`": "a.go ", "`b.go`": "`b.go`", "b.go": "`b.go`",
		"c.go": "c.go", "c.go ": "c.go ", "d.go": "dir/d.go", "zzz.go": "zzz.go",
	} {
		if got := matchPath(files, in); got != want {
			t.Errorf("matchPath(%q) = %q, want %q", in, got, want)
		}
		f, ok := placeRepoPath(map[string]bool{"e.go ": true}, true, plan{files: files}, finding{Path: in})
		if f.Path != want || ok != (in != "zzz.go") {
			t.Errorf("placeRepoPath(%q) = %q, %v; want %q", in, f.Path, ok, want)
		}
	}
	if got := matchPath(map[string]*diff.File{"x.go  ": {}, "x.go ": {}}, "x.go"); got != "x.go " {
		t.Errorf("with two names that read alike: %q", got)
	}
	if f, ok := placeRepoPath(map[string]bool{"e.go ": true}, true, plan{files: files}, finding{Path: "e.go"}); f.Path != "e.go " || !ok {
		t.Errorf("a repository file: %q, %v", f.Path, ok)
	}
}

// A push of a commit that doesn't descend from the reviewed one is reviewed
// whole: a comparison of the two leaves changes out.
func TestForcePushIsReviewedWhole(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), approvals)
	e.run()
	e.github(func(gh *fakeGitHub) {
		gh.notAncestor = map[string]bool{"aaa111": true}
		gh.compareFiles = []any{}
	})
	e.push("ccc333", fixedPatch, e.gh.content, reviewOf(seriousFinding), "2026-01-01T00:10:00Z")
	e.run()
	e.wantEvents(t, "after the force push", "APPROVE", "REQUEST_CHANGES")
}

func TestNewBaseBranchNeedsANewReview(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), approvals)
	e.run()
	e.wantEvents(t, "clean review", "APPROVE")

	e.github(func(gh *fakeGitHub) { gh.updatedAt = "2026-01-01T00:05:00Z" })
	e.run()
	e.wantEvents(t, "another edit", "APPROVE")

	e.github(func(gh *fakeGitHub) { gh.base, gh.updatedAt = "release", "2026-01-01T00:10:00Z" })
	e.model(func(lm *fakeLLM) { lm.review, lm.prompts = reviewOf(seriousFinding), nil })
	e.run()
	if len(e.gh.dismissed) != 1 {
		t.Errorf("dismissed = %v, want the approval against the earlier base", e.gh.dismissed)
	}
	e.wantEvents(t, "moved to another base", "APPROVE", "REQUEST_CHANGES")
	if p := strings.Join(e.lm.prompts["code_review"], "\n"); strings.Contains(p, "changed since") {
		t.Errorf("the review against the new base is a re-review of what changed:\n%s", p)
	}
}

// The list of files is read again if the pull request changed under it, and
// a list that may be another commit's is never used.
func TestFileListOfAnotherCommit(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), approvals)
	reads := 0
	e.gh.onFiles = func() { // pushed away and back while the first list is read
		if reads++; reads == 1 {
			e.gh.updatedAt = "2026-01-01T00:00:09Z"
		}
	}
	e.run()
	e.wantEvents(t, "pushed away and back", "APPROVE")
	if reads != 2 {
		t.Errorf("the files were listed %d times, want 2", reads)
	}

	e = newReviewEnv(t, reviewOf(), approvals)
	e.gh.onFiles = func() { e.gh.onFiles, e.gh.head, e.gh.updatedAt = nil, "ccc333", "2026-01-01T00:00:09Z" }
	e.run()
	e.wantEvents(t, "pushed", []string(nil)...)
	e.run()
	e.wantEvents(t, "the new commit", "APPROVE")
	if got := e.gh.reviews[0].CommitID; got != "ccc333" {
		t.Errorf("reviewed %s, want ccc333", got)
	}
}

// A push while the review is being made, which the bot hasn't been told of.
func TestOldCommitIsNotApproved(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), approvals)
	e.lm.seen = func(kind string, _ bool) {
		if kind == "code_review" {
			e.github(func(gh *fakeGitHub) { gh.head, gh.updatedAt = "ccc333", "2026-01-01T00:10:00Z" })
		}
	}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if ev := e.events(); len(ev) == 0 || ev[0] != "COMMENT" || !strings.Contains(e.gh.reviews[0].Body, "a newer commit was pushed") {
		t.Fatalf("reviews = %v, want the first to be a comment that says why", ev)
	}
}

// At the review limit, an approval of an earlier commit doesn't stand for the
// pushes that aren't reviewed.
func TestApprovalWithdrawnAtTheReviewLimit(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), func(cfg *settings.Settings) { cfg.Review.MaxRounds = settings.MinRounds })
	for i := range settings.MinRounds {
		if i > 0 {
			e.push(fmt.Sprintf("ccc%03d", i), fixedPatch, e.gh.content, reviewOf(), fmt.Sprintf("2026-01-01T00:%02d:00Z", 10+i))
		}
		e.run()
	}
	if ev := e.events(); len(ev) != settings.MinRounds || ev[len(ev)-1] != "APPROVE" {
		t.Fatalf("reviews = %v", ev)
	}
	before := len(e.gh.dismissed)
	e.push("eee555", fixedPatch, e.gh.content, reviewOf(), "2026-01-01T01:00:00Z")
	e.run()
	if len(e.gh.dismissed) == before {
		t.Error("the approval of the earlier commit stands")
	}
}

func TestWhoMaySettleAFinding(t *testing.T) {
	for _, c := range []struct {
		perm    string
		level   string // the finding's
		resolve bool
	}{{"read", "P2", false}, {"write", "P2", true}, {"admin", "P2", true}, {"502", "P2", false}, {"read", "P5", true}} {
		t.Run(c.perm+" "+c.level, func(t *testing.T) {
			e := newReviewEnv(t, reviewOf(strings.Replace(seriousFinding, `"P2"`, `"`+c.level+`"`, 1)), approvals)
			e.run()
			before := e.events()
			e.github(func(gh *fakeGitHub) {
				gh.perms = map[string]string{"alice": c.perm}
				gh.comments = append(gh.comments, map[string]any{"id": int64(901), "in_reply_to_id": firstFinding,
					"user": map[string]any{"login": "alice", "type": "User"}, "body": "This can't happen.",
					"path": "main.go", "line": 11, "created_at": time.Now().Add(time.Minute).Format(time.RFC3339)})
			})
			e.model(func(lm *fakeLLM) { lm.thread = `{"reply":"Thanks, agreed.","resolved":true}` })
			e.check(t)
			if got := len(e.gh.resolves) == 1; got != c.resolve {
				t.Errorf("resolved = %v, want %v", e.gh.resolves, c.resolve)
			}
			if len(e.gh.replies) != 1 || strings.HasSuffix(e.gh.replies[0], settleNote) == c.resolve {
				t.Errorf("replies = %q", e.gh.replies)
			}
			if !c.resolve && len(e.events()) != len(before) {
				t.Errorf("reviews = %v after a reply that settles nothing", e.events())
			}
			if _, owed, _ := e.st.Get(reopenOwedKey(firstFinding)); owed {
				t.Error("a reopen is still owed")
			}
		})
	}
}

// A check of a file too large to show doesn't close a finding on what it
// didn't see.
func TestFixCheckOfAnExcerpt(t *testing.T) {
	lines := make([]string, 2000)
	for i := range lines {
		lines[i] = fmt.Sprintf("x%d := compute(%d)", i+1, i+1)
	}
	lines[1499] = "\tresult := total / count"
	content := strings.Join(lines, "\n") + "\n"
	v := viewFile(content, []int{100, 700}, 6000)
	if v.whole || !v.shows(100) || !v.shows(700) || len(v.text) > 6000 {
		t.Fatalf("view: whole %v, shows %v, %d characters", v.whole, v.shown, len(v.text))
	}
	if d := v.describe(); !strings.HasPrefix(d, "EXCERPT of the current file, which has 2000 lines") {
		t.Errorf("described as %q", d)
	}
	for _, c := range []struct {
		line int
		code string
		sure bool
	}{{100, "return nil, errGone", true}, {100, "}", true}, {100, "", true}, {1500, "", false}, {0, "", false}, {5000, "", false},
		{100, "result := total / count", false}, {5001, "", false}} {
		if why := v.unsure(c.line, c.code); (why == "") != c.sure {
			t.Errorf("unsure(%d, %q) = %q", c.line, c.code, why)
		}
	}
	if whole := viewFile("a\nb\n", []int{9}, 6000); !whole.whole || whole.unsure(9, "zz") != "" {
		t.Error("a whole file is sure")
	}
	// However many lines are asked for, each is shown if there's room for them at all.
	around := []int{}
	for l := 1; l < 2000; l += 40 {
		around = append(around, l)
	}
	v = viewFile(content, around, 6000)
	for _, l := range around {
		if !v.shows(l) {
			t.Errorf("line %d isn't shown", l)
		}
	}
	if got := hunkLine("@@ -1,2 +1,3 @@\n x\n+\tresult := total / count"); got != "\tresult := total / count" {
		t.Errorf("hunkLine = %q", got)
	}
}

// GitHub lists at most 3,000 files. A file missing from a list that long may
// still be in the pull request.
func TestCutListOfFiles(t *testing.T) {
	e := newReviewEnv(t, reviewOf(seriousFinding), approvals)
	e.run()
	e.github(func(gh *fakeGitHub) {
		gh.noMain = true
		gh.extraFiles = []any{map[string]any{"filename": "a.go", "status": "added", "patch": "@@ -0,0 +1 @@\n+package a"}}
		for i := range 3000 {
			gh.extraFiles = append(gh.extraFiles, map[string]any{"filename": fmt.Sprintf("vendor/f%d.go", i), "status": "added", "patch": "@@ -0,0 +1 @@\n+x"})
		}
	})
	e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.run()
	if len(e.gh.resolves) != 0 {
		t.Errorf("closed %v because its file isn't listed", e.gh.resolves)
	}
	e.wantEvents(t, "a cut list", "REQUEST_CHANGES", "REQUEST_CHANGES")
	s := prFileStatus(make([]github.PRFile, 3000))
	if _, inPR, keep := s.place(finding{Path: "x.go"}, map[string]bool{}, nil); inPR || !keep {
		t.Errorf("a held finding: in the PR %v, kept %v; want it kept", inPR, keep)
	}
}

// What goes into a review's body is inert, and GitHub takes it.
func TestReviewBodyIsInertAndFits(t *testing.T) {
	evil := "x`![a](https://evil.example/p)`@acme/admins"
	ri := reviewInfo{head: "aaa111", model: "m `@alice`", skill: "s`pr`bot:x",
		held:  []finding{{Path: evil, Line: 2, Severity: "P2", Title: "t"}, {Path: "pkg/ok.go", Line: 2, Severity: "P3", Title: "t"}},
		still: []finding{{Path: evil, Line: 3, Severity: "P2", Title: "t"}}}
	for range 20 {
		ri.notes = append(ri.notes, finding{Path: "a.go", Line: 1, Severity: "P1", Title: "Long", Body: strings.Repeat("y", maxModelBody)})
	}
	for i := range 500 {
		ri.plan.skipped = append(ri.plan.skipped, fmt.Sprintf("%s%d (ignored by pattern)", strings.Repeat("dir/", 40), i))
	}
	body, _ := reviewBody(ri)
	if len(body) > 65_000 {
		t.Errorf("the body has %d characters", len(body))
	}
	for _, bad := range []string{"![", "@acme", "@alice", "prbot:x"} {
		if strings.Contains(body, bad) {
			t.Errorf("the body contains %q", bad)
		}
	}
	if !strings.Contains(body, "- `pkg/ok.go:2` ") {
		t.Error("a plain path isn't shown as it is")
	}
	if sevs, ok := noteSeverities(body); !ok || len(sevs) != 23 {
		t.Errorf("the marker has %d levels (%v), want the 20 notes, 2 held and 1 still open", len(sevs), ok)
	}
}

// A finding that the fix check closes and the same review makes again is
// open: the two disagree, and it's posted again.
func TestFindingMadeAgainByTheReviewThatClosedIt(t *testing.T) {
	e := newReviewEnv(t, reviewOf(seriousFinding), approvals)
	e.run()
	e.model(func(lm *fakeLLM) {
		lm.verify = fmt.Sprintf(`{"results":[{"id":%d,"fixed":true,"reason":"The divisor is checked."}]}`, firstFinding)
	})
	e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(seriousFinding), "2026-01-01T00:10:00Z")
	e.run()
	if len(e.gh.resolves) != 1 {
		t.Fatalf("resolved %v, want the thread the check closed", e.gh.resolves)
	}
	e.wantEvents(t, "made again", "REQUEST_CHANGES", "REQUEST_CHANGES")
}

// A review of a list of files that GitHub cut short says so for good: no
// later check approves its commit, and the next review looks at everything.
func TestCutListIsRemembered(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), approvals)
	e.github(func(gh *fakeGitHub) {
		for i := range 3000 {
			gh.extraFiles = append(gh.extraFiles, map[string]any{"filename": fmt.Sprintf("vendor/f%d.go", i), "status": "added", "patch": "@@ -0,0 +1 @@\n+x"})
		}
	})
	e.run()
	e.check(t)
	e.wantEvents(t, "a cut list", "COMMENT")

	e.github(func(gh *fakeGitHub) {
		gh.extraFiles = []any{map[string]any{"filename": "unseen.go", "status": "added", "patch": "@@ -0,0 +1 @@\n+package unseen"}}
		gh.compareFiles = []any{}
	})
	e.model(func(lm *fakeLLM) { lm.prompts = nil })
	e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.run()
	e.wantEvents(t, "a whole list", "COMMENT", "APPROVE")
	if p := strings.Join(e.lm.prompts["code_review"], "\n"); !strings.Contains(p, "package unseen") {
		t.Errorf("unseen.go wasn't reviewed:\n%s", p)
	}
}

// After a force push, a note can't be compared with the commit it was made on.
// It must not stay for that reason alone.
func TestNotesAfterAForcePush(t *testing.T) {
	other := `{"path":"other.go","line":900,"severity":"P2","title":"The lock is never released","body":"Every later call waits."}`
	e := newReviewEnv(t, reviewOf(other), approvals)
	e.gh.extraFiles = []any{map[string]any{"filename": "other.go", "status": "added", "patch": "@@ -0,0 +1 @@\n+package other"}}
	e.gh.fileAt = map[string]string{"aaa111:other.go": "package other\n"}
	e.run()
	e.wantEvents(t, "a note", "REQUEST_CHANGES")
	e.github(func(gh *fakeGitHub) {
		gh.extraFiles = nil // the PR has no such file any more
		gh.notAncestor = map[string]bool{"aaa111": true}
	})
	e.push("ccc333", fixedPatch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.run()
	e.wantEvents(t, "its file is gone", "REQUEST_CHANGES", "APPROVE")
}

// The approval of an earlier commit is withdrawn when the new one can't be
// reviewed at all.
func TestApprovalAndACommitWithNothingToReview(t *testing.T) {
	for _, c := range []struct {
		name string
		want int // approvals withdrawn
	}{{"tool.exe", 1}, {"logo.png", 0}} {
		e := newReviewEnv(t, reviewOf(), approvals)
		e.run()
		e.wantEvents(t, "clean review", "APPROVE")
		e.github(func(gh *fakeGitHub) {
			gh.noMain = true
			gh.extraFiles = []any{map[string]any{"filename": c.name, "status": "added"}}
			gh.fileAt = map[string]string{"ccc333:" + c.name: "\x00\x01\x02"}
		})
		e.push("ccc333", "", e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
		e.run()
		e.wantEvents(t, c.name, "APPROVE")
		if len(e.gh.dismissed) != c.want {
			t.Errorf("%s: withdrew %v, want %d", c.name, e.gh.dismissed, c.want)
		}
	}
}

func TestApprovalWithdrawnWhenReviewsFail(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), approvals)
	e.run()
	pr, _ := e.st.GetPR("acme/web", 7)
	pr.HeadSHA, pr.Status = "ccc333", "error"
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	e.check(t)
	if len(e.gh.dismissed) != 1 {
		t.Errorf("withdrew %v, want the approval of the earlier commit", e.gh.dismissed)
	}
}

// Reviews stored before the bot recorded their base branch and what they left
// out: they give no approval, and the next review looks at everything.
func TestReviewsFromAnEarlierVersion(t *testing.T) {
	e := newReviewEnv(t, reviewOf(divFinding), approvals)
	e.run()
	rv, err := e.st.LatestPostedReview(500, "acme/web", 7)
	if err != nil || rv == nil {
		t.Fatal(rv, err)
	}
	rv.BaseRef, rv.Skipped = "", nil
	if err := e.st.UpdateReview(rv); err != nil {
		t.Fatal(err)
	}
	e.github(func(gh *fakeGitHub) {
		gh.resolved[firstFinding] = true
		gh.resolvers = map[int64]string{firstFinding: "maintainer"}
	})
	e.check(t)
	e.wantEvents(t, "resolved by hand", "REQUEST_CHANGES")
	e.github(func(gh *fakeGitHub) { gh.compareFiles = []any{} })
	e.model(func(lm *fakeLLM) { lm.prompts = nil })
	e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.run()
	e.wantEvents(t, "the next review", "REQUEST_CHANGES", "APPROVE")
	if len(e.lm.prompts["code_review"]) == 0 {
		t.Error("the next review didn't look at the code")
	}
}

// A serious note that names no file, or one that isn't there, stays until a
// review of everything doesn't make it again. One asked for by hand also
// judges the other notes afresh.
func TestNotesThatNoCheckCanClear(t *testing.T) {
	for _, path := range []string{"", "nosuch.go", "main.go"} {
		t.Run(path, func(t *testing.T) {
			e := newReviewEnv(t, reviewOf(strings.Replace(seriousNote, "main.go", path, 1)), approvals)
			e.run()
			e.wantEvents(t, "a note", "REQUEST_CHANGES")
			e.model(func(lm *fakeLLM) { lm.held = `{"results":[{"id":1,"present":true,"line":900}]}` })
			e.push("ccc333", fixedPatch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
			e.run()
			e.wantEvents(t, "after a push", "REQUEST_CHANGES", "REQUEST_CHANGES")
			if err := e.b.ReviewNow("acme/web", 7, 500); err != nil {
				t.Fatal(err)
			}
			drain(e.ctx, e.b)
			e.wantEvents(t, "asked for by hand", "REQUEST_CHANGES", "REQUEST_CHANGES", "APPROVE")
		})
	}
}

// A review that reached GitHub just before the bot stopped is taken as posted
// with what it left out, so a file it couldn't show still holds back approval.
func TestReviewTakenAfterAStopKeepsWhatItLeftOut(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), func(cfg *settings.Settings) { cfg.Review.MaxFiles = 1 })
	e.gh.extraFiles = []any{map[string]any{"filename": "late.go", "status": "added", "additions": 1, "patch": "@@ -0,0 +1 @@\n+package late"}}
	var atPost store.Review
	e.gh.onReview = func() { atPost = lastReview(t, e.st) }
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if atPost.Status != store.ReviewPosting || holding(atPost.Skipped) != 1 || atPost.BaseRef == "" {
		t.Fatalf("recorded before posting: %s, left out %+v, base %q", atPost.Status, atPost.Skipped, atPost.BaseRef)
	}
	if err := e.st.UpdateReview(&atPost); err != nil {
		t.Fatal(err)
	}
	pr, _ := e.st.GetPR("acme/web", 7)
	if err := e.st.EndInterruptedReviews(); err != nil { // as a start of the bot does
		t.Fatal(err)
	}
	if covered, err := e.b.confirmPosted(e.ctx, e.cfg, pr); err != nil || !covered {
		t.Fatalf("covered = %v, %v", covered, err)
	}
	pr, _ = e.st.GetPR("acme/web", 7)
	app, err := e.b.getApp(e.ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.b.syncApproval(e.ctx, e.cfg, app.Installation(pr.InstallationID), pr, e.b.BotLogin()); err != nil {
		t.Fatal(err)
	}
	for _, r := range e.gh.reviews {
		if r.Event == "APPROVE" {
			t.Errorf("approved with a file left out: %s", r.Body)
		}
	}
}

// A file is read by the exact name the repository has for it, and what a
// reader wouldn't see in its lines is shown.
func TestToolsReadExactNamesAndShowHiddenCharacters(t *testing.T) {
	ctx := context.Background()
	rt := cachedTools(map[string]string{"a.go": "plain\n", " a.go ": "x\u202ey\n"}, nil, false)
	rt.cache.trees["h"] = toolTree{paths: []string{"a.go", " a.go "}, sizes: map[string]int{"a.go": 6, " a.go ": 6}}
	if out := rt.readFile(ctx, "h", " a.go ", 1, 0, 1000); !strings.Contains(out, `x\u{202E}y`) {
		t.Errorf("read of a name with blanks = %q", out)
	}
	if out := rt.readFile(ctx, "h", "./a.go ", 1, 0, 1000); !strings.Contains(out, "plain") {
		t.Errorf("read of an untidy name = %q", out)
	}
	if out := rt.search(ctx, "h", "^x", ""); !strings.Contains(out, `x\u{202E}y`) {
		t.Errorf("search = %q", out)
	}
}

// With several people answered at once, all of them must be able to settle it:
// the model may have agreed with the one who can't.
func TestEveryoneAnsweredMustBeAbleToSettle(t *testing.T) {
	for _, c := range []struct {
		perms   map[string]string
		resolve bool
	}{
		{map[string]string{"alice": "write", "bob": "read"}, false},
		{map[string]string{"alice": "read", "bob": "write"}, false},
		{map[string]string{"alice": "write", "bob": "admin"}, true},
	} {
		t.Run(fmt.Sprint(c.perms), func(t *testing.T) {
			e := newReviewEnv(t, reviewOf(seriousFinding), approvals)
			e.run()
			e.github(func(gh *fakeGitHub) {
				gh.perms = c.perms
				for i, who := range []string{"alice", "bob"} {
					gh.comments = append(gh.comments, map[string]any{"id": int64(901 + i), "in_reply_to_id": firstFinding,
						"user": map[string]any{"login": who, "type": "User"}, "body": "This can't happen.",
						"path": "main.go", "line": 11, "created_at": time.Now().Add(time.Duration(i+1) * time.Minute).Format(time.RFC3339)})
				}
			})
			e.model(func(lm *fakeLLM) { lm.thread = `{"reply":"Thanks, agreed.","resolved":true}` })
			e.check(t)
			if got := len(e.gh.resolves) == 1; got != c.resolve || len(e.gh.replies) != 1 {
				t.Errorf("resolved = %v with replies %q, want %v", e.gh.resolves, e.gh.replies, c.resolve)
			}
		})
	}
}

// That findings can't be found on GitHub is logged once, not at every check.
func TestMissingFindingsLoggedOnce(t *testing.T) {
	e := newReviewEnv(t, reviewOf(seriousFinding), approvals)
	e.run()
	e.github(func(gh *fakeGitHub) { gh.comments = nil })
	for range 3 {
		e.check(t)
	}
	acts, err := e.st.RecentActivity(store.AllAccounts, 300, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, a := range acts {
		if strings.Contains(a.Message, "can't be found on GitHub") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("logged %d times, want once", n)
	}
}

// Every prompt that comes with code says what the escapes in it are.
func TestPromptsExplainEscapes(t *testing.T) {
	for name, p := range map[string]string{
		"review":  reviewSystemPrompt("s", "text", true),
		"thread":  threadSystemPrompt("s", "text", ""),
		"mention": mentionSystemPrompt("s", "text", ""),
		"verify":  verifySystemPrompt,
		"held":    heldSystemPrompt,
	} {
		if !strings.Contains(p, `as escapes: \r for a carriage return, and \u{202E}`) || strings.Contains(p, "%!") {
			t.Errorf("the %s prompt doesn't explain them:\n%s", name, p)
		}
	}
}

// Notes that a review's text has no room for stay for the next review, which
// posts them.
func TestNotesThatDontFitArePostedNextTime(t *testing.T) {
	var notes []string
	const n = 8
	for i := range n {
		notes = append(notes, fmt.Sprintf(`{"path":"main.go","line":%d,"severity":"P2","title":"Problem %d","body":"Body %d. %s"}`, 900+i, i, i, strings.Repeat("y", 11_000)))
	}
	e := newReviewEnv(t, reviewOf(notes...), approvals)
	posted := func() (n int) {
		body := e.gh.reviews[len(e.gh.reviews)-1].Body
		for i := range notes {
			if strings.Contains(body, fmt.Sprintf("Body %d. y", i)) {
				n++
			}
		}
		return n
	}
	e.run()
	first := posted()
	var held []finding
	data, _, _ := e.st.HeldFindings(500, "acme/web", 7)
	if err := json.Unmarshal([]byte(data), &held); err != nil {
		t.Fatal(err)
	}
	waiting := 0
	for _, f := range held {
		if !f.Posted {
			waiting++
		}
	}
	if first == 0 || first == n || len(held) != n || waiting != n-first {
		t.Fatalf("%d of %d posted, %d held with %d still to be posted", first, n, len(held), waiting)
	}
	if r := lastReview(t, e.st); r.Notes != first || r.Sev[1] != first {
		t.Errorf("recorded %d notes and %v by level, want the %d posted", r.Notes, r.Sev, first)
	}
	var present []string
	for i := range n {
		present = append(present, fmt.Sprintf(`{"id":%d,"present":true,"line":%d}`, i+1, 900+i))
	}
	e.model(func(lm *fakeLLM) { lm.held = `{"results":[` + strings.Join(present, ",") + `]}` })
	e.push("ccc333", fixedPatch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.run()
	if got := posted(); got != n-first {
		t.Errorf("the next review posted %d, want the %d left out", got, n-first)
	}
}

// Findings listed in the review's text are told apart by their whole path and
// line, however long, and the text still fits.
func TestLongPathsInTheReviewBody(t *testing.T) {
	long := strings.Repeat("deep/", 60)
	body, _ := reviewBody(reviewInfo{held: []finding{{Path: long + "a.go", Line: 12, Severity: "P2", Title: "t"}, {Path: long + "b.go", Line: 34, Severity: "P2", Title: "t"}},
		notes: []finding{{Path: long + "c.go", Line: 56, Severity: "P2", Title: "t", Body: "b"}}})
	for _, want := range []string{"`" + long + "a.go:12`", "`" + long + "b.go:34`", "`" + long + "c.go:56`"} {
		if !strings.Contains(body, want) {
			t.Errorf("the body lacks %s:\n%s", want, body)
		}
	}
	ri := reviewInfo{summary: strings.Repeat("s", 4000)}
	for i := range 30 {
		f := finding{Path: strings.Repeat("é/", 1300) + fmt.Sprint(i) + ".go", Line: 7, Severity: "P2", Title: "t"}
		ri.held, ri.still = append(ri.held, f), append(ri.still, f)
	}
	for i := range 500 {
		ri.plan.skipped = append(ri.plan.skipped, fmt.Sprintf("%s%d (ignored by pattern)", strings.Repeat("dir/", 60), i))
	}
	body, _ = reviewBody(ri)
	if len(body) > 65_000 || !utf8.ValidString(body) || !strings.Contains(body, "/0.go:7`") || !strings.Contains(body, "- …and ") {
		t.Errorf("a body of %d characters:\n%.3000s", len(body), body)
	}
}
