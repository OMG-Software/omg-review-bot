package bot

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/llm"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
	"github.com/OMG-Software/omg-review-bot/internal/textutil"
)

func (b *Bot) handleReplies(ctx context.Context, j job) {
	pr, err := b.store.GetPR(j.repo, j.number)
	if err != nil || pr == nil {
		return
	}
	st := b.SettingsFor(pr.AccountID)
	if !conversationsOn(st) || !allowedRepo(st, pr.Repo) {
		return // off for this organization, or it's paused
	}
	app, err := b.getApp(ctx, st)
	if err != nil {
		return
	}
	login := b.BotLogin()
	if login == "" {
		return
	}
	cl := app.Installation(pr.InstallationID)
	mst, err := b.modelSettings(st, pr.AccountID)
	if err != nil {
		// Not answered with the instance's models instead: an organization
		// with its own uses only those.
		b.logf("error", pr.Repo, pr.Number, "not replying: %v", err)
	} else {
		st = mst
	}
	ctx = withCallTag(ctx, callTag{kind: store.CallReply, accountID: pr.AccountID})
	mc := &jobClient{b: b, st: st, pr: pr}
	// While the models' usage limit holds, no reply is attempted: the threads
	// and mentions are still unanswered, so a later job (the next sweep, push
	// or poll) answers them. Nothing is logged for each job that waits. A
	// request for a review needs no model, so it is acted on meanwhile; the
	// review it queues waits for the pause like any other.
	_, paused := b.modelsPaused(st)
	answer := err == nil && !paused
	if answer && st.Replies.Enabled {
		if err := b.replyThreads(ctx, st, mc, cl, pr, login); err != nil && !isPause(err) {
			b.logf("error", pr.Repo, pr.Number, "replying to review threads: %v", err)
		}
	}
	if st.Replies.Mentions {
		if err := b.replyMentions(ctx, st, mc, cl, pr, login, answer); err != nil && !isPause(err) {
			b.logf("error", pr.Repo, pr.Number, "replying to mentions: %v", err)
		}
	}
	if err := b.syncApproval(ctx, st, cl, pr, login); err != nil {
		b.logf("warn", pr.Repo, pr.Number, "updating approval: %v", err)
	}
}

// conversationsOn reports whether reviewed PRs need watching between pushes:
// for replies, mentions, or approving (or lifting a change request) once
// threads are resolved.
func conversationsOn(st settings.Settings) bool {
	return st.Replies.Enabled || st.Replies.Mentions || st.Review.ApprovalOn() || st.Review.RequestChangesOn()
}

func isBotUser(u github.User) bool {
	return u.Type == "Bot" || strings.HasSuffix(u.Login, "[bot]")
}

// replyThreads answers people who replied in review threads the bot started.
func (b *Bot) replyThreads(ctx context.Context, st settings.Settings, mc *jobClient, cl *github.Client, pr *store.PR, login string) error {
	comments, err := cl.ReviewComments(ctx, pr.Repo, pr.Number)
	if err != nil {
		return err
	}
	// What the bot's findings say, and their levels, are as posted: a comment
	// can be edited since.
	posted, err := b.bindPosted(pr, comments, login)
	if err != nil {
		return err
	}
	asPosted := map[int64]string{}
	for _, f := range posted {
		asPosted[f.CommentID] = f.Body
	}
	for i := range comments {
		if body, ok := asPosted[comments[i].ID]; ok {
			comments[i].Body = body
		}
	}
	byID := map[int64]*github.ReviewComment{}
	threads := map[int64][]*github.ReviewComment{}
	for i := range comments {
		c := &comments[i]
		byID[c.ID] = c
		root := c.ID
		if c.InReplyToID != 0 {
			root = c.InReplyToID // GitHub points replies at the thread's first comment
		}
		threads[root] = append(threads[root], c)
	}
	roots := make([]int64, 0, len(threads))
	for id := range threads {
		roots = append(roots, id)
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i] < roots[j] })

	// A reply that comes with a push ("Fixed in …") waits for that push's
	// review: its fix check resolves the thread if the fix holds, without an
	// answer, and only otherwise is the reply answered, against the new code.
	// handleReview queues this job again once the review is done.
	waitForReview := b.reviewComing(st, pr)
	waiting := 0

	denied := false // GitHub refused to resolve a thread: the others aren't tried
	// resolveThread resolves root's thread, before the reply to last says so,
	// and says how that went, with the reopen it's owed until that reply is
	// posted (see reopenOwed). Thread states are read afresh each time, not once per job:
	// someone may resolve or reopen a thread while the model writes a reply.
	resolveThread := func(root, last *github.ReviewComment) (resolveOutcome, string) {
		ts, err := cl.ReviewThreads(ctx, pr.Repo, pr.Number)
		if err != nil {
			b.logf("warn", pr.Repo, pr.Number, "could not read review thread states: %v", err)
			return resolveFailed, ""
		}
		var t *github.ReviewThread
		for i := range ts {
			if ts[i].RootCommentID == root.ID {
				t = &ts[i]
				break
			}
		}
		if t == nil {
			b.logf("warn", pr.Repo, pr.Number, "could not resolve the thread on %s:%d: GitHub didn't list it", root.Path, root.AnyLine())
			return resolveFailed, ""
		}
		if t.IsResolved {
			return resolveAlready, "" // before the refusal: no request is needed
		}
		if denied {
			return resolveDenied, ""
		}
		// Owed a reopen until the reply that says why is posted: the bot may
		// be stopped between the two.
		owed := reopenOwed(t.ID, last.ID)
		if err := b.store.Set(reopenOwedKey(root.ID), owed); err != nil {
			b.logf("warn", pr.Repo, pr.Number, "could not resolve the thread on %s:%d: %v", root.Path, root.AnyLine(), err)
			return resolveFailed, ""
		}
		if err := cl.ResolveReviewThread(ctx, t.ID); err != nil {
			b.clearReopenOwed(pr, root)
			if errors.Is(err, github.ErrThreadAccess) {
				denied = true
				b.logResolveDenied(pr, root, err)
				return resolveDenied, ""
			}
			b.logf("warn", pr.Repo, pr.Number, "could not resolve the thread on %s:%d: %v", root.Path, root.AnyLine(), err)
			return resolveFailed, ""
		}
		b.logf("info", pr.Repo, pr.Number, "resolved the thread on %s:%d after discussion", root.Path, root.AnyLine())
		return resolveDone, owed
	}

	for _, rootID := range roots {
		root := byID[rootID]
		if root == nil || root.User.Login != login {
			continue // only threads the bot started
		}
		list := threads[rootID]
		sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })

		// Collect human messages since the bot last spoke in this thread.
		var pending []*github.ReviewComment
		botReplies := 0
		for _, c := range list {
			switch {
			case c.ID == rootID:
			case c.User.Login == login:
				botReplies++
				pending = nil
			case isBotUser(c.User):
				// never converse with other bots
			default:
				pending = append(pending, c)
			}
		}
		if len(pending) == 0 {
			continue
		}
		// A thread resolved for a reply that never posted is opened first, also
		// once that reply has been given up on. Until it is, it isn't answered,
		// so no reply sits in it resolved.
		owed, isOwed, err := b.store.Get(reopenOwedKey(rootID))
		if err != nil {
			return err // unreadable: answering now might leave a reply in a resolved thread
		}
		if isOwed && !replyArrived(owed, rootID, comments, login) && !b.reopenThread(ctx, cl, pr, root, owed) {
			continue
		}
		last := pending[len(pending)-1]
		if b.store.IsHandled(last.ID) {
			continue
		}
		if last.CreatedAt.Unix() < pr.TrackedAt || botReplies >= st.Replies.MaxPerThread {
			for _, c := range pending {
				_ = b.store.MarkHandled(c.ID, "thread-skipped", pr.Repo, pr.Number, 0)
			}
			if botReplies >= st.Replies.MaxPerThread {
				b.logf("info", pr.Repo, pr.Number, "thread on %s reached the reply limit (%d); not replying", root.Path, st.Replies.MaxPerThread)
			}
			continue
		}
		if waitForReview {
			waiting++
			continue
		}
		try := store.ReplyTry{CommentID: last.ID, Kind: "thread", AccountID: pr.AccountID, Repo: pr.Repo, Number: pr.Number, Author: last.User.Login}
		if ok, err := b.startTry(try); err != nil {
			return err
		} else if !ok {
			continue
		}
		b.setCurrent(ctx, pr, "Replying to @%s on %s#%d", last.User.Login, pr.Repo, pr.Number)
		text, resolved, err := b.threadReply(ctx, st, mc, cl, pr, root, list, login, last)
		if err != nil {
			b.failTry(ctx, try, err)
			return err
		}
		body := sanitizeModelText(text)
		outcome, owed := resolveFailed, ""
		if resolved && !b.maySettle(ctx, st, cl, pr, root, pending) {
			resolved = false
			body += "\n\n" + settleNote
		}
		if resolved {
			// Resolve before replying, so the reply can say what happened
			// rather than what the model hoped would: GitHub may refuse. The
			// model is told not to mention resolving (threadSystemPrompt).
			outcome, owed = resolveThread(root, last)
			body += "\n\n" + resolveNote(outcome)
		}
		posted, err := cl.ReplyToReviewComment(ctx, pr.Repo, pr.Number, rootID, body)
		if err != nil {
			// The messages stay unhandled, so the next check answers them,
			// and maybe differently. A thread resolved just now is opened
			// again, so it isn't left closed with no reply saying why.
			if outcome == resolveDone {
				b.reopenThread(ctx, cl, pr, root, owed)
			}
			b.failTry(ctx, try, err)
			return err
		}
		if outcome == resolveDone {
			// In this order: until it's recorded, bindPosted does it.
			if b.recordResolved(pr, rootID, true) {
				b.clearReopenOwed(pr, root)
			}
		}
		for _, c := range pending {
			_ = b.store.MarkHandled(c.ID, "thread", pr.Repo, pr.Number, posted.ID)
		}
		b.logf("info", pr.Repo, pr.Number, "replied to @%s on %s:%d", last.User.Login, root.Path, root.AnyLine())
	}
	if waiting > 0 {
		b.mu.Lock()
		b.repliesWaiting[prKey(job{repo: pr.Repo, number: pr.Number})] = true
		b.mu.Unlock()
		b.logf("info", pr.Repo, pr.Number, "%d thread repl(ies) wait for the review of %s, whose fix check may resolve them", waiting, short(pr.HeadSHA))
	}
	return nil
}

// settleNote closes a reply that agrees a finding is settled when not everyone
// the bot answered may settle it (see maySettle).
const settleNote = "This finding decides whether I approve, so I leave the thread open. Someone with write access to this repository can resolve it, or agree here."

// maySettle reports whether the bot may resolve root's thread because a
// discussion settled it. Anyone can comment on a public repository, so a
// finding that holds back approval, or requests changes, is closed that way
// only if everyone being answered can write to the repository: the bot can't
// tell whose argument the model agreed with, and one of them may have said the
// opposite. One whose code is fixed is closed by the next review's fix check
// instead.
func (b *Bot) maySettle(ctx context.Context, st settings.Settings, cl *github.Client, pr *store.PR, root *github.ReviewComment, pending []*github.ReviewComment) bool {
	if !holdsBack(st, findingSeverity(root.Body)) {
		return true
	}
	asked := map[string]bool{}
	for _, c := range pending {
		who := c.User.Login
		if asked[who] {
			continue
		}
		asked[who] = true
		perm, err := cl.Permission(ctx, pr.Repo, who)
		if err != nil {
			b.logf("warn", pr.Repo, pr.Number, "reading @%s's access to settle the thread on %s:%d: %v", who, root.Path, root.AnyLine(), err)
		}
		if err != nil || !canWrite(perm) {
			b.logf("info", pr.Repo, pr.Number, "the thread on %s:%d stays open: not everyone answered there has write access", root.Path, root.AnyLine())
			return false
		}
	}
	return true
}

// resolveOutcome is what came of resolving a thread after discussion.
type resolveOutcome int

const (
	resolveDone    resolveOutcome = iota // resolved now
	resolveAlready                       // already resolved, by someone or an earlier try
	resolveDenied                        // the App's installation isn't allowed to resolve threads
	resolveFailed                        // any other failure
)

// resolveNote is the reply's closing line for a thread the model agreed is
// settled. It comes from what GitHub did, not from the model, so a reply
// never says the thread is resolved while it stays open.
func resolveNote(o resolveOutcome) string {
	switch o {
	case resolveDone:
		return "Marking this thread resolved."
	case resolveAlready:
		return "This thread is already resolved."
	case resolveDenied:
		return "I can't resolve this thread: GitHub doesn't let this App resolve review threads in this repository " +
			"(its installation needs **Contents: Read and write**). Please resolve it yourself."
	default:
		return "I couldn't resolve this thread just now; please resolve it yourself."
	}
}

// reopenThread opens again a thread resolved for a reply that then failed to
// post, and reports whether it did. If it couldn't, the thread is still owed
// the reopen (owed, see reopenOwed), which the store has over a restart. The
// reopen comes before the thread is answered again, so a later reply that
// disagrees isn't posted in a thread left resolved.
// The reply may have failed because the job's context ended, so this request
// gets its own short deadline rather than the job's.
func (b *Bot) reopenThread(ctx context.Context, cl *github.Client, pr *store.PR, root *github.ReviewComment, owed string) bool {
	threadID, _, _ := strings.Cut(owed, " ")
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	err := cl.UnresolveReviewThread(rctx, threadID)
	key := reopenOwedKey(root.ID)
	if err != nil {
		if serr := b.store.Set(key, owed); serr != nil {
			b.logf("warn", pr.Repo, pr.Number, "could not record that the thread on %s:%d is owed a reopen: %v", root.Path, root.AnyLine(), serr)
		}
	} else if derr := b.store.Delete(key); derr != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not clear the reopen owed to the thread on %s:%d: %v", root.Path, root.AnyLine(), derr)
	}
	if err != nil {
		b.logf("warn", pr.Repo, pr.Number, "the thread on %s:%d is resolved, but the reply saying why didn't post and it couldn't be opened again (tried again before the thread is next answered): %v",
			root.Path, root.AnyLine(), err)
		return false
	}
	b.logf("info", pr.Repo, pr.Number, "opened the thread on %s:%d again: the reply saying why it was resolved didn't post", root.Path, root.AnyLine())
	return true
}

// clearReopenOwed drops the reopen owed to root's thread.
func (b *Bot) clearReopenOwed(pr *store.PR, root *github.ReviewComment) {
	if err := b.store.Delete(reopenOwedKey(root.ID)); err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not clear the reopen owed to the thread on %s:%d: %v", root.Path, root.AnyLine(), err)
	}
}

// reopenOwed is what's stored of a reopen owed to a thread: its ID, and that of
// the comment whose reply was to say why it's resolved.
func reopenOwed(threadID string, comment int64) string {
	return threadID + " " + strconv.FormatInt(comment, 10)
}

// replyArrived reports whether the reply that a reopen is owed for is among the
// comments of the thread that starts at root after all: the only one of the
// bot's that can come after the comment it answers, as nothing else is posted
// there while it's owed.
func replyArrived(owed string, root int64, comments []github.ReviewComment, login string) bool {
	_, id, _ := strings.Cut(owed, " ")
	comment, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return false // stored before it had the comment
	}
	return slices.ContainsFunc(comments, func(c github.ReviewComment) bool {
		return c.InReplyToID == root && c.User.Login == login && c.ID > comment
	})
}

// reopenOwedKey is the store key that records a reopen owed to the thread
// whose first comment is rootID (see reopenOwed). Comment IDs are unique across
// GitHub, so the key needs no repository.
func reopenOwedKey(rootID int64) string {
	return "thread:reopen-owed:" + strconv.FormatInt(rootID, 10)
}

// releaseReplies queues the reply check for thread replies that waited for a
// review of j's PR (see replyThreads), so they're answered unless that
// review's fix check resolved their threads. While a review is still due or
// under way they go on waiting for it; one that a limit stops (the PR shows
// "limit" or "daily") lets them go, as no review is coming soon, and so does
// switching its repository off.
func (b *Bot) releaseReplies(j job) {
	k := prKey(j)
	b.mu.Lock()
	waited := b.repliesWaiting[k]
	b.mu.Unlock()
	if !waited {
		return
	}
	pr, err := b.store.GetPR(j.repo, j.number)
	if err != nil || pr == nil || pr.Status == "pending" && !b.reviewsOff(pr) || pr.Status == "reviewing" {
		return // unreadable now: the next review of the PR tries again
	}
	b.mu.Lock()
	delete(b.repliesWaiting, k)
	b.mu.Unlock()
	if pr.Open {
		// handleReplies checks whether conversations are on for the org.
		b.enqueue(job{kind: jobReplies, repo: pr.Repo, number: pr.Number, org: pr.AccountID})
	}
}

// reviewComing reports whether a review of a commit newer than the last one
// reviewed is due or under way.
func (b *Bot) reviewComing(st settings.Settings, pr *store.PR) bool {
	return pr.HeadSHA != "" && pr.HeadSHA != pr.ReviewedSHA &&
		(pr.Status == "pending" && !b.reviewsOff(pr) || pr.Status == "reviewing") && (st.Review.Enabled || pr.ForceRetry)
}

var threadSchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"reply", "resolved"},
	"properties": map[string]any{
		"reply":    map[string]any{"type": "string"},
		"resolved": map[string]any{"type": "boolean"},
	},
}

// replyGuidelines renders the project docs for a reply. Like a review, it
// reads them at the base's commit, not by the branch's name, which a tag can
// have too.
func (b *Bot) replyGuidelines(ctx context.Context, st settings.Settings, cl *github.Client, pr *store.PR, gp *github.PullRequest, paths []string) string {
	guide, _ := b.guidelinesFor(ctx, st, cl, pr.Repo, pr.Number, gp.Base.SHA, gp.Base.Ref, paths, 10)
	return guide
}

func (b *Bot) threadReply(ctx context.Context, st settings.Settings, mc *jobClient, cl *github.Client, pr *store.PR,
	root *github.ReviewComment, thread []*github.ReviewComment, login string, last *github.ReviewComment) (text string, resolved bool, err error) {
	sk := b.loadSkill(st)
	totalChars := (st.LLM.ContextTokens - st.LLM.MaxOutputTokens - 256) * charsPerToken
	skillText, _, _ := sk.Prompt([]string{root.Path}, totalChars*25/100)

	line := root.AnyLine()
	var sb strings.Builder
	fmt.Fprintf(&sb, "Pull request %s#%d: %s\n", pr.Repo, pr.Number, pr.Title)
	fmt.Fprintf(&sb, "File: %s, line %d", root.Path, line)
	if root.Line == nil {
		sb.WriteString(" (this comment is now outdated: the code has changed since)")
	}
	sb.WriteString("\n\nDiff hunk your comment was attached to:\n```diff\n")
	sb.WriteString(textutil.Truncate(root.DiffHunk, 6000))
	sb.WriteString("\n```\n")
	if pr.HeadSHA != "" {
		// Show the current code so the model can confirm a claimed fix. An
		// outdated comment's line has moved, so show a wider window.
		radius, note := 30, ""
		if root.Line == nil {
			radius, note = 60, "; line numbers may have shifted since the comment"
		}
		if content, err := cl.FileContent(ctx, pr.Repo, root.Path, pr.HeadSHA); err == nil {
			if ex := numberedExcerpt(content, line, radius); ex != "" {
				fmt.Fprintf(&sb, "\nCurrent code around that line (latest commit %s%s):\n```\n%s```\n", short(pr.HeadSHA), note, ex)
			}
		} else if github.IsStatus(err, 404) {
			sb.WriteString("\nThis file no longer exists in the latest commit.\n")
		}
	}
	sb.WriteString("\nThread so far (oldest first):\n")
	for _, c := range thread {
		who := "@" + c.User.Login
		if c.User.Login == login {
			who = "You (the reviewer bot)"
		}
		fmt.Fprintf(&sb, "\n--- %s:\n%s\n", who, textutil.Truncate(stripFooter(c.Body), 4000))
	}
	fmt.Fprintf(&sb, "\nWrite your reply to @%s's latest message. Respond with the JSON object only.", last.User.Login)
	guide := ""
	if gp, err := cl.Pull(ctx, pr.Repo, pr.Number); err == nil {
		guide = b.replyGuidelines(ctx, st, cl, pr, gp, []string{root.Path})
	}
	system := threadSystemPrompt(sk.Name, skillText, guide)

	lc, err := mc.get()
	if err != nil {
		return "", false, err
	}
	var out struct {
		Reply    string `json:"reply"`
		Resolved bool   `json:"resolved"`
	}
	_, _, jerr := b.chatJSON(ctx, lc, st, threadSchema, "thread_reply", system, sb.String(), &out)
	if jerr == nil {
		if r := strings.TrimSpace(out.Reply); r != "" {
			return r, out.Resolved, nil
		}
	}
	if isPause(jerr) {
		return "", false, jerr // the account's usage limit: the reply waits
	}
	// The model couldn't produce the JSON: still answer, but don't resolve.
	b.logf("warn", pr.Repo, pr.Number, "model gave no structured thread reply; answering in plain text")
	text, err = b.freeText(ctx, lc, st, system+"\n\nIgnore the JSON format: output only the reply text.", sb.String())
	return text, false, err
}

func mentionRE(slug string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(^|[^\w-])@` + regexp.QuoteMeta(slug) + `(\[bot\])?($|[^\w-])`)
}

// replyMentions answers PR conversation comments that @mention the bot, and
// acts on the ones that ask it for a review ("@<app-name> review"). Without
// answer (the models are paused, say), and once a model call fails, it only
// acts on review requests: the rest stay unanswered for a later job.
func (b *Bot) replyMentions(ctx context.Context, st settings.Settings, mc *jobClient, cl *github.Client, pr *store.PR, login string, answer bool) error {
	slug := b.botSlug()
	if slug == "" {
		return nil
	}
	ics, err := cl.IssueComments(ctx, pr.Repo, pr.Number)
	if err != nil {
		return err
	}
	re, cmd := mentionRE(slug), reviewCommandRE(slug)
	var modelErr error
	may, limited, which := &writers{cl: cl, repo: pr.Repo}, 0, ""
	for i, c := range ics {
		if c.User.Login == login || isBotUser(c.User) || !re.MatchString(c.Body) || b.store.IsHandled(c.ID) {
			continue
		}
		if c.CreatedAt.Unix() < pr.TrackedAt {
			_ = b.store.MarkHandled(c.ID, "mention-skipped", pr.Repo, pr.Number, 0)
			continue
		}
		if asksForReview(cmd, c.Body) {
			if b.commandTaken(pr, c.ID) {
				continue
			}
			if err := b.reviewCommand(ctx, cl, pr, c); err != nil {
				// Tried again on a later check; the comments after it are
				// answered meanwhile.
				b.logf("warn", pr.Repo, pr.Number, "review request from @%s: %v", c.User.Login, err)
			}
			continue
		}
		if b.mentionAnswered(pr, c.ID) || !answer || modelErr != nil {
			continue
		}
		try := store.ReplyTry{CommentID: c.ID, Kind: "mention", AccountID: pr.AccountID, Repo: pr.Repo, Number: pr.Number, Author: c.User.Login}
		ok, limit, err := b.startMention(ctx, st, may, &try)
		if err != nil {
			modelErr = err // as below; a later check tries this one again
			continue
		}
		if limit != "" {
			limited, which = limited+1, limit
		}
		if !ok {
			continue
		}
		b.setCurrent(ctx, pr, "Answering @%s on %s#%d", c.User.Login, pr.Repo, pr.Number)
		text, err := b.mentionReply(ctx, st, mc, cl, pr, ics[:i+1], login)
		if err != nil {
			b.failTry(ctx, try, err)
			modelErr = err // the review requests after it are still acted on
			continue
		}
		posted, err := cl.CreateIssueComment(ctx, pr.Repo, pr.Number, afterPrefix("@"+c.User.Login, sanitizeModelText(text)))
		if err != nil {
			b.failTry(ctx, try, err)
			return err
		}
		b.markAnswered(pr, c.ID, posted.ID)
		b.logf("info", pr.Repo, pr.Number, "answered mention from @%s", c.User.Login)
	}
	if limited > 0 {
		b.logf("warn", pr.Repo, pr.Number, "left %d mention(s) unanswered: the most the bot answers in 24 hours is %s", limited, which)
	}
	return modelErr
}

// mentionPaths lists the PR files a mention reply's skill references are
// chosen by: every changed file it may be asked about, as its prompt lists
// them. Unlike reviewablePaths, a file GitHub sent no patch for counts: past
// the first megabyte or so of a large PR's diff, it sends none.
func mentionPaths(st settings.Settings, files []github.PRFile) []string {
	ignore := compileGlobs(st.Review.IgnorePatterns)
	paths := []string{} // non-nil: an empty list means "no languages", not "all"
	for _, f := range files {
		if f.Status != "removed" && !matchAny(ignore, f.Filename) {
			paths = append(paths, f.Filename)
		}
	}
	return paths
}

func (b *Bot) mentionReply(ctx context.Context, st settings.Settings, mc *jobClient, cl *github.Client, pr *store.PR, convo []github.IssueComment, login string) (string, error) {
	files, filesErr := cl.PullFiles(ctx, pr.Repo, pr.Number)
	var paths []string // nil (all references) if the file list is unavailable
	if filesErr == nil {
		paths = mentionPaths(st, files)
	}
	sk := b.loadSkill(st)
	totalChars := (st.LLM.ContextTokens - st.LLM.MaxOutputTokens - 256) * charsPerToken
	skillText, _, _ := sk.Prompt(paths, totalChars*25/100)

	var sb strings.Builder
	gp, gpErr := cl.Pull(ctx, pr.Repo, pr.Number)
	if gpErr == nil {
		sb.WriteString(prHeader(gp))
	} else {
		fmt.Fprintf(&sb, "Pull request %s#%d: %s\n", pr.Repo, pr.Number, pr.Title)
	}
	if filesErr == nil {
		sb.WriteString("\nChanged files:\n")
		for i, f := range files {
			if i == 100 {
				fmt.Fprintf(&sb, "- …and %d more\n", len(files)-100)
				break
			}
			fmt.Fprintf(&sb, "- %s (%s, +%d -%d)\n", f.Filename, f.Status, f.Additions, f.Deletions)
		}
	}
	if rv, err := b.store.LatestPostedReview(pr.AccountID, pr.Repo, pr.Number); err == nil && rv != nil {
		fmt.Fprintf(&sb, "\nYour latest review summary (commit %s):\n%s\n", short(rv.HeadSHA), rv.Summary)
	}
	sb.WriteString("\nConversation (oldest first):\n")
	start := max(0, len(convo)-10)
	for _, c := range convo[start:] {
		who := "@" + c.User.Login
		if c.User.Login == login {
			who = "You (the reviewer bot)"
		}
		fmt.Fprintf(&sb, "\n--- %s:\n%s\n", who, textutil.Truncate(c.Body, 3000))
	}
	fmt.Fprintf(&sb, "\nReply to @%s's latest message, which mentions you.", convo[len(convo)-1].User.Login)
	var changed []string
	for _, f := range files {
		changed = append(changed, f.Filename)
	}
	guide := ""
	if gpErr == nil {
		guide = b.replyGuidelines(ctx, st, cl, pr, gp, changed)
	}
	lc, err := mc.get()
	if err != nil {
		return "", err
	}
	return b.freeText(ctx, lc, st, mentionSystemPrompt(sk.Name, skillText, guide), sb.String())
}

func (b *Bot) freeText(ctx context.Context, lc llm.Client, st settings.Settings, system, user string) (string, error) {
	resp, err := lc.Chat(ctx, llm.Request{
		Messages:    []llm.Message{{Role: "system", Content: system}, {Role: "user", Content: user}},
		Temperature: st.LLM.Temperature,
		MaxTokens:   2048, // or less: the answering model's own cap (see tuned)
	})
	if err != nil {
		return "", err
	}
	text := llm.StripThinking(resp.Content)
	if text == "" {
		return "", errors.New("model returned an empty reply")
	}
	return text, nil
}
