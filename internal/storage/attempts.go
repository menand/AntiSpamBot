package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	BanAttemptsTTL   = 24 * time.Hour
	publicCaptchaTTL = 30 * 24 * time.Hour
)

// IncrementAttempt возвращает новое значение счётчика. Если последнее
// обновление старше ttl, счётчик сбрасывается в 1.
func (d *DB) IncrementAttempt(ctx context.Context, chatID, userID int64, ttl time.Duration) (int, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	count, err := incrementAttempt(ctx, tx, chatID, userID, ttl)
	if err != nil {
		return 0, err
	}
	return count, tx.Commit()
}

func incrementAttempt(ctx context.Context, tx *sql.Tx, chatID, userID int64, ttl time.Duration) (int, error) {
	now := time.Now().Unix()
	ttlSec := int64(ttl.Seconds())
	var existingCount int
	var existingUpdated int64
	row := tx.QueryRowContext(ctx,
		`SELECT count, updated_at FROM attempts WHERE chat_id = ? AND user_id = ?`,
		chatID, userID)
	err := row.Scan(&existingCount, &existingUpdated)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("query attempt: %w", err)
	}

	newCount := 1
	if err == nil && (now-existingUpdated) <= ttlSec {
		newCount = existingCount + 1
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO attempts (chat_id, user_id, count, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(chat_id, user_id) DO UPDATE SET
			count = excluded.count,
			updated_at = excluded.updated_at
	`, chatID, userID, newCount, now)
	if err != nil {
		return 0, fmt.Errorf("upsert attempt: %w", err)
	}
	return newCount, nil
}

func (d *DB) NeedsPublicCaptcha(ctx context.Context, chatID, userID int64) (bool, error) {
	var public bool
	err := d.sql.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM attempts WHERE chat_id = ? AND user_id = ? AND public_captcha_until > ?
	)`, chatID, userID, time.Now().Unix()).Scan(&public)
	return public, err
}

// AttemptCount возвращает 0, если записи нет или она старше ttl.
func (d *DB) AttemptCount(ctx context.Context, chatID, userID int64, ttl time.Duration) (int, error) {
	var count int
	var updated int64
	err := d.sql.QueryRowContext(ctx,
		`SELECT count, updated_at FROM attempts WHERE chat_id = ? AND user_id = ?`,
		chatID, userID).Scan(&count, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("attempt count: %w", err)
	}
	if time.Now().Unix()-updated > int64(ttl.Seconds()) {
		return 0, nil
	}
	return count, nil
}

func (d *DB) ResetAttempts(ctx context.Context, chatID, userID int64) error {
	_, err := d.sql.ExecContext(ctx,
		`DELETE FROM attempts WHERE chat_id = ? AND user_id = ?`,
		chatID, userID)
	if err != nil {
		return fmt.Errorf("reset attempts: %w", err)
	}
	return nil
}

// Строка нужна до истечения обоих сроков, даже если счётчик бана уже обнулился.
func (d *DB) SweepAttempts(ctx context.Context, ttl time.Duration) error {
	now := time.Now()
	_, err := d.sql.ExecContext(ctx,
		`DELETE FROM attempts WHERE updated_at < ? AND public_captcha_until <= ?`, now.Add(-ttl).Unix(), now.Unix())
	if err != nil {
		return fmt.Errorf("sweep attempts: %w", err)
	}
	return nil
}

// PruneEvents удаляет события старше cutoff порциями не больше batch — одна
// инструкция не должна подолгу держать единственное соединение. Возвращает
// число удалённых строк. Вызывается из полусуточного sweeper'а.
func (d *DB) PruneEvents(ctx context.Context, cutoff time.Time, batch int64) (int64, error) {
	var total int64
	for {
		res, err := d.sql.ExecContext(ctx,
			`DELETE FROM events WHERE id IN (SELECT id FROM events WHERE at < ? ORDER BY at LIMIT ?)`,
			cutoff.Unix(), batch)
		if err != nil {
			return total, fmt.Errorf("prune events: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("prune events: rows affected: %w", err)
		}
		total += n
		if n < batch {
			return total, nil
		}
	}
}
