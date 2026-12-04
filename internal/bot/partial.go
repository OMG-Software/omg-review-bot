package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// A large pull request is reviewed part by part, and a model that fails in a
// later part (the job's time runs out, the server refuses a request, the reply
// is not JSON) used to cost the review everything the earlier parts found. A
// review that has something from a finished part is posted as a partial one
// instead: the findings of the finished parts, never an approval, and a list
// of the files it did not reach. The next review covers those files.

// partialRetryWait is how long the follow-up review of a partial review's
// unreviewed files waits. It is not a failed attempt, so the PR's attempt count
// does not move; the daily limit and the round limit still bound how often it
// runs. (A variable so a test can shorten it.)
var partialRetryWait = 5 * time.Minute

// partialReview is returned by reviewPR, with the pull request fetched, once it
// has posted a partial review. It is a result, not a failure: handleReview
// schedules the follow-up and does not count an attempt.
type partialReview struct {
	reason     string   // why it stopped, in a short phrase
	cause      error    // what the model's request failed with
	unreviewed []string // the files that were not reviewed
	followUp   string   // what happens to them, for the review and its notice (see followUpLine)
}

// followUpLine says whether a follow-up review covers the files a partial
// review left out. One asked for by hand runs past the round limit; an
// automatic one doesn't, and waits, as any review does, for the daily limit.
// round is the partial review's number on the PR (0: not counted).
func followUpLine(force bool, round, maxRounds int) string {
	switch {
	case force:
		return "The bot reviews the rest in a follow-up review."
	case round > 0 && round >= maxRounds:
		return "This was the last review the bot posts automatically on this pull request, so the rest is reviewed only if someone asks for a review, or once *Most reviews per PR* is raised."
	}
	return "The bot reviews the rest in a follow-up review, within its round and daily limits."
}

// followUpText is p's follow-up line, or the general one.
func (p *partialReview) followUpText() string {
	if p.followUp != "" {
		return p.followUp
	}
	return "The bot reviews the rest in a follow-up review, within its round and daily limits."
}

func (e *partialReview) Error() string {
	return fmt.Sprintf("partial review: %s (%d file(s) not reviewed): %v", e.reason, len(e.unreviewed), e.cause)
}

func (e *partialReview) Unwrap() error { return e.cause }

// failureReason names what stopped a review, for the review's body.
func failureReason(err error) string {
	var bad badJSON
	switch s := strings.ToLower(err.Error()); {
	case isPause(err):
		return "the model's usage limit was reached"
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(s, "deadline exceeded") || strings.Contains(s, "timed out"):
		return "the time limit was reached"
	case strings.Contains(s, "http 429") || strings.Contains(s, "rate limit"):
		return "the model's rate limit was reached"
	case errors.As(err, &bad):
		return "the model did not return a valid reply"
	}
	return "the model returned an error"
}

// unreviewedFrom lists the files of part i and every later part that a review
// under scope would have looked at: what a review that failed in part i did not
// reach. A file split over several parts is listed whole.
func unreviewedFrom(p plan, i int, scope *reviewScope) []string {
	var out []string
	for _, bt := range p.batches[i:] {
		if !scope.touches(bt) {
			continue
		}
		for _, path := range bt.paths {
			if !slices.Contains(out, path) {
				out = append(out, path)
			}
		}
	}
	return out
}

// commonUnreviewed is what no model reviewed: the files every one of the failed
// passes left out. A file any of them reviewed is reviewed.
func commonUnreviewed(passes []reviewPass) []string {
	var out []string
	for _, path := range passes[0].unreviewed {
		if !slices.ContainsFunc(passes[1:], func(ps reviewPass) bool { return !slices.Contains(ps.unreviewed, path) }) {
			out = append(out, path)
		}
	}
	return out
}
