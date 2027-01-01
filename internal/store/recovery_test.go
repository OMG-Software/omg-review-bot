package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// At start, a review that was running has failed, and one that was being
// posted counts as posted until it's known.
func TestEndInterruptedReviews(t *testing.T) {
	st := openTest(t)
	now := time.Now().Unix()
	for n, status := range map[int]string{1: "running", 2: ReviewPosting, 3: "posted", 4: "error"} {
		if _, err := st.CreateReview(&Review{AccountID: 500, Repo: "acme/web", Number: n, Status: status, StartedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.EndInterruptedReviews(); err != nil {
		t.Fatal(err)
	}
	for n, want := range map[int]string{1: "error", 2: ReviewUnconfirmed, 3: "posted", 4: "error"} {
		rs, err := st.ListReviews(500, "acme/web", n, 1)
		if err != nil || len(rs) != 1 || rs[0].Status != want {
			t.Errorf("#%d = %+v, %v; want %s", n, rs, err, want)
		}
	}
	if u, err := st.DailyReviewUsage(500, now-10, now); err != nil || u.Posted != 2 {
		t.Errorf("%d reviews counted today (%v), want 2", u.Posted, err)
	}
	if r, err := st.UnconfirmedReview(500, "acme/web", 2); err != nil || r == nil {
		t.Errorf("unconfirmed review of #2 = %v, %v", r, err)
	}
	if r, err := st.UnconfirmedReview(500, "acme/web", 3); err != nil || r != nil {
		t.Errorf("unconfirmed review of #3 = %v, %v", r, err)
	}
}

// Marks of pull requests that aren't due a review any more are dropped.
func TestForgetSettledInterruptions(t *testing.T) {
	st := openTest(t)
	for n, pr := range map[int]PR{1: {Open: true, Status: "pending"}, 2: {Open: true, Status: "reviewed"}, 3: {Status: "pending"}} {
		pr.Repo, pr.Number = "acme/web", n
		if err := st.SavePR(&pr); err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n <= 4; n++ { // 4 isn't tracked at all
		if err := st.SetInterrupted("acme/web", n, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.ForgetSettledInterruptions(); err != nil {
		t.Fatal(err)
	}
	if got, err := st.InterruptedReviews(); err != nil || len(got) != 1 || !got[PRKey{"acme/web", 1}] {
		t.Errorf("marks = %v, %v; want only #1's", got, err)
	}
}

// A repository moved to another organization is watched there if that's the
// default for new ones. One that stays keeps its own setting.
func TestMovedRepoFollowsTheDefault(t *testing.T) {
	st := openTest(t)
	enabled := func(account int64) bool {
		t.Helper()
		rs, err := st.ListRepos(account)
		if err != nil || len(rs) != 1 {
			t.Fatalf("repositories of %d = %+v, %v", account, rs, err)
		}
		return rs[0].Enabled
	}
	put := func(account int64, name string, on bool) {
		t.Helper()
		if err := st.UpsertRepo(100, account/50, account, name, on); err != nil {
			t.Fatal(err)
		}
	}
	put(500, "acme/web", true)
	put(500, "acme/site", false) // renamed, with a new default
	if !enabled(500) {
		t.Error("a renamed repository lost its setting")
	}
	put(600, "beta/web", false)
	if enabled(600) {
		t.Error("a repository moved to an organization that doesn't watch new ones is watched")
	}
	if _, err := st.SetRepoEnabled(100, AllAccounts, true); err != nil {
		t.Fatal(err)
	}
	put(600, "beta/web", false)
	if !enabled(600) {
		t.Error("the new organization's own choice wasn't kept")
	}
}

// A comment whose record can't be read isn't answered.
func TestUnreadableCommentCountsAsHandled(t *testing.T) {
	st := openTest(t)
	if st.IsHandled(1) {
		t.Error("a new comment counts as handled")
	}
	_ = st.Close()
	if !st.IsHandled(1) {
		t.Error("a comment that can't be looked up counts as new")
	}
}

// A verdict recorded again doesn't lose that the bot has withdrawn it.
func TestVerdictStaysWithdrawn(t *testing.T) {
	st := openTest(t)
	if err := errors.Join(st.AddVerdict(500, "acme/web", 7, 501, "APPROVE"),
		st.SetVerdictWithdrawn(500, "acme/web", 7, 501, "APPROVE", true),
		st.AddVerdict(500, "acme/web", 7, 501, "APPROVE")); err != nil {
		t.Fatal(err)
	}
	if vs, err := st.Verdicts(500, "acme/web", 7); err != nil || !vs[501].Withdrawn {
		t.Errorf("verdicts = %+v, %v; want it withdrawn", vs, err)
	}
}
