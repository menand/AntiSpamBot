package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// События chat_member и new_chat_members могут прийти в любом порядке.
// Старый реплай не заменяет новое добавление. Для одного события
// сохраняем известного пригласившего, даже если в другом апдейте он скрыт.
const mergeBotAddition = `
	ON CONFLICT(chat_id, bot_id) DO UPDATE SET
		added_at = excluded.added_at, added_by = excluded.added_by
	WHERE excluded.added_at > bot_additions.added_at
	   OR (excluded.added_at = bot_additions.added_at AND bot_additions.added_by = 0)`

func (d *DB) RecordBotAddition(ctx context.Context, chatID, botID, addedAt, addedBy int64) error {
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO bot_additions (chat_id, bot_id, added_at, added_by)
		VALUES (?, ?, ?, ?)`+mergeBotAddition, chatID, botID, addedAt, addedBy)
	return err
}

func (d *DB) BotAddition(ctx context.Context, chatID, botID int64) (at time.Time, by int64, err error) {
	var unix int64
	err = d.sql.QueryRowContext(ctx, `
		SELECT added_at, added_by FROM bot_additions WHERE chat_id = ? AND bot_id = ?`,
		chatID, botID).Scan(&unix, &by)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, 0, nil
	}
	if err != nil {
		return time.Time{}, 0, err
	}
	return time.Unix(unix, 0), by, nil
}
