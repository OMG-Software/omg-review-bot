package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/bot"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/skill"
	"github.com/OMG-Software/omg-review-bot/internal/store"
	"github.com/OMG-Software/omg-review-bot/internal/textutil"
)

// ---------- sign-in pages ----------

func (s *Server) setupPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "setup.html", page{Title: "First-time setup"})
}

func (s *Server) setupSubmit(w http.ResponseWriter, r *http.Request) {
	pw, confirm := r.FormValue("password"), r.FormValue("confirm")
	if len(pw) < 10 {
		s.render(w, r, "setup.html", page{Title: "First-time setup", Err: "Use at least 10 characters."})
		return
	}
	if pw != confirm {
		s.render(w, r, "setup.html", page{Title: "First-time setup", Err: "The passwords don't match."})
		return
	}
	// Setup also follows `prbot -reset-password`, usually done because the
	// password (or a session) leaked: a new signing key ends every session
	// made before, as changing the password on the Account page does. This
	// request may have been let in before another one set the password, so
	// that's checked again as it's saved.
	set, err := s.setPassword(pw, true)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !set {
		s.redirectErr(w, r, "/admin-login", errors.New("the administrator password has already been set: sign in with it"))
		return
	}
	s.store.Log("info", "", 0, "administrator password set on the setup page from "+clientOf(r).name)
	if err := s.issueAdminSession(w, r); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.redirectMsg(w, asAdmin(r), "/settings", "Administrator password set. Next: connect your GitHub App and model.")
}

// asAdmin is r as the password administrator just signed in by it, so a
// message for the next page reaches them.
func asAdmin(r *http.Request) *http.Request {
	return withViewer(r, &viewer{ID: localAdminID, Admin: true, Local: true})
}

func (s *Server) loginData(next string) map[string]any {
	return map[string]any{"SignIn": s.bot.Settings().GitHub.SignInOn(), "Next": next}
}

// loginPage is the sign-in page for everyone: GitHub only. The administrator
// password has its own page, /admin-login, which nothing here links to. Until
// GitHub sign-in is set up the administrator is the only one who can sign in,
// so /login sends them there.
func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if s.sessionViewer(r) != nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	if !s.bot.Settings().GitHub.SignInOn() {
		http.Redirect(w, r, adminLoginPath(next), http.StatusSeeOther)
		return
	}
	s.render(w, r, "login.html", page{Title: "Sign in", D: s.loginData(next)})
}

func adminLoginPath(next string) string {
	if next == "/" {
		return "/admin-login"
	}
	return "/admin-login?next=" + url.QueryEscape(next)
}

func (s *Server) adminLoginPage(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if s.sessionViewer(r) != nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	s.render(w, r, "admin_login.html", page{Title: "Administrator sign-in", D: s.loginData(next)})
}

func (s *Server) adminLoginSubmit(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.FormValue("next"))
	fail := func(code int, msg string) {
		s.render(w, r, "admin_login.html", page{Title: "Administrator sign-in", Code: code, Err: msg, D: s.loginData(next)})
	}
	ok, err := s.checkAdminPassword(r, r.FormValue("password"))
	if err != nil {
		fail(passwordError(w, err), upperFirst(err.Error())+".")
		return
	}
	if !ok {
		fail(0, "Wrong password.")
		return
	}
	if err := s.issueAdminSession(w, r); err != nil {
		s.log.Error("sign in the administrator", "err", err)
		fail(http.StatusServiceUnavailable, "The password is right, but the bot couldn't sign you in. Try again in a moment.")
		return
	}
	s.store.Log("info", "", 0, "administrator signed in from "+clientOf(r).name+unloggedNote(s.guard.takeUnlogged()))
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// logout sends the password administrator back to their own sign-in page and
// everyone else to the GitHub one. The administrator's sessions end here,
// not only their cookie, on every device: nobody else shares that account.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	s.clearSession(w, r)
	if v := me(r); !v.Local {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if err := s.store.Increment(adminEpochKey); err != nil {
		s.log.Error("end the administrator's sessions", "err", err)
		http.Error(w, "This browser is signed out, but the bot couldn't end the administrator's sessions, so a copy of one would still work. Sign in and sign out again.", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin-login", http.StatusSeeOther)
}

func (s *Server) accountPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "account.html", page{Title: "Account", Nav: "account", D: s.loginData("/")})
}

// accountSubmit changes the administrator password.
func (s *Server) accountSubmit(w http.ResponseWriter, r *http.Request) {
	if !me(r).Local {
		s.forbidden(w, r, "Only the password administrator has a password here; GitHub users sign in with GitHub.")
		return
	}
	fail := func(code int, msg string) {
		s.render(w, r, "account.html", page{Title: "Account", Nav: "account", Code: code, Err: msg, D: s.loginData("/")})
	}
	ok, err := s.checkAdminPassword(r, r.FormValue("current"))
	if err != nil {
		fail(passwordError(w, err), upperFirst(err.Error())+".")
		return
	}
	if !ok {
		fail(0, "Current password is wrong.")
		return
	}
	pw := r.FormValue("password")
	if len(pw) < 10 || pw != r.FormValue("confirm") {
		fail(0, "New passwords must match and be at least 10 characters.")
		return
	}
	_, err = s.setPassword(pw, false)
	if err == nil {
		s.store.Log("info", "", 0, "administrator password changed from "+clientOf(r).name)
		err = s.issueAdminSession(w, r)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.redirectMsg(w, r, "/account", "Password changed. Everyone has been signed out, including GitHub users; they sign in again with GitHub.")
}

// accountSignOutAll ends every session of the signed-in GitHub user.
func (s *Server) accountSignOutAll(w http.ResponseWriter, r *http.Request) {
	v := me(r)
	if v.Local {
		s.forbidden(w, r, "Change the administrator password to sign out every administrator session.")
		return
	}
	if err := s.store.BumpUserEpoch(v.ID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.clearSession(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---------- home and administrator dashboard ----------

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	v := me(r)
	if !v.Admin {
		if len(v.Orgs) == 1 {
			http.Redirect(w, r, "/orgs/"+url.PathEscape(v.Orgs[0].OrgLogin), http.StatusSeeOther)
			return
		}
		s.orgsPage(w, r)
		return
	}
	s.render(w, r, "dashboard.html", page{Title: "Dashboard", Nav: "dash", D: s.dashboardData()})
}

// dashboardData is what the administrator dashboard shows besides the bot's status.
func (s *Server) dashboardData() map[string]any {
	now := time.Now()
	stats, _ := s.store.ReviewStatsSince(store.AllAccounts, store.DayWindowStart(30, now)) // the chart's days
	days, _ := s.store.ReviewsPerDay(store.AllAccounts, 30, now)
	byOrg, _ := s.store.PostedPerDayByOrg(30, now)
	repos, _ := s.store.RepoStatsSince(store.AllAccounts, store.DayWindowStart(30, now), 10)
	reviews, _ := s.store.RecentReviews(store.AllAccounts, 10)
	acts, _ := s.store.RecentActivity(store.AllAccounts, 15, "", 0)
	counts, _ := s.store.CountPRsByStatus(store.AllAccounts)
	orgs, _ := s.store.OrgSummaries(nil)
	users, _ := s.store.CountUsers()
	st := s.bot.Settings()
	return map[string]any{
		"Reviews": reviews, "Activity": acts, "Counts": counts, "Stats": stats, "Days": days, "Orgs": orgs,
		"OrgDays": splitByOrg(days, byOrg, false), "RepoRows": repoReviewRows(repos, 10),
		"Users": users, "SignIn": st.GitHub.SignInOn(), "WebhookOn": st.GitHub.WebhookSecret != "",
		"Deliveries24h": s.store.CountDeliveriesSince(time.Now().Add(-24 * time.Hour).Unix()),
	}
}

// ---------- pull requests and reviews ----------

// queueShown is the most waiting jobs the queue page lists.
const queueShown = 200

// queueRow is one waiting job on the queue page.
type queueRow struct {
	bot.QueuedJob
	Title string
}

// WaitsForPR and WaitsForShare say what holds the job back besides the jobs
// ahead of it.
func (q queueRow) WaitsForPR() bool    { return q.Waits == bot.WaitPR }
func (q queueRow) WaitsForShare() bool { return q.Waits == bot.WaitShare }

// queuePage lists the jobs waiting for a review slot, in the order they're
// expected to run.
func (s *Server) queuePage(w http.ResponseWriter, r *http.Request) {
	jobs := s.bot.Queue()
	rows := make([]queueRow, 0, min(len(jobs), queueShown))
	for _, j := range jobs[:min(len(jobs), queueShown)] {
		row := queueRow{QueuedJob: j}
		// The name may have passed to another account's PR since.
		if pr, err := s.store.GetPR(j.Repo, j.Number); err == nil && pr != nil && (j.Account == 0 || j.Account == pr.AccountID) {
			row.Title = pr.Title
		}
		rows = append(rows, row)
	}
	s.render(w, r, "queue.html", page{Title: "Review queue", Nav: "queue", D: map[string]any{
		"Rows": rows, "More": len(jobs) - len(rows),
	}})
}

// prStatuses are the PR statuses the pull request list can be filtered by.
var prStatuses = []string{"pending", "reviewing", "reviewed", "baseline", "draft", "skipped", "error", "limit", "daily", "closed"}

// prList renders the pull requests of one organization (or all of them),
// filtered by the query's status and author.
func (s *Server) prList(w http.ResponseWriter, r *http.Request, p page, accountID int64, base string) {
	q := r.URL.Query()
	f := store.PRFilter{AccountID: accountID, IncludeClosed: q.Get("all") == "1", Author: q.Get("author"), Limit: 500}
	if st := q.Get("status"); slices.Contains(prStatuses, st) {
		f.Status = st
	}
	if f.Status == "closed" {
		f.IncludeClosed = true // or nothing could match
	}
	authors, err := s.store.PRAuthors(accountID, f.IncludeClosed)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if f.Author != "" {
		// The form shows the author filtered by, even one with no PRs listed.
		if i := slices.IndexFunc(authors, func(a string) bool { return strings.EqualFold(a, f.Author) }); i >= 0 {
			f.Author = authors[i]
		} else {
			authors = append(authors, f.Author)
		}
	}
	prs, err := s.store.ListPRs(f)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var baselines []store.PR
	if accountID == store.AllAccounts || me(r).CanManage(accountID) { // the first is for administrators only
		if baselines, err = s.bot.BaselinePRs(accountID); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	p.D = map[string]any{"PRs": prs, "All": f.IncludeClosed, "Status": f.Status, "Author": f.Author,
		"Statuses": prStatuses, "Authors": authors, "Base": base, "Limit": f.Limit, "Baselines": len(baselines)}
	s.render(w, r, "prs.html", p)
}

func (s *Server) prsPage(w http.ResponseWriter, r *http.Request) {
	s.prList(w, r, page{Title: "Pull requests", Nav: "prs"}, store.AllAccounts, "/prs")
}

func (s *Server) allReviewBaselines(w http.ResponseWriter, r *http.Request) {
	s.reviewBaselines(w, r, store.AllAccounts, "/prs")
}

// reviewBaselines queues the PRs of one organization (or all of them) that
// were open before their repository was watched, and goes back to the list.
func (s *Server) reviewBaselines(w http.ResponseWriter, r *http.Request, accountID int64, base string) {
	n, err := s.bot.ReviewBaselines(accountID)
	if err != nil {
		s.redirectErr(w, r, base, err)
		return
	}
	s.redirectMsg(w, r, base, fmt.Sprintf("Reviews queued: %d. Drafts and PRs with a skip label are left out.", n))
}

func prKey(r *http.Request) (string, int, error) {
	n, err := strconv.Atoi(r.PathValue("number"))
	if err != nil {
		return "", 0, errors.New("bad PR number")
	}
	return r.PathValue("owner") + "/" + r.PathValue("repo"), n, nil
}

func prPath(repo string, n int) string { return fmt.Sprintf("/prs/%s/%d", repo, n) }

// prFor loads the PR in the URL if the viewer may see it; otherwise it
// answers 404 and returns nil.
func (s *Server) prFor(w http.ResponseWriter, r *http.Request) *store.PR {
	repo, n, err := prKey(r)
	if err != nil {
		s.notFound(w, r)
		return nil
	}
	pr, err := s.store.GetPR(repo, n)
	if err != nil || pr == nil || me(r).Role(pr.AccountID) == "" {
		s.notFound(w, r)
		return nil
	}
	return pr
}

func (s *Server) prPage(w http.ResponseWriter, r *http.Request) {
	pr := s.prFor(w, r)
	if pr == nil {
		return
	}
	// Only this organization's history: a repository name can be reused by
	// another organization later.
	reviews, _ := s.store.ListReviews(pr.AccountID, pr.Repo, pr.Number, 50)
	acts, _ := s.store.RecentActivity(pr.AccountID, 50, pr.Repo, pr.Number)
	org, _ := s.store.GetOrg(pr.AccountID)
	s.render(w, r, "pr.html", page{Title: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), Nav: "prs", Org: org, Tab: "prs", D: map[string]any{
		"PR": pr, "Reviews": reviews, "Activity": acts, "CanManage": me(r).CanManage(pr.AccountID),
		"Progress": s.progressOf(pr),
	}})
}

func (s *Server) prReview(w http.ResponseWriter, r *http.Request) {
	pr := s.prFor(w, r)
	if pr == nil {
		return
	}
	if err := s.bot.ReviewNow(pr.Repo, pr.Number, pr.AccountID); err != nil {
		s.redirectErr(w, r, prPath(pr.Repo, pr.Number), err)
		return
	}
	s.redirectMsg(w, r, prPath(pr.Repo, pr.Number), "Review queued.")
}

func (s *Server) prReplies(w http.ResponseWriter, r *http.Request) {
	pr := s.prFor(w, r)
	if pr == nil {
		return
	}
	if err := s.bot.CheckReplies(pr.Repo, pr.Number, pr.AccountID); err != nil {
		s.redirectErr(w, r, prPath(pr.Repo, pr.Number), err)
		return
	}
	s.redirectMsg(w, r, prPath(pr.Repo, pr.Number), "Checking for replies and mentions.")
}

func (s *Server) prSkip(w http.ResponseWriter, r *http.Request) {
	pr := s.prFor(w, r)
	if pr == nil {
		return
	}
	if !me(r).CanManage(pr.AccountID) {
		s.forbidden(w, r, "Only the organization's owners can stop or resume automatic reviews.")
		return
	}
	skip := r.FormValue("skip") == "1"
	if err := s.bot.SetSkip(pr.Repo, pr.Number, pr.AccountID, skip); err != nil {
		s.redirectErr(w, r, prPath(pr.Repo, pr.Number), err)
		return
	}
	msg := "Automatic reviews resumed."
	if skip {
		msg = "Automatic reviews disabled for this PR."
	}
	s.redirectMsg(w, r, prPath(pr.Repo, pr.Number), msg)
}

func (s *Server) reviewPage(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	rv, err := s.store.GetReview(id)
	if err != nil || rv == nil || me(r).Role(rv.AccountID) == "" {
		s.notFound(w, r)
		return
	}
	org, _ := s.store.GetOrg(rv.AccountID)
	s.render(w, r, "review.html", page{Title: fmt.Sprintf("Review %d", id), Nav: "reviews", Org: org, Tab: "reviews", D: rv})
}

// reviewCol is a column of the review history. Its heading sorts by it,
// unless it has no Key.
type reviewCol struct {
	Key, Label string
	Asc        bool   // the first click sorts it lowest first
	URL        string // sorts by it, or reverses the order
	Sorted     string // "ascending" or "descending" when it's what the list is sorted by
}

// reviewCols are in the order reviews.html shows them.
var reviewCols = []reviewCol{{Key: "id", Label: "#"}, {Key: "org", Label: "Organization", Asc: true}, {Key: "pr", Label: "PR", Asc: true},
	{Label: "Commit"}, {Key: "result", Label: "Result", Asc: true}, {Key: "findings", Label: "Findings"},
	{Key: "p1", Label: "P1"}, {Key: "p2", Label: "P2"}, {Key: "p3", Label: "P3"}, {Key: "p4", Label: "P4"}, {Key: "p5", Label: "P5"},
	{Key: "fixed", Label: "Fixed"}, {Key: "model", Label: "Model", Asc: true}, {Key: "tokens", Label: "Tokens"}, {Key: "when", Label: "When"}}

// reviewList renders the review history for one organization or all.
func (s *Server) reviewList(w http.ResponseWriter, r *http.Request, p page, accountID int64, base string) {
	q := r.URL.Query()
	pageNo, _ := strconv.Atoi(q.Get("page"))
	pageNo = max(1, pageNo)
	const perPage = 50
	f := store.ReviewFilter{AccountID: accountID, Repo: q.Get("repo"), Status: q.Get("status"), Limit: perPage, Offset: (pageNo - 1) * perPage}
	if n, _ := strconv.Atoi(q.Get("level")); n >= 1 && n <= 5 {
		f.Level = n
	}
	// link is this list with its filters, in an order.
	link := func(sort, dir string, page int) string {
		v := url.Values{}
		for k, s := range map[string]string{"repo": f.Repo, "status": f.Status, "sort": sort, "dir": dir} {
			if s != "" {
				v.Set(k, s)
			}
		}
		if f.Level > 0 {
			v.Set("level", strconv.Itoa(f.Level))
		}
		if page > 1 {
			v.Set("page", strconv.Itoa(page))
		}
		if len(v) == 0 {
			return base
		}
		return base + "?" + v.Encode()
	}
	var cols []reviewCol
	dir := ""
	for _, c := range reviewCols {
		if c.Key == "org" && p.Org != nil {
			continue
		}
		next := "desc"
		if c.Asc {
			next = "asc"
		}
		if c.Key != "" && c.Key == q.Get("sort") {
			if dir = q.Get("dir"); dir != "asc" && dir != "desc" {
				dir = next
			}
			f.Sort, f.Desc = c.Key, dir == "desc"
			c.Sorted, next = "ascending", "desc"
			if f.Desc {
				c.Sorted, next = "descending", "asc"
			}
		}
		c.URL = link(c.Key, next, 1)
		cols = append(cols, c)
	}
	reviews, total, err := s.store.QueryReviews(f)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// The filter offers the repositories and the names reviews are filed
	// under, so an earlier repository's reviews can be picked too.
	var repos []string
	seen := map[string]bool{}
	stored, _ := s.store.ListRepos(accountID)
	named, _ := s.store.ReviewRepoNames(accountID)
	for _, n := range named {
		seen[n] = true
	}
	for _, rp := range stored {
		if !seen[rp.FullName] {
			named = append(named, rp.FullName)
			seen[rp.FullName] = true
		}
	}
	repos = named
	sort.Slice(repos, func(i, j int) bool { return strings.ToLower(repos[i]) < strings.ToLower(repos[j]) })
	orgs := map[int64]string{}
	if accountID == store.AllAccounts {
		if all, err := s.store.ListOrgs(); err == nil {
			for _, o := range all {
				orgs[o.ID] = o.Login
			}
		}
	}
	p.D = map[string]any{
		"Reviews": reviews, "Total": total, "Page": pageNo, "Pages": (total + perPage - 1) / perPage,
		"Cols": cols, "Sort": f.Sort, "Dir": dir, "Level": f.Level, "Levels": []int{1, 2, 3, 4, 5}, "Prev": link(f.Sort, dir, pageNo-1), "Next": link(f.Sort, dir, pageNo+1),
		"Repo": f.Repo, "Status": f.Status, "Repos": repos, "Base": base, "OrgNames": orgs,
		"Statuses": []string{"posted", "error", "running", "skipped", "nothing to review", store.ReviewUnconfirmed},
	}
	s.render(w, r, "reviews.html", p)
}

func (s *Server) reviewsPage(w http.ResponseWriter, r *http.Request) {
	s.reviewList(w, r, page{Title: "Reviews", Nav: "reviews"}, store.AllAccounts, "/reviews")
}

// ---------- repositories (administrator view) ----------

func (s *Server) reposPage(w http.ResponseWriter, r *http.Request) {
	repos, err := s.store.ListRepos(store.AllAccounts)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, "repos.html", page{Title: "Repositories", Nav: "repos", D: reposData(repos, "/repos", true, true)})
}

// reposData is what the repositories page shows. canManage is for switching
// reviews on and off, admin for setting priorities.
func reposData(repos []store.Repo, base string, canManage, admin bool) map[string]any {
	enabled := 0
	for _, rp := range repos {
		if rp.Enabled {
			enabled++
		}
	}
	var priorities []int // highest first
	for p := store.MaxRepoPriority; p >= store.MinRepoPriority; p-- {
		priorities = append(priorities, p)
	}
	return map[string]any{"Repos": repos, "Enabled": enabled, "Base": base, "CanManage": canManage,
		"Admin": admin, "Priorities": priorities, "DefaultPriority": store.DefaultRepoPriority}
}

func (s *Server) reposSync(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	n, err := s.bot.SyncRepos(ctx)
	if err != nil {
		s.redirectErr(w, r, "/repos", err)
		return
	}
	s.bot.Wake()
	s.redirectMsg(w, r, "/repos", fmt.Sprintf("Found %d repositories.", n))
}

// reviewsStop lets the reviews under way finish but starts no more, so the
// bot can be upgraded or restarted safely.
func (s *Server) reviewsStop(w http.ResponseWriter, r *http.Request) {
	if err := s.bot.StopReviews(); err != nil {
		s.redirectErr(w, r, "/", err)
		return
	}
	s.redirectMsg(w, r, "/", "New reviews are stopped. Restart the bot once every review slot is idle.")
}

func (s *Server) reviewsResume(w http.ResponseWriter, r *http.Request) {
	if err := s.bot.ResumeReviews(); err != nil {
		s.redirectErr(w, r, "/", err)
		return
	}
	s.redirectMsg(w, r, "/", "Reviews resumed.")
}

func (s *Server) reposAll(w http.ResponseWriter, r *http.Request) {
	on := r.FormValue("enabled") == "1"
	if err := s.store.SetAllReposEnabled(store.AllAccounts, on); err != nil {
		s.redirectErr(w, r, "/repos", err)
		return
	}
	s.bot.Wake()
	s.redirectMsg(w, r, "/repos", "Updated all repositories.")
}

func (s *Server) repoToggle(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.store.SetRepoEnabled(id, r.FormValue("enabled") == "1"); err != nil {
		s.redirectErr(w, r, "/repos", err)
		return
	}
	s.bot.Wake()
	http.Redirect(w, r, "/repos", http.StatusSeeOther)
}

func (s *Server) repoPriority(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	rp, err := s.store.GetRepo(id)
	if err != nil || rp == nil {
		s.notFound(w, r)
		return
	}
	s.setRepoPriority(w, r, rp, "/repos")
}

// setRepoPriority saves the priority an administrator chose for rp, and
// returns to the page back.
func (s *Server) setRepoPriority(w http.ResponseWriter, r *http.Request, rp *store.Repo, back string) {
	p, err := strconv.Atoi(r.FormValue("priority"))
	if err != nil {
		p = 0 // refused, as any other that's out of range
	}
	if err := s.bot.SetRepoPriority(rp.ID, p); err != nil {
		s.redirectErr(w, r, back, err)
		return
	}
	s.store.LogFor(rp.AccountID, "info", rp.FullName, 0, fmt.Sprintf("%s set the repository's priority to %d", me(r).Display(), p))
	s.redirectMsg(w, r, back, fmt.Sprintf("%s now has priority %d.", rp.FullName, p))
}

// ---------- settings ----------

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request) {
	st, err := s.bot.ReadSettings()
	if err != nil { // not a form of defaults, which would be saved over what's stored
		s.unreadable(w, "read the settings", err)
		return
	}
	base := publicURL(st, r)
	s.render(w, r, "settings.html", page{Title: "Settings", Nav: "settings", D: map[string]any{
		"S": st, "P": st.Policy(), "HasKey": st.GitHub.PrivateKey != "",
		"HasClientSecret": st.GitHub.ClientSecret != "", "HasWebhookSecret": st.GitHub.WebhookSecret != "",
		"CallbackURL": base + "/auth/github/callback", "WebhookURL": base + "/webhooks/github",
		"Providers": settings.Providers, "Severities": settings.Severities,
		"SkillDir": s.bot.SkillDir(st), "Instance": true, "MinSlots": settings.MinSlots, "MaxSlots": settings.MaxSlots,
	}})
}

// parsePolicy merges the review policy fields of a form into cur.
func parsePolicy(r *http.Request, cur settings.Policy) settings.Policy {
	v := cur
	f := func(k string) string { return strings.TrimSpace(r.FormValue(k)) }
	on := func(k string) bool { return r.FormValue(k) != "" }
	num := func(k string, def int) int {
		if n, err := strconv.Atoi(f(k)); err == nil {
			return n
		}
		return def
	}
	v.Review.Enabled = on("rv_enabled")
	v.Review.SkipDrafts = on("rv_skip_drafts")
	v.Review.SkipLabels = textutil.SplitList(r.FormValue("rv_skip_labels"))
	v.Review.IgnorePatterns = textutil.SplitList(r.FormValue("rv_ignore"))
	v.Review.GuidelineFiles = textutil.SplitList(r.FormValue("rv_guidelines"))
	v.Review.DebounceSeconds = num("rv_debounce", v.Review.DebounceSeconds)
	v.Review.MaxComments = num("rv_max_comments", v.Review.MaxComments)
	v.Review.CommentLevel = f("rv_comment_level")
	v.Review.ApprovalLevel = f("rv_approval_level")
	if l := f("rv_request_changes_level"); l != "" {
		v.Review.RequestChangesLevel = l
	}
	v.Review.MaxFiles = num("rv_max_files", v.Review.MaxFiles)
	v.Review.MaxRounds = num("rv_max_rounds", v.Review.MaxRounds)
	v.Review.ReviewExisting = on("rv_existing")

	v.Replies.Enabled = on("rp_enabled")
	v.Replies.Mentions = on("rp_mentions")
	v.Replies.MaxPerThread = num("rp_max", v.Replies.MaxPerThread)
	return v
}

// parseSettings merges the settings form into cur. Secrets left blank keep their saved value.
func parseSettings(r *http.Request, cur settings.Settings) settings.Settings {
	v := cur
	f := func(k string) string { return strings.TrimSpace(r.FormValue(k)) }
	on := func(k string) bool { return r.FormValue(k) != "" }
	num := func(k string, def int) int {
		if n, err := strconv.Atoi(f(k)); err == nil {
			return n
		}
		return def
	}

	if id, err := strconv.ParseInt(f("gh_app_id"), 10, 64); err == nil {
		v.GitHub.AppID = id
	}
	if k := f("gh_private_key"); k != "" {
		v.GitHub.PrivateKey = k
	}
	v.GitHub.APIBaseURL = f("gh_api_base")
	v.GitHub.Accounts = textutil.SplitList(r.FormValue("gh_accounts"))
	v.GitHub.NewReposEnabled = on("gh_new_repos")
	v.GitHub.ClientID = f("gh_client_id")
	if k := f("gh_client_secret"); k != "" {
		v.GitHub.ClientSecret = k
	}
	if k := f("gh_webhook_secret"); k != "" {
		v.GitHub.WebhookSecret = k
	}
	if on("gh_webhook_secret_clear") {
		v.GitHub.WebhookSecret = ""
	}
	v.GitHub.PublicURL = f("gh_public_url")

	p := parsePolicy(r, v.Policy())
	v.Review, v.Replies = p.Review, p.Replies
	v.Review.SkillDir = f("rv_skill_dir")

	v.Poll.IntervalSeconds = num("poll_interval", v.Poll.IntervalSeconds)
	v.Poll.RepoRefreshMinutes = num("poll_refresh", v.Poll.RepoRefreshMinutes)
	v.Poll.WebhookIntervalSeconds = num("poll_webhook_interval", v.Poll.WebhookIntervalSeconds)
	v.Limits.Slots = num("lim_slots", v.Limits.Slots)
	v.Limits.OrgSlotPercent = num("lim_org_slot_percent", v.Limits.OrgSlotPercent)
	v.Normalize()
	return v
}

// keepSecretsHome keeps the App's saved secrets with the API address they
// were saved for. v is the settings form merged into cur: if it changes the
// address, the private key has to be entered again, as whoever fills in the
// form may never have seen it and the bot would sign in to the new address
// with it. A client secret left blank is dropped, as it goes to the website
// at that address when someone signs in; it reports whether it did that.
func keepSecretsHome(r *http.Request, cur settings.Settings, v *settings.Settings) (dropped bool, err error) {
	if v.GitHub.APIBaseURL == cur.GitHub.APIBaseURL {
		return false, nil
	}
	blank := func(k string) bool { return strings.TrimSpace(r.FormValue(k)) == "" }
	if cur.GitHub.PrivateKey != "" && blank("gh_private_key") {
		return false, fmt.Errorf("the saved private key is only used with the API base URL it was saved for (%s): to use %s, paste the App's private key again",
			cur.GitHub.APIBaseURL, v.GitHub.APIBaseURL)
	}
	if cur.GitHub.ClientSecret != "" && blank("gh_client_secret") {
		v.GitHub.ClientSecret = ""
		return true, nil
	}
	return false, nil
}

func (s *Server) settingsSubmit(w http.ResponseWriter, r *http.Request) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	cur, err := s.bot.ReadSettings()
	if err != nil {
		s.unreadable(w, "read the settings", err)
		return
	}
	v := parseSettings(r, cur)
	dropped, err := keepSecretsHome(r, cur, &v)
	if err != nil {
		s.redirectErr(w, r, "/settings", fmt.Errorf("nothing was saved: %w", err))
		return
	}
	if v.Limits.RaisedFrom(cur.Limits) {
		v.Limits.RaisedAt = time.Now().Unix()
	}
	if err := settings.CheckPublicURL(v.GitHub.PublicURL); err != nil {
		s.redirectErr(w, r, "/settings", err)
		return
	}
	// The Public URL decides which names the bot answers under: a wrong one
	// mustn't shut out whoever is setting it.
	if !s.answersTo(r.Host, v) {
		s.redirectErr(w, r, "/settings", fmt.Errorf("nothing was saved: with that Public URL the bot would no longer answer at %s, the address you're using now. "+
			"Check the Public URL; if it's right, open the bot by its IP address and save it there, or start the bot with -hosts %s to keep this address too", r.Host, hostName(r.Host)))
		return
	}
	if err := settings.Save(s.store, v); err != nil {
		s.redirectErr(w, r, "/settings", err)
		return
	}
	s.bot.SettingsSaved()
	msg := "Settings saved."
	if dropped {
		msg += " The client secret was saved for the earlier API base URL, so it was removed: enter the new one to turn GitHub sign-in back on."
	}
	s.redirectMsg(w, r, "/settings", msg)
}

// apiStatus reports the bot's status, without other organizations' repositories.
func (s *Server) apiStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.statusFor(me(r)))
}

// statusFor is the bot's status as v may see it: anyone but an administrator
// sees neither another organization's repository, nor the instance's
// configuration problems and poll errors (which can name any repository), nor
// what kinds of job the instance's queue holds.
func (s *Server) statusFor(v *viewer) bot.Status { return visibleStatus(s.bot.Status(), v) }

// visibleStatus is the part of the bot's status v may see. A running job is
// shown only to members of the account it was started for.
func visibleStatus(st bot.Status, v *viewer) bot.Status {
	if v != nil && v.Admin {
		return st
	}
	st.Working, st.Slots = visibleJobs(st.Working, v), visibleJobs(st.Slots, v)
	st.ConfigIssues, st.LastPollErr = nil, ""
	st.QueueReviews, st.QueueReplies = 0, 0 // they count every organization's jobs
	return st
}

// visibleJobs copies jobs, hiding those v may not see. The copy leaves the
// bot's own status as it was.
func visibleJobs(jobs []bot.Activity, v *viewer) []bot.Activity {
	if jobs == nil {
		return nil
	}
	out := make([]bot.Activity, len(jobs))
	for i, a := range jobs {
		if a.Repo != "" && (v == nil || a.Account == 0 || v.Role(a.Account) == "") {
			a = bot.Activity{What: "a review for another organization", Since: a.Since}
		}
		out[i] = a
	}
	return out
}

func (s *Server) apiTestGitHub(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	cur, err := s.bot.ReadSettings()
	if err != nil {
		respond(w, "", fmt.Errorf("the bot can't read its settings right now: %w", err), nil)
		return
	}
	v := parseSettings(r, cur)
	if _, err := keepSecretsHome(r, cur, &v); err != nil {
		respond(w, "", err, nil)
		return
	}
	msg, err := s.bot.TestGitHub(ctx, v)
	respond(w, msg, err, nil)
}

func respond(w http.ResponseWriter, msg string, err error, models []string) {
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "models": models})
}

// ---------- skill ----------

func (s *Server) skillPage(w http.ResponseWriter, r *http.Request) {
	st, err := s.bot.ReadSettings()
	if err != nil {
		s.unreadable(w, "read the settings", err)
		return
	}
	dir := s.bot.SkillDir(st)
	sk, loadErr := skill.Load(dir)
	raw, _ := skill.ReadRaw(dir)
	if loadErr != nil {
		sk = skill.Default()
		raw = skill.DefaultText()
	}
	tokens, base := sk.Size()/3, sk.BaseSize()/3
	d := map[string]any{
		"Skill": sk, "Dir": dir, "CustomDir": st.Review.SkillDir != "", "Raw": raw, "Tokens": tokens, "BaseTokens": base, "Context": st.LLM.ContextTokens,
		"Percent": base * 100 / max(1, st.LLM.ContextTokens), "HasLang": base != tokens, "LoadErr": "",
		"Source": skill.BuiltinSource(),
	}
	if loadErr != nil {
		d["LoadErr"] = loadErr.Error()
	}
	s.render(w, r, "skill.html", page{Title: "Review skill", Nav: "skill", D: d})
}

func (s *Server) skillUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 25<<20)
	file, hdr, err := r.FormFile("file")
	if err != nil {
		s.redirectErr(w, r, "/skill", fmt.Errorf("upload failed: %w", err))
		return
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		s.redirectErr(w, r, "/skill", err)
		return
	}
	s.settingsMu.Lock() // it may change the settings it reads here
	defer s.settingsMu.Unlock()
	st, err := s.bot.ReadSettings()
	if err != nil {
		s.unreadable(w, "read the settings", err)
		return
	}
	dir := s.bot.SkillDir(st)
	// A Skill folder the user pointed at a git clone is theirs to manage
	// (updated with git pull): an upload must not replace it.
	clone := st.Review.SkillDir != "" && inGitCheckout(dir)
	note := ""
	switch ext := strings.ToLower(filepath.Ext(hdr.Filename)); {
	case ext == ".zip" && clone:
		def := st
		def.Review.SkillDir = ""
		dir = s.bot.SkillDir(def) // the bot's own <data>/skill folder
		if err = skill.InstallZip(data, dir); err == nil {
			note = fmt.Sprintf(" Settings → Skill folder pointed at a git clone (%s), which was left untouched; it now points at the uploaded skill.", st.Review.SkillDir)
			err = settings.Save(s.store, def)
		}
	case ext == ".zip":
		// A folder the setting names may hold anything, if it was mistyped.
		if st.Review.SkillDir != "" {
			err = skill.OnlySkill(dir)
		}
		if err == nil {
			err = skill.InstallZip(data, dir)
		}
	case (ext == ".md" || ext == ".markdown") && clone:
		err = fmt.Errorf("the skill folder is a git clone (%s): edit SKILL.md there, or upload a .zip of a whole skill to install it separately", dir)
	case ext == ".md" || ext == ".markdown":
		err = writeSkillFile(st, dir, string(data))
	default:
		err = errors.New("upload a .zip of the skill folder or a SKILL.md file")
	}
	if err != nil {
		s.redirectErr(w, r, "/skill", err)
		return
	}
	sk, err := skill.Load(dir)
	if err != nil {
		s.redirectErr(w, r, "/skill", fmt.Errorf("installed %s, but it doesn't load: %w", hdr.Filename, err))
		return
	}
	s.store.Log("info", "", 0, fmt.Sprintf("installed skill %q from %s into %s (%d reference files)", sk.Name, hdr.Filename, dir, len(sk.References)))
	s.redirectMsg(w, r, "/skill", fmt.Sprintf("Installed skill %q from %s into %s, with %d reference files. It applies from the next review.%s",
		sk.Name, hdr.Filename, dir, len(sk.References), note))
}

// inGitCheckout reports whether dir is inside a git working tree.
func inGitCheckout(dir string) bool {
	d, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	for {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(d)
		if parent == d {
			return false
		}
		d = parent
	}
}

func (s *Server) skillSave(w http.ResponseWriter, r *http.Request) {
	content := r.FormValue("content")
	if strings.TrimSpace(content) == "" {
		s.redirectErr(w, r, "/skill", errors.New("SKILL.md can't be empty"))
		return
	}
	st, err := s.bot.ReadSettings()
	if err != nil {
		s.unreadable(w, "read the settings", err)
		return
	}
	if err := writeSkillFile(st, s.bot.SkillDir(st), content); err != nil {
		s.redirectErr(w, r, "/skill", err)
		return
	}
	s.redirectMsg(w, r, "/skill", "SKILL.md saved.")
}

// writeSkillFile saves SKILL.md into dir. While the bot's own skill folder
// has none, the bot is using its built-in skill, so the built-in reference
// files are written first: an edited SKILL.md then keeps them rather than
// losing them all. A folder named in Settings → Skill folder is the user's,
// and gets only the SKILL.md they saved.
func writeSkillFile(st settings.Settings, dir, content string) error {
	if st.Review.SkillDir == "" && !skill.HasSkillFile(dir) {
		if err := skill.InstallBuiltin(dir); err != nil {
			return err
		}
	}
	return skill.WriteSkillFile(dir, content)
}

// ---------- activity ----------

func (s *Server) activityPage(w http.ResponseWriter, r *http.Request) {
	acts, _ := s.store.RecentActivity(store.AllAccounts, 300, "", 0)
	s.render(w, r, "activity.html", page{Title: "Activity", Nav: "activity", D: acts})
}
