package storage

import (
	"context"
	"database/sql"
)

// Старые вердикты уже имеют AUTOINCREMENT ID. Новые решения и прощения
// используют тот же порядок, включая промежутки после удаления вердиктов.
func nextSpamDecision(ctx context.Context, tx *sql.Tx) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `
		INSERT INTO bot_meta (key, value) VALUES ('spam_decision_id',
			1 + COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'spam_verdicts'), 0))
		ON CONFLICT(key) DO UPDATE SET value = max(1 + CAST(bot_meta.value AS INTEGER), CAST(excluded.value AS INTEGER))
		RETURNING CAST(value AS INTEGER)`).Scan(&id)
	return id, err
}

const rememberSpamDecisionSQL = `INSERT INTO chat_spam_decisions (chat_id, user_id, verdict_id, pardon_id, pardon_at)
	VALUES (?, ?, ?, ?, unixepoch()) ON CONFLICT(chat_id, user_id) DO UPDATE SET
	pardon_at = CASE WHEN excluded.pardon_id > pardon_id THEN excluded.pardon_at ELSE pardon_at END,
	verdict_id = max(verdict_id, excluded.verdict_id), pardon_id = max(pardon_id, excluded.pardon_id)`

func (d *DB) BeginDirectSpamDecision(ctx context.Context, v SpamVote, why, reason string, ownerConfirmed bool) (int64, error) {
	return d.beginSpamDecision(ctx, v, why, reason, ownerConfirmed, 0)
}

// BeginReplySpamDecision закрепляет вердикт за конкретной карточкой.
// При отказе удаление вердикта освобождает исходное ожидание через FK.
func (d *DB) BeginReplySpamDecision(ctx context.Context, v SpamVote, why, reason string, greetingID int) (int64, error) {
	if greetingID <= 0 {
		return 0, nil
	}
	return d.beginSpamDecision(ctx, v, why, reason, false, greetingID)
}

func (d *DB) beginSpamDecision(ctx context.Context, v SpamVote, why, reason string, ownerConfirmed bool, greetingID int) (int64, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	id, err := nextSpamDecision(ctx, tx)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, rememberSpamDecisionSQL, v.ChatID, v.AuthorID, id, 0); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO spam_verdicts
		(id, chat_id, bot_msg_id, target_msg_id, author_id, initiator_id, prob, created_at, fingerprint, extra_ids, sample_preview, is_spam, why, ballots, ban_reason, owner_confirmed)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, coalesce(nullif(?, ''), '[]'), ?, 1, ?, '[]', ?, ?)`, id, v.ChatID, v.BotMsgID, v.TargetMsgID,
		v.AuthorID, v.InitiatorID, v.Prob, v.CreatedAt.Unix(), v.Fingerprint, v.extraIDs, v.SamplePreview, why, reason, ownerConfirmed); err != nil {
		return 0, err
	}
	if greetingID > 0 {
		res, err := tx.ExecContext(ctx, `UPDATE pending_replies SET spam_verdict_id = ?
			WHERE chat_id = ? AND user_id = ? AND greeting_msg_id = ? AND suspended = 0 AND spam_verdict_id IS NULL`,
			id, v.ChatID, v.AuthorID, greetingID)
		if err != nil {
			return 0, err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return 0, err
		}
	}
	return id, tx.Commit()
}

func (d *DB) PardonSpamInChat(ctx context.Context, chatID, userID int64) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	pardon, err := nextSpamDecision(ctx, tx)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, rememberSpamDecisionSQL, chatID, userID, 0, pardon); err != nil {
		return err
	}
	return tx.Commit()
}

// Chat ID zero is reserved for full pardons. Local pardons affect only their chat.
func (d *DB) SpamBanStillCurrent(ctx context.Context, chatID, userID, id int64) (bool, error) {
	var current bool
	err := d.sql.QueryRowContext(ctx, `SELECT NOT EXISTS(
		SELECT 1 FROM chat_spam_decisions WHERE chat_id IN (0, ?) AND user_id = ? AND pardon_id >= ?
	)`, chatID, userID, id).Scan(&current)
	return current, err
}

func (d *DB) IsSpamBannedInChat(ctx context.Context, chatID, userID int64) (bool, error) {
	var banned bool
	err := d.sql.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM spam_banned AS s WHERE s.user_id = ? AND NOT EXISTS (
			SELECT 1 FROM chat_spam_decisions AS c WHERE c.chat_id IN (0, ?)
			AND c.user_id = s.user_id AND c.pardon_id > 0 AND c.pardon_id >= s.decision_id
		)
	)`, userID, chatID).Scan(&banned)
	return banned, err
}

// После нового локального бана запоздалый /fullunban больше не применим.
// Общую базу спама это решение не меняет.
func rememberLocalBan(ctx context.Context, tx *sql.Tx, chatID, userID int64) error {
	id, err := nextSpamDecision(ctx, tx)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, rememberSpamDecisionSQL, chatID, userID, id, 0)
	return err
}

// RememberNativeBan защищает от отложенного разбана, но не создаёт спам-вердикт.
// Запоздалое событие до команды игнорируем, при равенстве секунд сохраняем бан.
func (d *DB) RememberNativeBan(ctx context.Context, chatID, userID, at int64) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	// У старых /whitelist нет номера решения. Время добавления в доверенные
	// позволяет отсеять баны, которые заведомо предшествуют команде.
	if _, err := tx.ExecContext(ctx, `DELETE FROM pending_admissions
		WHERE chat_id = ? AND user_id = ? AND action = ? AND pardon_id = 0
		AND NOT EXISTS (SELECT 1 FROM trusted_users WHERE chat_id = ? AND user_id = ? AND ? > 0 AND at > ?)`,
		chatID, userID, AdmissionWhitelist, chatID, userID, at, at); err != nil {
		return err
	}
	var pending bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chat_spam_decisions
		WHERE chat_id = ? AND user_id = ? AND pardon_id > verdict_id AND (? = 0 OR pardon_at <= ?))`, chatID, userID, at, at).Scan(&pending)
	if err != nil {
		return err
	}
	if pending {
		if err := rememberLocalBan(ctx, tx, chatID, userID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DB) NewerSpamDecision(ctx context.Context, chatID, userID, pardonID int64) (bool, error) {
	var newer bool
	err := d.sql.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM chat_spam_decisions WHERE chat_id = ? AND user_id = ? AND verdict_id > ?
	)`, chatID, userID, pardonID).Scan(&newer)
	return newer, err
}

const rememberGlobalSpamBanSQL = `INSERT INTO spam_banned (user_id, chat_id, at, decision_id)
	SELECT ?, ?, ?, ? WHERE NOT EXISTS (
		SELECT 1 FROM chat_spam_decisions WHERE chat_id IN (0, ?) AND user_id = ? AND pardon_id >= ?
	) ON CONFLICT(user_id) DO UPDATE SET decision_id = max(decision_id, excluded.decision_id)`
