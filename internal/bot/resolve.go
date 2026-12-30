package bot

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/llm"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
	"github.com/OMG-Software/omg-review-bot/internal/textutil"
)

// botThread is an inline review thread the bot started (one finding).
type botThread struct {
	root     *github.ReviewComment
	nodeID   string // GraphQL thread ID; "" when unknown
	resolved bool
	replies  []int64 // people's replies since the bot last spoke in the thread (see noteReplies)
	// confirmed: the bot's last word in the thread says the finding is fixed
	// (see isFixNote). The bot said it, and the thread is still open: closing
	// it failed, so it is not said again.
	confirmed bool
	// byPerson: resolved by someone, or by the bot after a discussion, rather
	// than by the bot on finding the code fixed.
	byPerson bool
}

// The starts of the replies that close a finding as fixed.
const (
	confirmedFixedNote = "✅ Confirmed fixed in `"
	resolvedAsOfNote   = "✅ Resolved as of `"
)

// isFixNote reports whether body is one of the bot's replies closing a
// finding as fixed.
func isFixNote(body string) bool {
	return strings.HasPrefix(body, confirmedFixedNote) || strings.HasPrefix(body, resolvedAsOfNote)
}

// noteReplies records, for each thread, the replies people posted since the
// bot last spoke in it, and whether its last word was a fix note. Other bots'
// replies aren't counted.
func noteReplies(threads []botThread, comments []github.ReviewComment, login string) {
	idx := make(map[int64]int, len(threads))
	for i, t := range threads {
		idx[t.root.ID] = i
	}
	// In the order they were posted: GitHub's IDs only grow, and unlike the
	// times (to the second) they never tie.
	sorted := append([]github.ReviewComment(nil), comments...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	for _, c := range sorted {
		i, ok := idx[c.InReplyToID] // GitHub points replies at the thread's first comment
		if c.InReplyToID == 0 || !ok {
			continue
		}
		switch {
		case c.User.Login == login:
			threads[i].replies = nil
			threads[i].confirmed = isFixNote(c.Body)
		case isBotUser(c.User):
		default:
			threads[i].replies = append(threads[i].replies, c.ID)
			threads[i].confirmed = false
		}
	}
}

func (t botThread) severity() string { return findingSeverity(t.root.Body) }

// botRoots returns the bot's top-level review comments: one per finding.
func botRoots(comments []github.ReviewComment, login string) []github.ReviewComment {
	var out []github.ReviewComment
	for _, c := range comments {
		if c.User.Login == login && c.InReplyToID == 0 {
			out = append(out, c)
		}
	}
	return out
}

// atOrAbove reports whether a finding at sev reaches level (the approval or
// request-changes level). A level the bot can't read on the finding counts,
// so an unreadable finding never lets a PR through. A level that is off
// (rank 0) is reached by nothing.
func atOrAbove(sev, level string) bool {
	lr := settings.SeverityRank(level)
	return lr > 0 && settings.SeverityRank(sev) <= lr
}

// countOpen counts the unresolved threads at level or above.
func countOpen(level string, threads []botThread) int {
	n := 0
	for _, t := range threads {
		if !t.resolved && atOrAbove(t.severity(), level) {
			n++
		}
	}
	return n
}

// countFindings counts the findings at level or above.
func countFindings(level string, fs []finding) int {
	n := 0
	for _, f := range fs {
		if atOrAbove(f.Severity, level) {
			n++
		}
	}
	return n
}

// countLevels counts the severities (e.g. a review's notes) at level or above.
func countLevels(level string, sevs []string) int {
	n := 0
	for _, s := range sevs {
		if atOrAbove(s, level) {
			n++
		}
	}
	return n
}

// logResolveDenied says that GitHub won't let the bot resolve review threads,
// and what that means. A job says it once, for the first thread, not for each.
func (b *Bot) logResolveDenied(pr *store.PR, root *github.ReviewComment, err error) {
	b.logf("warn", pr.Repo, pr.Number, "could not close the finding on %s:%d: %v. Findings confirmed fixed stay open (which can hold up approving) until someone resolves them; the other threads of this job aren't tried. GitHub lets an App resolve review threads only with the repository permission Contents: Read and write; grant it to the App and accept it on %s's installation.",
		root.Path, root.AnyLine(), err, strings.SplitN(pr.Repo, "/", 2)[0])
}

// replyAndResolve replies in a finding's thread, then marks it resolved.
// Without a reply the thread is left open, so a resolution is never silent.
// The exception is a thread someone has answered since the bot last spoke
// ("Fixed in …"): that answer already says why it's resolved, so the thread
// is resolved without another comment, and the answer isn't replied to
// later either.
// A thread whose last word is already the bot's own fix note isn't answered
// again: its resolving failed last time, and replying once more on each try
// would pile the same note up in it.
// With noResolve the thread is only answered: a refusal to resolve threads has
// already come, so asking again would only get it again.
func (b *Bot) replyAndResolve(ctx context.Context, cl *github.Client, pr *store.PR, t *botThread, text string, noResolve bool) error {
	// The thread is open, so it's owed no reopen; and the reply below isn't the
	// one that would have settled it (see settleArrived).
	b.clearReopenOwed(pr, t.root)
	if len(t.replies) == 0 && !t.confirmed {
		if _, err := cl.ReplyToReviewComment(ctx, pr.Repo, pr.Number, t.root.ID, text); err != nil {
			return fmt.Errorf("reply: %w", err)
		}
		t.confirmed = true
	}
	if noResolve {
		return github.ErrThreadAccess
	}
	if err := cl.ResolveReviewThread(ctx, t.nodeID); err != nil {
		return fmt.Errorf("resolve thread: %w", err)
	}
	t.resolved = true
	b.recordResolved(pr, t.root.ID, false)
	for _, id := range t.replies {
		_ = b.store.MarkHandled(id, "thread-fixed", pr.Repo, pr.Number, 0)
	}
	return nil
}

// recordResolved records that the bot resolved the thread that starts at
// commentID (settled: after a discussion). The next read of the threads would
// too, unless the comment is deleted before it.
// It reports whether it could.
func (b *Bot) recordResolved(pr *store.PR, commentID int64, settled bool) bool {
	if err := b.store.ResolvePostedFinding(commentID, settled); err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not record that a finding is resolved: %v", err)
		return false
	}
	return true
}

// ---------- fix verification ----------

var verifySchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"results"},
	"properties": map[string]any{
		"results": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"id", "fixed", "reason"},
				"properties": map[string]any{
					"id":     map[string]any{"type": "integer"},
					"fixed":  map[string]any{"type": "boolean"},
					"reason": map[string]any{"type": "string"},
				},
			},
		},
	},
}

type verifyOutput struct {
	Results []struct {
		ID     int64  `json:"id"`
		Fixed  bool   `json:"fixed"`
		Reason string `json:"reason"`
	} `json:"results"`
}

type verifyResult struct {
	fixed int
	usage llm.Response
}

// verifyFixes asks the model whether unresolved findings on files that changed
// since the last review are fixed at head. Each confirmed fix gets a reply in
// its thread, then the thread is resolved. Failures are logged, not returned:
// they must not stop the review itself.
func (b *Bot) verifyFixes(ctx context.Context, st settings.Settings, lc llm.Client, cl *github.Client, pr *store.PR,
	head string, threads []botThread, files []github.PRFile, raw *strings.Builder) (res verifyResult) {
	var open []int
	for i, t := range threads {
		if !t.resolved && t.nodeID != "" {
			open = append(open, i)
		}
	}
	if len(open) == 0 {
		return res
	}
	var changed map[string]bool // nil: check every file
	if pr.ReviewedSHA != "" {
		if pr.ReviewedSHA == head {
			return res // nothing changed since the last review
		}
		if names, err := cl.ChangedFiles(ctx, pr.Repo, pr.ReviewedSHA, head); err == nil {
			changed = make(map[string]bool, len(names))
			for _, n := range names {
				changed[n] = true
			}
		} else {
			b.logf("info", pr.Repo, pr.Number, "comparing %s...%s failed (%v); checking every open finding", short(pr.ReviewedSHA), short(head), err)
		}
	}
	status := map[string]string{}  // path in the PR -> file status
	renamed := map[string]string{} // old path -> new path
	for _, f := range files {
		status[f.Filename] = f.Status
		if f.PreviousFilename != "" {
			renamed[f.PreviousFilename] = f.Filename
		}
	}

	byPath := map[string][]int{}
	var paths []string
	for _, i := range open {
		p := threads[i].root.Path
		if np, ok := renamed[p]; ok {
			p = np
		}
		if changed != nil && !changed[p] && !changed[threads[i].root.Path] {
			continue
		}
		if byPath[p] == nil {
			paths = append(paths, p)
		}
		byPath[p] = append(byPath[p], i)
	}

	denied := false // GitHub refused to resolve a thread: the others aren't tried
	resolve := func(i int, text string) {
		t := &threads[i]
		err := b.replyAndResolve(ctx, cl, pr, t, text, denied)
		if errors.Is(err, github.ErrThreadAccess) {
			if !denied {
				denied = true
				b.logResolveDenied(pr, t.root, err)
			}
			return
		}
		if err != nil {
			b.logf("warn", pr.Repo, pr.Number, "could not close the finding on %s:%d: %v", t.root.Path, t.root.AnyLine(), err)
			return
		}
		res.fixed++
		b.logf("info", pr.Repo, pr.Number, "resolved fixed finding on %s:%d", t.root.Path, t.root.AnyLine())
	}

	for _, path := range paths {
		idx := byPath[path]
		st0, inPR := status[path]
		if !inPR && github.FilesCut(files) {
			// The list ends before it has every file, so the PR may well
			// change this one still.
			fmt.Fprintf(raw, "findings on %s kept: GitHub's list of this pull request's files is cut short, and the file isn't in it\n\n", path)
			continue
		}
		if !inPR && changed == nil {
			// The commits couldn't be compared, so any file listed may be this
			// one under another name (even a modified one, if it was renamed
			// back). None is if this one is still there.
			if _, err := cl.FileContent(ctx, pr.Repo, path, head); err != nil {
				fmt.Fprintf(raw, "findings on %s kept: the file may have another name now (%v)\n\n", path, err)
				continue
			}
		}
		if !inPR || st0 == "removed" {
			why := "this file is no longer changed by the pull request"
			if st0 == "removed" {
				why = "the pull request now deletes this file"
			}
			for _, i := range idx {
				resolve(i, fmt.Sprintf("%s%s`: %s, so this finding no longer applies.", resolvedAsOfNote, short(head), why))
			}
			continue
		}
		b.setCurrent(ctx, pr, "Checking fixes in %s on %s#%d", path, pr.Repo, pr.Number)
		content, err := cl.FileContent(ctx, pr.Repo, path, head)
		if err != nil {
			b.logf("warn", pr.Repo, pr.Number, "could not read %s to verify fixes: %v", path, err)
			continue
		}
		var issues strings.Builder
		var lines []int
		for _, i := range idx {
			c := threads[i].root
			fmt.Fprintf(&issues, "\n--- Issue id %d (raised at line %d):\n%s\n", c.ID, c.AnyLine(), textutil.Truncate(stripFooter(c.Body), 1500))
			if h := lastLines(c.DiffHunk, 12); h != "" {
				fmt.Fprintf(&issues, "Code it was raised on (diff at the time):\n```diff\n%s\n```\n", h)
			}
			lines = append(lines, c.AnyLine())
		}
		total := (st.LLM.ContextTokens - st.LLM.MaxOutputTokens - 256) * charsPerToken
		budget := total - len(verifySystemPrompt) - issues.Len() - 1000
		if budget < 2000 {
			b.logf("warn", pr.Repo, pr.Number, "model context too small to verify fixes in %s", path)
			continue
		}
		view := viewFile(content, lines, budget)
		user := fmt.Sprintf("Pull request %s#%d: %s\nFile: %s (latest commit %s)\n\n%s:\n```\n%s```\n\nIssues raised earlier on this file:\n%s\nRespond with the JSON object only.",
			pr.Repo, pr.Number, pr.Title, path, short(head), view.describe(), view.text, issues.String())
		var out verifyOutput
		usage, rawOut, err := b.chatJSON(ctx, lc, st, verifySchema, "fix_check", verifySystemPrompt, user, &out)
		fmt.Fprintf(raw, "===== fix check: %s =====\n%s\n\n", path, rawOut)
		res.usage.PromptTokens += usage.PromptTokens
		res.usage.CompletionTokens += usage.CompletionTokens
		if err != nil {
			b.logf("warn", pr.Repo, pr.Number, "fix check for %s failed: %v", path, err)
			continue
		}
		want := map[int64]int{}
		for _, i := range idx {
			want[threads[i].root.ID] = i
		}
		for _, r := range out.Results {
			i, ok := want[r.ID]
			if !ok || !r.Fixed {
				continue
			}
			delete(want, r.ID) // one reply per thread even if the model repeats an id
			if why := view.unsure(threads[i].root.AnyLine(), hunkLine(threads[i].root.DiffHunk)); why != "" {
				fmt.Fprintf(raw, "issue %d kept open: %s\n\n", r.ID, why)
				continue
			}
			reason := sanitizeModelText(textutil.Truncate(r.Reason, 500))
			text := fmt.Sprintf("%s%s`.", confirmedFixedNote, short(head))
			if reason != "" {
				text = afterPrefix(text, reason)
			}
			resolve(i, text)
		}
	}
	return res
}

// stripFooter drops the bot's sub-line and hidden marker from a finding comment.
func stripFooter(body string) string {
	if i := strings.Index(body, "\n\n<sub>"); i >= 0 {
		return body[:i]
	}
	return body
}

// hunkLine is the code a comment was made on: the last line of its diff hunk,
// without the diff's mark.
func hunkLine(hunk string) string {
	l := lastLines(hunk, 1)
	if l == "" || strings.HasPrefix(l, "@@") {
		return ""
	}
	return l[1:]
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func sortedUnique(xs []int) []int {
	out := append([]int(nil), xs...)
	sort.Ints(out)
	j := 0
	for i, x := range out {
		if i == 0 || x != out[j-1] {
			out[j] = x
			j++
		}
	}
	return out[:j]
}

// ---------- approval ----------

// standing says which of the bot's earlier reviews to dismiss: a later
// COMMENT review replaces neither an approval nor a change request on
// GitHub, so each has to be dismissed once it no longer holds.
type standing struct {
	withdrawApproval bool   // something at the approval level is open, or why says what else
	blocking         int    // how many, for the dismissal message
	why              string // what the dismissal message says instead, if not ""
	liftRequest      bool   // nothing at the request-changes level is open
}

// dismissStanding dismisses the bot's approvals and/or change requests, as s
// says. reviews is the PR's review list (oldest first) when the caller
// already has it; nil fetches it.
//
// GitHub keeps each review's own state, so a change request the bot later
// replaced with an approval still reads CHANGES_REQUESTED. Change requests
// are only dismissed when one is in force: the bot's latest approval or
// change request is one, or the approvals that replaced it are being
// withdrawn now.
//
// What GitHub refuses, or can't be asked, is recorded as owed (see
// store.OwedDismissal), for syncApproval to try again.
func (b *Bot) dismissStanding(ctx context.Context, st settings.Settings, cl *github.Client, pr *store.PR, login string, s standing, reviews []github.Review) {
	if !s.withdrawApproval && !s.liftRequest {
		return
	}
	withdraw := s.why
	if withdraw == "" {
		withdraw = fmt.Sprintf("%d unresolved finding(s) at %s or above.", s.blocking, settings.SeverityInfo(st.Review.ApprovalLevel).Label)
	}
	// What s doesn't ask for stays as it is.
	owe := func(approval, request bool) {
		b.oweDismissal(pr, func(o *store.OwedDismissal) {
			if s.withdrawApproval {
				o.Withdraw = ""
				if approval {
					o.Withdraw = withdraw
				}
			}
			if s.liftRequest {
				o.Lift = request
			}
		})
	}
	if reviews == nil {
		var err error
		if reviews, err = cl.Reviews(ctx, pr.Repo, pr.Number); err != nil {
			owe(true, true)
			b.logf("warn", pr.Repo, pr.Number, "could not list reviews to update the bot's approval or change request: %v", err)
			return
		}
	}
	latest, approvals, requests := "", 0, 0
	for _, r := range reviews {
		if r.User.Login != login {
			continue
		}
		switch r.State {
		case "APPROVED":
			latest = r.State
			approvals++
		case "CHANGES_REQUESTED":
			latest = r.State
			requests++
		}
	}
	withdrawing := s.withdrawApproval && approvals > 0
	lifting := s.liftRequest && requests > 0 && (latest == "CHANGES_REQUESTED" || withdrawing)
	if !withdrawing && !lifting {
		owe(false, false)
		return
	}
	var approvalLeft, requestLeft bool // one couldn't be dismissed
	lift := "Changes are no longer requested by this bot."
	if st.Review.RequestChangesOn() {
		lift = fmt.Sprintf("No unresolved findings at %s or above.", settings.SeverityInfo(st.Review.RequestChangesLevel).Label)
	}
	for _, r := range reviews {
		if r.User.Login != login {
			continue
		}
		var msg, what, event string
		switch {
		case r.State == "APPROVED" && withdrawing:
			msg, what, event = withdraw, "approval", "APPROVE"
		case r.State == "CHANGES_REQUESTED" && lifting:
			msg, what, event = lift, "change request", "REQUEST_CHANGES"
		default:
			continue
		}
		// Recorded first: an approval that reads as dismissed by someone else
		// isn't given again (see dismissedByOthers).
		if err := b.store.SetVerdictWithdrawn(pr.AccountID, pr.Repo, pr.Number, r.ID, event, true); err != nil {
			b.logf("warn", pr.Repo, pr.Number, "could not record the withdrawal of %s %d: %v", what, r.ID, err)
		}
		if err := cl.DismissReview(ctx, pr.Repo, pr.Number, r.ID, msg); err != nil {
			if err := b.store.SetVerdictWithdrawn(pr.AccountID, pr.Repo, pr.Number, r.ID, event, false); err != nil {
				b.logf("warn", pr.Repo, pr.Number, "could not record that %s %d stands: %v", what, r.ID, err)
			}
			b.logf("warn", pr.Repo, pr.Number, "could not withdraw %s %d: %v", what, r.ID, err)
			if event == "APPROVE" {
				approvalLeft = true
			} else {
				requestLeft = true
			}
			continue
		}
		b.logf("info", pr.Repo, pr.Number, "withdrew %s: %s", what, msg)
	}
	owe(approvalLeft, requestLeft)
}

// oweDismissal has change update what pr's reviews are owed.
func (b *Bot) oweDismissal(pr *store.PR, change func(o *store.OwedDismissal)) {
	was, err := b.store.OwedDismissal(pr.AccountID, pr.Repo, pr.Number)
	if err == nil {
		now := was
		if change(&now); now == was {
			return
		}
		err = b.store.SetOwedDismissal(pr.AccountID, pr.Repo, pr.Number, now)
	}
	if err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not record which of the bot's reviews are still to be withdrawn: %v", err)
	}
}

// retryDismissal tries again what dismissStanding couldn't do, for a PR whose
// commit has no review of its own to say what should stand. A change request is
// lifted only if nothing that it's for has been opened again since.
func (b *Bot) retryDismissal(ctx context.Context, st settings.Settings, cl *github.Client, pr *store.PR, login string) error {
	owed, err := b.store.OwedDismissal(pr.AccountID, pr.Repo, pr.Number)
	if err != nil {
		return err
	}
	s := standing{withdrawApproval: st.Review.ApprovalOn() && owed.Withdraw != "", why: owed.Withdraw}
	if owed.Lift {
		t, err := b.loadThreads(ctx, cl, pr, login)
		if err != nil {
			return err
		}
		held, _, err := b.loadHeld(pr)
		if err != nil {
			return err
		}
		level := st.Review.RequestChangesLevel
		s.liftRequest = t.known && t.open(level)+countFindings(level, held) == 0
	}
	b.dismissStanding(ctx, st, cl, pr, login, s, nil)
	return nil
}

// dismissedByOthers reports whether one of the bot's approvals of head, from
// its latest review on (whose GitHub ID is since), was dismissed by someone
// else, a person or a rule of the repository. A dismissed review doesn't say
// what it was, so one that isn't recorded counts as an approval.
func dismissedByOthers(reviews []github.Review, verdicts map[int64]store.Verdict, login, head string, since int64) bool {
	for _, r := range reviews {
		if r.User.Login != login || r.State != "DISMISSED" || r.CommitID != head || r.ID < since {
			continue
		}
		if v, ok := verdicts[r.ID]; !ok || v.Event == "APPROVE" && !v.Withdrawn {
			return true
		}
	}
	return false
}

// approvalMarker is in the body of an approval that isn't a review (see
// syncApproval), to tell the two apart.
const approvalMarker = "<!-- prbot:approval -->"

// syncApproval keeps the approval and change request in line with the
// findings between pushes, e.g. after a thread is resolved in conversation:
// it approves the reviewed head once nothing at or above the approval level
// is open, withdraws an approval when something is, and lifts a change
// request once nothing at or above the request-changes level is open. It
// doesn't request changes between pushes: a thread reopened by hand only
// withdraws the approval, and the next review requests changes again.
//
// It never approves what a review couldn't have: a commit with files that no
// model was shown, or one that isn't the head any more. An approval someone
// else dismissed isn't given again until another review. One given for
// another base branch, or for an earlier commit when the later ones won't be
// reviewed, is withdrawn.
func (b *Bot) syncApproval(ctx context.Context, st settings.Settings, cl *github.Client, pr *store.PR, login string) error {
	apOn := st.Review.ApprovalOn()
	if (!apOn && !st.Review.RequestChangesOn()) || pr.HeadSHA == "" || !pr.Open {
		return nil
	}
	if pr.Status == "limit" || pr.Status == "error" {
		// Not reviewed again, but its last review may have reached GitHub
		// without the bot hearing so: its approval stands then.
		if _, err := b.confirmPosted(ctx, st, pr); err != nil {
			return err
		}
	}
	rv, err := b.store.LatestPostedReview(pr.AccountID, pr.Repo, pr.Number)
	if err != nil {
		return err
	}
	if rv == nil {
		return b.retryDismissal(ctx, st, cl, pr, login)
	}
	why := ""
	// The PR is at a commit, or on a base branch, that the review wasn't of.
	behind := rv.HeadSHA != pr.HeadSHA || pr.ReviewedSHA != pr.HeadSHA
	switch {
	case rv.BaseRef != "" && pr.BaseRef != "" && rv.BaseRef != pr.BaseRef:
		why = "The pull request was moved to another base branch since this approval."
	case pr.Status == "limit" && behind:
		why = "The pull request changed since this approval, and I don't review it again: it reached its review limit."
	case pr.Status == "error" && behind:
		why = "The pull request changed since this approval, and I couldn't review it again."
	}
	if why != "" {
		b.dismissStanding(ctx, st, cl, pr, login, standing{withdrawApproval: apOn, why: why}, nil)
		return nil
	}
	missed := missedFiles(rv)
	if pr.ReviewedSHA != pr.HeadSHA || rv.HeadSHA != pr.HeadSHA {
		// No review was posted for this commit (e.g. nothing reviewable), or
		// only part of one.
		if rv.HeadSHA == pr.HeadSHA && missed != "" {
			b.dismissStanding(ctx, st, cl, pr, login, standing{withdrawApproval: apOn, why: missed}, nil)
			return nil
		}
		return b.retryDismissal(ctx, st, cl, pr, login)
	}
	t, err := b.loadThreads(ctx, cl, pr, login)
	if err != nil {
		return err
	}
	if !t.known {
		return nil
	}
	// The findings without a thread: listed in the review's text, or held for
	// the next one.
	held, _, err := b.loadHeld(pr)
	if err != nil {
		return err
	}
	reviews, err := cl.Reviews(ctx, pr.Repo, pr.Number)
	if err != nil {
		return err
	}
	var notes []string
	approvedHead := false
	for _, r := range reviews { // oldest first
		if r.User.Login != login || r.CommitID != pr.HeadSHA {
			continue
		}
		if ns, ok := noteSeverities(r.Body); ok {
			notes = ns
		}
		if r.State == "APPROVED" {
			approvedHead = true
		}
	}
	open := func(level string) int {
		// The review's own marker has the same findings. It can be edited, so
		// it only ever adds to what's stored (which lacks the notes of a review
		// from before they were).
		return t.open(level) + max(countFindings(level, held), countLevels(level, notes))
	}
	blocking, requesting := open(st.Review.ApprovalLevel), open(st.Review.RequestChangesLevel)
	if apOn && blocking == 0 && missed != "" {
		// Nor does an approval stand that was given before this review.
		b.dismissStanding(ctx, st, cl, pr, login, standing{withdrawApproval: true, why: missed, liftRequest: requesting == 0}, reviews)
		return nil
	}
	if apOn && blocking == 0 && !approvedHead {
		// A review from before the bot recorded what it left out (its BaseRef
		// is empty) can't say that it saw everything. The next one does.
		if rv.BaseRef == "" {
			b.liftIfClear(ctx, st, cl, pr, login, requesting, reviews)
			return nil
		}
		verdicts, err := b.store.Verdicts(pr.AccountID, pr.Repo, pr.Number)
		if err != nil {
			return err
		}
		if dismissedByOthers(reviews, verdicts, login, pr.HeadSHA, rv.GHReviewID) {
			b.liftIfClear(ctx, st, cl, pr, login, requesting, reviews)
			return nil
		}
		if why := b.moved(ctx, cl, pr, pr.HeadSHA, pr.BaseRef); why != "" {
			b.logf("info", pr.Repo, pr.Number, "not approving %s: %s", short(pr.HeadSHA), why)
			return nil
		}
		// An approval replaces the bot's change request too, so nothing to lift.
		level := settings.SeverityInfo(st.Review.ApprovalLevel).Label
		body := fmt.Sprintf("✅ **Approved:** every finding at %s or above is now resolved.\n"+approvalMarker, level)
		posted, err := cl.CreateReview(ctx, pr.Repo, pr.Number, github.ReviewRequest{CommitID: pr.HeadSHA, Body: body, Event: "APPROVE"})
		if err != nil {
			return fmt.Errorf("approve: %w", err)
		}
		b.recordVerdict(pr, posted.ID, "APPROVE")
		b.logf("info", pr.Repo, pr.Number, "approved %s: no unresolved findings at %s or above", short(pr.HeadSHA), level)
		return nil
	}
	if apOn && blocking == 0 { // the approval of this commit holds after all
		b.oweDismissal(pr, func(o *store.OwedDismissal) { o.Withdraw = "" })
	}
	b.dismissStanding(ctx, st, cl, pr, login, standing{
		withdrawApproval: apOn && blocking > 0, blocking: blocking,
		liftRequest: requesting == 0,
	}, reviews)
	return nil
}

// liftIfClear lifts the bot's change request, when it isn't replaced by an
// approval, if nothing at the request-changes level is open.
func (b *Bot) liftIfClear(ctx context.Context, st settings.Settings, cl *github.Client, pr *store.PR, login string, requesting int, reviews []github.Review) {
	b.dismissStanding(ctx, st, cl, pr, login, standing{liftRequest: requesting == 0}, reviews)
}

// unlistedFiles stands, among the files a review skipped, for those that
// GitHub's list of the pull request's files left out (see github.FilesCut).
var unlistedFiles = store.SkippedFile{Holds: true}

// missedFiles is why rv, a posted review, can't leave its commit approved, or ""
// if it saw every file that matters.
func missedFiles(rv *store.Review) string {
	if len(rv.Unreviewed) == 0 && holding(rv.Skipped) == 0 {
		return ""
	}
	return fmt.Sprintf("Not approved any more: the review of %s couldn't cover every file.", short(rv.HeadSHA))
}

// holding counts the skipped files that hold back approval.
func holding(skipped []store.SkippedFile) int {
	n := 0
	for _, f := range skipped {
		if f.Holds {
			n++
		}
	}
	return n
}
