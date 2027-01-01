package store

import (
	"path/filepath"
	"slices"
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
	if rv.Unfinished() {
		t.Error("a new review is unfinished")
	}
	// A path may hold a newline: it comes back as one path.
	want := []string{"a/b.go", "odd\nname.go", "c.go"}
	rv.Error, rv.Unreviewed = "Partial review: the time limit was reached", want
	rv.SecondLook = []string{"seen\nonce.go"}
	if err := st.UpdateReview(rv); err != nil {
		t.Fatal(err)
	}
	got, err := st.LatestPostedReview(500, "acme/web", 7)
	if err != nil || got == nil || !slices.Equal(got.Unreviewed, want) {
		t.Errorf("latest posted review = %+v (%v), want its unreviewed files %q back", got, err, want)
	}
	if !slices.Equal(got.SecondLook, rv.SecondLook) || !got.Unfinished() {
		t.Errorf("files due a second look = %q, want %q, and the review unfinished", got.SecondLook, rv.SecondLook)
	}
}
