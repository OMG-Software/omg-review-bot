package store

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// What the bot needs to know after it stopped in the middle of something:
// which reviews were under way, which of them have already ended a run of the
// bot, which were being posted, and how often a reply has been tried.

const recoverySchema = `
-- Pull requests whose review was under way when the bot last stopped without
-- putting it back (a crash, or the process killed). They're reviewed one at a
-- time until their review has ended, so if one of them stops the bot, it's
-- known which.
CREATE TABLE IF NOT EXISTS interrupted_reviews (
  repo   TEXT NOT NULL,
  number INTEGER NOT NULL,
  PRIMARY KEY (repo, number)
);
-- One row per comment the bot has tried to answer with a model call. A try is
-- recorded before the call, so one that ends the bot counts too.
CREATE TABLE IF NOT EXISTS reply_tries (
  gh_comment_id INTEGER NOT NULL,
  kind          TEXT NOT NULL,              -- thread | mention
  account_id    INTEGER NOT NULL,
  repo          TEXT NOT NULL,
  number        INTEGER NOT NULL,
  author        TEXT NOT NULL,              -- a GitHub login, in lower case
  writer        INTEGER NOT NULL DEFAULT 0, -- the author may write to the repository
  tries         INTEGER NOT NULL DEFAULT 0,
  tried_at      INTEGER NOT NULL DEFAULT 0, -- when the last one began
  PRIMARY KEY (gh_comment_id, kind)
);
CREATE INDEX IF NOT EXISTS idx_reply_tries_account ON reply_tries(account_id, kind, tried_at);
`

// A review is ReviewPosting while its request to GitHub is under way, and
// ReviewUnconfirmed when the bot didn't hear back, as it stopped or the request
// broke off: GitHub may have the review or not.
const (
	ReviewPosting     = "posting"
	ReviewUnconfirmed = "unconfirmed"
)

// ReviewingPRs returns the PRs recorded as being reviewed.
func (s *Store) ReviewingPRs() ([]PR, error) {
	return s.queryPRs(`SELECT * FROM pulls_v WHERE status='reviewing' ORDER BY repo, number`)
}

// EndInterruptedReviews closes the review records a run of the bot left open:
// one that was being posted may be on GitHub (ReviewUnconfirmed), and any other
// ended with nothing posted. It's called at start, before any review runs.
func (s *Store) EndInterruptedReviews() error {
	now := time.Now().Unix()
	if _, err := s.db.Exec(`UPDATE reviews SET status='unconfirmed', finished_at=? WHERE status='posting'`, now); err != nil {
		return err
	}
	_, err := s.db.Exec(`UPDATE reviews SET status='error', error='The bot stopped before this review ended.', finished_at=? WHERE status='running'`, now)
	return err
}

// UnconfirmedReview returns the PR's latest review that may or may not have
// reached GitHub, or nil. It's asked while no review of the PR is being posted,
// so one still recorded as that is one whose end couldn't be recorded.
func (s *Store) UnconfirmedReview(accountID int64, repo string, number int) (*Review, error) {
	r, err := scanReview(s.db.QueryRow(`SELECT * FROM reviews_v WHERE account_id=? AND repo=? AND number=? AND status IN ('unconfirmed','posting') ORDER BY id DESC LIMIT 1`,
		accountID, repo, number))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// LastReviewID returns the ID of the PR's latest review record, posted or not
// (0 if it has none).
func (s *Store) LastReviewID(accountID int64, repo string, number int) (id int64, err error) {
	err = s.db.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM reviews WHERE account_id=? AND repo=? AND number=?`, accountID, repo, number).Scan(&id)
	return id, err
}

// HasGitHubReview reports whether a review with GitHub's ID ghID is recorded.
func (s *Store) HasGitHubReview(accountID int64, repo string, number int, ghID int64) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM reviews WHERE account_id=? AND repo=? AND number=? AND gh_review_id=?`,
		accountID, repo, number, ghID).Scan(&n)
	return n > 0, err
}

// PRKey names a PR.
type PRKey struct {
	Repo   string
	Number int
}

// InterruptedReviews returns the PRs to be reviewed one at a time, since the
// bot stopped while they were being reviewed.
func (s *Store) InterruptedReviews() (map[PRKey]bool, error) {
	rows, err := s.db.Query(`SELECT repo, number FROM interrupted_reviews`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[PRKey]bool{}
	for rows.Next() {
		var k PRKey
		if err := rows.Scan(&k.Repo, &k.Number); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}

// SetInterrupted marks a PR as one to be reviewed apart from the other
// interrupted ones, or clears the mark.
func (s *Store) SetInterrupted(repo string, number int, on bool) error {
	q := `DELETE FROM interrupted_reviews WHERE repo=? AND number=?`
	if on {
		q = `INSERT OR IGNORE INTO interrupted_reviews(repo, number) VALUES(?,?)`
	}
	_, err := s.db.Exec(q, repo, number)
	return err
}

// ForgetSettledInterruptions clears the marks of PRs no review is due for.
func (s *Store) ForgetSettledInterruptions() error {
	_, err := s.db.Exec(`DELETE FROM interrupted_reviews WHERE NOT EXISTS(SELECT 1 FROM pulls p
  WHERE p.repo=interrupted_reviews.repo AND p.number=interrupted_reviews.number AND p.open=1 AND p.status IN ('reviewing', 'pending', 'daily'))`)
	return err
}

// CheckWritable reports whether the database takes writes now.
func (s *Store) CheckWritable() error {
	return s.Set("write-check", time.Now().UTC().Format(time.RFC3339Nano))
}

// ---------- replies tried ----------

// ReplyTry is an answer about to be asked of a model.
type ReplyTry struct {
	CommentID int64
	Kind      string // thread | mention
	AccountID int64
	Repo      string
	Number    int
	Author    string
	Writer    bool // the author may write to the repository
}

// ReplyTries returns how often an answer to a comment has been tried, and when
// the last try began.
func (s *Store) ReplyTries(commentID int64, kind string) (tries int, last int64, err error) {
	err = s.db.QueryRow(`SELECT tries, tried_at FROM reply_tries WHERE gh_comment_id=? AND kind=?`, commentID, kind).Scan(&tries, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	return tries, last, err
}

// replyTriesKept is how long the tries are kept: well past the time a comment
// left unanswered is looked at again.
const replyTriesKept = 60 * 24 * time.Hour

// CountReplyTry records that t is being tried once more. An error means it
// isn't recorded, so it mustn't be tried.
func (s *Store) CountReplyTry(t ReplyTry) error {
	now := time.Now()
	_, err := s.db.Exec(`INSERT INTO reply_tries(gh_comment_id, kind, account_id, repo, number, author, writer, tries, tried_at) VALUES(?,?,?,?,?,?,?,1,?)
ON CONFLICT(gh_comment_id, kind) DO UPDATE SET tries=tries+1, tried_at=excluded.tried_at`,
		t.CommentID, t.Kind, t.AccountID, t.Repo, t.Number, strings.ToLower(t.Author), b2i(t.Writer), now.Unix())
	if err == nil && s.replies.Add(1)%200 == 0 {
		_, _ = s.db.Exec(`DELETE FROM reply_tries WHERE tried_at<?`, now.Add(-replyTriesKept).Unix())
	}
	return err
}

// UncountReplyTry takes back a try that didn't get as far as an answer for a
// reason that isn't its own (the model's usage limit, or the bot stopping).
func (s *Store) UncountReplyTry(commentID int64, kind string) error {
	_, err := s.db.Exec(`UPDATE reply_tries SET tries=tries-1 WHERE gh_comment_id=? AND kind=? AND tries>0`, commentID, kind)
	return err
}

// MentionUse is how many answers to mentions were asked of a model in a
// period, counting every try.
type MentionUse struct {
	Author, PR, Org int
}

// MentionUseSince counts the answers to mentions since since (a Unix time) by
// people who may write to the repository (writer) or by those who may not: in
// t's organization, on its PR, and by its author.
func (s *Store) MentionUseSince(t ReplyTry, writer bool, since int64) (MentionUse, error) {
	var u MentionUse
	err := s.db.QueryRow(`SELECT COALESCE(SUM(CASE WHEN author=? THEN tries END), 0),
  COALESCE(SUM(CASE WHEN repo=? AND number=? THEN tries END), 0), COALESCE(SUM(tries), 0)
FROM reply_tries WHERE account_id=? AND kind='mention' AND tried_at>=? AND writer=?`,
		strings.ToLower(t.Author), t.Repo, t.Number, t.AccountID, since, b2i(writer)).Scan(&u.Author, &u.PR, &u.Org)
	return u, err
}
