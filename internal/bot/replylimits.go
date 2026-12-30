package bot

import (
	"context"
	"fmt"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// Every answer the bot writes is a model call, and on a public repository
// anyone can ask for one by mentioning it. Two things bound how many are made:
// each comment is tried a few times at most, and only so many mentions are
// answered in 24 hours. People who may write to the repository are counted
// apart from everyone else, so others using up their share doesn't leave the
// team without answers. Past a limit a mention is left unanswered, for good:
// answering it a day late would help nobody.

// replyRetryWaits are the waits after each failed try at answering a comment:
// the next check tries again at once, as most failures pass, and the ones after
// that wait. After the last there's one more try, and then the comment is left.
// (A variable so a test can shorten it.)
var replyRetryWaits = []time.Duration{0, 15 * time.Minute, 2 * time.Hour}

// mentionLimit is how many mentions are answered in mentionWindow for one
// author, on one pull request and in one organization. 0 is no limit.
type mentionLimit struct{ author, pr, org int }

const mentionWindow = 24 * time.Hour

// (Variables so a test can lower them.)
var (
	// outsiderMentions binds people who may not write to the repository.
	outsiderMentions = mentionLimit{author: 10, pr: 20, org: 50}
	// writerMentions binds those who may, on the instance's models. An
	// organization on its own models pays for its team's questions itself, so
	// they aren't limited there.
	writerMentions = mentionLimit{author: 100, pr: 150, org: 300}
)

// startTry counts one more try at answering t's comment, just before it's
// asked of a model. It's false if the comment isn't to be tried now: the last
// try was too recent, or there have been enough, in which case the comment is
// marked as handled. An error means the try couldn't be recorded, so it
// mustn't be made: unrecorded, it would be made again at every check.
func (b *Bot) startTry(t store.ReplyTry) (ok bool, err error) {
	tries, last, err := b.store.ReplyTries(t.CommentID, t.Kind)
	if err != nil {
		return false, err
	}
	if tries > len(replyRetryWaits) {
		b.giveUpReply(t, tries)
		return false, nil
	}
	if tries > 0 && time.Since(time.Unix(last, 0)) < replyRetryWaits[tries-1] {
		return false, nil
	}
	if err := b.store.CountReplyTry(t); err != nil {
		b.storeFailed("reply start", err)
		return false, fmt.Errorf("record the reply before asking for it: %w", err)
	}
	return true, nil
}

// failTry settles a try at t that ended with err. One that a usage limit or
// the bot stopping ended isn't counted. The last one allowed marks the comment
// as handled.
func (b *Bot) failTry(ctx context.Context, t store.ReplyTry, err error) {
	if isPause(err) || stopping(ctx) {
		if err := b.store.UncountReplyTry(t.CommentID, t.Kind); err != nil {
			b.log.Warn("uncount reply try", "err", err)
		}
		return
	}
	if tries, _, err := b.store.ReplyTries(t.CommentID, t.Kind); err == nil && tries > len(replyRetryWaits) {
		b.giveUpReply(t, tries)
	}
}

func (b *Bot) giveUpReply(t store.ReplyTry, tries int) {
	if err := b.store.MarkHandled(t.CommentID, t.Kind+"-failed", t.Repo, t.Number, 0); err != nil {
		b.log.Warn("mark comment as handled", "err", err)
		return
	}
	b.logAs(t.AccountID, "warn", t.Repo, t.Number, "not answering @%s's comment: %d tries at it failed", t.Author, tries)
}

// writers looks up who may write to a job's repository, once each.
type writers struct {
	cl    *github.Client
	repo  string
	known map[string]bool
}

func (w *writers) has(ctx context.Context, login string) (bool, error) {
	if may, ok := w.known[login]; ok {
		return may, nil
	}
	perm, err := w.cl.Permission(ctx, w.repo, login)
	if err != nil && !github.IsStatus(err, 404) { // 404: no such collaborator
		return false, fmt.Errorf("reading @%s's access to %s: %w", login, w.repo, err)
	}
	if w.known == nil {
		w.known = map[string]bool{}
	}
	w.known[login] = err == nil && canAskForReview(perm)
	return w.known[login], nil
}

// overMentionLimit reports whether answering t would go past a limit on
// mentions, and which limit that is.
func (b *Bot) overMentionLimit(st settings.Settings, t store.ReplyTry) (over bool, which string, err error) {
	limit := outsiderMentions
	if t.Writer {
		if st.OwnModels != 0 {
			return false, "", nil
		}
		limit = writerMentions
	}
	use, err := b.store.MentionUseSince(t, t.Writer, time.Now().Add(-mentionWindow).Unix())
	if err != nil {
		return false, "", err
	}
	switch full := func(used, max int) bool { return max > 0 && used >= max }; {
	case full(use.Author, limit.author):
		return true, fmt.Sprintf("%d for this person", limit.author), nil
	case full(use.PR, limit.pr):
		return true, fmt.Sprintf("%d on this pull request", limit.pr), nil
	case full(use.Org, limit.org):
		return true, fmt.Sprintf("%d in this organization", limit.org), nil
	}
	return false, "", nil
}

// startMention decides whether mention c is asked of a model now, and counts
// it if so. limited is set when it was left unanswered for a limit.
func (b *Bot) startMention(ctx context.Context, st settings.Settings, w *writers, t *store.ReplyTry) (ok bool, limited string, err error) {
	if t.Writer, err = w.has(ctx, t.Author); err != nil {
		return false, "", err
	}
	// Checked and counted in one step: other pull requests' mentions, answered
	// at the same time, count against the same limits.
	b.mentionMu.Lock()
	defer b.mentionMu.Unlock()
	over, which, err := b.overMentionLimit(st, *t)
	if err != nil {
		return false, "", err
	}
	if over {
		// If it can't be marked, the next check finds it over the limit again.
		if err := b.store.MarkHandled(t.CommentID, "mention-limit", t.Repo, t.Number, 0); err != nil {
			return false, "", err
		}
		return false, which, nil
	}
	ok, err = b.startTry(*t)
	return ok, "", err
}

// markAnswered records mention id as answered by comment replyID. If the write
// fails, it's kept in memory, and mentionAnswered records it on a later check
// instead of the mention being answered again.
func (b *Bot) markAnswered(pr *store.PR, id, replyID int64) {
	err := b.store.MarkHandled(id, "mention", pr.Repo, pr.Number, replyID)
	b.mu.Lock()
	_, again := b.answered[id]
	if err == nil {
		delete(b.answered, id)
	} else {
		b.answered[id] = replyID
	}
	b.mu.Unlock()
	if err != nil && !again {
		b.logf("warn", pr.Repo, pr.Number, "could not record mention %d as answered; trying again on the next check: %v", id, err)
	}
}

// mentionAnswered reports whether mention id has its answer already, though
// that isn't recorded yet; if so, it tries recording it again.
func (b *Bot) mentionAnswered(pr *store.PR, id int64) bool {
	b.mu.Lock()
	replyID, ok := b.answered[id]
	b.mu.Unlock()
	if ok {
		b.markAnswered(pr, id, replyID)
	}
	return ok
}
