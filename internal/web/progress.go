package web

import (
	"bytes"
	"fmt"
	"net/http"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/bot"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// maxCells is the most parts of a diff drawn as cells: past it the track is
// too fine to read, and the count in words says what it did.
const maxCells = 24

// progressView is the progress card on a PR's page while the bot works on that
// PR. It shows only what the bot knows. There is no percentage: how many
// passes each part takes depends on what the model finds, so the one total
// that would make it a fraction can't be known.
type progressView struct {
	State  string   // "working", or "queued": the job is waiting for a worker
	Label  string   // what the bot is doing
	Cells  []string // one per part of the diff: "done", "now" or "todo"; none until it is split
	Detail []string // where it is, in short phrases: "part 3 of 5", "pass 2", "4 findings so far"
	Doing  string   // what the model is at, while it reviews
	Step   string   // how long this step has taken
	Total  string   // how long the job has run
}

// progressFor builds the card from what bot.PRWork reported; nil when the bot
// isn't doing anything for the PR.
func progressFor(act bot.Activity, working, queued bool, now time.Time) *progressView {
	switch {
	case queued:
		return &progressView{State: "queued", Label: "Queued", Detail: []string{"waiting for a free worker"}}
	case !working:
		return nil
	}
	p := act.Progress
	v := &progressView{State: "working", Label: p.Phase, Doing: p.Doing}
	if v.Label == "" {
		v.Label = act.What
	}
	reviewing := p.Parts > 0 && p.Part <= p.Parts // some part is being reviewed
	if p.Parts > 0 && p.Parts <= maxCells {
		for i := 1; i <= p.Parts; i++ {
			switch {
			case i < p.Part:
				v.Cells = append(v.Cells, "done")
			case i == p.Part:
				v.Cells = append(v.Cells, "now")
			default:
				v.Cells = append(v.Cells, "todo")
			}
		}
	}
	if reviewing && p.Parts > 1 {
		v.Detail = append(v.Detail, fmt.Sprintf("part %d of %d", p.Part, p.Parts))
	}
	if reviewing && p.Pass > 0 {
		v.Detail = append(v.Detail, fmt.Sprintf("pass %d", p.Pass))
	}
	switch {
	case p.Found == 0 && reviewing:
		v.Detail = append(v.Detail, "no findings yet")
	case p.Found > 0 && reviewing:
		v.Detail = append(v.Detail, plural(p.Found, "finding")+" so far")
	case p.Found > 0:
		v.Detail = append(v.Detail, plural(p.Found, "finding"))
	}
	if !act.Since.IsZero() {
		v.Step = shortDur(now.Sub(act.Since))
	}
	if !act.Started.IsZero() {
		v.Total = shortDur(now.Sub(act.Started))
	}
	return v
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// shortDur is a duration to the second, as "42s", "3m 05s" or "1h 02m".
func shortDur(d time.Duration) string {
	d = max(d, 0).Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(d/time.Minute), int(d%time.Minute/time.Second))
	}
	return fmt.Sprintf("%dh %02dm", int(d/time.Hour), int(d%time.Hour/time.Minute))
}

// progressOf is what the bot is doing for pr right now, as a card; nil if
// nothing. Callers have checked that the viewer may see pr, which is who may
// see its work: the bot is asked about this PR of this account, no other.
func (s *Server) progressOf(pr *store.PR) *progressView {
	act, working, queued := s.bot.PRWork(pr.Repo, pr.Number, pr.AccountID)
	return progressFor(act, working, queued, time.Now())
}

// prProgress is the PR page's progress card as HTML, for the page to swap in
// while the bot works on the PR. The X-Progress header says whether it is
// ("working" or "queued") and, as "idle", that it has stopped, so the page
// reloads to show what it did.
func (s *Server) prProgress(w http.ResponseWriter, r *http.Request) {
	pr := s.prFor(w, r)
	if pr == nil {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	v := s.progressOf(pr)
	if v == nil {
		w.Header().Set("X-Progress", "idle")
		return
	}
	var buf bytes.Buffer
	if err := s.pages["pr.html"].ExecuteTemplate(&buf, "pr-progress", v); err != nil {
		s.log.Error("render", "page", "pr-progress", "err", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("X-Progress", v.State)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}
