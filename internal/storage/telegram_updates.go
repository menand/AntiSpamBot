package storage

import "context"

func (d *DB) HandledTelegramUpdates(ctx context.Context, botID int64) (map[int]bool, map[int]int64, error) {
	rows, err := d.sql.QueryContext(ctx, "SELECT update_id, departed_chat_id FROM handled_telegram_updates WHERE bot_id = ?", botID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	handled := make(map[int]bool)
	departures := make(map[int]int64)
	for rows.Next() {
		var id int
		var chatID int64
		if err := rows.Scan(&id, &chatID); err != nil {
			return nil, nil, err
		}
		handled[id] = true
		if chatID != 0 {
			departures[id] = chatID
		}
	}
	return handled, departures, rows.Err()
}

const markTelegramHandled = `INSERT INTO handled_telegram_updates (bot_id, update_id, departed_chat_id)
    VALUES (?, ?, ?) ON CONFLICT(bot_id, update_id) DO UPDATE SET
    departed_chat_id = excluded.departed_chat_id, pending_rejoin = NULL
    WHERE departed_chat_id <> excluded.departed_chat_id OR pending_rejoin IS NOT NULL`

func (d *DB) MarkTelegramUpdateHandled(ctx context.Context, botID int64, updateID int, departedChatID int64) error {
	_, err := d.sql.ExecContext(ctx, markTelegramHandled, botID, updateID, departedChatID)
	return err
}

func (d *DB) DeferTelegramRejoin(ctx context.Context, botID int64, updateID int, member []byte) error {
	_, err := d.sql.ExecContext(ctx, `INSERT INTO handled_telegram_updates (bot_id, update_id, pending_rejoin)
		VALUES (?, ?, ?) ON CONFLICT(bot_id, update_id) DO NOTHING`, botID, updateID, member)
	return err
}

func (d *DB) TelegramRejoins(ctx context.Context, botID int64) (map[int][]byte, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT update_id, pending_rejoin FROM handled_telegram_updates
		WHERE bot_id = ? AND pending_rejoin IS NOT NULL`, botID)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	rejoins := make(map[int][]byte)
	for rows.Next() {
		var id int
		var data []byte
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		rejoins[id] = data
	}
	return rejoins, rows.Err()
}

// Подтверждение Telegram не завершает локальную очистку или отложенный вход.
func (d *DB) ForgetConfirmedTelegramUpdates(ctx context.Context, botID int64, offset int) error {
	_, err := d.sql.ExecContext(ctx, `DELETE FROM handled_telegram_updates WHERE bot_id = ?
		AND departed_chat_id = 0 AND pending_rejoin IS NULL AND (? = 0 OR update_id < ?)`, botID, offset, offset)
	return err
}
