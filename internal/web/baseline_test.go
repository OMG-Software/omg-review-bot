package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/OMG-Software/omg-review-bot/internal/store"
)

func TestReviewAllBaselinePRs(t *testing.T) {
	s := newTestSite(t)
	s.seedOrgs()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.st.UpsertRepo(101, 10, acmeID, "acme/off", false))
	add := func(repo string, n int, acct int64, change func(*store.PR)) {
		p := store.PR{Repo: repo, Number: n, AccountID: acct, Open: true, Status: "baseline", HeadSHA: "aaa", ReviewedSHA: "aaa"}
		if change != nil {
			change(&p)
		}
		must(s.st.SavePR(&p))
	}
	add("acme/web", 1, acmeID, nil)
	add("acme/web", 2, acmeID, func(p *store.PR) { p.Draft = true })
	add("acme/web", 4, acmeID, func(p *store.PR) { p.Labels = []string{"skip-review"} })
	add("acme/web", 5, acmeID, func(p *store.PR) { p.Open = false })
	add("acme/off", 6, acmeID, nil)
	add("other/secret", 8, otherID, nil)
	want := func(when string, statuses map[string]string) {
		t.Helper()
		prs, err := s.st.ListPRs(store.PRFilter{AccountID: store.AllAccounts, IncludeClosed: true, Limit: 50})
		must(err)
		got := map[string]string{}
		for _, p := range prs {
			got[p.Repo+"#"+string(rune('0'+p.Number))] = p.Status
		}
		for pr, w := range statuses {
			if got[pr] != w {
				t.Errorf("%s: %s is %q, want %q", when, pr, got[pr], w)
			}
		}
	}
	const path, button = "/orgs/acme/prs", "Review all baseline PRs"

	// A member sees no button and can't use its address.
	s.gh.acmeRole = "member"
	must(s.st.SetOrgAutoJoin(acmeID, true))
	s.signIn()
	if code, body, _ := s.get(path); code != http.StatusOK || strings.Contains(body, button) {
		t.Fatalf("member's list = %d, has the button: %v", code, strings.Contains(body, button))
	}
	if code, _ := s.post(path+"/review-baseline", url.Values{}); code != http.StatusForbidden {
		t.Fatalf("member's request = %d, want 403", code)
	}
	want("after the member", map[string]string{"acme/web#1": "baseline"})

	// An owner gets their organization's, and only those.
	s.gh.acmeRole = "admin"
	s.signIn()
	if _, body, _ := s.get(path); !strings.Contains(body, button+" (1)") {
		t.Error("the owner's list has no button for the one PR that would be reviewed")
	}
	if code, _ := s.post("/prs/review-baseline", url.Values{}); code == http.StatusSeeOther {
		t.Error("an owner could use the administrators' button")
	}
	if code, _ := s.post(path+"/review-baseline", url.Values{}); code != http.StatusSeeOther {
		t.Fatalf("owner's request = %d", code)
	}
	want("after the owner", map[string]string{"acme/web#1": "pending", "acme/web#2": "draft", "acme/web#4": "skipped",
		"acme/web#5": "baseline", "acme/web#7": "reviewed", "acme/off#6": "baseline", "other/secret#8": "baseline"})
	if _, body, _ := s.get(path); strings.Contains(body, button) {
		t.Error("the button is still there with nothing left to review")
	}

	// All organizations at once, as for an administrator.
	if n, err := s.b.ReviewBaselines(store.AllAccounts); err != nil || n != 1 {
		t.Errorf("ReviewBaselines for all = %d, %v, want 1", n, err)
	}
	want("after all", map[string]string{"other/secret#8": "pending", "acme/off#6": "baseline"})
}
