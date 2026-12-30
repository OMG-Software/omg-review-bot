package bot

import (
	"context"
	"fmt"
	"strings"

	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
	"github.com/OMG-Software/omg-review-bot/internal/textutil"
)

// Whether the bot approves depends on which of its findings are open. A
// finding is a comment on GitHub, which other people can edit or delete, and
// GitHub's lists are read page by page while they change. So the bot keeps its
// own record of what it posted (store.PostedFinding) and holds it against what
// it reads: a finding stays open until its thread is resolved or its fix is
// confirmed, and a comment that isn't there proves neither.

// unknownCommit stands for the commit of a finding that was recorded without
// one. No repository has it, so a comparison with it fails, and the finding is
// checked against the whole of its file.
const unknownCommit = "0000000000000000000000000000000000000000"

// prThreads is the state of the bot's findings on a pull request.
type prThreads struct {
	comments []github.ReviewComment // every review comment, anyone's
	threads  []botThread            // the bot's findings whose comment was read
	// lost are the findings the bot posted whose comment is gone, and whose
	// thread wasn't resolved when last seen. They count as open.
	lost []store.PostedFinding
	// unlisted counts open threads that start with a comment of the bot's (or
	// of someone GitHub doesn't name) that isn't in the comments read, even
	// after reading them again. They count as open at every level.
	unlisted int
	// known is false when GitHub's GraphQL API couldn't be read. Every thread
	// then counts as unresolved, and nothing is approved.
	known bool
}

// open counts the open findings at level or above.
func (t *prThreads) open(level string) int {
	n := countOpen(level, t.threads)
	for _, f := range t.lost {
		if atOrAbove(findingSeverity(f.Body), level) {
			n++
		}
	}
	if settings.SeverityRank(level) > 0 {
		n += t.unlisted
	}
	return n
}

// reported lists the findings that a new one may repeat (see isDuplicate):
// those with an open thread, and those that people closed. One the bot closed
// as fixed isn't among them: found again, it's a finding again.
func (t *prThreads) reported() []github.ReviewComment {
	var out []github.ReviewComment
	for _, th := range t.threads {
		if !th.resolved || th.byPerson {
			out = append(out, *th.root)
		}
	}
	return out
}

// sameAccount compares two logins. GitHub's GraphQL API leaves out the "[bot]"
// that its REST API puts after an App's.
func sameAccount(a, b string) bool {
	return strings.EqualFold(strings.TrimSuffix(a, "[bot]"), strings.TrimSuffix(b, "[bot]"))
}

// loadThreads reads the bot's findings on a pull request and their threads.
func (b *Bot) loadThreads(ctx context.Context, cl *github.Client, pr *store.PR, login string) (*prThreads, error) {
	comments, err := cl.ReviewComments(ctx, pr.Repo, pr.Number)
	if err != nil {
		return nil, fmt.Errorf("list review comments: %w", err)
	}
	posted, err := b.bindPosted(pr, comments, login)
	if err != nil {
		return nil, err
	}
	t := &prThreads{comments: comments, known: true}
	byRoot := map[int64]github.ReviewThread{}
	ts, err := cl.ReviewThreads(ctx, pr.Repo, pr.Number)
	if err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not read review thread states: %v", err)
		t.known = false
	}
	for _, th := range ts {
		byRoot[th.RootCommentID] = th
	}
	// A comment deleted while the pages are read moves the next page's first
	// one out of sight. If anything seems to be missing, read them once more.
	if missing, open := unread(t.comments, posted, ts, login); missing+open > 0 {
		again, err := cl.ReviewComments(ctx, pr.Repo, pr.Number)
		if err != nil {
			return nil, fmt.Errorf("list review comments: %w", err)
		}
		t.comments = mergeComments(comments, again)
		if posted, err = b.bindPosted(pr, t.comments, login); err != nil {
			return nil, err
		}
		_, t.unlisted = unread(t.comments, posted, ts, login)
	}

	byComment := make(map[int64]*store.PostedFinding, len(posted))
	for i := range posted {
		if posted[i].CommentID != 0 {
			byComment[posted[i].CommentID] = &posted[i]
		}
	}
	// Whether or not its comment was read: once the comment is deleted, there's
	// no thread left to say that it was resolved.
	for id, rec := range byComment {
		if g, ok := byRoot[id]; ok && rec.Resolved != g.IsResolved {
			rec.Resolved = g.IsResolved
			if err := b.store.UpdatePostedFinding(*rec); err != nil {
				return nil, fmt.Errorf("record the state of a finding: %w", err)
			}
		}
	}
	roots := botRoots(t.comments, login)
	seen := make(map[int64]bool, len(roots))
	for i := range roots {
		root := &roots[i]
		seen[root.ID] = true
		th := botThread{root: root}
		rec := byComment[root.ID]
		if rec != nil {
			root.Body = rec.Body // as posted, whatever the comment says now
		}
		if g, ok := byRoot[root.ID]; ok {
			th.nodeID, th.resolved = g.ID, g.IsResolved
			person := g.ResolvedBy != "" && !sameAccount(g.ResolvedBy, login)
			th.byPerson = g.IsResolved && (person || rec != nil && rec.Settled)
		}
		t.threads = append(t.threads, th)
	}
	for _, f := range posted {
		if f.Resolved || seen[f.CommentID] {
			continue
		}
		if _, listed := byRoot[f.CommentID]; listed && f.CommentID != 0 {
			continue // its comment is there: counted in unlisted, unless it's resolved
		}
		t.lost = append(t.lost, f)
	}
	n, k := len(t.lost)+t.unlisted, prNumberKey(pr.Repo, pr.Number)
	b.mu.Lock()
	said := b.lostNoted[k]
	if n == 0 {
		delete(b.lostNoted, k)
	} else {
		b.lostNoted[k] = n
	}
	b.mu.Unlock()
	if n > 0 && n != said {
		b.logf("warn", pr.Repo, pr.Number, "%d finding(s) the bot posted can't be found on GitHub (a deleted comment, say), so they count as unresolved", n)
	}
	return t, nil
}

// unread compares what the bot knows it posted, and GitHub's threads, with the
// comments read. missing is how many posted findings have no comment there;
// open is how many unresolved threads start with a comment that isn't there
// and may be the bot's.
func unread(comments []github.ReviewComment, posted []store.PostedFinding, ts []github.ReviewThread, login string) (missing, open int) {
	have := make(map[int64]bool, len(comments))
	for _, c := range comments {
		have[c.ID] = true
	}
	for _, f := range posted {
		if !f.Resolved && !have[f.CommentID] {
			missing++
		}
	}
	for _, t := range ts {
		if !t.IsResolved && !have[t.RootCommentID] && (t.RootAuthor == "" || sameAccount(t.RootAuthor, login)) {
			open++
		}
	}
	return missing, open
}

// mergeComments is a and what b has besides, by ID.
func mergeComments(a, b []github.ReviewComment) []github.ReviewComment {
	have := make(map[int64]bool, len(a))
	for _, c := range a {
		have[c.ID] = true
	}
	out := append([]github.ReviewComment(nil), a...)
	for _, c := range b {
		if !have[c.ID] {
			out = append(out, c)
		}
	}
	return out
}

// bindPosted returns the findings recorded as posted on pr, each with the
// comment it is among comments, as far as it's found. GitHub's answer to a new
// review doesn't name its comments, so they're matched the first time they're
// read. A comment of the bot's that isn't recorded (posted before the bot kept
// this record, or just before it stopped) is recorded as it is now.
func (b *Bot) bindPosted(pr *store.PR, comments []github.ReviewComment, login string) ([]store.PostedFinding, error) {
	posted, err := b.store.PostedFindings(pr.AccountID, pr.Repo, pr.Number)
	if err != nil {
		return nil, fmt.Errorf("read the findings posted so far: %w", err)
	}
	taken := make(map[int64]bool, len(posted))
	for _, f := range posted {
		if f.CommentID != 0 {
			taken[f.CommentID] = true
		}
	}
	roots := botRoots(comments, login)
	for _, exact := range []bool{true, false} { // on its line first, then anywhere in the file
		for i := range posted {
			f := &posted[i]
			if f.CommentID != 0 {
				continue
			}
			for _, c := range roots {
				if taken[c.ID] || c.Path != f.Path || findingTitle(c.Body) != findingTitle(f.Body) || exact && !c.On(f.Line) {
					continue
				}
				f.CommentID, taken[c.ID] = c.ID, true
				if err := b.store.UpdatePostedFinding(*f); err != nil {
					return nil, fmt.Errorf("record a posted finding: %w", err)
				}
				break
			}
		}
	}
	var fresh []store.PostedFinding
	for _, c := range roots {
		if !taken[c.ID] {
			fresh = append(fresh, store.PostedFinding{CommentID: c.ID, Path: c.Path, Line: c.AnyLine(), HeadSHA: unknownCommit, Body: c.Body})
		}
	}
	if len(fresh) > 0 {
		if err := b.store.AddPostedFindings(pr.AccountID, pr.Repo, pr.Number, fresh); err != nil {
			return nil, fmt.Errorf("record the findings posted so far: %w", err)
		}
		if posted, err = b.store.PostedFindings(pr.AccountID, pr.Repo, pr.Number); err != nil {
			return nil, fmt.Errorf("read the findings posted so far: %w", err)
		}
	}
	return posted, b.settleArrived(pr, posted, comments, login)
}

// settleArrived records the findings among posted that a discussion settled, if
// the bot stopped after its reply saying so was posted and before it had
// recorded that. A thread like that is still owed a reopen (see reopenOwed),
// though the reply it's owed for is among comments.
func (b *Bot) settleArrived(pr *store.PR, posted []store.PostedFinding, comments []github.ReviewComment, login string) error {
	answered := map[int64]bool{} // the threads the bot has replied in
	for _, c := range comments {
		if c.InReplyToID != 0 && c.User.Login == login {
			answered[c.InReplyToID] = true
		}
	}
	for i := range posted {
		f := &posted[i]
		if !answered[f.CommentID] {
			continue
		}
		owed, ok, err := b.store.Get(reopenOwedKey(f.CommentID))
		if err != nil {
			return fmt.Errorf("read what a thread is owed: %w", err)
		}
		if !ok || !replyArrived(owed, f.CommentID, comments, login) {
			continue
		}
		f.Resolved, f.Settled = true, true
		if err := b.store.UpdatePostedFinding(*f); err != nil { // before what says it's to be done
			return fmt.Errorf("record a settled finding: %w", err)
		}
		if err := b.store.Delete(reopenOwedKey(f.CommentID)); err != nil {
			b.logf("warn", pr.Repo, pr.Number, "could not clear the reopen owed to the thread on %s:%d: %v", f.Path, f.Line, err)
		}
	}
	return nil
}

// recordPosted records the inline comments of a review just posted.
func (b *Bot) recordPosted(pr *store.PR, head string, drafts []github.DraftComment) {
	fs := make([]store.PostedFinding, len(drafts))
	for i, d := range drafts {
		fs[i] = store.PostedFinding{Path: d.Path, Line: d.Line, HeadSHA: head, Body: d.Body}
	}
	if len(fs) == 0 {
		return
	}
	if err := b.store.AddPostedFindings(pr.AccountID, pr.Repo, pr.Number, fs); err != nil {
		// They're recorded when they're next read instead.
		b.logf("warn", pr.Repo, pr.Number, "could not record the findings of this review: %v", err)
	}
}

// recordVerdict records an approval or change request just posted. It replaces
// the bot's earlier ones on GitHub, so what they're owed goes: all of it for an
// approval, and the lifting for a change request.
func (b *Bot) recordVerdict(pr *store.PR, reviewID int64, event string) {
	if event == "COMMENT" {
		return
	}
	if err := b.store.AddVerdict(pr.AccountID, pr.Repo, pr.Number, reviewID, event); err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not record review %d: %v", reviewID, err)
	}
	b.oweDismissal(pr, func(o *store.OwedDismissal) {
		o.Lift = false
		if event == "APPROVE" {
			o.Withdraw = ""
		}
	})
}

// holdLost moves the findings whose comments are gone to the held ones, so the
// review under way checks them and posts those that still apply again.
func (b *Bot) holdLost(pr *store.PR, t *prThreads) error {
	if len(t.lost) == 0 {
		return nil
	}
	held, heldHead, err := b.loadHeld(pr)
	if err != nil {
		return err
	}
	drop := make([]int64, 0, len(t.lost))
	for _, p := range t.lost {
		held = append(held, lostFinding(p))
		drop = append(drop, p.ID)
	}
	data, err := heldData(held, unknownCommit)
	if err != nil {
		return err
	}
	if heldHead == "" {
		heldHead = unknownCommit
	}
	if err := b.store.HoldPostedFindings(pr.AccountID, pr.Repo, pr.Number, heldHead, data, drop); err != nil {
		return fmt.Errorf("keep %d finding(s) whose comments are gone: %w", len(drop), err)
	}
	t.lost = nil
	return nil
}

// lostFinding reads a finding back from the comment it was posted as.
func lostFinding(p store.PostedFinding) finding {
	text := strings.TrimSpace(stripFooter(p.Body))
	_, body, _ := strings.Cut(text, "\n")
	f := finding{Path: p.Path, Line: p.Line, Severity: findingSeverity(p.Body), Title: findingTitle(text),
		Body: strings.TrimSpace(body), Seen: p.HeadSHA, SeenPath: p.Path}
	if f.Severity == "" {
		f.Severity = "P1" // unreadable: it counts at every level, as its thread did
	}
	if f.Title == "" {
		f.Title = textutil.Truncate(textutil.FirstLine(text), 100)
	}
	return f
}

// holdsBack reports whether a finding at sev is at the approval level or the
// request-changes level, so that it decides what the bot's review says.
func holdsBack(st settings.Settings, sev string) bool {
	return atOrAbove(sev, st.Review.ApprovalLevel) || atOrAbove(sev, st.Review.RequestChangesLevel)
}

// moved says why a review of head against baseRef can't approve any more: the
// pull request was pushed to, moved to another base branch or closed since it
// was read, or that can't be told. "" if none of it.
func (b *Bot) moved(ctx context.Context, cl *github.Client, pr *store.PR, head, baseRef string) string {
	gp, err := cl.Pull(ctx, pr.Repo, pr.Number)
	if err != nil {
		b.logf("warn", pr.Repo, pr.Number, "not approving %s: couldn't check that it's still the latest commit: %v", short(head), err)
		return "I couldn't check that this is still the latest commit."
	}
	cur, err := b.store.GetPR(pr.Repo, pr.Number)
	stored := err == nil && cur != nil && cur.AccountID == pr.AccountID && newerOnGitHub(cur.GHUpdatedAt, gp.UpdatedAt)
	switch {
	case gp.State != "open":
		return "the pull request is closed."
	case gp.Head.SHA != head || stored && cur.HeadSHA != head:
		return fmt.Sprintf("a newer commit was pushed while I reviewed `%s`.", short(head))
	case gp.Base.Ref != baseRef || stored && cur.BaseRef != "" && cur.BaseRef != baseRef:
		return "the pull request was moved to another base branch while I reviewed it."
	}
	return ""
}
