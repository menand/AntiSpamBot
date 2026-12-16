package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// GetMeta читает служебную метку бота (таблица bot_meta); отсутствие ключа —
// пустая строка без ошибки.
func (d *DB) GetMeta(ctx context.Context, key string) (string, error) {
	var v string
	err := d.sql.QueryRowContext(ctx,
		`SELECT value FROM bot_meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get meta %s: %w", key, err)
	}
	return v, nil
}

// SetMeta пишет служебную метку бота.
func (d *DB) SetMeta(ctx context.Context, key, value string) error {
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO bot_meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, value)
	if err != nil {
		return fmt.Errorf("set meta %s: %w", key, err)
	}
	return nil
}

// messageArchiveIDKey identifies archives made from this database and its backups.
const messageArchiveIDKey = "message_archive_id"

func (d *DB) MessageArchiveID(ctx context.Context) (string, error) {
	return d.GetMeta(ctx, messageArchiveIDKey)
}

// ClaimAIAlert резервирует отправку до вызова Telegram. Даже при перезапуске
// после отправки или неопределённом результате доставки не будет дубля.
func (d *DB) ClaimAIAlert(ctx context.Context, owner int64, now time.Time) (bool, error) {
	result, err := d.sql.ExecContext(ctx, `INSERT INTO bot_meta (key,value) VALUES (?,?)
 ON CONFLICT(key) DO UPDATE SET value=excluded.value
 WHERE CAST(bot_meta.value AS INTEGER)<=?`, fmt.Sprintf("ai_alert:%d", owner), now.UnixMilli(), now.Add(-24*time.Hour).UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
