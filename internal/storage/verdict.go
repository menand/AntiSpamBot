package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

type SpamVerdict struct {
	ID int64
	SpamVote
	IsSpam      bool
	Why         string
	Ballots     []Ballot
	Outcome     SpamOutcome
	FanoutReady bool
	BanReason   string
	// RetryNotBefore is a Unix millisecond timestamp. Zero means no delay.
	RetryNotBefore int64
}

type SpamOutcome string

const (
	SpamBanApplied  SpamOutcome = "banned"
	SpamBanDenied   SpamOutcome = "denied"
	SpamCleared     SpamOutcome = "clear"
	SpamUnavailable SpamOutcome = "unavailable"
)

const spamVerdictColumns = "id, " + spamVoteColumns + ", is_spam, why, ballots, outcome, fanout_ready, ban_reason, retry_not_before"

// AcceptSpamVerdict freezes the vote and its ballots before any Telegram
// request. The decision function uses the exact ballot set in the transaction.
func (d *DB) AcceptSpamVerdict(ctx context.Context, chatID int64, botMsgID int, ownerConfirmed bool,
	decide func(yes, no int) (spam bool, why string, decided bool)) (int64, error) {
	if botMsgID <= 0 {
		return 0, nil
	}
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("accept verdict: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	var authorID int64
	err = tx.QueryRowContext(ctx, `SELECT author_id FROM spam_votes WHERE chat_id = ? AND bot_msg_id = ?`, chatID, botMsgID).Scan(&authorID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read vote for verdict: %w", err)
	}

	ballots, err := readBallots(ctx, tx, chatID, botMsgID)
	if err != nil {
		return 0, err
	}
	yes := 0
	for _, ballot := range ballots {
		if ballot.IsSpam {
			yes++
		}
	}
	spam, why, decided := decide(yes, len(ballots)-yes)
	if !decided {
		return 0, nil
	}
	payload, err := json.Marshal(ballots)
	if err != nil {
		return 0, fmt.Errorf("encode verdict ballots: %w", err)
	}
	id, err := nextSpamDecision(ctx, tx)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO spam_verdicts (id, `+spamVoteColumns+`, is_spam, why, ballots, owner_confirmed)
		SELECT ?, `+spamVoteColumns+`, ?, ?, ?, ? AND NOT sample_unverified
		FROM spam_votes WHERE chat_id = ? AND bot_msg_id = ?`,
		id, spam, why, string(payload), ownerConfirmed && spam, chatID, botMsgID); err != nil {
		return 0, fmt.Errorf("save accepted verdict: %w", err)
	}
	if spam {
		if _, err := tx.ExecContext(ctx, rememberSpamDecisionSQL, chatID, authorID, id, 0); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM spam_votes WHERE chat_id = ? AND bot_msg_id = ?`, chatID, botMsgID); err != nil {
		return 0, fmt.Errorf("close accepted vote: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM spam_ballots WHERE chat_id = ? AND bot_msg_id = ?`, chatID, botMsgID); err != nil {
		return 0, fmt.Errorf("close accepted ballots: %w", err)
	}
	return id, tx.Commit()
}

func scanSpamVerdict(row interface{ Scan(...any) error }) (SpamVerdict, error) {
	var v SpamVerdict
	var payload string
	var created int64
	err := row.Scan(&v.ID, &v.ChatID, &v.BotMsgID, &v.TargetMsgID, &v.AuthorID,
		&v.InitiatorID, &v.Prob, &created, &v.Fingerprint, &v.extraIDs, &v.SamplePreview, &v.IsSpam, &v.Why, &payload, &v.Outcome, &v.FanoutReady, &v.BanReason, &v.RetryNotBefore)
	if err != nil {
		return v, err
	}
	v.CreatedAt = time.Unix(created, 0)
	return v, json.Unmarshal([]byte(payload), &v.Ballots)
}

func (d *DB) SpamVerdict(ctx context.Context, id int64) (SpamVerdict, bool, error) {
	v, err := scanSpamVerdict(d.sql.QueryRowContext(ctx,
		`SELECT `+spamVerdictColumns+` FROM spam_verdicts WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return v, false, nil
	}
	return v, err == nil, err
}

func (d *DB) ListSpamVerdicts(ctx context.Context) ([]SpamVerdict, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT `+spamVerdictColumns+` FROM spam_verdicts ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	var out []SpamVerdict
	for rows.Next() {
		v, err := scanSpamVerdict(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// RecordSpamOutcome persists local success together with the one ban event
// and global entry. Owner confirmation survives delayed bans and restarts.
func (d *DB) RecordSpamOutcome(ctx context.Context, v SpamVerdict, outcome SpamOutcome, at time.Time, reason string) (bool, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck
	var ownerConfirmed bool
	err = tx.QueryRowContext(ctx, `UPDATE spam_verdicts SET outcome = ? WHERE id = ? AND chat_id = ? AND outcome = ''
		RETURNING owner_confirmed`, outcome, v.ID, v.ChatID).Scan(&ownerConfirmed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if outcome == SpamBanApplied || outcome == SpamUnavailable {
		r, err := tx.ExecContext(ctx, `DELETE FROM pending_replies WHERE chat_id = ? AND user_id = ? AND spam_verdict_id = ?`, v.ChatID, v.AuthorID, v.ID)
		if err != nil {
			return false, err
		}
		if outcome == SpamUnavailable {
			n, err := r.RowsAffected()
			if err != nil {
				return false, err
			}
			if n > 0 {
				if _, err := tx.ExecContext(ctx, `INSERT INTO events (chat_id, user_id, kind, at) VALUES (?, ?, ?, ?)`, v.ChatID, v.AuthorID, EventAbort, at.Unix()); err != nil {
					return false, err
				}
			}
		}
	}
	if outcome == SpamBanApplied {
		if ownerConfirmed {
			if _, err := tx.ExecContext(ctx, `INSERT INTO confirmed_spam(fingerprint, message_json, approved_at)
				SELECT fingerprint, sample_preview, ? FROM spam_verdicts AS s
				WHERE id = ? AND is_spam AND fingerprint <> '' AND NOT `+samplePardoned+`
				ON CONFLICT(fingerprint) DO NOTHING`, at.Unix(), v.ID); err != nil {
				return false, err
			}
			// Такой же образец мог уже ждать решения после бана другого автора.
			if _, err := tx.ExecContext(ctx, `DELETE FROM pending_spam_samples
				WHERE fingerprint = (SELECT fingerprint FROM spam_verdicts WHERE id = ?)
				AND fingerprint IN (SELECT fingerprint FROM confirmed_spam)`, v.ID); err != nil {
				return false, err
			}
		} else if _, err := tx.ExecContext(ctx, `INSERT INTO pending_spam_samples
			(id, fingerprint, chat_id, author_id, preview, created_at)
			SELECT id, fingerprint, chat_id, author_id, sample_preview, ? FROM spam_verdicts AS v
			WHERE id = ? AND is_spam AND fingerprint <> ''
			  AND NOT EXISTS (SELECT 1 FROM confirmed_spam WHERE fingerprint = v.fingerprint)
			ON CONFLICT(fingerprint) DO NOTHING`, at.Unix(), v.ID); err != nil {
			return false, err
		}
		if err := recordLocalSpamBan(ctx, tx, v, at, reason); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

func recordLocalSpamBan(ctx context.Context, tx *sql.Tx, v SpamVerdict, at time.Time, reason string) error {
	if _, err := tx.ExecContext(ctx, rememberGlobalSpamBanSQL,
		v.AuthorID, v.ChatID, at.Unix(), v.ID, v.ChatID, v.AuthorID, v.ID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO events (chat_id, user_id, kind, at, reason) VALUES (?, ?, ?, ?, ?)`,
		v.ChatID, v.AuthorID, EventSpamBan, at.Unix(), nullableString(reason))
	return err
}

func (d *DB) CancelSpamVerdict(ctx context.Context, id int64) error {
	_, err := d.sql.ExecContext(ctx, `DELETE FROM spam_verdicts WHERE id = ?`, id)
	return err
}

func (d *DB) DeferSpamVerdict(ctx context.Context, id int64, until time.Time) error {
	_, err := d.sql.ExecContext(ctx, `UPDATE spam_verdicts SET retry_not_before = max(retry_not_before, ?)
		WHERE id = ? AND outcome = ''`, until.UnixMilli(), id)
	return err
}

func (d *DB) FinishSpamVerdict(ctx context.Context, id, chatID int64) (bool, error) {
	r, err := d.sql.ExecContext(ctx, `DELETE FROM spam_verdicts WHERE id = ? AND chat_id = ? AND outcome <> ''
		AND (outcome <> ? OR (fanout_ready = 1 AND NOT EXISTS (
			SELECT 1 FROM spam_verdict_targets WHERE verdict_id = ? AND status < ?
		)))`, id, chatID, SpamBanApplied, id, CrossBanSkipped)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == 1, err
}
