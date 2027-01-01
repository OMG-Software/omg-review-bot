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
// of the files it did not reach. The next review covers those files. So it does
// when every part had its first pass, but there was no time for a second one
// that was due: a pass that may find a serious problem is put off, not dropped.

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
	secondLook []string // the files looked at, but still due another look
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
	return fmt.Sprintf("partial review: %s (%s): %v", e.reason, e.leftText("not reviewed"), e.cause)
}

// leftText says how many files the review left, and how: not, in the caller's
// markup, for those it did not reach.
func (e *partialReview) leftText(not string) string {
	var parts []string
	if n := len(e.unreviewed); n > 0 {
		parts = append(parts, fmt.Sprintf("%d file(s) were %s", n, not))
	}
	if n := len(e.secondLook); n > 0 {
		parts = append(parts, fmt.Sprintf("%d file(s) were looked at but are still due a second look", n))
	}
	return strings.Join(parts, " and ")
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

// noTimeLeft reports whether a pass failed with err because the review can't go
// on now: its time is up, or the model's usage limit is reached. The pass is
// then left for the follow-up review. After any other failure, asking again
// may well fail the same way, so the part makes do with the passes it had.
func noTimeLeft(ctx context.Context, err error) bool { return ctx.Err() != nil || isPause(err) }

// leave records the files of parts as still to do: unreviewed, or if first is
// false or all the part needed was its second look, due that look. Of a
// re-review's parts, only the files it set out to review count: the others
// that share a part with them were reviewed before, and the follow-up would
// take them for new. A file split over several parts is listed whole, and once.
func (ps *reviewPass) leave(p plan, scope *reviewScope, first bool, parts ...int) {
	for _, i := range parts {
		bt := p.batches[i]
		list := &ps.secondLook
		if first && !scope.secondLook(bt) {
			list = &ps.unreviewed
		}
		for _, path := range bt.paths {
			if scope.has(path) && !slices.Contains(*list, path) {
				*list = append(*list, path)
			}
		}
	}
}

// commonUnreviewed is what no model reviewed: the files every one of the failed
// passes left out. A file any of them reviewed is reviewed.
func commonUnreviewed(passes []reviewPass) []string {
	return leftByAll(passes, func(ps reviewPass) []string { return ps.unreviewed })
}

// commonSecondLook is what no model is done with, though at least one looked at
// it: the files due a second look from every one of the passes that reached them.
func commonSecondLook(passes []reviewPass) []string {
	unreviewed := commonUnreviewed(passes)
	left := leftByAll(passes, func(ps reviewPass) []string { return slices.Concat(ps.secondLook, ps.unreviewed) })
	return slices.DeleteFunc(left, func(path string) bool { return slices.Contains(unreviewed, path) })
}

// leftByAll is the files that are in every pass's list, each once.
func leftByAll(passes []reviewPass, list func(reviewPass) []string) []string {
	if len(passes) == 0 {
		return nil
	}
	var out []string
	for _, path := range list(passes[0]) {
		if !slices.Contains(out, path) &&
			!slices.ContainsFunc(passes[1:], func(ps reviewPass) bool { return !slices.Contains(list(ps), path) }) {
			out = append(out, path)
		}
	}
	return out
}

// reviewedFiles counts the files a review under scope reviewed: those it set
// out to, in the parts it looked at, less the ones it did not reach.
func reviewedFiles(p plan, scope *reviewScope, unreviewed []string) int {
	seen := map[string]bool{}
	for _, bt := range p.batches {
		if scope.touches(bt) {
			for _, path := range bt.paths {
				if scope.has(path) {
					seen[path] = true
				}
			}
		}
	}
	for _, path := range unreviewed {
		delete(seen, path)
	}
	return len(seen)
}
