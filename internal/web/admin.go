package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// ---------- users ----------

func (s *Server) usersPage(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.ListUsers()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	orgs, err := s.store.MembershipsByUser()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, "users.html", page{Title: "Users", Nav: "users", D: map[string]any{
		"Users": users, "Orgs": orgs, "Me": me(r).ID,
	}})
}

// userFor loads the user in the URL; an administrator can't change their own
// account here, so nobody locks themselves out.
func (s *Server) userFor(w http.ResponseWriter, r *http.Request) *store.User {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	u, err := s.store.GetUser(id)
	if err != nil || u == nil {
		s.notFound(w, r)
		return nil
	}
	if u.ID == me(r).ID {
		s.redirectErr(w, r, "/admin/users", errors.New("you can't change your own account; ask another administrator"))
		return nil
	}
	return u
}

func (s *Server) userSetAdmin(w http.ResponseWriter, r *http.Request) {
	u := s.userFor(w, r)
	if u == nil {
		return
	}
	on := r.FormValue("on") == "1"
	if err := s.store.SetUserAdmin(u.ID, on); err != nil {
		s.redirectErr(w, r, "/admin/users", err)
		return
	}
	verb := map[bool]string{true: "made @%s an administrator", false: "removed @%s as an administrator"}[on]
	s.store.Log("info", "", 0, me(r).Display()+" "+fmt.Sprintf(verb, u.Login))
	s.redirectMsg(w, r, "/admin/users", "Done: "+fmt.Sprintf(verb, u.Login)+".")
}

func (s *Server) userSetDisabled(w http.ResponseWriter, r *http.Request) {
	u := s.userFor(w, r)
	if u == nil {
		return
	}
	on := r.FormValue("on") == "1"
	if err := s.store.SetUserDisabled(u.ID, on); err != nil {
		s.redirectErr(w, r, "/admin/users", err)
		return
	}
	verb := map[bool]string{true: "blocked @%s (signed out everywhere)", false: "unblocked @%s"}[on]
	s.store.Log("info", "", 0, me(r).Display()+" "+fmt.Sprintf(verb, u.Login))
	s.redirectMsg(w, r, "/admin/users", "Done: "+fmt.Sprintf(verb, u.Login)+".")
}

// ---------- webhooks ----------

func (s *Server) webhooksPage(w http.ResponseWriter, r *http.Request) {
	ds, err := s.store.RecentDeliveries(200)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	names := map[int64]string{}
	if orgs, err := s.store.ListOrgs(); err == nil {
		for _, o := range orgs {
			names[o.ID] = o.Login
		}
	}
	st := s.bot.Settings()
	s.render(w, r, "webhooks.html", page{Title: "Webhooks", Nav: "settings", D: map[string]any{
		"Deliveries": ds, "Names": names, "On": st.GitHub.WebhookSecret != "", "URL": publicURL(st, r) + "/webhooks/github",
		"Interval": st.Poll.WebhookIntervalSeconds,
	}})
}

// maxWebhookBody is the largest webhook payload the bot accepts.
const maxWebhookBody = 5 << 20

const (
	// webhookReadsAtOnce is how many webhook bodies are held in memory
	// before their signatures are checked; more wait for up to webhookWait.
	webhookReadsAtOnce = 16
	// webhookReadsPerAddress is how many of those one address may take.
	webhookReadsPerAddress = 4
	webhookWait            = 5 * time.Second
	// webhookTimeout is how long a body may take to arrive: GitHub itself
	// gives up on a delivery after 10 seconds.
	webhookTimeout = 10 * time.Second
)

// webhookShares holds each address's own places for the bodies being read, so
// one address that sends them slowly can't take every place.
type webhookShares struct {
	mu sync.Mutex
	m  map[string]*webhookShare
}

type webhookShare struct {
	places chan struct{}
	users  int // requests that hold or wait for a place
}

// of returns the places of the address key. done must be called once the
// request no longer uses them.
func (s *webhookShares) of(key string) (places chan struct{}, done func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.m[key]
	if c == nil {
		if s.m == nil {
			s.m = map[string]*webhookShare{}
		}
		c = &webhookShare{places: make(chan struct{}, webhookReadsPerAddress)}
		s.m[key] = c
	}
	c.users++
	return c.places, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if c.users--; c.users == 0 {
			delete(s.m, key)
		}
	}
}

// webhookBody reads a delivery's body and checks its signature, answering
// the request itself if either fails.
func (s *Server) webhookBody(w http.ResponseWriter, r *http.Request, secret string) ([]byte, bool) {
	// Anyone can send one, and it's read before the signature can be
	// checked, so it's kept small (the events the bot subscribes to carry no
	// diffs and are far below the limit), and only so many are held at once.
	if r.ContentLength > maxWebhookBody {
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return nil, false
	}
	wait := time.NewTimer(webhookWait)
	defer wait.Stop()
	places := []chan struct{}{s.webhookReads}
	if who := clientOf(r); !who.shared {
		// Its own share first, so waiting for that takes nobody else's place.
		own, done := s.webhookShares.of(who.key)
		defer done()
		places = []chan struct{}{own, s.webhookReads}
	}
	for _, p := range places {
		select {
		case p <- struct{}{}:
			defer func() { <-p }()
		case <-wait.C:
			http.Error(w, "too many deliveries at once; try again", http.StatusServiceUnavailable)
			return nil, false
		case <-r.Context().Done():
			return nil, false
		}
	}
	if r.Body != http.NoBody {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(webhookTimeout))
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBody))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return nil, false
	case err != nil:
		http.Error(w, "the payload didn't arrive whole", http.StatusBadRequest)
		return nil, false
	}
	if !github.VerifySignature(secret, body, r.Header.Get("X-Hub-Signature-256")) {
		s.log.Warn("webhook with a bad signature", "remote", r.RemoteAddr, "event", r.Header.Get("X-GitHub-Event"))
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return nil, false
	}
	return body, true
}

// webhook receives GitHub's deliveries. It answers quickly: the bot only
// records state and queues work, and GitHub gives up after 10 seconds.
func (s *Server) webhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "webhooks are POSTed", http.StatusMethodNotAllowed)
		return
	}
	st, err := s.bot.ReadSettings()
	if err != nil {
		s.unreadable(w, "read the settings", err)
		return
	}
	secret := st.GitHub.WebhookSecret
	if secret == "" {
		http.Error(w, "webhooks are not enabled on this bot (no webhook secret is set)", http.StatusNotFound)
		return
	}
	body, ok := s.webhookBody(w, r, secret)
	if !ok {
		return
	}
	event := r.Header.Get("X-GitHub-Event")
	id := r.Header.Get("X-GitHub-Delivery")
	if id == "" {
		id = fmt.Sprintf("local-%d", time.Now().UnixNano())
	}
	d := store.Delivery{ID: id, Event: event}
	var probe github.WebhookEvent
	if json.Unmarshal(body, &probe) == nil {
		d.Action = probe.Action
		if probe.Repository != nil {
			d.Repo = probe.Repository.FullName
		}
	}
	claim, err := s.store.RecordDelivery(d)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if claim == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": "duplicate delivery ignored"})
		return
	}
	account, result, err := s.bot.HandleWebhook(event, body)
	if err != nil {
		result = "error: " + err.Error()
	}
	if serr := s.store.SetDeliveryResult(id, claim, account, result); serr != nil {
		// The delivery stays unfinished, so a redelivery after the claim
		// lapses runs it again.
		s.log.Error("save webhook delivery result", "delivery", id, "err", serr)
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "result": result})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result})
}
