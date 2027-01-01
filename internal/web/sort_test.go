package web

import (
	"database/sql"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/OMG-Software/omg-review-bot/internal/store"
)

func TestReviewsSortAndLevelFilter(t *testing.T) {
	s := newTestSite(t)
	s.seedOrgs()
	first := int64(0)
	add := func(acct int64, p1 int, detailed bool) {
		t.Helper()
		r := store.Review{AccountID: acct, Repo: "acme/sorted", Number: 1, Status: "running"}
		id, err := s.st.CreateReview(&r)
		if err != nil {
			t.Fatal(err)
		}
		if first == 0 {
			first = id
		}
		r.ID, r.Status, r.Sev[0] = id, "posted", p1
		if err := s.st.UpdateReview(&r); err != nil {
			t.Fatal(err)
		}
		if !detailed {
			db, err := sql.Open("sqlite", s.db)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`UPDATE reviews SET detailed=0 WHERE id=?`, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	add(acmeID, 2, true)
	add(acmeID, 0, false) // from before levels were recorded
	add(acmeID, 10, true)
	add(acmeID, 0, true)
	add(otherID, 99, true)
	for range 50 { // a second page
		add(acmeID, 1, true)
	}
	s.signIn()
	ids := func(query string) (out []int64, body string) {
		t.Helper()
		code, body, _ := s.get("/orgs/acme/reviews?repo=acme%2Fsorted" + query)
		if code != http.StatusOK {
			t.Fatalf("%s = %d", query, code)
		}
		for _, m := range regexp.MustCompile(`<a href="/reviews/(\d+)">\d`).FindAllStringSubmatch(body, -1) {
			var id int64
			fmt.Sscan(m[1], &id)
			out = append(out, id-first)
		}
		return out, body
	}

	got, body := ids("&sort=p1")
	if len(got) != 50 || got[0] != 2 || got[1] != 0 || got[2] != 54 {
		t.Errorf("most P1s first = %v", got)
	}
	for _, want := range []string{`aria-sort="descending"><a class="sort" href="/orgs/acme/reviews?dir=asc&amp;repo=acme%2Fsorted&amp;sort=p1"`,
		`href="/orgs/acme/reviews?dir=desc&amp;page=2&amp;repo=acme%2Fsorted&amp;sort=p1"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	// The second page goes on in the same order, unknown counts last.
	if got, _ = ids("&sort=p1&page=2"); len(got) != 4 || got[2] != 3 || got[3] != 1 {
		t.Errorf("second page = %v", got)
	}
	if got, _ = ids("&sort=p1&dir=asc"); len(got) == 0 || got[0] != 3 {
		t.Errorf("fewest P1s first = %v", got)
	}
	if got, _ = ids("&sort=p1&dir=asc&page=2"); len(got) != 4 || got[2] != 2 || got[3] != 1 {
		t.Errorf("fewest first, second page = %v", got)
	}
	if got, _ = ids("&level=1&page=2"); len(got) != 2 || got[0] != 2 || got[1] != 0 {
		t.Errorf("with P1s, second page = %v", got)
	}
	// Each row has a cell for every heading, also one without its levels and
	// in the list of every organization.
	cells := func(body string, reviews int) {
		t.Helper()
		head, rows, _ := strings.Cut(body, "</thead>")
		want := strings.Count(head, "<th>") + strings.Count(head, "<th ")
		n := 0
		for i, row := range strings.Split(rows, "</tr>") {
			if !strings.Contains(row, "<td") {
				continue
			}
			n++
			if got := strings.Count(row, "<td") + 5*strings.Count(row, `colspan="6"`); got != want {
				t.Errorf("row %d has %d cells for %d headings", i, got, want)
			}
		}
		if n != reviews {
			t.Errorf("%d rows, want %d", n, reviews)
		}
	}
	_, body = ids("&sort=p1&page=2")
	if !strings.Contains(body, `colspan="6"`) {
		t.Error("the page lacks the review without levels")
	}
	cells(body, 4)
	if err := s.st.SetUserAdmin(aliceID, true); err != nil {
		t.Fatal(err)
	}
	_, body, _ = s.get("/reviews?sort=org")
	if !strings.Contains(body, "Organization</a></th>") {
		t.Error("the list of every organization lacks their column")
	}
	cells(body, 50)
	if _, body, _ = s.get("/reviews?sort=org&page=2"); !strings.Contains(body, `colspan="6"`) {
		t.Error("the second page lacks the review without levels")
	}
	cells(body, 7)
	// An unknown sort is the usual order.
	if got, _ = ids("&sort=id;DROP&dir=x"); len(got) != 50 || got[0] != 54 {
		t.Errorf("unknown sort = %v", got)
	}
	// Every column's sort is one the store knows and can run.
	for _, c := range reviewCols {
		if c.Key == "" {
			continue
		}
		_, _, err := s.st.QueryReviews(store.ReviewFilter{AccountID: store.AllAccounts, Sort: c.Key})
		if store.ReviewSorts[c.Key] == "" || err != nil {
			t.Errorf("sort by %q (%q): %v", c.Key, store.ReviewSorts[c.Key], err)
		}
	}
}
