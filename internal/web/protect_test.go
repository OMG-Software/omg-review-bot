package web

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

const adminPW = "admin-password-1"

// signInAdmin sets the administrator password and signs s.cl in with it.
func (s *testSite) signInAdmin() {
	s.t.Helper()
	// One round, as the real number is slow by design.
	key, err := pbkdf2.Key(sha256.New, adminPW, []byte("salt"), 1, 32)
	if err != nil {
		s.t.Fatal(err)
	}
	enc := base64.RawStdEncoding
	if err := s.st.Set(pwKey, "pbkdf2-sha256$1$"+enc.EncodeToString([]byte("salt"))+"$"+enc.EncodeToString(key)); err != nil {
		s.t.Fatal(err)
	}
	if code, _ := s.post("/admin-login", url.Values{"password": {adminPW}}); code != http.StatusSeeOther {
		s.t.Fatalf("administrator sign-in = %d", code)
	}
}

// request sends one straight to the server, under any host name and from any
// address.
func (s *testSite) request(method, target, host string, form url.Values, change func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
	r.Host = host
	r.RemoteAddr = "203.0.113.5:4000"
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", "http://"+host)
	}
	if change != nil {
		change(r)
	}
	w := httptest.NewRecorder()
	s.srv.ServeHTTP(w, r)
	return w
}

func setupForm(pw string) url.Values { return url.Values{"password": {pw}, "confirm": {pw}} }

// TestSetupClosedWhileUnreadable: a database that can't be read isn't one
// with no password, so the setup page stays shut, as does everything else.
func TestSetupClosedWhileUnreadable(t *testing.T) {
	s := newTestSite(t)
	if code, _, hdr := s.get("/setup"); code != http.StatusSeeOther || hdr.Get("Location") != "/admin-login" {
		t.Fatalf("/setup with a password set = %d %s", code, hdr.Get("Location"))
	}
	s.st.Close()
	for _, p := range []string{"/setup", "/admin-login", "/login", "/settings"} {
		if code, _, _ := s.get(p); code != http.StatusServiceUnavailable {
			t.Errorf("GET %s with the database unreadable = %d, want 503", p, code)
		}
	}
	code, hdr := s.post("/setup", setupForm("another-password"))
	if code != http.StatusServiceUnavailable || hdr.Get("Set-Cookie") != "" {
		t.Errorf("POST /setup with the database unreadable = %d, cookie %q", code, hdr.Get("Set-Cookie"))
	}
}

// TestSetupOnce: a setup request let in before the password was set, whose
// form arrives after, doesn't replace it.
func TestSetupOnce(t *testing.T) {
	s := newTestSite(t)
	if err := s.st.Delete(pwKey); err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", strings.TrimPrefix(s.ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	late := setupForm("late-password-1").Encode()
	fmt.Fprintf(conn, "POST /setup HTTP/1.1\r\nHost: %s\r\nOrigin: %s\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n",
		strings.TrimPrefix(s.ts.URL, "http://"), s.ts.URL, len(late))
	br := bufio.NewReader(conn)
	if line, err := br.ReadString('\n'); err != nil || !strings.Contains(line, "100 Continue") { // it's let in
		t.Fatalf("held request: %q, %v", line, err)
	}
	_, _ = br.ReadString('\n')

	if code, hdr := s.post("/setup", setupForm(adminPW)); code != http.StatusSeeOther || !strings.HasPrefix(hdr.Get("Location"), "/settings?") {
		t.Fatalf("setup = %d %s", code, hdr.Get("Location"))
	}
	if code, body, _ := s.get("/settings"); code != http.StatusOK || !strings.Contains(body, "Private key") {
		t.Fatalf("signed in by setup: /settings = %d", code)
	}
	secret, _, _ := s.st.Get(secretKey)

	if _, err := io.WriteString(conn, late); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resp.Header.Get("Location"), "/admin-login") || resp.Header.Get("Set-Cookie") != "" {
		t.Errorf("late setup = %d to %q, cookies %q", resp.StatusCode, resp.Header.Get("Location"), resp.Header["Set-Cookie"])
	}
	stored, _, _ := s.st.Get(pwKey)
	if !checkPassword(stored, adminPW) {
		t.Error("the late setup request replaced the password")
	}
	if now, _, _ := s.st.Get(secretKey); now != secret {
		t.Error("the late setup request replaced the signing key")
	}
	acts, _ := s.st.RecentActivity(store.AllAccounts, 5, "", 0)
	if len(acts) != 1 || !strings.Contains(acts[0].Message, "password set on the setup page") {
		t.Errorf("activity = %+v, want the one setup", acts)
	}
}

// TestAppKeyStaysWithItsAddress: the saved private key is used only with the
// API address it was saved for, and the client secret isn't kept for another.
func TestAppKeyStaysWithItsAddress(t *testing.T) {
	s := newTestSite(t)
	s.signInAdmin()
	var calls []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		http.NotFound(w, r)
	}))
	defer other.Close()
	saved, err := settings.Load(s.st)
	if err != nil {
		t.Fatal(err)
	}
	form := func(api, key string) url.Values {
		return url.Values{"gh_app_id": {"1"}, "gh_api_base": {api}, "gh_private_key": {key}, "gh_client_id": {"Iv-test"}}
	}

	s.post("/api/test/github", form(other.URL, ""))
	_, hdr := s.post("/settings", form(other.URL, ""))
	if len(calls) != 0 {
		t.Errorf("the saved key was used with another address: %v", calls)
	}
	if loc, _ := url.Parse(hdr.Get("Location")); !strings.Contains(loc.Query().Get("err"), "paste the App's private key again") {
		t.Errorf("saving another address without the key: %s", loc)
	}
	if got, _ := settings.Load(s.st); got.GitHub.APIBaseURL != saved.GitHub.APIBaseURL || got.GitHub.PrivateKey != saved.GitHub.PrivateKey {
		t.Error("the refused save changed the settings")
	}

	// The same address needs nothing entered again.
	s.post("/settings", form(s.cfg.GitHub.APIBaseURL+"/", ""))
	if got, _ := settings.Load(s.st); got.GitHub.PrivateKey != saved.GitHub.PrivateKey || got.GitHub.ClientSecret != "shh" {
		t.Error("saving with the address unchanged lost a secret")
	}
	// With the key entered, the new address is tested and saved.
	key := testPEM(t)
	s.post("/api/test/github", form(other.URL, key))
	if len(calls) == 0 {
		t.Error("the test with the key entered didn't reach the new address")
	}
	_, hdr = s.post("/settings", form(other.URL, key))
	got, _ := settings.Load(s.st)
	if got.GitHub.APIBaseURL != other.URL || got.GitHub.PrivateKey != strings.TrimSpace(key) || got.GitHub.ClientSecret != "" {
		t.Errorf("saved %s, key kept %v, client secret %q", got.GitHub.APIBaseURL, got.GitHub.PrivateKey == strings.TrimSpace(key), got.GitHub.ClientSecret)
	}
	if !strings.Contains(hdr.Get("Location"), "client+secret") {
		t.Errorf("the page doesn't say the client secret was removed: %s", hdr.Get("Location"))
	}
}

// TestPasswordGuessesLimited: wrong passwords sent at once are checked only
// a few at a time, and an address that keeps getting it wrong has to wait,
// without keeping out anyone else, or a browser that's known.
func TestPasswordGuessesLimited(t *testing.T) {
	s := newTestSite(t)
	s.signInAdmin()
	s.srv.guard.delay, s.srv.guard.firstWait = 30*time.Millisecond, time.Minute
	try := func(pw, from string, change func(*http.Request)) int {
		return s.request(http.MethodPost, "/admin-login", "127.0.0.1", url.Values{"password": {pw}}, func(r *http.Request) {
			r.RemoteAddr = from + ":4000"
			if change != nil {
				change(r)
			}
		}).Code
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for i := range 60 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code := try("wrong", fmt.Sprintf("198.51.100.%d", i), nil)
			mu.Lock()
			codes[code]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if checked := codes[http.StatusOK]; checked == 0 || checked >= 40 || codes[http.StatusTooManyRequests] == 0 {
		t.Errorf("60 guesses at once = %v, want most refused", codes)
	}

	for range freeGuesses {
		if code := try("wrong", "203.0.113.5", nil); code != http.StatusOK {
			t.Fatalf("a wrong password = %d", code)
		}
	}
	if code := try(adminPW, "203.0.113.5", nil); code != http.StatusTooManyRequests {
		t.Errorf("after %d wrong passwords the next try = %d, want 429", freeGuesses, code)
	}
	if code := try(adminPW, "203.0.113.6", nil); code != http.StatusSeeOther {
		t.Errorf("the right password from another address = %d", code)
	}
	// A browser that signed in with the password before isn't held up, even
	// at that address.
	home, _ := url.Parse(s.ts.URL)
	known := func(r *http.Request) {
		for _, c := range s.cl.Jar.Cookies(home) {
			if c.Name == knownCookie {
				r.AddCookie(c)
			}
		}
	}
	if code := try(adminPW, "203.0.113.5", known); code != http.StatusSeeOther {
		t.Errorf("the right password from a known browser = %d", code)
	}
	// Behind a proxy that doesn't say who it passes on, nobody waits for
	// someone else's mistakes; one that does has each visitor counted alone.
	for range freeGuesses + 1 {
		try("wrong", "127.0.0.1", nil)
		try("wrong", "127.0.0.1", func(r *http.Request) { r.Header.Set("X-Forwarded-For", "203.0.113.5, 192.0.2.1") })
	}
	if code := try(adminPW, "127.0.0.1", nil); code != http.StatusSeeOther {
		t.Errorf("the right password through a shared proxy = %d", code)
	}
	for range freeGuesses + 1 { // the same for a proxy on another machine or in a container
		try("wrong", "172.17.0.1", nil)
	}
	if code := try(adminPW, "172.17.0.1", nil); code != http.StatusSeeOther {
		t.Errorf("the right password through a shared proxy on a private address = %d", code)
	}
	if code := try(adminPW, "127.0.0.1", func(r *http.Request) { r.Header.Set("X-Forwarded-For", "192.0.2.1") }); code != http.StatusTooManyRequests {
		t.Errorf("a visitor behind the proxy who guessed wrong = %d, want 429", code)
	}
	if code := try(adminPW, "127.0.0.1", func(r *http.Request) { r.Header.Set("X-Forwarded-For", "192.0.2.2") }); code != http.StatusSeeOther {
		t.Errorf("another visitor behind the proxy = %d", code)
	}

	// Noted in the activity, but a flood doesn't fill it.
	acts, _ := s.st.RecentActivity(store.AllAccounts, 300, "", 0)
	wrong := 0
	for _, a := range acts {
		if strings.HasPrefix(a.Message, "wrong administrator password from ") {
			wrong++
		}
	}
	if wrong == 0 || wrong > guessLogBurst {
		t.Errorf("%d activity entries for wrong passwords, want 1 to %d", wrong, guessLogBurst)
	}
}

// TestAccountPasswordGuessesLimited: the Account page's current password is
// guarded the same way.
func TestAccountPasswordGuessesLimited(t *testing.T) {
	s := newTestSite(t)
	s.signInAdmin()
	s.srv.guard.delay, s.srv.guard.firstWait = time.Millisecond, time.Minute
	change := func(cur, pw string) (int, http.Header) {
		return s.post("/account", url.Values{"current": {cur}, "password": {pw}, "confirm": {pw}})
	}
	for range freeGuesses {
		if code, _ := change("wrong", "new-password-1"); code != http.StatusOK {
			t.Fatalf("a wrong current password = %d", code)
		}
	}
	code, hdr := change(adminPW, "new-password-1")
	if code != http.StatusTooManyRequests || hdr.Get("Retry-After") == "" {
		t.Errorf("after %d wrong passwords = %d, Retry-After %q", freeGuesses, code, hdr.Get("Retry-After"))
	}
	s.srv.guard = newGuard() // the wait is over
	old := s.cl.Jar.Cookies(mustURL(t, s.ts.URL))
	if code, hdr := change(adminPW, "new-password-1"); code != http.StatusSeeOther || !strings.Contains(hdr.Get("Location"), "Password+changed") {
		t.Fatalf("changing the password = %d %s", code, hdr.Get("Location"))
	}
	if code, body, _ := s.get("/account"); code != http.StatusOK || strings.Contains(body, "Password changed.") {
		t.Errorf("/account after the change = %d", code) // (no message without its signed address)
	}
	s.cl = s.newClient()
	s.cl.Jar.SetCookies(mustURL(t, s.ts.URL), old)
	if code, _, _ := s.get("/settings"); code == http.StatusOK {
		t.Error("a session from before the password change still works")
	}
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// TestBodiesLimited: no request that needs no sign-in stores a large body,
// whatever its method, and a form cut off by the limit changes nothing.
func TestBodiesLimited(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	s := newTestSite(t)
	var big bytes.Buffer
	mw := multipart.NewWriter(&big)
	fw, _ := mw.CreateFormFile("f", "f")
	_, _ = fw.Write(make([]byte, 3*maxForm))
	_ = mw.Close()
	for _, c := range []struct{ method, path string }{
		{"POST", "/admin-login"}, {"GET", "/admin-login"}, {"HEAD", "/admin-login"}, {"GET", "/login"},
		{"GET", "/auth/github"}, {"GET", "/auth/github/callback"}, {"POST", "/setup"}, {"GET", "/static/app.js"},
	} {
		body := &countingReader{r: bytes.NewReader(big.Bytes())}
		r := httptest.NewRequest(c.method, c.path, body)
		r.Host = "127.0.0.1"
		r.Header.Set("Origin", "http://127.0.0.1")
		r.Header.Set("Content-Type", mw.FormDataContentType())
		w := httptest.NewRecorder()
		s.srv.ServeHTTP(w, r)
		if body.n > maxForm+64<<10 {
			t.Errorf("%s %s read %d bytes", c.method, c.path, body.n)
		}
		if c.method == "POST" && c.path == "/admin-login" && w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("a form over the limit = %d, want 413", w.Code)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "multipart-*")); len(left) > 0 {
		t.Errorf("stored %v", left)
	}

	s.signInAdmin()
	before, _ := settings.Load(s.st)
	if code, _ := s.post("/settings", url.Values{"gh_app_id": {"7"}, "pad": {strings.Repeat("x", maxForm)}}); code != http.StatusRequestEntityTooLarge {
		t.Errorf("settings form over the limit = %d", code)
	}
	if after, _ := settings.Load(s.st); after.GitHub.AppID != before.GitHub.AppID || after.GitHub.ClientID != before.GitHub.ClientID {
		t.Error("a form that was cut off was saved")
	}
	// An ordinary form, sent as multipart (as the page's scripts do), works.
	var small bytes.Buffer
	mw = multipart.NewWriter(&small)
	_ = mw.WriteField("strategy", settings.StrategyRoundRobin)
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, s.ts.URL+"/settings/models/strategy", &small)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", s.ts.URL)
	resp, err := s.cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got, _ := settings.Load(s.st); got.Models.Strategy != settings.StrategyRoundRobin {
		t.Errorf("a multipart form wasn't read: %d", resp.StatusCode)
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// TestWebhookBodiesLimited: only so many bodies are read at once, and a
// delivery gets its turn once one is done.
func TestWebhookBodiesLimited(t *testing.T) {
	s := newTestSite(t)
	send := func(length int64) *httptest.ResponseRecorder {
		body := `{"zen":"ok"}`
		r := httptest.NewRequest(http.MethodPost, "/webhooks/github", strings.NewReader(body))
		r.Host = "hooks.example" // GitHub may know the bot by any name
		if length > 0 {
			r.ContentLength = length
		}
		r.Header.Set("X-GitHub-Event", "ping")
		r.Header.Set("X-Hub-Signature-256", github.Sign("hook-secret", []byte(body)))
		w := httptest.NewRecorder()
		s.srv.ServeHTTP(w, r)
		return w
	}
	if w := send(maxWebhookBody + 1); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a payload over the limit = %d", w.Code)
	}
	for range cap(s.srv.webhookReads) {
		s.srv.webhookReads <- struct{}{}
	}
	done := make(chan int, 1)
	go func() { done <- send(0).Code }()
	select {
	case code := <-done:
		t.Fatalf("read with every place taken: %d", code)
	case <-time.After(100 * time.Millisecond):
	}
	<-s.srv.webhookReads
	if code := <-done; code != http.StatusOK {
		t.Errorf("delivery once there's room = %d", code)
	}
	for len(s.srv.webhookReads) > 0 {
		<-s.srv.webhookReads
	}

	// One address that never sends its bodies leaves places for the others.
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range 2 * webhookReadsAtOnce {
		wg.Go(func() {
			pr, pw := io.Pipe()
			defer pw.Close()
			stop := context.AfterFunc(ctx, func() { _ = pw.CloseWithError(io.ErrUnexpectedEOF) })
			defer stop()
			r := httptest.NewRequest(http.MethodPost, "/webhooks/github", pr).WithContext(ctx)
			r.RemoteAddr = "203.0.113.9:4000"
			s.srv.ServeHTTP(httptest.NewRecorder(), r)
		})
	}
	for end := time.Now().Add(5 * time.Second); len(s.srv.webhookReads) < webhookReadsPerAddress && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(s.srv.webhookReads); n != webhookReadsPerAddress {
		t.Errorf("one address holds %d places, want %d", n, webhookReadsPerAddress)
	}
	if code := send(0).Code; code != http.StatusOK {
		t.Errorf("a delivery meanwhile = %d", code)
	}
	cancel()
	wg.Wait()
	if n := len(s.srv.webhookShares.m); n != 0 {
		t.Errorf("%d addresses remembered with nothing being read", n)
	}
}

// failSettings makes reading the stored settings fail, and undoes it.
func (s *testSite) failSettings() (restore func()) {
	s.t.Helper()
	raw, _, err := s.st.Get("settings")
	if err != nil || raw == "" {
		s.t.Fatalf("stored settings: %q, %v", raw, err)
	}
	if err := s.st.Set("settings", "{"); err != nil {
		s.t.Fatal(err)
	}
	return func() {
		s.t.Helper()
		if now, _, _ := s.st.Get("settings"); now != "{" {
			s.t.Errorf("settings that couldn't be read were replaced with %.80s", now)
		}
		if err := s.st.Set("settings", raw); err != nil {
			s.t.Fatal(err)
		}
	}
}

// TestUnreadableSettingsNotReplaced: while the settings can't be read, no
// page offers a form of defaults and no save replaces them; GitHub sign-in
// doesn't give access the allow-list might exclude.
func TestUnreadableSettingsNotReplaced(t *testing.T) {
	s := newTestSite(t)
	s.seedOrgs()
	s.signInAdmin()
	restore := s.failSettings()
	for _, p := range []string{"/settings", "/settings/models", "/skill", "/orgs/acme/settings"} {
		if code, _, _ := s.get(p); code != http.StatusServiceUnavailable {
			t.Errorf("GET %s = %d, want 503", p, code)
		}
	}
	for path, form := range map[string]url.Values{
		"/settings":                   {"gh_app_id": {"1"}},
		"/settings/models/strategy":   {"strategy": {settings.StrategySingle}},
		"/settings/models/add":        {"provider": {"openai"}, "base_url": {"http://127.0.0.1:9/v1"}, "model": {"x"}, "context": {"16384"}, "max_output": {"2048"}},
		"/settings/models/x/delete":   {"all": {"1"}},
		"/skill/save":                 {"content": {"x"}},
		"/orgs/acme/settings":         {"rv_enabled": {"on"}},
		"/settings/models/m1/chatgpt": {},
	} {
		if code, hdr := s.post(path, form); code < 400 && !strings.Contains(hdr.Get("Location"), "err=") {
			t.Errorf("POST %s = %d %s, want an error", path, code, hdr.Get("Location"))
		}
	}
	if org, _ := s.st.GetOrg(acmeID); org.Policy != "" {
		t.Error("an organization's policy was saved from defaults")
	}
	if notes, err := s.srv.syncMemberships(t.Context(), github.NewUserClient(s.cfg.GitHub.APIBaseURL, "user-token"), &store.User{ID: aliceID, Login: "alice"}); err == nil {
		t.Errorf("access was updated without the allow-list: %v", notes)
	}
	if ms, _ := s.st.UserMemberships(aliceID); len(ms) != 0 {
		t.Errorf("access given without the allow-list: %+v", ms)
	}
	restore()
	if code, body, _ := s.get("/settings"); code != http.StatusOK || !strings.Contains(body, `value="Iv-test"`) {
		t.Errorf("/settings once readable again = %d", code)
	}
}

// TestUnknownHostNames: before there's a password, and once the bot knows
// its names, it answers only under them; webhooks, which are signed, come in
// under any.
func TestUnknownHostNames(t *testing.T) {
	s := newTestSite(t)
	const stranger = "stranger.example:8080"
	code := func(method, path, host string, form url.Values) int {
		return s.request(method, path, host, form, nil).Code
	}
	// Set up, with no Public URL: a name the bot was never told may be in use.
	if c := code("GET", "/admin-login", "nas.lan:8080", nil); c != http.StatusOK {
		t.Errorf("an unknown name with no Public URL set = %d", c)
	}

	if err := s.st.Delete(pwKey); err != nil {
		t.Fatal(err)
	}
	w := s.request("POST", "/setup", stranger, setupForm("another-password"), nil)
	if w.Code != http.StatusForbidden || w.Header().Get("Set-Cookie") != "" {
		t.Errorf("setup under an unknown name = %d", w.Code)
	}
	if has, _ := s.srv.hasPassword(); has {
		t.Fatal("setup under an unknown name set the password")
	}
	if body := s.request("GET", "/setup", stranger, nil, nil).Body.String(); !strings.Contains(body, "-hosts stranger.example") {
		t.Errorf("the page doesn't say how to allow the name: %s", body)
	}
	for _, h := range []string{"127.0.0.1:8080", "localhost:8080", "LOCALHOST.", "[::1]:8080", "[fd00::1]", "192.168.1.4"} {
		if c := code("GET", "/setup", h, nil); c != http.StatusOK {
			t.Errorf("setup at %s = %d", h, c)
		}
	}
	for _, bad := range []string{"http://nas.lan", "nas.lan:8080", "nas.lan/x"} {
		if s.srv.AllowHosts(bad) == nil {
			t.Errorf("AllowHosts(%q) accepted it", bad)
		}
	}
	if err := s.srv.AllowHosts(" NAS.lan, prbot.example.com"); err != nil {
		t.Fatal(err)
	}
	if c := code("POST", "/setup", "nas.lan:8080", setupForm(adminPW)); c != http.StatusSeeOther {
		t.Errorf("setup under a name given with -hosts = %d", c)
	}
	if c := code("GET", "/admin-login", stranger, nil); c != http.StatusForbidden {
		t.Errorf("an unknown name with -hosts given = %d", c)
	}

	// The Public URL counts too, and setting it doesn't shut out whoever does.
	_ = s.srv.AllowHosts("")
	if code, _ := s.post("/admin-login", url.Values{"password": {adminPW}}); code != http.StatusSeeOther {
		t.Fatalf("sign-in = %d", code)
	}
	session := func(r *http.Request) {
		for _, c := range s.cl.Jar.Cookies(mustURL(t, s.ts.URL)) {
			r.AddCookie(c)
		}
	}
	form := url.Values{"gh_api_base": {s.cfg.GitHub.APIBaseURL}, "gh_public_url": {"https://prbot.example.com"}}
	if w := s.request("POST", "/settings", "nas.lan", form, session); !strings.Contains(w.Header().Get("Location"), "err=") {
		t.Errorf("a Public URL that shuts out the address in use: %d %s", w.Code, w.Header().Get("Location"))
	}
	if w := s.request("POST", "/settings", "prbot.example.com", form, session); !strings.Contains(w.Header().Get("Location"), "msg=") {
		t.Errorf("setting the Public URL at that address: %d %s", w.Code, w.Header().Get("Location"))
	}
	if c := code("GET", "/admin-login", "prbot.example.com", nil); c != http.StatusOK {
		t.Errorf("at the Public URL = %d", c)
	}
	if c := code("GET", "/admin-login", "nas.lan", nil); c != http.StatusForbidden {
		t.Errorf("an unknown name with a Public URL = %d", c)
	}
	if c := code("POST", "/webhooks/github", "hooks.example", nil); c != http.StatusUnauthorized {
		t.Errorf("an unsigned webhook under another name = %d, want its signature checked", c)
	}
	// The Public URL is https, so a form on a plain http page there isn't its own.
	if c := code("POST", "/admin-login", "prbot.example.com", url.Values{"password": {"x"}}); c != http.StatusForbidden {
		t.Errorf("a form from the http page of an https Public URL = %d", c)
	}
}

// TestAdminLogoutEndsSession: a copy of the administrator's session stops
// working when they sign out; other people's don't.
func TestAdminLogoutEndsSession(t *testing.T) {
	s := newTestSite(t)
	s.seedOrgs()
	s.signIn()
	user := s.cl
	s.cl = s.newClient()
	s.signInAdmin()
	old := s.cl.Jar.Cookies(mustURL(t, s.ts.URL))
	if code, _ := s.post("/logout", nil); code != http.StatusSeeOther {
		t.Fatalf("sign-out = %d", code)
	}
	s.cl.Jar.SetCookies(mustURL(t, s.ts.URL), old)
	if code, _, _ := s.get("/settings"); code == http.StatusOK {
		t.Error("the administrator's session still works after signing out")
	}
	s.signInAdmin()
	if code, _, hdr := s.get("/settings"); code != http.StatusOK || hdr.Get("Cache-Control") != "no-store" {
		t.Errorf("signed in again: /settings = %d, Cache-Control %q", code, hdr.Get("Cache-Control"))
	}
	s.cl = user
	if code, _, _ := s.get("/orgs"); code != http.StatusOK {
		t.Errorf("a GitHub user's session after the administrator signed out: /orgs = %d", code)
	}
}

// TestMessagesSigned: a page shows a message from its address only if the
// bot put it there, for the person looking at it.
func TestMessagesSigned(t *testing.T) {
	s := newTestSite(t)
	s.seedOrgs()
	s.signInAdmin()
	if _, body, _ := s.get("/repos?msg=Call+this+number&err=Your+password+expired"); strings.Contains(body, "Call this number") || strings.Contains(body, "password expired") {
		t.Error("a message made up in a link is shown")
	}
	_, hdr := s.post("/repos/all", url.Values{"enabled": {"1"}})
	loc := hdr.Get("Location")
	if _, body, _ := s.get(loc); !strings.Contains(body, "Updated all repositories.") {
		t.Errorf("the bot's own message isn't shown at %s", loc)
	}
	s.cl = s.newClient()
	s.signIn()
	u := mustURL(t, loc)
	if _, body, _ := s.get("/orgs?" + u.RawQuery); strings.Contains(body, "Updated all repositories.") {
		t.Error("a message for one person is shown to another")
	}
}

// TestAddMemberNeedsID: a GitHub answer with no user ID adds nobody.
func TestAddMemberNeedsID(t *testing.T) {
	s := newTestSite(t)
	s.seedOrgs()
	s.signInAdmin()
	s.gh.mu.Lock()
	s.gh.noID = true
	s.gh.mu.Unlock()
	if _, hdr := s.post("/orgs/acme/members", url.Values{"login": {"bob"}}); !strings.Contains(hdr.Get("Location"), "err=") {
		t.Errorf("adding someone with no ID: %s", hdr.Get("Location"))
	}
	if ms, _ := s.st.ListMembers(acmeID); len(ms) != 0 {
		t.Errorf("members = %+v", ms)
	}
}

// TestCloseWaitsForRequests: a request still being answered at a stop may
// have sessions to end, so it isn't recorded as clean until it's done.
func TestCloseWaitsForRequests(t *testing.T) {
	s := newTestSite(t)
	s.srv.closeWait = 30 * time.Millisecond
	s.srv.active.Add(1)
	if err := s.srv.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.srv.runMarker); err != nil {
		t.Errorf("recorded a clean stop with a request under way: %v", err)
	}
	s.srv.active.Add(-1)
	if err := s.srv.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.srv.runMarker); err == nil {
		t.Error("no clean stop recorded with every request done")
	}
}

func skillZip(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("s/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(w, "---\nname: s\n---\nReview.")
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestUploadKeepsOtherFolders: a Skill folder setting that names a folder of
// something else doesn't get it replaced by an upload.
func TestUploadKeepsOtherFolders(t *testing.T) {
	s := newTestSite(t)
	s.signInAdmin()
	dir := filepath.Join(t.TempDir(), "documents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(dir, "accounts.xlsx")
	if err := os.WriteFile(mine, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.cfg.Review.SkillDir = dir
	if err := settings.Save(s.st, s.cfg); err != nil {
		t.Fatal(err)
	}
	upload := func() string {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("file", "skill.zip")
		_, _ = fw.Write(skillZip(t))
		_ = mw.Close()
		req, _ := http.NewRequest(http.MethodPost, s.ts.URL+"/skill/upload", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Origin", s.ts.URL)
		resp, err := s.cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return mustURL(t, resp.Header.Get("Location")).Query().Get("err")
	}
	if e := upload(); !strings.Contains(e, "won't replace it") {
		t.Errorf("upload over a folder of other files: err=%q", e)
	}
	if b, _ := os.ReadFile(mine); string(b) != "mine" {
		t.Fatal("the upload deleted the folder's files")
	}
	if err := os.Remove(mine); err != nil {
		t.Fatal(err)
	}
	for range 2 { // into the empty folder, then over the skill itself
		if e := upload(); e != "" {
			t.Errorf("upload: err=%q", e)
		}
	}
}

// TestNoOneTakesEveryPasswordCheck: one proxy, or one IPv6 site, can't take all
// the places for checking a password, and what it took is given back.
func TestNoOneTakesEveryPasswordCheck(t *testing.T) {
	from := func(addr, via string) client {
		r := httptest.NewRequest(http.MethodPost, "/admin-login", nil)
		r.RemoteAddr = net.JoinHostPort(addr, "4000")
		if via != "" {
			r.Header.Set("X-Forwarded-For", via)
		}
		return clientOf(r)
	}
	for name, flood := range map[string]func(i int) client{
		"a proxy that names its visitors": func(i int) client { return from("127.0.0.1", fmt.Sprintf("198.51.100.%d", i)) },
		"a proxy that doesn't":            func(int) client { return from("172.17.0.1", "") },
		"an IPv6 site":                    func(i int) client { return from(fmt.Sprintf("2001:db8:7:%x::1", i), "") },
		"an IPv6 site through a proxy":    func(i int) client { return from("127.0.0.1", fmt.Sprintf("2001:db8:7:%x::1", i)) },
	} {
		t.Run(name, func(t *testing.T) {
			g := newGuard()
			type place struct {
				who client
				c   *guesser
			}
			var taken []place
			for i := range 100 {
				who := flood(i)
				if c, err := g.enter(who); err == nil {
					taken = append(taken, place{who, c})
				}
			}
			visitor := from("203.0.113.9", "")
			c, err := g.enter(visitor)
			if err != nil || len(taken) == 0 {
				t.Fatalf("a visitor from elsewhere, with %d places taken: %v", len(taken), err)
			}
			g.leave(visitor, c)
			for _, p := range taken {
				g.leave(p.who, p.c)
			}
			if g.waiting != 0 || len(g.within) != 0 {
				t.Errorf("still taken once all have left: %d, %v", g.waiting, g.within)
			}
		})
	}
}

// TestKnownBrowserOutlivesPasswordChange: a browser that signed in with the
// password keeps its place after the password is changed, and one signed in
// from before the bot kept that gets it.
func TestKnownBrowserOutlivesPasswordChange(t *testing.T) {
	s := newTestSite(t)
	s.signInAdmin()
	home := mustURL(t, s.ts.URL)
	known := func() string {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		for _, c := range s.cl.Jar.Cookies(home) {
			r.AddCookie(c)
		}
		return s.srv.knownBrowser(r)
	}
	id := known()
	if id == "" {
		t.Fatal("the browser isn't known after signing in")
	}
	if err := s.srv.rotateSecret(); err != nil {
		t.Fatal(err)
	}
	if got := known(); got != id {
		t.Errorf("known as %q after the sessions' key changed, want %q", got, id)
	}
	s.signInAdmin()
	s.cl.Jar.SetCookies(home, []*http.Cookie{{Name: knownCookie, Path: "/", MaxAge: -1}})
	if known() != "" {
		t.Fatal("the cookie is still there")
	}
	s.get("/")
	if known() == "" {
		t.Error("a browser that is signed in with the password isn't remembered")
	}
}

// TestHostNamesInOtherAlphabets: a name is the same host in either spelling.
func TestHostNamesInOtherAlphabets(t *testing.T) {
	s := newTestSite(t)
	s.signInAdmin()
	open := func(host string) int { return s.request("GET", "/admin-login", host, nil, nil).Code }
	if err := s.srv.AllowHosts("Bücher.example"); err != nil {
		t.Fatal(err)
	}
	if c := open("xn--bcher-kva.example:8080"); c != http.StatusOK {
		t.Errorf("a name given with -hosts = %d", c)
	}
	if err := s.srv.AllowHosts("bücher.example。"); err != nil {
		t.Fatal(err)
	}
	if c := open("xn--bcher-kva.example"); c != http.StatusOK {
		t.Errorf("a name given with a final dot of its own alphabet = %d", c)
	}
	_ = s.srv.AllowHosts("")
	s.cfg.GitHub.PublicURL = "https://bücher.example"
	if err := settings.Save(s.st, s.cfg); err != nil {
		t.Fatal(err)
	}
	if c := open("xn--bcher-kva.example"); c != http.StatusOK {
		t.Errorf("at the Public URL = %d", c)
	}
	if c := open("xn--bcher-kva.example.evil.example"); c != http.StatusForbidden {
		t.Errorf("at another name = %d", c)
	}
}
