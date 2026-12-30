package store

import (
	"database/sql"
	"errors"
)

// PostedFinding is a finding the bot posted as an inline comment, as it was
// posted. The bot reads a finding's level and text from here rather than from
// the comment, and a comment that is gone doesn't take the finding with it.
type PostedFinding struct {
	ID        int64
	CommentID int64  // the thread's first comment on GitHub; 0 until it has been read back
	Path      string // the file and line it was posted on
	Line      int
	HeadSHA   string // the commit it was posted on
	Body      string // the comment as posted
	Resolved  bool   // its thread was resolved when last read
	Settled   bool   // the bot resolved it after a discussion, not because the code changed
}

// PostedFindings lists the findings posted on a pull request, oldest first.
func (s *Store) PostedFindings(accountID int64, repo string, number int) ([]PostedFinding, error) {
	rows, err := s.db.Query(`SELECT id, comment_id, path, line, head_sha, body, resolved, settled FROM posted_findings
WHERE account_id=? AND repo=? AND number=? ORDER BY id`, accountID, repo, number)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PostedFinding
	for rows.Next() {
		var f PostedFinding
		if err := rows.Scan(&f.ID, &f.CommentID, &f.Path, &f.Line, &f.HeadSHA, &f.Body, &f.Resolved, &f.Settled); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// AddPostedFindings records findings posted on a pull request, all or none.
func (s *Store) AddPostedFindings(accountID int64, repo string, number int, fs []PostedFinding) error {
	return s.inTx(func(tx *sql.Tx) error {
		for _, f := range fs {
			if _, err := tx.Exec(`INSERT INTO posted_findings(account_id, repo, number, comment_id, path, line, head_sha, body, resolved, settled)
VALUES(?,?,?,?,?,?,?,?,?,?)`, accountID, repo, number, f.CommentID, f.Path, f.Line, f.HeadSHA, f.Body, f.Resolved, f.Settled); err != nil {
				return err
			}
		}
		return nil
	})
}

// UpdatePostedFinding saves which comment a finding is and whether it's resolved.
func (s *Store) UpdatePostedFinding(f PostedFinding) error {
	_, err := s.db.Exec(`UPDATE posted_findings SET comment_id=?, resolved=?, settled=? WHERE id=?`, f.CommentID, f.Resolved, f.Settled, f.ID)
	return err
}

// ResolvePostedFinding records that the bot resolved the thread that starts at
// commentID; settled if after a discussion.
func (s *Store) ResolvePostedFinding(commentID int64, settled bool) error {
	_, err := s.db.Exec(`UPDATE posted_findings SET resolved=1, settled=? WHERE comment_id=? AND comment_id<>0`, settled, commentID)
	return err
}

// HoldPostedFindings replaces a pull request's held findings (see
// SetHeldFindings) and drops the posted findings that data now has, in one
// step, so none is lost or counted twice.
func (s *Store) HoldPostedFindings(accountID int64, repo string, number int, headSHA, data string, drop []int64) error {
	return s.inTx(func(tx *sql.Tx) error {
		if err := setHeld(tx, accountID, repo, number, headSHA, data); err != nil {
			return err
		}
		for _, id := range drop {
			if _, err := tx.Exec(`DELETE FROM posted_findings WHERE id=?`, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// AddVerdict records an approval or change request the bot posted. Recorded
// again, one the bot has withdrawn since stays so.
func (s *Store) AddVerdict(accountID int64, repo string, number int, reviewID int64, event string) error {
	_, err := s.db.Exec(`INSERT INTO bot_verdicts(review_id, account_id, repo, number, event) VALUES(?,?,?,?,?)
ON CONFLICT(review_id) DO UPDATE SET account_id=excluded.account_id, repo=excluded.repo, number=excluded.number, event=excluded.event`,
		reviewID, accountID, repo, number, event)
	return err
}

// SetVerdictWithdrawn records whether the bot itself dismissed a review of its own.
func (s *Store) SetVerdictWithdrawn(accountID int64, repo string, number int, reviewID int64, event string, withdrawn bool) error {
	_, err := s.db.Exec(`INSERT INTO bot_verdicts(review_id, account_id, repo, number, event, withdrawn) VALUES(?,?,?,?,?,?)
ON CONFLICT(review_id) DO UPDATE SET withdrawn=excluded.withdrawn`, reviewID, accountID, repo, number, event, withdrawn)
	return err
}

// Verdict is an approval or change request the bot posted.
type Verdict struct {
	Event     string // APPROVE or REQUEST_CHANGES
	Withdrawn bool   // the bot dismissed it itself
}

// Verdicts returns the bot's recorded approvals and change requests of a pull
// request, by GitHub's review ID.
func (s *Store) Verdicts(accountID int64, repo string, number int) (map[int64]Verdict, error) {
	rows, err := s.db.Query(`SELECT review_id, event, withdrawn FROM bot_verdicts WHERE account_id=? AND repo=? AND number=?`, accountID, repo, number)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]Verdict{}
	for rows.Next() {
		var id int64
		var v Verdict
		if err := rows.Scan(&id, &v.Event, &v.Withdrawn); err != nil {
			return nil, err
		}
		out[id] = v
	}
	return out, rows.Err()
}

// OwedDismissal is what is still to be done about the reviews the bot has
// standing on a pull request, as GitHub didn't do it when asked.
type OwedDismissal struct {
	Withdraw string // why its approvals are to be withdrawn; "" if they aren't
	Lift     bool   // its change request is to be lifted
}

// OwedDismissal returns what a pull request's reviews are owed: the zero value
// for nothing.
func (s *Store) OwedDismissal(accountID int64, repo string, number int) (OwedDismissal, error) {
	var o OwedDismissal
	err := s.db.QueryRow(`SELECT withdraw, lift FROM owed_dismissals WHERE account_id=? AND repo=? AND number=?`,
		accountID, repo, number).Scan(&o.Withdraw, &o.Lift)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return o, err
}

// SetOwedDismissal replaces what a pull request's reviews are owed.
func (s *Store) SetOwedDismissal(accountID int64, repo string, number int, o OwedDismissal) error {
	if o == (OwedDismissal{}) {
		_, err := s.db.Exec(`DELETE FROM owed_dismissals WHERE account_id=? AND repo=? AND number=?`, accountID, repo, number)
		return err
	}
	_, err := s.db.Exec(`INSERT OR REPLACE INTO owed_dismissals(account_id, repo, number, withdraw, lift) VALUES(?,?,?,?,?)`,
		accountID, repo, number, o.Withdraw, o.Lift)
	return err
}

// inTx runs f in a transaction, which is rolled back if f fails.
func (s *Store) inTx(f func(tx *sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // after a commit there is nothing to roll back
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}
