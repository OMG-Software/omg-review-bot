// Package web serves the management UI.
package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/bot"
	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

//go:embed templates/*.html static/*
var assets embed.FS

type Server struct {
	store  *store.Store
	bot    *bot.Bot
	log    *slog.Logger
	pages  map[string]*template.Template
	secret atomic.Pointer[[]byte] // the session signing key; replaced whole, never changed in place
	// secretMu makes saving a new key and publishing it one step, so two
	// rotations can't leave the server using one key and the database the
	// other.
	secretMu sync.Mutex
	knownKey []byte // signs the knownCookie; it never changes
	mux      *http.ServeMux
	// settingsMu makes each change to the instance's settings, from reading
	// them to saving them, one step, so two can't undo each other's.
	settingsMu sync.Mutex
	guard      *guard // limits guessing the administrator password
	// hosts are the further names the bot may be reached under (AllowHosts).
	hosts map[string]bool
	// webhookReads holds a place for each webhook body being read.
	webhookReads  chan struct{}
	webhookShares webhookShares
	// active counts the requests being answered (see Close).
	active    atomic.Int64
	closeWait time.Duration // how long Close waits for them (tests shorten it)
	// modelLocks holds a *sync.Mutex per organization, doing the same for
	// changes to its own models (see modelsLock).
	modelLocks sync.Map
	// signIns holds the ChatGPT sign-ins started on the models pages, until
	// the address each ended on is pasted back (see chatgptAction).
	signIns sync.Map
	// signInGens holds each model's sign-in generation (see signInGen).
	signInGens sync.Map

	// unreconciled holds the IDs of people whose access sign-in couldn't
	// update: none of their sessions count until a sign-in does. It's kept
	// in memory so it works even when the database can't record it.
	unreconciled sync.Map
	// syncAccess and endSessions are syncMemberships and the store's
	// BumpUserEpoch; tests replace them to make them fail.
	syncAccess  func(ctx context.Context, uc *github.UserClient, u *store.User) ([]string, error)
	endSessions func(userID int64) error
	// saveSecret stores a new signing key (tests slow it down).
	saveSecret func(hexKey string) error
	// retrying holds the IDs whose sessions retryEndSessions is still trying
	// to end in the database; retryWait is its first wait (tests shorten it).
	retrying  sync.Map
	retryWait time.Duration
	// userLocks holds a *sync.Mutex per person: a sign-in, from updating
	// their access to issuing the session, and each retry of ending their
	// sessions run one at a time, so one can't undo what another recorded.
	userLocks sync.Map
	// pending lists, on disk, the people whose sessions still have to be
	// ended in the database, so a restart doesn't let them back in.
	pending pendingEnds
	// runMarker is a file that exists while the server runs; see checkCleanStop.
	runMarker string
}

func New(st *store.Store, b *bot.Bot, log *slog.Logger) (*Server, error) {
	s := &Server{store: st, bot: b, log: log, pages: map[string]*template.Template{},
		guard: newGuard(), webhookReads: make(chan struct{}, webhookReadsAtOnce)}
	s.syncAccess, s.endSessions = s.syncMemberships, st.BumpUserEpoch
	s.saveSecret = func(v string) error { return st.Set(secretKey, v) }
	s.retryWait, s.closeWait = 15*time.Second, 5*time.Second
	s.pending.path = filepath.Join(b.DataDir(), "pending-session-ends.json")
	s.runMarker = filepath.Join(b.DataDir(), "running")
	if err := errors.Join(s.loadSecret(), s.loadKnownKey()); err != nil {
		return nil, err
	}
	if err := s.checkCleanStop(); err != nil {
		return nil, err
	}
	if err := s.resumePendingEnds(); err != nil {
		return nil, err
	}
	names, err := fs.Glob(assets, "templates/*.html")
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		base := strings.TrimPrefix(n, "templates/")
		if base == "layout.html" || base == "partials.html" {
			continue
		}
		t, err := template.New(base).Funcs(funcs).ParseFS(assets, "templates/layout.html", "templates/partials.html", n)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", n, err)
		}
		s.pages[base] = t
	}
	s.routes()
	return s, nil
}

func (s *Server) routes() {
	m := http.NewServeMux()
	static, _ := fs.Sub(assets, "static")
	m.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))

	// Sign-in.
	m.HandleFunc("GET /setup", s.setupPage)
	m.HandleFunc("POST /setup", s.setupSubmit)
	m.HandleFunc("GET /login", s.loginPage)
	m.HandleFunc("GET /admin-login", s.adminLoginPage)
	m.HandleFunc("POST /admin-login", s.adminLoginSubmit)
	m.HandleFunc("GET /auth/github", s.githubStart)
	m.HandleFunc("GET /auth/github/callback", s.githubCallback)
	m.HandleFunc("POST /logout", s.logout)
	m.HandleFunc("GET /account", s.accountPage)
	m.HandleFunc("POST /account", s.accountSubmit)
	m.HandleFunc("POST /account/signout-all", s.accountSignOutAll)

	// Everyone signed in (access is checked per organization).
	m.HandleFunc("GET /{$}", s.home)
	m.HandleFunc("GET /orgs", s.orgsPage)
	m.HandleFunc("GET /orgs/{org}", s.orgOverview)
	m.HandleFunc("GET /orgs/{org}/prs", s.orgPRs)
	m.HandleFunc("POST /orgs/{org}/prs/review-baseline", s.orgReviewBaselines)
	m.HandleFunc("GET /orgs/{org}/reviews", s.orgReviews)
	m.HandleFunc("GET /orgs/{org}/repos", s.orgRepos)
	m.HandleFunc("POST /orgs/{org}/repos/all", s.orgReposAll)
	m.HandleFunc("POST /orgs/{org}/repos/{id}/toggle", s.orgRepoToggle)
	m.HandleFunc("GET /orgs/{org}/members", s.orgMembers)
	m.HandleFunc("POST /orgs/{org}/members", s.orgMemberAdd)
	m.HandleFunc("POST /orgs/{org}/members/{uid}/role", s.orgMemberRole)
	m.HandleFunc("POST /orgs/{org}/members/{uid}/remove", s.orgMemberRemove)
	m.HandleFunc("POST /orgs/{org}/autojoin", s.orgAutoJoin)
	m.HandleFunc("GET /orgs/{org}/settings", s.orgSettings)
	m.HandleFunc("POST /orgs/{org}/settings", s.orgSettingsSubmit)
	m.HandleFunc("GET /orgs/{org}/models", s.orgModelsPage)
	m.HandleFunc("POST /orgs/{org}/models/{action}", s.orgModelsAction)
	m.HandleFunc("POST /orgs/{org}/models/{id}/{action}", s.orgModelsAction)
	m.HandleFunc("GET /orgs/{org}/activity", s.orgActivity)
	m.HandleFunc("GET /orgs/{org}/metrics", s.orgMetrics)
	m.HandleFunc("GET /prs/{owner}/{repo}/{number}", s.prPage)
	m.HandleFunc("GET /prs/{owner}/{repo}/{number}/progress", s.prProgress)
	m.HandleFunc("POST /prs/{owner}/{repo}/{number}/review", s.prReview)
	m.HandleFunc("POST /prs/{owner}/{repo}/{number}/replies", s.prReplies)
	m.HandleFunc("POST /prs/{owner}/{repo}/{number}/skip", s.prSkip)
	m.HandleFunc("GET /reviews/{id}", s.reviewPage)
	m.HandleFunc("GET /api/status", s.apiStatus)

	// Administrators only.
	a := func(pattern string, h http.HandlerFunc) { m.HandleFunc(pattern, s.adminOnly(h)) }
	a("GET /prs", s.prsPage)
	a("POST /prs/review-baseline", s.allReviewBaselines)
	a("GET /queue", s.queuePage)
	a("GET /metrics", s.adminMetrics)
	a("GET /reviews", s.reviewsPage)
	a("GET /repos", s.reposPage)
	a("POST /repos/sync", s.reposSync)
	a("POST /reviews/stop", s.reviewsStop)
	a("POST /reviews/resume", s.reviewsResume)
	a("POST /repos/all", s.reposAll)
	a("POST /repos/{id}/toggle", s.repoToggle)
	a("POST /repos/{id}/priority", s.repoPriority)
	a("GET /settings", s.settingsPage)
	a("POST /settings", s.settingsSubmit)
	a("GET /settings/models", s.instanceModelsPage)
	a("POST /settings/models/{action}", s.instanceModelsAction)
	a("POST /settings/models/{id}/{action}", s.instanceModelsAction)
	a("GET /skill", s.skillPage)
	a("POST /skill/upload", s.skillUpload)
	a("POST /skill/save", s.skillSave)
	a("GET /activity", s.activityPage)
	a("GET /admin/users", s.usersPage)
	a("POST /admin/users/{id}/admin", s.userSetAdmin)
	a("POST /admin/users/{id}/disable", s.userSetDisabled)
	a("GET /admin/webhooks", s.webhooksPage)
	a("POST /orgs/{org}/daily-limit", s.orgDailyLimit)
	a("POST /orgs/{org}/repos/{id}/priority", s.orgRepoPriority)
	a("POST /api/test/github", s.apiTestGitHub)
	s.mux = m
}

// publicPaths are reachable without signing in (once an admin password exists).
var publicPaths = map[string]bool{"/login": true, "/admin-login": true, "/auth/github": true, "/auth/github/callback": true}

const (
	// maxForm is the largest body of a request other than a skill upload or
	// a webhook, which have limits of their own.
	maxForm = 1 << 20
	// formTimeout is how long such a body may take to arrive.
	formTimeout = time.Minute
	// answerTimeout is how long a request may take in all, its answer sent;
	// modelAnswerTimeout is for the models pages, where testing a model
	// waits for it as long as its own timeout says (an hour at most).
	answerTimeout      = 15 * time.Minute
	modelAnswerTimeout = 70 * time.Minute
)

// ServeHTTP applies security headers, limits on the request, CSRF protection
// and authentication.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.active.Add(1)
	defer s.active.Add(-1)
	h := w.Header()
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: https:; style-src 'self'; script-src 'self'; frame-ancestors 'none'")

	path := r.URL.Path
	limit := answerTimeout
	if strings.Contains(path, "/models/") {
		limit = modelAnswerTimeout
	}
	rc := http.NewResponseController(w) // its errors: a test's recorder has no deadlines
	_ = rc.SetWriteDeadline(time.Now().Add(limit))
	if path == "/webhooks/github" {
		// Authenticated by its signature, not a session; GitHub sends no Origin.
		s.webhook(w, r)
		return
	}
	upload := path == "/skill/upload"
	if !upload && r.Body != nil && r.Body != http.NoBody {
		r.Body = http.MaxBytesReader(w, r.Body, maxForm)
		_ = rc.SetReadDeadline(time.Now().Add(formTimeout))
	}
	if strings.HasPrefix(path, "/static/") {
		s.mux.ServeHTTP(w, r)
		return
	}
	// Pages can hold private code and settings: no copy is kept by the
	// browser, or by a proxy on the way.
	h.Set("Cache-Control", "no-store")

	has, err := s.hasPassword()
	if err != nil {
		s.unreadable(w, "read the administrator password", err)
		return
	}
	if ok, err := s.hostAllowed(r.Host, has); err != nil {
		s.unreadable(w, "read the settings", err)
		return
	} else if !ok {
		s.unknownHost(w, r)
		return
	}
	changes := r.Method != http.MethodGet && r.Method != http.MethodHead
	if changes && !s.sameOrigin(r) {
		http.Error(w, "cross-origin request blocked", http.StatusForbidden)
		return
	}
	switch {
	case !has:
		if path != "/setup" {
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
	case path == "/setup":
		http.Redirect(w, r, "/admin-login", http.StatusSeeOther)
		return
	case publicPaths[path]:
	default:
		v := s.sessionViewer(r)
		if v == nil {
			if strings.HasPrefix(path, "/api/") {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "message": "not signed in"})
				return
			}
			to := "/login"
			if r.Method == http.MethodGet && path != "/" {
				to += "?next=" + url.QueryEscape(r.URL.RequestURI())
			}
			http.Redirect(w, r, to, http.StatusSeeOther)
			return
		}
		r = withViewer(r, v)
		if v.Local && s.knownBrowser(r) == "" {
			s.rememberBrowser(w, r) // signed in before the bot kept this
		}
	}
	if changes && !upload && !readForm(w, r) {
		return
	}
	s.mux.ServeHTTP(w, r)
}

// readForm reads the whole form before its handler runs, and answers the
// request itself if it can't: to the handler, a form that was too large or
// broke off would look like one whose fields were left blank.
func readForm(w http.ResponseWriter, r *http.Request) bool {
	err := r.ParseForm()
	if err == nil {
		// Within maxForm, so it's all kept in memory, with no temporary files.
		if err = r.ParseMultipartForm(2 * maxForm); errors.Is(err, http.ErrNotMultipart) {
			err = nil
		}
	}
	if err == nil && r.Body != nil {
		_, err = io.Copy(io.Discard, r.Body) // what follows a multipart form's end
	}
	var tooLarge *http.MaxBytesError
	switch {
	case err == nil:
		return true
	case errors.As(err, &tooLarge):
		http.Error(w, "The form is too large, so nothing was saved.", http.StatusRequestEntityTooLarge)
	default:
		http.Error(w, "The form didn't arrive whole, so nothing was saved. Go back and try again.", http.StatusBadRequest)
	}
	return false
}

// unreadable answers a request that can't be let through or refused while
// the database can't be read.
func (s *Server) unreadable(w http.ResponseWriter, what string, err error) {
	s.log.Error(what, "err", err)
	http.Error(w, "The bot can't read its database right now. Try again in a moment; if it keeps happening, check the bot's log.", http.StatusServiceUnavailable)
}

// adminOnly restricts a handler to administrators.
func (s *Server) adminOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if v := me(r); v == nil || !v.Admin {
			s.forbidden(w, r, "This page is for administrators.")
			return
		}
		h(w, r)
	}
}

func (s *Server) forbidden(w http.ResponseWriter, r *http.Request, msg string) {
	w.WriteHeader(http.StatusForbidden)
	s.render(w, r, "message.html", page{Title: "Not allowed", D: map[string]any{"Heading": "Not allowed", "Text": msg}})
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNotFound)
	s.render(w, r, "message.html", page{Title: "Not found", D: map[string]any{"Heading": "Not found",
		"Text": "That page doesn't exist, or you don't have access to it."}})
}

type page struct {
	Title  string
	Code   int // the HTTP status, if not 200
	Nav    string
	Msg    string
	Err    string
	Auth   bool
	V      *viewer
	Org    *store.Org // set on organization pages: shows the organization's tabs
	Role   string     // the viewer's role in Org
	Tab    string     // the active organization tab
	Status bot.Status
	D      any
}

// CanManage reports whether the viewer may change Org.
func (p page) CanManage() bool { return p.Role == "admin" || p.Role == store.RoleOwner }

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, p page) {
	q := r.URL.Query()
	if p.Msg == "" {
		p.Msg = s.flashed(r, q, "msg")
	}
	if p.Err == "" {
		p.Err = s.flashed(r, q, "err")
	}
	p.V = me(r)
	p.Auth = p.V != nil
	p.Status = s.statusFor(p.V)
	if p.Org != nil && p.Role == "" {
		p.Role = p.V.Role(p.Org.ID)
	}
	t := s.pages[name]
	if t == nil {
		http.Error(w, "unknown page "+name, http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", p); err != nil {
		s.log.Error("render", "page", name, "err", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if p.Code != 0 {
		w.WriteHeader(p.Code)
	}
	_, _ = buf.WriteTo(w)
}

func (s *Server) redirectMsg(w http.ResponseWriter, r *http.Request, to, msg string) {
	http.Redirect(w, r, s.withFlash(r, to, "msg", msg), http.StatusSeeOther)
}

func (s *Server) redirectErr(w http.ResponseWriter, r *http.Request, to string, err error) {
	http.Redirect(w, r, s.withFlash(r, to, "err", err.Error()), http.StatusSeeOther)
}

// withFlash adds a message (k "msg" or "err") to the address to, for the
// page there to show. It's signed for the person it's meant for, so a link
// made by anyone else can't put words on the bot's pages.
func (s *Server) withFlash(r *http.Request, to, k, v string) string {
	u, err := url.Parse(to)
	if err != nil {
		return to
	}
	q := u.Query()
	q.Del("msg")
	q.Del("err")
	q.Set(k, v)
	q.Set("sig", s.sign(flashPayload(r, k, v)))
	u.RawQuery = q.Encode()
	return u.String()
}

// flashed returns the message k of the address, if the bot put it there for
// this viewer.
func (s *Server) flashed(r *http.Request, q url.Values, k string) string {
	v := q.Get(k)
	if v == "" || !hmac.Equal([]byte(q.Get("sig")), []byte(s.sign(flashPayload(r, k, v)))) {
		return ""
	}
	return v
}

func flashPayload(r *http.Request, k, v string) string {
	who := "nobody"
	if m := me(r); m != nil {
		who = strconv.FormatInt(m.ID, 10)
	}
	return "flash|" + who + "|" + k + "|" + v
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

var funcs = template.FuncMap{
	// earlier: kept under the name of a repository whose name another one
	// has since taken, so there's no PR page to link to.
	"earlier": func(repo string) bool { return strings.HasSuffix(repo, store.EarlierRepoSuffix) },
	"ago": func(unix int64) string {
		if unix == 0 {
			return "—"
		}
		return agoString(time.Since(time.Unix(unix, 0)))
	},
	"agoT": func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		return agoString(time.Since(t))
	},
	"when": func(unix int64) string {
		if unix == 0 {
			return ""
		}
		return time.Unix(unix, 0).Format("2006-01-02 15:04:05")
	},
	"short": func(s string) string {
		if len(s) > 7 {
			return s[:7]
		}
		return s
	},
	"lines":     func(ss []string) string { return strings.Join(ss, "\n") },
	"join":      strings.Join,
	"hasPrefix": strings.HasPrefix,
	"dur": func(a, b int64) string {
		if a == 0 || b == 0 {
			return ""
		}
		return (time.Duration(b-a) * time.Second).String()
	},
	"secs": func(n int) string {
		if n <= 0 {
			return "—"
		}
		return (time.Duration(n) * time.Second).String()
	},
	"div":         func(a, b int) int { return a / max(1, b) },
	"add":         func(a, b int) int { return a + b },
	"sum64":       func(a, b int64) int64 { return a + b },
	"secsBetween": func(a, b int64) int64 { return b - a },
	// dict builds a map from key, value pairs, to pass several values to a template.
	"dict": func(kv ...any) (map[string]any, error) {
		if len(kv)%2 != 0 {
			return nil, errors.New("dict needs key, value pairs")
		}
		m := make(map[string]any, len(kv)/2)
		for i := 0; i < len(kv); i += 2 {
			k, ok := kv[i].(string)
			if !ok {
				return nil, fmt.Errorf("dict key %v isn't a string", kv[i])
			}
			m[k] = kv[i+1]
		}
		return m, nil
	},
	"sub":           func(a, b int) int { return a - b },
	"num":           humanNum,
	"num64":         func(n int64) string { return humanNum(int(n)) },
	"orgPath":       func(login string) string { return "/orgs/" + url.PathEscape(login) },
	"dayChart":      dayChart,
	"sevChart":      sevChart,
	"rankChart":     rankChart,
	"sevStackChart": sevStackChart,
	"sevDayChart":   sevDayChart,
	"orgDayChart":   orgDayChart,
	"periodUnit":    periodUnit,
	"ms": func(n int64) string {
		if n <= 0 {
			return "—"
		}
		return (time.Duration(n) * time.Millisecond).Round(100 * time.Millisecond).String()
	},
	"query": func(base string, kv ...any) string {
		q := url.Values{}
		for i := 0; i+1 < len(kv); i += 2 {
			if v := fmt.Sprint(kv[i+1]); v != "" && v != "0" {
				q.Set(fmt.Sprint(kv[i]), v)
			}
		}
		if len(q) == 0 {
			return base
		}
		return base + "?" + q.Encode()
	},
}

// humanNum shortens large counts: 1234 -> 1.2k, 2500000 -> 2.5M.
func humanNum(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 10_000:
		return fmt.Sprintf("%dk", n/1000)
	case n >= 1000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

func agoString(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}
