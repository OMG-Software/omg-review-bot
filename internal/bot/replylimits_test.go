package bot

import (
	"fmt"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// newMentionEnv is a reviewed PR whose conversation alice (write access) and
// others (read) take part in, with small limits on mentions.
func newMentionEnv(t *testing.T) *reviewEnv {
	t.Helper()
	outsiders, writers := outsiderMentions, writerMentions
	outsiderMentions, writerMentions = mentionLimit{author: 2, pr: 3, org: 4}, mentionLimit{author: 3, pr: 5, org: 6}
	t.Cleanup(func() { outsiderMentions, writerMentions = outsiders, writers })
	e := newReviewEnv(t, cleanReview, noApproval)
	e.gh.perms = map[string]string{"alice": "write"}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	return e
}

// answers is how many mentions the model was asked to answer.
func (e *reviewEnv) answers() int {
	e.lm.mu.Lock()
	defer e.lm.mu.Unlock()
	return len(e.lm.prompts["text"])
}

// One person, or many of them, can have only so many mentions answered. The
// rest are left for good, without a model call, and someone who may write to
// the repository is still answered.
func TestMentionsAreLimited(t *testing.T) {
	e := newMentionEnv(t)
	for n := range 4 {
		e.say("mallory", fmt.Sprintf("@testbot question %d?", n))
	}
	e.checkReplies(t)
	if n := e.answers(); n != 2 {
		t.Fatalf("mallory had %d answers, want 2", n)
	}
	for n := range 5 {
		e.say(fmt.Sprintf("reader%d", n), "@testbot what about this?")
	}
	e.checkReplies(t)
	if n := e.answers(); n != 3 {
		t.Fatalf("%d answers to people without write access on one PR, want 3", n)
	}
	e.say("alice", "@testbot is this right?")
	e.checkReplies(t)
	if n := e.answers(); n != 4 {
		t.Fatalf("alice wasn't answered: %d answers in all", n)
	}
	for id := int64(8001); id <= 8010; id++ {
		if !e.st.IsHandled(id) {
			t.Errorf("comment %d is still waiting", id)
		}
	}
	if n := activity(t, e.st, "warn", "mention(s) unanswered"); n != 2 {
		t.Errorf("%d lines about it, want one for each check", n)
	}

	// The team's own mentions are limited too, on the instance's models.
	for range 4 {
		e.say("alice", "@testbot and this?")
	}
	e.checkReplies(t)
	if n := e.answers(); n != 6 {
		t.Errorf("%d answers in all, want alice's 3", n)
	}
	st := e.cfg
	alice := store.ReplyTry{CommentID: 1, Kind: "mention", AccountID: 500, Repo: "acme/web", Number: 7, Author: "Alice", Writer: true}
	if over, _, err := e.b.overMentionLimit(st, alice); !over || err != nil {
		t.Errorf("over the limit = %v, %v", over, err)
	}
	st.OwnModels = 500
	if over, _, err := e.b.overMentionLimit(st, alice); over || err != nil {
		t.Errorf("limited on the organization's own models (%v)", err)
	}
	// Asking for a review isn't answered by a model, so it isn't limited.
	e.say("alice", "@testbot review")
	e.checkReplies(t)
	if len(e.gh.reviews) != 2 {
		t.Errorf("%d reviews, want the one asked for", len(e.gh.reviews))
	}
}

// The organization's limit covers all its pull requests, and what is counted
// falls out after 24 hours.
func TestMentionLimitPerOrganization(t *testing.T) {
	e := newMentionEnv(t)
	try := store.ReplyTry{Kind: "mention", AccountID: 500, Repo: "acme/web", Author: "reader"}
	over := func(number int, account int64) bool {
		t.Helper()
		c := try
		c.Number, c.AccountID, c.Author = number, account, "someone"
		over, _, err := e.b.overMentionLimit(settings.Defaults(), c)
		if err != nil {
			t.Fatal(err)
		}
		return over
	}
	for n := range 4 {
		if over(100, 500) {
			t.Fatalf("over the limit after %d", n)
		}
		c := try
		c.CommentID, c.Number, c.Author = int64(n+1), n+1, fmt.Sprintf("reader%d", n)
		if err := e.st.CountReplyTry(c); err != nil {
			t.Fatal(err)
		}
	}
	if !over(100, 500) || over(100, 600) {
		t.Errorf("over = %v, and %v for another organization; want true and false", over(100, 500), over(100, 600))
	}
	if u, err := e.st.MentionUseSince(try, false, time.Now().Add(time.Minute).Unix()); err != nil || u.Org != 0 {
		t.Errorf("use after the window = %+v, %v", u, err)
	}
}

// shortReplyRetries makes every retry of a reply due at once.
func shortReplyRetries(t *testing.T) {
	old := replyRetryWaits
	replyRetryWaits = make([]time.Duration, len(old))
	t.Cleanup(func() { replyRetryWaits = old })
}

// A comment whose answer always fails is tried a few times, not at every check
// for ever. One that fails once is still answered.
func TestFailingReplyIsGivenUpOn(t *testing.T) {
	shortReplyRetries(t)
	e := newMentionEnv(t)
	writerMentions = mentionLimit{} // each try counts towards it
	e.lm.text = " "                 // an answer with nothing in it
	e.say("alice", "@testbot why?")
	for range len(replyRetryWaits) + 5 {
		e.checkReplies(t)
	}
	if n, want := e.answers(), len(replyRetryWaits)+1; n != want {
		t.Fatalf("asked the model %d times, want %d", n, want)
	}
	if !e.st.IsHandled(8001) || activity(t, e.st, "warn", "tries at it failed") != 1 {
		t.Error("the comment wasn't given up on, with a line saying so")
	}

	e = newMentionEnv(t)
	e.lm.text = " "
	e.say("alice", "@testbot why?")
	e.checkReplies(t)
	e.lm.text = "Because."
	e.checkReplies(t)
	if last := e.gh.posted[len(e.gh.posted)-1]; !e.st.IsHandled(8001) || last != "@alice Because." {
		t.Errorf("last comment = %q, want the answer", last)
	}
}

// A reply that ends the bot counts as tried, since the try is recorded before
// the model is asked. A usage limit doesn't count.
func TestReplyTryCountsBeforeTheCall(t *testing.T) {
	shortReplyRetries(t)
	e := newMentionEnv(t)
	try := store.ReplyTry{CommentID: 5, Kind: "thread", AccountID: 500, Repo: "acme/web", Number: 7, Author: "bob"}
	for n := range len(replyRetryWaits) + 1 {
		if ok, err := e.b.startTry(try); !ok || err != nil { // and the bot is gone
			t.Fatalf("try %d: %v, %v", n+1, ok, err)
		}
	}
	if ok, err := e.b.startTry(try); ok || err != nil || !e.st.IsHandled(5) {
		t.Errorf("after the last try: %v, %v, handled %v", ok, err, e.st.IsHandled(5))
	}
	try.CommentID = 6
	for range 10 {
		if ok, err := e.b.startTry(try); !ok || err != nil {
			t.Fatalf("a reply waiting for a usage limit was given up on (%v)", err)
		}
		e.b.failTry(e.ctx, try, &pauseError{until: time.Now()})
	}
	// Between tries it waits.
	replyRetryWaits[0] = time.Hour
	_ = e.st.CountReplyTry(try)
	if ok, err := e.b.startTry(try); ok || err != nil || e.st.IsHandled(6) {
		t.Errorf("tried again at once: %v, %v", ok, err)
	}
}

// No answer is asked for unless its try is recorded, and one that was posted
// but not recorded isn't given again.
func TestReplyNotRepeatedWhenUnrecorded(t *testing.T) {
	shortReplyRetries(t)
	e := newMentionEnv(t)
	work := e.failWrites(t, "INSERT ON reply_tries", "")
	e.say("alice", "@testbot why?")
	e.checkReplies(t)
	e.checkReplies(t)
	if n := e.answers(); n != 0 {
		t.Fatalf("the model was asked %d times with no try recorded", n)
	}
	work()
	work = e.failWrites(t, "INSERT ON handled_comments", "")
	for range 3 {
		e.checkReplies(t)
	}
	if n := e.answers(); n != 1 {
		t.Fatalf("answered %d times while the answer couldn't be recorded, want once", n)
	}
	work()
	e.checkReplies(t)
	if !e.st.IsHandled(8001) || e.answers() != 1 {
		t.Errorf("handled %v after %d answers", e.st.IsHandled(8001), e.answers())
	}
}
