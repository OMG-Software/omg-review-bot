package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/bot"
)

func TestProgressFor(t *testing.T) {
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	act := func(p bot.Progress) bot.Activity {
		return bot.Activity{What: "Reviewing acme/web#7", Progress: p, Since: now.Add(-72 * time.Second), Started: now.Add(-400 * time.Second)}
	}
	for _, c := range []struct {
		name    string
		act     bot.Activity
		working bool
		queued  bool
		want    *progressView
	}{
		{name: "idle", want: nil},
		{name: "queued", queued: true, want: &progressView{State: "queued", Label: "Queued", Detail: []string{"waiting for a free worker"}}},
		{
			name: "a step with no progress says what the bot says", working: true, act: act(bot.Progress{}),
			want: &progressView{State: "working", Label: "Reviewing acme/web#7", Step: "1m 12s", Total: "6m 40s"},
		},
		{
			name: "one part, first pass", working: true, act: act(bot.Progress{Phase: "Reviewing", Parts: 1, Part: 1, Pass: 1, Doing: "thinking"}),
			want: &progressView{State: "working", Label: "Reviewing", Cells: []string{"now"}, Detail: []string{"pass 1", "no findings yet"}, Doing: "thinking", Step: "1m 12s", Total: "6m 40s"},
		},
		{
			name: "part 3 of 5, second pass", working: true, act: act(bot.Progress{Phase: "Reviewing", Parts: 5, Part: 3, Pass: 2, Found: 4, Doing: "reading main.go"}),
			want: &progressView{State: "working", Label: "Reviewing", Cells: []string{"done", "done", "now", "todo", "todo"},
				Detail: []string{"part 3 of 5", "pass 2", "4 findings so far"}, Doing: "reading main.go", Step: "1m 12s", Total: "6m 40s"},
		},
		{
			name: "one finding", working: true, act: act(bot.Progress{Phase: "Reviewing", Parts: 2, Part: 1, Pass: 1, Found: 1}),
			want: &progressView{State: "working", Label: "Reviewing", Cells: []string{"now", "todo"}, Detail: []string{"part 1 of 2", "pass 1", "1 finding so far"}, Step: "1m 12s", Total: "6m 40s"},
		},
		{
			name: "across the parts: every part is done", working: true, act: act(bot.Progress{Phase: "Following the changes across the parts", Parts: 3, Part: 4, Found: 2}),
			want: &progressView{State: "working", Label: "Following the changes across the parts", Cells: []string{"done", "done", "done"},
				Detail: []string{"2 findings"}, Step: "1m 12s", Total: "6m 40s"},
		},
		{
			name: "too many parts to draw", working: true, act: act(bot.Progress{Phase: "Reviewing", Parts: maxCells + 1, Part: 2, Pass: 1}),
			want: &progressView{State: "working", Label: "Reviewing", Detail: []string{"part 2 of 25", "pass 1", "no findings yet"}, Step: "1m 12s", Total: "6m 40s"},
		},
	} {
		if got := progressFor(c.act, c.working, c.queued, now); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, got, c.want)
		}
	}
}

func TestShortDur(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second: "0s", 0: "0s", 42 * time.Second: "42s", 59*time.Second + 600*time.Millisecond: "1m 00s",
		3*time.Minute + 5*time.Second: "3m 05s", 59*time.Minute + 59*time.Second: "59m 59s",
		time.Hour + 2*time.Minute + 30*time.Second: "1h 02m",
	} {
		if got := shortDur(d); got != want {
			t.Errorf("shortDur(%v) = %q, want %q", d, got, want)
		}
	}
}

// The card's markup: a cell for each part, in the state it is in, and
// nothing the model or the repository named is let through as HTML.
func TestProgressCardMarkup(t *testing.T) {
	s := newTestSite(t)
	v := &progressView{State: "working", Label: "Reviewing", Cells: []string{"done", "now", "todo"},
		Detail: []string{"part 2 of 3", "pass 1"}, Doing: `reading <script>alert(1)</script>.go`, Step: "12s", Total: "1m 05s"}
	var buf bytes.Buffer
	if err := s.srv.pages["pr.html"].ExecuteTemplate(&buf, "pr-progress", v); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, want := range []string{"<strong>Reviewing</strong>", "part 2 of 3 · pass 1", `<li class="done" title="Part 1 of 3">`, `<li class="now" title="Part 2 of 3">`,
		`<li class="todo" title="Part 3 of 3">`, "This step 12s · running 1m 05s", "The model is reading &lt;script&gt;"} {
		if !strings.Contains(html, want) {
			t.Errorf("the card lacks %q:\n%s", want, html)
		}
	}
	if strings.Contains(html, "<script>") {
		t.Errorf("the card let markup through:\n%s", html)
	}

	// With no parts yet there is no track, and with nothing queued yet to say, no clutter.
	buf.Reset()
	if err := s.srv.pages["pr.html"].ExecuteTemplate(&buf, "pr-progress", &progressView{State: "queued", Label: "Queued", Detail: []string{"waiting for a free worker"}}); err != nil {
		t.Fatal(err)
	}
	if html := buf.String(); strings.Contains(html, "track") || strings.Contains(html, "This step") || !strings.Contains(html, "Queued") {
		t.Errorf("a queued card = %s", html)
	}
}

// A PR's page shows the card only while the bot has work for the PR, the
// card's own address answers with what the page needs to poll it, and nobody
// outside the PR's organization can ask.
func TestPRProgressEndpoint(t *testing.T) {
	s := newTestSite(t)
	s.seedOrgs()

	// Not signed in: not served.
	if code, _, _ := s.get("/prs/acme/web/7/progress"); code == http.StatusOK {
		t.Fatalf("progress served to someone not signed in: %d", code)
	}
	s.signIn()

	// Idle: no card on the page, and the endpoint says so, without a body.
	if _, body, _ := s.get("/prs/acme/web/7"); strings.Contains(body, `id="progress"`) {
		t.Errorf("an idle PR's page has a progress card")
	}
	code, body, hdr := s.get("/prs/acme/web/7/progress")
	var card progressView
	if err := json.Unmarshal([]byte(body), &card); err != nil || code != http.StatusOK || card.State != "idle" ||
		!strings.HasPrefix(hdr.Get("Content-Type"), "application/json") || hdr.Get("Cache-Control") != "no-store" {
		t.Errorf("idle: %d %q %v (%v)", code, body, hdr, err)
	}

	// Review now queues a job, and nothing here runs it: the PR is waiting.
	if code, _ := s.post("/prs/acme/web/7/review", url.Values{}); code != http.StatusSeeOther {
		t.Fatalf("review now = %d", code)
	}
	_, page, _ := s.get("/prs/acme/web/7")
	for _, want := range []string{`id="progress"`, `data-state="queued"`, `data-poll="/prs/acme/web/7/progress"`, "Queued"} {
		if !strings.Contains(page, want) {
			t.Errorf("a queued PR's page lacks %q", want)
		}
	}
	code, body, hdr = s.get("/prs/acme/web/7/progress")
	card = progressView{}
	if err := json.Unmarshal([]byte(body), &card); err != nil || code != http.StatusOK || card.State != "queued" || card.Label != "Queued" ||
		len(card.Detail) != 1 || card.Detail[0] != "waiting for a free worker" ||
		!strings.HasPrefix(hdr.Get("Content-Type"), "application/json") || strings.Contains(body, "<") {
		t.Errorf("queued: %d %q %v (%v)", code, body, hdr, err)
	}

	// Another organization's PR: not even its existence.
	for _, p := range []string{"/prs/other/secret/3/progress", "/prs/acme/web/99/progress", "/prs/acme/web/x/progress"} {
		if code, body, _ := s.get(p); code != http.StatusNotFound || strings.Contains(body, "waiting") {
			t.Errorf("GET %s = %d, want 404", p, code)
		}
	}
}
