package bot

import (
	"testing"

	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// Queuing the baseline PRs changes nothing on GitHub, so the run loop is told
// to look for due reviews, and not to poll GitHub first.
func TestReviewBaselinesDoesNotPoll(t *testing.T) {
	b := newProgressBot(t)
	if err := b.store.UpsertRepo(100, 10, 500, "acme/web", true); err != nil {
		t.Fatal(err)
	}
	pr := store.PR{Repo: "acme/web", Number: 7, AccountID: 500, Open: true, HeadSHA: "aaa111", ReviewedSHA: "aaa111", Status: "baseline"}
	if err := b.store.SavePR(&pr); err != nil {
		t.Fatal(err)
	}
	if n, err := b.ReviewBaselines(500); err != nil || n != 1 {
		t.Fatalf("ReviewBaselines = %d, %v, want 1", n, err)
	}
	if len(b.kick) != 1 {
		t.Error("the run loop wasn't told to look for due reviews")
	}
	if len(b.wake) != 0 {
		t.Error("the reviews wait for a poll of GitHub")
	}
}
