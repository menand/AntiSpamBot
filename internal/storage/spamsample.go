package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// SpamSample — предложение владельцу. Для автобана используется только confirmed_spam.
type SpamSample struct {
	ID, ChatID, AuthorID int64
	Preview              string
}

type SpamSampleCard struct {
	OwnerID   int64
	MessageID int
}

const spamSampleTTL = 30 * 24 * time.Hour

// После разбана старое предложение не должно включить автобан задним числом.
const samplePardoned = `EXISTS (
	SELECT 1 FROM chat_spam_decisions AS d
	WHERE d.user_id = s.author_id AND d.chat_id IN (0, s.chat_id) AND d.pardon_id >= s.id
)`

func (d *DB) PruneSpamSamples(ctx context.Context, now time.Time) error {
	_, err := d.sql.ExecContext(ctx, `DELETE FROM pending_spam_samples AS s
		WHERE created_at <= ? OR `+samplePardoned, now.Add(-spamSampleTTL).Unix())
	return err
}

func (d *DB) DueSpamSamples(ctx context.Context, botID, ownerID int64, now time.Time) ([]SpamSample, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT s.id, s.chat_id, s.author_id, s.preview
		FROM pending_spam_samples AS s LEFT JOIN spam_sample_cards AS c
		ON c.sample_id = s.id AND c.bot_id = ? AND c.owner_id = ?
		WHERE (c.sample_id IS NULL OR (c.message_id = 0 AND c.retry_at <= ?))
		AND s.created_at > ? AND NOT `+samplePardoned+` ORDER BY s.id`,
		botID, ownerID, now.Unix(), now.Add(-spamSampleTTL).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	var out []SpamSample
	for rows.Next() {
		var s SpamSample
		if err := rows.Scan(&s.ID, &s.ChatID, &s.AuthorID, &s.Preview); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Если другой владелец уже ответил во время отправки, новую карточку нужно закрыть.
func (d *DB) SaveSpamSampleCard(ctx context.Context, id, botID int64, card SpamSampleCard, retry time.Time) (bool, error) {
	res, err := d.sql.ExecContext(ctx, `INSERT INTO spam_sample_cards(sample_id, bot_id, owner_id, message_id, retry_at)
		SELECT id, ?, ?, ?, ? FROM pending_spam_samples WHERE id = ?
		ON CONFLICT(sample_id,bot_id,owner_id) DO UPDATE SET message_id=excluded.message_id, retry_at=excluded.retry_at
		WHERE spam_sample_cards.message_id=0`, botID, card.OwnerID, card.MessageID, retry.Unix(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (d *DB) SpamSampleChat(ctx context.Context, id int64) (int64, error) {
	var chatID int64
	err := d.sql.QueryRowContext(ctx, `SELECT chat_id FROM pending_spam_samples WHERE id = ?`, id).Scan(&chatID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return chatID, err
}

// DecideSpamSample фиксирует первый ответ с привязанной ЛС-карточки.
// Отказ удаляет только заявку. При ошибке записи кнопки остаются рабочими.
func (d *DB) DecideSpamSample(ctx context.Context, id, chatID, botID int64, source SpamSampleCard, approve bool) ([]SpamSampleCard, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	rows, err := tx.QueryContext(ctx, `SELECT owner_id, message_id FROM spam_sample_cards
		WHERE sample_id = ? AND bot_id = ? AND message_id > 0`, id, botID)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	var cards []SpamSampleCard
	valid := false
	for rows.Next() {
		var card SpamSampleCard
		if err := rows.Scan(&card.OwnerID, &card.MessageID); err != nil {
			return nil, err
		}
		valid = valid || card == source
		cards = append(cards, card)
	}
	if err := rows.Err(); err != nil || !valid {
		return nil, err
	}
	var fingerprint, preview string
	err = tx.QueryRowContext(ctx, `DELETE FROM pending_spam_samples AS s
		WHERE id = ? AND chat_id = ? AND created_at > ? AND NOT `+samplePardoned+`
		RETURNING fingerprint, preview`, id, chatID, time.Now().Add(-spamSampleTTL).Unix()).Scan(&fingerprint, &preview)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if approve {
		if _, err := tx.ExecContext(ctx, `INSERT INTO confirmed_spam(fingerprint, message_json, approved_at)
			VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, fingerprint, preview, time.Now().Unix()); err != nil {
			return nil, err
		}
	}
	return cards, tx.Commit()
}

func (d *DB) FuzzySpamState(ctx context.Context, chatID int64) (enabled bool, version int64, err error) {
	err = d.sql.QueryRowContext(ctx, `SELECT
    COALESCE((SELECT fuzzy_spam_enabled FROM chat_settings WHERE chat_id = ?), 1),
    COALESCE((SELECT value FROM bot_meta WHERE key='fuzzy_spam_version'),0)`, chatID).Scan(&enabled, &version)
	return
}

// FuzzySpamSamples возвращает только оригиналы. Старые превью могут быть обрезаны.
// Закрываем rows до сравнения, чтобы не держать единственное соединение БД.
func (d *DB) FuzzySpamSamples(ctx context.Context) (map[string]string, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT fingerprint, json_extract(message_json, '$.Original')
		FROM confirmed_spam
		WHERE json_valid(message_json)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	samples := make(map[string]string)
	for rows.Next() {
		var fingerprint string
		var text sql.NullString
		if err := rows.Scan(&fingerprint, &text); err != nil {
			return nil, err
		}
		if text.String != "" {
			samples[fingerprint] = text.String
		}
	}
	return samples, rows.Err()
}
