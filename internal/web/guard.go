package web

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Guessing the administrator password is limited in two ways. All requests
// together get a few checks at a time, each wrong one holding its place for a
// moment, which bounds the rate however many addresses take part. And an
// address that keeps getting it wrong waits longer and longer between tries.
//
// Neither may lock the administrator out for good. Waits are per address and
// capped, an address that many people may share (a proxy's, when it doesn't
// say who it's passing on) never waits, and no one address, proxy or IPv6 site
// can take all the places. And a browser that has signed in with the password
// before has a place of its own that nobody else can take.

const (
	checksAtOnce     = 2                // password checks under way, all requests together
	checksWaiting    = 14               // requests waiting for one, all together
	checksPerAddress = 2                // of both, from one address
	checksPerSite    = 4                // from one IPv6 site (a /48), whose holder has many /64s
	checksPerPeer    = 8                // through one proxy, or address that may be one
	freeGuesses      = 5                // wrong passwords before an address has to wait
	firstGuessWait   = 2 * time.Second  // doubled for each wrong password after that
	maxGuessWait     = 5 * time.Minute  // the longest an address waits
	guessMemory      = time.Hour        // wrong passwords older than this are forgotten
	queueWait        = 20 * time.Second // how long a request waits for its check
	guessLogEvery    = time.Minute      // at most one activity entry per this, after the first few
	guessLogBurst    = 5

	knownCookie = "prbot_known"
	knownTTL    = 180 * 24 * time.Hour
)

// tooManyGuesses means a password wasn't checked: try again after wait.
type tooManyGuesses struct{ wait time.Duration }

func (e tooManyGuesses) Error() string {
	return fmt.Sprintf("too many password attempts, so this one wasn't checked: try again in %s", e.wait)
}

// guesser is one address's (or known browser's) recent attempts.
type guesser struct {
	busy  int // checking or waiting to
	wrong int
	last  time.Time // of the last wrong one
	until time.Time // no further checks before this
}

// guard limits password checks; see above.
type guard struct {
	slots, known chan struct{} // places for checks; known's are for known browsers
	delay        time.Duration // how long a wrong password keeps its place (tests shorten it)
	firstWait    time.Duration // firstGuessWait (tests lengthen it)

	mu      sync.Mutex
	clients map[string]*guesser
	waiting int
	within  map[string]int // places taken, by client.within
	// Wrong passwords are recorded in the activity, but a flood of them
	// mustn't push everything else out of it.
	logged   int       // entries since logFrom
	logFrom  time.Time // when the current period of guessLogEvery started
	unlogged int       // wrong passwords since the last entry that have none
}

func newGuard() *guard {
	return &guard{slots: make(chan struct{}, checksAtOnce), known: make(chan struct{}, 1),
		delay: 700 * time.Millisecond, firstWait: firstGuessWait, clients: map[string]*guesser{}, within: map[string]int{}}
}

// check runs verify when who may try a password, and reports whether it was
// right. The error is tooManyGuesses if verify wasn't run, or verify's own.
func (g *guard) check(ctx context.Context, who client, verify func() (bool, error)) (bool, error) {
	c, err := g.enter(who)
	if err != nil {
		return false, err
	}
	defer g.leave(who, c)

	slots := g.slots
	if who.known {
		slots = g.known
	}
	timeout := time.NewTimer(queueWait)
	defer timeout.Stop()
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-timeout.C:
		return false, tooManyGuesses{queueWait}
	case <-ctx.Done():
		return false, ctx.Err()
	}
	// Another try from the same address may have failed while this waited.
	if err := g.mustWait(c); err != nil {
		return false, err
	}
	ok, err := verify()
	if err != nil {
		return false, err
	}
	g.record(who, c, ok)
	if !ok {
		time.Sleep(g.delay) // even if the client has gone: it keeps the place
	}
	return ok, nil
}

func (g *guard) enter(who client) (*guesser, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.clients[who.key]
	if c == nil {
		c = &guesser{}
	}
	if left := time.Until(c.until); left > 0 {
		return nil, tooManyGuesses{roundUp(left)}
	}
	full := !who.shared && c.busy >= checksPerAddress
	if !who.known {
		full = full || g.waiting >= checksAtOnce+checksWaiting
		for _, w := range who.within {
			full = full || g.within[w.key] >= w.max
		}
	}
	if full {
		return nil, tooManyGuesses{5 * time.Second}
	}
	if !who.known {
		g.waiting++
		for _, w := range who.within {
			g.within[w.key]++
		}
	}
	c.busy++
	g.clients[who.key] = c
	return c, nil
}

func (g *guard) leave(who client, c *guesser) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !who.known {
		g.waiting--
		for _, w := range who.within {
			if g.within[w.key]--; g.within[w.key] <= 0 {
				delete(g.within, w.key)
			}
		}
	}
	c.busy--
	if c.busy == 0 && c.wrong == 0 {
		delete(g.clients, who.key)
	}
}

func (g *guard) mustWait(c *guesser) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if left := time.Until(c.until); left > 0 {
		return tooManyGuesses{roundUp(left)}
	}
	return nil
}

// record notes the outcome of a check of who's.
func (g *guard) record(who client, c *guesser, ok bool) {
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	// Forgotten here, as only a check adds to the list and their rate is
	// limited: it stays short.
	for k, o := range g.clients {
		if o.busy == 0 && now.Sub(o.last) > guessMemory {
			delete(g.clients, k)
		}
	}
	if ok {
		c.wrong, c.until = 0, time.Time{}
		return
	}
	if now.Sub(c.last) > guessMemory {
		c.wrong = 0
	}
	c.wrong++
	c.last = now
	if n := c.wrong - freeGuesses; n >= 0 && !who.shared {
		wait := maxGuessWait
		if n < 10 {
			wait = min(g.firstWait<<n, maxGuessWait)
		}
		c.until = now.Add(wait)
	}
}

// logWrong reports whether a wrong password gets an activity entry of its
// own, and how many before it went without one.
func (g *guard) logWrong() (bool, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	quiet := now.Sub(g.logFrom) > guessLogEvery
	if quiet && g.unlogged == 0 {
		g.logged = 0 // a new burst
	}
	if !quiet && g.logged >= guessLogBurst {
		g.unlogged++
		return false, 0
	}
	g.logged++
	g.logFrom = now
	n := g.unlogged
	g.unlogged = 0
	return true, n
}

// takeUnlogged returns how many wrong passwords have no entry yet.
func (g *guard) takeUnlogged() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := g.unlogged
	g.unlogged = 0
	return n
}

func roundUp(d time.Duration) time.Duration { return d.Truncate(time.Second) + time.Second }

// client is who a password attempt comes from.
type client struct {
	key    string
	shared bool   // many people may be behind it, so it never waits
	known  bool   // a browser that has signed in with the password before
	name   string // for the activity log
	within []share
}

// share is a larger group a client is in, and how many places all of that
// may take.
type share struct {
	key string
	max int
}

// clientOf works out who sent r. X-Forwarded-For is read only from a proxy
// on this computer or a private network, and only its last entry, the one
// that proxy added. Someone who can still make it up only gets out of their
// own wait, not the limits on all requests together and through one proxy; and
// as the proxy is part of the key, they can't make a direct visitor wait. Such
// an address without the header may be a proxy that doesn't say who it passes
// on, so it's shared.
func clientOf(r *http.Request) client {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return client{key: "unknown", shared: true, name: "an unknown address", within: []share{{"unknown", checksPerPeer}}}
	}
	addr = addr.Unmap().WithZone("")
	proxy := addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() // or it may be one
	if !proxy {
		return client{key: network(addr), name: addr.String(), within: site("", addr)}
	}
	peer := share{"peer " + network(addr), checksPerPeer}
	if via, ok := forwardedFor(r); ok {
		return client{key: addr.String() + "|" + network(via), name: fmt.Sprintf("%s (through the proxy at %s)", via, addr),
			within: append(site(addr.String()+"|", via), peer)}
	}
	return client{key: network(addr), shared: true, name: addr.String(), within: []share{peer}}
}

// site is the share of a's IPv6 /48, which one person may hold; prefix tells
// apart those seen through different proxies. An IPv4 address has none.
func site(prefix string, a netip.Addr) []share {
	if a.Is4() {
		return nil
	}
	p, err := a.Prefix(48)
	if err != nil {
		return nil
	}
	return []share{{"site " + prefix + p.String(), checksPerSite}}
}

func forwardedFor(r *http.Request) (netip.Addr, bool) {
	all := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	last := strings.TrimSpace(all[len(all)-1])
	addr, err := netip.ParseAddr(last)
	if err != nil {
		ap, err := netip.ParseAddrPort(last)
		if err != nil {
			return netip.Addr{}, false
		}
		addr = ap.Addr()
	}
	return addr.Unmap().WithZone(""), true
}

// network is what one visitor can easily change addresses within: the
// address itself, or for IPv6 its /64.
func network(a netip.Addr) string {
	if a.Is4() {
		return a.String()
	}
	p, err := a.Prefix(64)
	if err != nil {
		return a.String()
	}
	return p.String()
}

// errPasswordUnread means the stored password couldn't be read.
var errPasswordUnread = errors.New("the password couldn't be checked, because the bot can't read its database right now: try again in a moment")

// checkAdminPassword reports whether pw is the administrator password, with
// the limits above. An error means it wasn't checked.
func (s *Server) checkAdminPassword(r *http.Request, pw string) (bool, error) {
	who := clientOf(r)
	if id := s.knownBrowser(r); id != "" {
		who = client{key: "browser " + id, known: true, name: who.name}
	}
	ok, err := s.guard.check(r.Context(), who, func() (bool, error) {
		// Read only now, with the whole request in: a request that was
		// started before a password change mustn't be checked against the
		// old password. A change that lands during the check has replaced
		// the signing key too.
		key := s.secret.Load()
		stored, _, err := s.store.Get(pwKey)
		if err != nil {
			s.log.Error("read the administrator password", "err", err)
			return false, errPasswordUnread
		}
		return checkPassword(stored, pw) && s.secret.Load() == key, nil
	})
	if err != nil {
		return false, err
	}
	if !ok {
		if entry, more := s.guard.logWrong(); entry {
			s.store.Log("warn", "", 0, "wrong administrator password from "+who.name+unloggedNote(more))
		}
	}
	return ok, nil
}

func unloggedNote(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(" (and %d more wrong ones since the last entry)", n)
}

// passwordError answers a request whose password wasn't checked: the status
// for it, with Retry-After when trying again later is all it takes.
func passwordError(w http.ResponseWriter, err error) int {
	var many tooManyGuesses
	if errors.As(err, &many) {
		w.Header().Set("Retry-After", strconv.Itoa(int(many.wait/time.Second)))
		return http.StatusTooManyRequests
	}
	return http.StatusServiceUnavailable
}

// rememberBrowser marks the browser as one that has signed in with the
// administrator password. It grants nothing but a place of its own for the
// next password check, so it's signed with a key of its own, which a password
// change doesn't replace.
func (s *Server) rememberBrowser(w http.ResponseWriter, r *http.Request) {
	exp := time.Now().Add(knownTTL).Unix()
	payload := fmt.Sprintf("known:%s:%d", randomToken(), exp)
	s.setCookie(w, r, knownCookie, payload+"."+mac(s.knownKey, payload), "/", int(knownTTL.Seconds()))
}

// knownBrowser returns the ID in the browser's rememberBrowser cookie, or "".
func (s *Server) knownBrowser(r *http.Request) string {
	c, err := r.Cookie(knownCookie)
	if err != nil {
		return ""
	}
	payload, ok := checkMAC(s.knownKey, c.Value)
	parts := strings.Split(payload, ":")
	if !ok || len(parts) != 3 || parts[0] != "known" {
		return ""
	}
	if exp, err := strconv.ParseInt(parts[2], 10, 64); err != nil || time.Now().Unix() >= exp {
		return ""
	}
	return parts[1]
}
