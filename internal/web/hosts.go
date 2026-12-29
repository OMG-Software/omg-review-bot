package web

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"golang.org/x/net/idna"

	"github.com/OMG-Software/omg-review-bot/internal/settings"
)

// A website can point a host name of its own at the bot's address, even at
// 127.0.0.1, and its pages in the operator's browser then count as the bot's
// own to the browser. So the bot answers only under names it's known by: any
// IP address, localhost, the Public URL's host and the names given with
// -hosts. No website can take one of those.
//
// An instance with neither a Public URL nor -hosts may be in use under a
// name the bot was never told. Once it has a password, that keeps working: a
// page under another name has no session. Until then the setup page is open
// to whoever asks, so there the names always count.

// AllowHosts adds names (comma-separated, without ports) the bot may be
// reached under. Call it before serving.
func (s *Server) AllowHosts(names string) error {
	hosts := map[string]bool{}
	for _, n := range strings.Split(names, ",") {
		n = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(n), "."))
		if n == "" {
			continue
		}
		if strings.ContainsAny(n, ":/*@ ") {
			return fmt.Errorf("%q isn't a host name: give names only, separated by commas, such as prbot.example.com,nas.lan", n)
		}
		hosts[hostName(asciiHost(n))] = true
	}
	s.hosts = hosts
	return nil
}

// hostAllowed reports whether a request for host is answered. hasPassword:
// the administrator password has been set.
func (s *Server) hostAllowed(host string, hasPassword bool) (bool, error) {
	if s.knownHost(host, "") {
		return true, nil
	}
	st, err := s.bot.ReadSettings()
	if err != nil {
		return false, err
	}
	if !hasPassword {
		return s.knownHost(host, st.GitHub.PublicURL), nil
	}
	return s.answersTo(host, st), nil
}

// answersTo reports whether the bot, once it has a password, answers a
// request for host with the settings st.
func (s *Server) answersTo(host string, st settings.Settings) bool {
	if len(s.hosts) == 0 && !publicURLSet(st) {
		return true
	}
	return s.knownHost(host, st.GitHub.PublicURL)
}

func publicURLSet(st settings.Settings) bool {
	return st.GitHub.PublicURL != "" && settings.CheckPublicURL(st.GitHub.PublicURL) == nil
}

// knownHost reports whether host (a Host header, with or without a port) is
// an IP address, localhost, publicURL's host or one of -hosts.
func (s *Server) knownHost(host, publicURL string) bool {
	name := hostName(host)
	if name == "" {
		return false
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return true
	}
	if name == "localhost" || s.hosts[name] {
		return true
	}
	u, err := url.Parse(publicURL)
	return err == nil && u.Host != "" && name == hostName(asciiHost(u.Host))
}

// hostName is a Host header's name: no port, brackets or final dot, and in
// lower case.
func hostName(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// asciiHost is host (with or without a port) as a browser sends it: a name with
// other letters than ASCII's, such as bücher.example, in its xn-- form.
func asciiHost(host string) string {
	if strings.IndexFunc(host, func(r rune) bool { return r >= 0x80 }) < 0 {
		return host
	}
	name, port, err := net.SplitHostPort(host)
	if err != nil {
		name, port = host, ""
	}
	if name, err = idna.Lookup.ToASCII(name); err != nil {
		return host
	}
	if port != "" {
		name = net.JoinHostPort(name, port)
	}
	return name
}

func (s *Server) unknownHost(w http.ResponseWriter, r *http.Request) {
	s.log.Warn("refused a request for a host name the bot isn't set up for", "host", r.Host, "remote", r.RemoteAddr)
	name := hostName(r.Host)
	s.render(w, r, "message.html", page{Title: "Unknown address", Code: http.StatusForbidden, D: map[string]any{
		"Heading": "Unknown address",
		"Text":    fmt.Sprintf("This bot isn't set up to be reached as %q. Open it by its IP address, as localhost on the computer it runs on, or at its Public URL.", name),
		"More": fmt.Sprintf("If this name is one you gave the bot, start it with -hosts %s, or set PRBOT_HOSTS=%s for its service. "+
			"If you did open one of the addresses above, a reverse proxy in between is replacing the Host header: set it to pass on the original one.", name, name),
	}})
}
