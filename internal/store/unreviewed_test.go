package store

import (
	"path/filepath"
	"testing"
)

// A partial review keeps the files it did not reach, and a whole review has none.
func TestReviewUnreviewedFiles(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	id, err := st.CreateReview(&Review{Repo: "acme/web", Number: 7, Status: "posted", AccountID: 500})
	if err != nil {
		t.Fatal(err)
	}
	rv, _ := st.GetReview(id)
	if len(rv.Unreviewed) != 0 {
		t.Fatalf("a new review has unreviewed files %v", rv.Unreviewed)
	}
	rv.Error, rv.Unreviewed = "Partial review: the time limit was reached", []string{"a/b.go", "c.go"}
	if err := st.UpdateReview(rv); err != nil {
		t.Fatal(err)
	}
	got, err := st.LatestPostedReview(500, "acme/web", 7)
	if err != nil || got == nil || len(got.Unreviewed) != 2 || got.Unreviewed[0] != "a/b.go" || got.Unreviewed[1] != "c.go" {
		t.Errorf("latest posted review = %+v (%v), want its two unreviewed files back", got, err)
	}
}
