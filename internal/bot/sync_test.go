package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// syncGitHub is a GitHub with several installations. Installation n is account
// 100*n's ("org<n>"), and its repositories are named in repos.
type syncGitHub struct {
	repos     map[int][]string
	unlisted  map[int]bool   // still installed, but missing from the list
	suspended map[int]bool   // listed as suspended, and refused a token
	refused   map[int]int    // the status a token is refused with
	lookups   map[int]int    // the status GET /app/installations/{id} fails with
	shift     map[int]string // a repository its first listing misses
	listings  map[int]int    // listings of its repositories
	polled    []string       // repositories whose pull requests were listed
	pulls     []int          // open pull requests of org1/web
	pullShift int            // one that the first listing misses (0: none)
	pullLists int
	ids       map[string]int // the IDs of renamed repositories, by their new name
}

func repoID(name string) int {
	n := 0
	for _, c := range name {
		n = (n*31 + int(c)) % 1000003
	}
	return n + 1
}

func (f *syncGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	inst := func(n int) map[string]any {
		m := map[string]any{"id": n, "account": map[string]any{"id": 100 * n, "login": fmt.Sprintf("org%d", n), "type": "Organization"}}
		if f.suspended[n] {
			m["suspended_at"] = "2026-01-01T00:00:00Z"
		}
		return m
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch p := r.URL.Path; {
	case p == "/app":
		send(map[string]any{"id": 1, "slug": "testbot", "name": "Test Bot"})
	case p == "/app/installations":
		list := []any{}
		for n := 1; n < 10; n++ {
			if _, ok := f.repos[n]; ok && !f.unlisted[n] {
				list = append(list, inst(n))
			}
		}
		send(list)
	case strings.HasSuffix(p, "/access_tokens"):
		n, _ := strconv.Atoi(parts[2])
		if code := f.refused[n]; code != 0 || f.suspended[n] {
			w.WriteHeader(max(code, http.StatusForbidden))
			return
		}
		send(map[string]any{"token": fmt.Sprintf("tok-%d", n), "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)})
	case strings.HasPrefix(p, "/app/installations/"):
		n, _ := strconv.Atoi(parts[2])
		if code := f.lookups[n]; code != 0 {
			w.WriteHeader(code)
		} else if _, ok := f.repos[n]; !ok {
			w.WriteHeader(http.StatusNotFound)
		} else {
			send(inst(n))
		}
	case p == "/installation/repositories":
		n, _ := strconv.Atoi(strings.TrimPrefix(r.Header.Get("Authorization"), "token tok-"))
		if code := f.refused[n]; code != 0 { // the bot may hold a token from before
			w.WriteHeader(code)
			return
		}
		if pageNumber(r) == 0 {
			f.listings[n]++
		}
		var all []any
		for _, name := range f.repos[n] {
			if f.shift[n] != name || f.listings[n] > 1 {
				id, renamed := f.ids[name]
				if !renamed {
					id = repoID(name)
				}
				all = append(all, map[string]any{"id": id, "full_name": name})
			}
		}
		send(map[string]any{"repositories": page(w, r, all)})
	case strings.HasSuffix(p, "/pulls"):
		f.polled = append(f.polled, parts[1]+"/"+parts[2])
		all := []any{}
		if p == "/repos/org1/web/pulls" {
			if pageNumber(r) == 0 {
				f.pullLists++
			}
			for _, n := range f.pulls {
				if n != f.pullShift || f.pullLists > 1 {
					all = append(all, map[string]any{"number": n, "state": "open", "title": "t", "updated_at": "2026-01-01T00:00:00Z",
						"head": map[string]any{"ref": "f", "sha": fmt.Sprintf("sha%d", n)}, "base": map[string]any{"ref": "main", "sha": "b"},
						"user": map[string]any{"login": "alice", "type": "User"}})
				}
			}
		}
		send(page(w, r, all))
	case strings.Contains(p, "/pulls/"): // one that's gone from the list
		send(map[string]any{"number": 1, "state": "closed", "head": map[string]any{"sha": "x"}, "base": map[string]any{"sha": "b"}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// page is the part of all that r asks for, 100 at a time, with a link to the
// next one.
func page(w http.ResponseWriter, r *http.Request, all []any) []any {
	n := max(pageNumber(r), 1)
	from := min((n-1)*100, len(all))
	to := min(from+100, len(all))
	if to < len(all) {
		w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?page=%d>; rel="next"`, r.Host, r.URL.Path, n+1))
	}
	return append([]any{}, all[from:to]...)
}

// pageNumber is the page r asks for, 0 for the first.
func pageNumber(r *http.Request) int {
	n, _ := strconv.Atoi(r.URL.Query().Get("page"))
	return n
}

type syncEnv struct {
	t  *testing.T
	gh *syncGitHub
	st *store.Store
	b  *Bot
}

func newSyncEnv(t *testing.T, repos map[int][]string) *syncEnv {
	t.Helper()
	gh := &syncGitHub{repos: repos, unlisted: map[int]bool{}, suspended: map[int]bool{}, refused: map[int]int{}, lookups: map[int]int{},
		shift: map[int]string{}, listings: map[int]int{}}
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := settings.Defaults()
	cfg.GitHub.AppID, cfg.GitHub.PrivateKey, cfg.GitHub.APIBaseURL = 1, testKey(t), srv.URL
	cfg.LLM.BaseURL, cfg.LLM.Model = "http://127.0.0.1:1/v1", "m"
	if err := settings.Save(st, cfg); err != nil {
		t.Fatal(err)
	}
	e := &syncEnv{t: t, gh: gh, st: st, b: New(st, dir, slog.New(slog.NewTextHandler(io.Discard, nil)))}
	e.poll()
	return e
}

// poll is one poll that reads the repositories again.
func (e *syncEnv) poll() {
	e.gh.polled, e.gh.listings = nil, map[int]int{}
	e.b.mu.Lock()
	e.b.lastRepoSync, e.b.syncTried = time.Time{}, time.Time{}
	e.b.mu.Unlock()
	e.b.pollOnce(context.Background())
}

func (e *syncEnv) names() (out []string) {
	e.t.Helper()
	rs, err := e.st.ListRepos(store.AllAccounts)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, r := range rs {
		out = append(out, r.FullName)
	}
	slices.Sort(out)
	return out
}

// An installation that is suspended, or that GitHub refuses, keeps its
// repositories and doesn't stop the others being polled.
func TestOneBadInstallationDoesntStopTheOthers(t *testing.T) {
	for name, bad := range map[string]func(*syncGitHub){
		"suspended": func(f *syncGitHub) { f.suspended[1] = true },
		"refused":   func(f *syncGitHub) { f.refused[1] = http.StatusForbidden },
	} {
		t.Run(name, func(t *testing.T) {
			e := newSyncEnv(t, map[int][]string{1: {"org1/web"}, 2: {"org2/web"}})
			bad(e.gh)
			e.gh.repos[2] = append(e.gh.repos[2], "org2/new")
			e.poll()
			e.poll()
			if got := fmt.Sprint(e.names()); got != "[org1/web org2/new org2/web]" {
				t.Errorf("repositories = %s", got)
			}
			if !slices.Contains(e.gh.polled, "org2/web") || !slices.Contains(e.gh.polled, "org2/new") {
				t.Errorf("polled %v, want org2's", e.gh.polled)
			}
			if o, err := e.st.GetOrg(100); err != nil || o == nil || !o.Active {
				t.Errorf("org1 = %+v, %v; want it still installed", o, err)
			}
			if n := activity(t, e.st, "warn", "org1: "); n != 1 {
				t.Errorf("%d warnings about it in two polls, want 1", n)
			}
			delete(e.gh.suspended, 1)
			delete(e.gh.refused, 1)
			e.poll()
			if !slices.Contains(e.gh.polled, "org1/web") || activity(t, e.st, "info", "works again") != 1 {
				t.Errorf("polled %v once it's allowed again", e.gh.polled)
			}
		})
	}
}

// An installation missing from the list is only taken as uninstalled when
// GitHub says there's no such installation.
func TestMissingInstallationIsLookedUp(t *testing.T) {
	e := newSyncEnv(t, map[int][]string{1: {"org1/web"}, 2: {"org2/web"}, 3: {"org3/web"}})
	if _, err := e.st.SetRepoEnabled(int64(repoID("org1/web")), store.AllAccounts, false); err != nil {
		t.Fatal(err)
	}
	e.gh.unlisted[1] = true // there all the same
	e.gh.unlisted[2], e.gh.lookups[2] = true, http.StatusBadGateway
	delete(e.gh.repos, 3) // uninstalled
	e.poll()
	if got := fmt.Sprint(e.names()); got != "[org1/web org2/web]" {
		t.Fatalf("repositories = %s, want only org3's gone", got)
	}
	rs, _ := e.st.ListRepos(100)
	if len(rs) != 1 || rs[0].Enabled {
		t.Errorf("org1's repositories = %+v, want its own setting kept", rs)
	}
	for id, active := range map[int64]bool{100: true, 200: true, 300: false} {
		if o, err := e.st.GetOrg(id); err != nil || o.Active != active {
			t.Errorf("organization %d = %+v, %v; want active %v", id, o, err, active)
		}
	}
}

// A repository or a pull request that slips between two pages of a list as
// it's read isn't taken as gone.
func TestEntryMissedBetweenPagesIsKept(t *testing.T) {
	var many []string
	for i := range 101 {
		many = append(many, fmt.Sprintf("org1/r%03d", i))
	}
	e := newSyncEnv(t, map[int][]string{1: many})
	e.gh.shift[1] = "org1/r050"
	e.poll()
	if n := e.names(); len(n) != 101 {
		t.Errorf("%d repositories kept, want 101", len(n))
	}
	e.gh.repos[1] = many[1:] // one that's really gone
	e.gh.shift = map[int]string{}
	e.poll()
	if n := e.names(); len(n) != 100 || slices.Contains(n, many[0]) {
		t.Errorf("%d repositories, want the removed one gone", len(n))
	}

	e = newSyncEnv(t, map[int][]string{1: {"org1/web"}})
	for i := range 101 {
		e.gh.pulls = append(e.gh.pulls, i+1)
	}
	e.poll()
	e.gh.pullLists, e.gh.pullShift = 0, 50
	e.poll()
	if pr, err := e.st.GetPR("org1/web", 50); err != nil || pr == nil || !pr.Open {
		t.Errorf("#50 = %+v, %v; want it still open", pr, err)
	}
}

// A review goes on in a repository that's renamed meanwhile: it isn't taken
// for one that ended without a result.
func TestReviewUnderWayInARenamedRepo(t *testing.T) {
	e := newSyncEnv(t, map[int][]string{1: {"org1/web"}})
	pr := &store.PR{Repo: "org1/web", Number: 3, Open: true, HeadSHA: "sha3", Status: "reviewing", AccountID: 100}
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	var cancelled error
	end := e.b.startRun(job{kind: jobReview, repo: "org1/web", number: 3, org: 100}, func(err error) { cancelled = err })
	app, err := e.b.getApp(context.Background(), e.b.Settings())
	if err != nil {
		t.Fatal(err)
	}
	e.gh.ids = map[string]int{"org1/site": repoID("org1/web")}
	e.gh.repos[1] = []string{"org1/site"}
	if _, err := e.b.syncRepos(context.Background(), e.b.Settings(), app); err != nil {
		t.Fatal(err)
	}
	e.b.settleLeftReviews()
	if pr, _ := e.st.GetPR("org1/site", 3); pr == nil || pr.Status != "reviewing" || pr.Attempts != 0 || cancelled != nil {
		t.Fatalf("PR = %+v, want its review still under way", pr)
	}
	end() // without a result, under the name it no longer has
	e.b.settleLeftReviews()
	if pr, _ := e.st.GetPR("org1/site", 3); pr == nil || pr.Status == "reviewing" {
		t.Errorf("PR = %+v, want it settled once the review ended", pr)
	}
}

// Each installation that can't be listed is retried after its own waits: one
// refused for good doesn't put off the retry of one that has just failed.
func TestSyncRetriesArePerInstallation(t *testing.T) {
	e := newSyncEnv(t, map[int][]string{1: {"org1/web"}, 2: {"org2/web"}})
	b := e.b
	b.mu.Lock()
	defer b.mu.Unlock()
	b.syncGap = time.Hour
	for range 5 {
		b.retrySync(map[int64]bool{1: true}, 1000*time.Hour)
	}
	b.retrySync(map[int64]bool{1: true, 2: true}, 1000*time.Hour)
	if b.syncFails[1] != 6 || b.syncFails[2] != 1 {
		t.Errorf("failures = %v, want 6 and 1", b.syncFails)
	}
	b.retrySync(map[int64]bool{1: true}, 90*time.Minute)
	if len(b.syncFails) != 1 || b.syncRetry != nil {
		t.Errorf("failures = %v, retry %v; want the second forgotten and the regular sync waited for", b.syncFails, b.syncRetry)
	}
	b.retrySync(map[int64]bool{2: true}, 90*time.Minute)
	if b.syncRetry == nil {
		t.Error("a first failure isn't retried before the regular sync")
	} else {
		b.syncRetry.Stop()
	}
}

// A sync that stops halfway leaves a renamed repository under an interim name,
// and the review under way in it is still found there.
func TestReviewUnderWayAsARenameFails(t *testing.T) {
	e := newSyncEnv(t, map[int][]string{1: {"org1/web"}})
	pr := &store.PR{Repo: "org1/web", Number: 3, Open: true, HeadSHA: "sha3", Status: "reviewing", AccountID: 100}
	if err := e.st.SavePR(pr); err != nil {
		t.Fatal(err)
	}
	defer e.b.startRun(job{kind: jobReview, repo: "org1/web", number: 3, org: 100}, func(error) {})()
	app, err := e.b.getApp(context.Background(), e.b.Settings())
	if err != nil {
		t.Fatal(err)
	}
	e.gh.ids = map[string]int{"org1/site": repoID("org1/web")}
	e.gh.repos[1] = []string{"org1/site"}
	work := (&reviewEnv{b: e.b}).failWrites(t, "UPDATE ON repos", "WHEN NEW.full_name = 'org1/site'")
	for _, fails := range []bool{true, true, false} {
		if !fails {
			work()
		}
		if _, err := e.b.syncRepos(context.Background(), e.b.Settings(), app); (err != nil) != fails {
			t.Fatalf("sync = %v, want it to fail: %v", err, fails)
		}
		e.b.settleLeftReviews()
		prs, err := e.st.ReviewingPRs()
		if err != nil || len(prs) != 1 || prs[0].Attempts != 0 {
			t.Fatalf("under review after a sync that fails (%v): %+v, %v", fails, prs, err)
		}
	}
	if pr, _ := e.st.GetPR("org1/site", 3); pr == nil {
		t.Error("the PR isn't stored under its repository's new name")
	}
}
