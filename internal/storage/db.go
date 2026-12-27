package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"fmt"
	"net/url"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

type DB struct {
	sql          *sql.DB
	voteMu       sync.Mutex
	sendingVotes map[*SpamVote]bool
}

func Open(ctx context.Context, path string) (*DB, error) {
	u := url.URL{Scheme: "file", Path: path, OmitHost: true}
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(on)")
	u.RawQuery = q.Encode()
	raw, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Сериализуем записи: у SQLite один писатель, и это убирает возню с
	// «database is locked» на малом трафике. WAL (задан в DSN выше) не даёт
	// чтениям блокироваться за ними. Если трафик когда-нибудь вырастет —
	// поднять пул.
	raw.SetMaxOpenConns(1)
	if err := raw.PingContext(ctx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	if _, err := raw.ExecContext(ctx, schemaSQL); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}

	// Аддитивные миграции для существующих БД. В свежих БД эти колонки уже
	// есть через schema.sql. Идемпотентность — по PRAGMA table_info, а не
	// по подстроке «duplicate column name» в тексте ошибки: переформулировка
	// драйвером не должна валить стартап, а чужая ошибка с той же подстрокой
	// не должна молча пропускать миграцию.
	migrations := []struct {
		table  string // только константы из этого списка (интерполяция в PRAGMA)
		column string
		stmt   string
	}{
		{"attempts", "public_captcha_until", `ALTER TABLE attempts ADD COLUMN public_captcha_until INTEGER NOT NULL DEFAULT 0`},
		{"chat_settings", "max_attempts", `ALTER TABLE chat_settings ADD COLUMN max_attempts INTEGER`},
		{"chat_settings", "captcha_timeout_seconds", `ALTER TABLE chat_settings ADD COLUMN captcha_timeout_seconds INTEGER`},
		{"chat_settings", "daily_stats_enabled", `ALTER TABLE chat_settings ADD COLUMN daily_stats_enabled INTEGER NOT NULL DEFAULT 0`},
		{"chat_settings", "last_daily_stats_day", `ALTER TABLE chat_settings ADD COLUMN last_daily_stats_day TEXT`},
		{"chat_settings", "daily_stats_utc_hour", `ALTER TABLE chat_settings ADD COLUMN daily_stats_utc_hour INTEGER`},
		{"chat_settings", "captcha_mode", `ALTER TABLE chat_settings ADD COLUMN captcha_mode TEXT`},
		{"chat_settings", "greeting_text", `ALTER TABLE chat_settings ADD COLUMN greeting_text TEXT`},
		{"chat_settings", "silent_announce_enabled", `ALTER TABLE chat_settings ADD COLUMN silent_announce_enabled INTEGER NOT NULL DEFAULT 1`},
		{"pending_captchas", "thread_id", `ALTER TABLE pending_captchas ADD COLUMN thread_id INTEGER NOT NULL DEFAULT 0`},
		{"chat_settings", "fuzzy_spam_enabled", `ALTER TABLE chat_settings ADD COLUMN fuzzy_spam_enabled INTEGER NOT NULL DEFAULT 1`},
		{"chat_settings", "spam_check_enabled", `ALTER TABLE chat_settings ADD COLUMN spam_check_enabled INTEGER NOT NULL DEFAULT 0`},
		{"chat_settings", "spam_threshold", `ALTER TABLE chat_settings ADD COLUMN spam_threshold INTEGER`},
		{"chat_settings", "spam_whitelist_msgs", `ALTER TABLE chat_settings ADD COLUMN spam_whitelist_msgs INTEGER`},
		{"chat_settings", "spam_vote_margin", `ALTER TABLE chat_settings ADD COLUMN spam_vote_margin INTEGER`},
		{"events", "reason", `ALTER TABLE events ADD COLUMN reason TEXT`},
		{"chat_settings", "greeting_entities", `ALTER TABLE chat_settings ADD COLUMN greeting_entities TEXT`},
		{"chat_settings", "reply_check_enabled", `ALTER TABLE chat_settings ADD COLUMN reply_check_enabled INTEGER NOT NULL DEFAULT 0`},
		{"chat_settings", "reply_check_seconds", `ALTER TABLE chat_settings ADD COLUMN reply_check_seconds INTEGER`},
		{"owner_settings", "mod_notify", `ALTER TABLE owner_settings ADD COLUMN mod_notify INTEGER NOT NULL DEFAULT 0`},
		{"owner_settings", "daily_report", `ALTER TABLE owner_settings ADD COLUMN daily_report INTEGER NOT NULL DEFAULT 0`},
		{"owner_settings", "last_report_day", `ALTER TABLE owner_settings ADD COLUMN last_report_day TEXT`},
		{"chat_settings", "ephemeral_enabled", `ALTER TABLE chat_settings ADD COLUMN ephemeral_enabled INTEGER NOT NULL DEFAULT 0`},
		{"pending_captchas", "ephemeral_msg_id", `ALTER TABLE pending_captchas ADD COLUMN ephemeral_msg_id INTEGER NOT NULL DEFAULT 0`},
		{"owner_settings", "captcha_notify", `ALTER TABLE owner_settings ADD COLUMN captcha_notify INTEGER NOT NULL DEFAULT 0`},
		{"owner_settings", "version_notify", `ALTER TABLE owner_settings ADD COLUMN version_notify INTEGER NOT NULL DEFAULT 1`},
		{"chats", "username", `ALTER TABLE chats ADD COLUMN username TEXT`},
		{"chats", "approval_status", `ALTER TABLE chats ADD COLUMN approval_status TEXT NOT NULL DEFAULT 'approved'`},
		{"owner_settings", "last_stats_period", `ALTER TABLE owner_settings ADD COLUMN last_stats_period TEXT`},
		{"chats", "bot_added_at", `ALTER TABLE chats ADD COLUMN bot_added_at INTEGER`},
		{"confirmed_spam", "message_json", `ALTER TABLE confirmed_spam ADD COLUMN message_json TEXT`},
		{"confirmed_spam", "approved_at", `ALTER TABLE confirmed_spam ADD COLUMN approved_at INTEGER`},
		// У старых открытых голосований версия сообщения не сверялась.
		{"spam_votes", "sample_unverified", `ALTER TABLE spam_votes ADD COLUMN sample_unverified INTEGER NOT NULL DEFAULT 1`},
		{"spam_votes", "sample_preview", `ALTER TABLE spam_votes ADD COLUMN sample_preview TEXT NOT NULL DEFAULT ''`},
		{"spam_verdicts", "owner_confirmed", `ALTER TABLE spam_verdicts ADD COLUMN owner_confirmed INTEGER NOT NULL DEFAULT 0`},
		{"spam_verdicts", "sample_preview", `ALTER TABLE spam_verdicts ADD COLUMN sample_preview TEXT NOT NULL DEFAULT ''`},
		{"spam_votes", "fingerprint", `ALTER TABLE spam_votes ADD COLUMN fingerprint TEXT NOT NULL DEFAULT ''`},
		{"spam_votes", "extra_ids", `ALTER TABLE spam_votes ADD COLUMN extra_ids TEXT NOT NULL DEFAULT '[]'`},
		{"spam_verdicts", "fingerprint", `ALTER TABLE spam_verdicts ADD COLUMN fingerprint TEXT NOT NULL DEFAULT ''`},
		{"spam_verdicts", "extra_ids", `ALTER TABLE spam_verdicts ADD COLUMN extra_ids TEXT NOT NULL DEFAULT '[]'`},
		{"spam_votes", "initiator_id", `ALTER TABLE spam_votes ADD COLUMN initiator_id INTEGER NOT NULL DEFAULT 0`},
		{"chat_settings", "captcha_interval_minutes", `ALTER TABLE chat_settings ADD COLUMN captcha_interval_minutes INTEGER`},
		{"chat_settings", "quarantine_enabled", `ALTER TABLE chat_settings ADD COLUMN quarantine_enabled INTEGER NOT NULL DEFAULT 0`},
		{"chat_settings", "quarantine_hours", `ALTER TABLE chat_settings ADD COLUMN quarantine_hours INTEGER`},
		{"pending_captchas", "stage", `ALTER TABLE pending_captchas ADD COLUMN stage INTEGER NOT NULL DEFAULT 1`},
		{"pending_replies", "spam_verdict_id", `ALTER TABLE pending_replies ADD COLUMN spam_verdict_id INTEGER REFERENCES spam_verdicts(id) ON DELETE SET NULL`},
		{"pending_replies", "stage", `ALTER TABLE pending_replies ADD COLUMN stage INTEGER NOT NULL DEFAULT 1`},
		{"pending_replies", "thread_id", `ALTER TABLE pending_replies ADD COLUMN thread_id INTEGER NOT NULL DEFAULT 0`},
		{"pending_captchas", "suspended", `ALTER TABLE pending_captchas ADD COLUMN suspended INTEGER NOT NULL DEFAULT 0`},
		{"pending_captchas", "generation", `ALTER TABLE pending_captchas ADD COLUMN generation TEXT NOT NULL DEFAULT ''`},
		{"pending_captchas", "restrict_until", `ALTER TABLE pending_captchas ADD COLUMN restrict_until INTEGER NOT NULL DEFAULT 0`},
		{"pending_replies", "suspended", `ALTER TABLE pending_replies ADD COLUMN suspended INTEGER NOT NULL DEFAULT 0`},
		{"pending_replies", "greeting_msg_id", `ALTER TABLE pending_replies ADD COLUMN greeting_msg_id INTEGER NOT NULL DEFAULT 0`},
		{"pending_replies", "welcome_claimed", `ALTER TABLE pending_replies ADD COLUMN welcome_claimed INTEGER NOT NULL DEFAULT 0`},
		{"pending_admissions", "ban_pending", `ALTER TABLE pending_admissions ADD COLUMN ban_pending INTEGER NOT NULL DEFAULT 0`},
		{"pending_admissions", "requester_id", `ALTER TABLE pending_admissions ADD COLUMN requester_id INTEGER NOT NULL DEFAULT 0`},
		{"pending_admissions", "retry_not_before", `ALTER TABLE pending_admissions ADD COLUMN retry_not_before INTEGER NOT NULL DEFAULT 0`},
		{"handled_telegram_updates", "departed_chat_id", `ALTER TABLE handled_telegram_updates ADD COLUMN departed_chat_id INTEGER NOT NULL DEFAULT 0`},
		{"handled_telegram_updates", "pending_rejoin", `ALTER TABLE handled_telegram_updates ADD COLUMN pending_rejoin BLOB`},
		{"chat_spam_decisions", "pardon_at", `ALTER TABLE chat_spam_decisions ADD COLUMN pardon_at INTEGER NOT NULL DEFAULT 0`},
		{"pending_punishments", "retry_not_before", `ALTER TABLE pending_punishments ADD COLUMN retry_not_before INTEGER NOT NULL DEFAULT 0`},
		{"pending_admissions", "pardon_id", `ALTER TABLE pending_admissions ADD COLUMN pardon_id INTEGER NOT NULL DEFAULT 0`},
		{"spam_banned", "decision_id", `ALTER TABLE spam_banned ADD COLUMN decision_id INTEGER NOT NULL DEFAULT 0`},
		{"spam_verdicts", "fanout_ready", `ALTER TABLE spam_verdicts ADD COLUMN fanout_ready INTEGER NOT NULL DEFAULT 0`},
		{"spam_verdicts", "ban_reason", `ALTER TABLE spam_verdicts ADD COLUMN ban_reason TEXT NOT NULL DEFAULT ''`},
		{"spam_verdicts", "retry_not_before", `ALTER TABLE spam_verdicts ADD COLUMN retry_not_before INTEGER NOT NULL DEFAULT 0`},
		{"spam_verdict_targets", "retry_not_before", `ALTER TABLE spam_verdict_targets ADD COLUMN retry_not_before INTEGER NOT NULL DEFAULT 0`},
		{"chat_settings", "welcome_mode", `ALTER TABLE chat_settings ADD COLUMN welcome_mode TEXT`},
		{"chat_settings", "reply_text", `ALTER TABLE chat_settings ADD COLUMN reply_text TEXT`},
		{"chat_settings", "reply_entities", `ALTER TABLE chat_settings ADD COLUMN reply_entities TEXT`},
		// reply_watches создана в v1.23.0; ALTER'ы страхуют dev-БД, где таблица
		// успела появиться до добавления колонок (schema.sql не трогает
		// существующую таблицу).
		{"reply_watches", "edit_reports", `ALTER TABLE reply_watches ADD COLUMN edit_reports INTEGER NOT NULL DEFAULT 0`},
		{"reply_watches", "edit_notified_at", `ALTER TABLE reply_watches ADD COLUMN edit_notified_at INTEGER NOT NULL DEFAULT 0`},
		{"reply_watches", "report_attempts", `ALTER TABLE reply_watches ADD COLUMN report_attempts INTEGER NOT NULL DEFAULT 0`},
		// Новые таблицы (spam_votes, spam_ballots) и индексы миграций не
		// требуют: schema.sql идемпотентен и выполняется при каждом открытии.
	}
	for _, m := range migrations {
		exists, err := columnExists(ctx, raw, m.table, m.column)
		if err != nil {
			_ = raw.Close()
			return nil, fmt.Errorf("check column %s.%s: %w", m.table, m.column, err)
		}
		if exists {
			continue
		}
		if _, err := raw.ExecContext(ctx, m.stmt); err != nil {
			_ = raw.Close()
			return nil, fmt.Errorf("apply migration %q: %w", m.stmt, err)
		}
	}

	if err := preserveCaptchaModes(ctx, raw); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("preserve existing captcha modes: %w", err)
	}

	if err := migrateOwnerDMLinkKey(ctx, raw); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("migrate owner dm links: %w", err)
	}

	// Разовая конвертация легаси-пер-чатовых таймаутов (секунды одиночной
	// капчи) в минуты интервала серии: ceil(сек/60), минимум 1. Идемпотентно —
	// заполняет только NULL; старая колонка остаётся как архив (не читается).
	if _, err := raw.ExecContext(ctx, `
		UPDATE chat_settings
		SET captcha_interval_minutes = max(1, CAST((captcha_timeout_seconds + 59) / 60 AS INTEGER))
		WHERE captcha_interval_minutes IS NULL AND captcha_timeout_seconds IS NOT NULL
	`); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("migrate captcha_timeout_seconds to interval minutes: %w", err)
	}

	// Разовая миграция текстов под режимы «после капчи»: у чатов с включённым
	// «требовать ответа» greeting_text фактически был текстом ПРОВЕРКИ (якорем
	// серии напоминаний) — в новой модели его читает reply_text, а greeting_text
	// обслуживает обычное приветствие. ПЕРЕНОСИМ (не копируем): при переключении
	// на «Приветствие» такой чат получит стандартный тёплый текст, а не старое
	// «иначе придётся тебя забанить». Идемпотентно: после переноса greeting_text
	// пуст, а reply_text заполнен — оба условия не срабатывают; welcome_mode
	// IS NULL не даёт задеть чаты, уже переключённые явным выбором режима.
	if _, err := raw.ExecContext(ctx, `
		UPDATE chat_settings
		SET reply_text = greeting_text,
		    reply_entities = greeting_entities,
		    greeting_text = NULL,
		    greeting_entities = NULL
		WHERE reply_check_enabled = 1 AND welcome_mode IS NULL
		  AND greeting_text IS NOT NULL AND reply_text IS NULL
	`); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("migrate greeting text to reply text: %w", err)
	}

	if _, err := raw.ExecContext(ctx, `INSERT OR IGNORE INTO bot_meta (key, value) VALUES (?, ?)`,
		messageArchiveIDKey, rand.Text()); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("initialize message archive identity: %w", err)
	}

	return &DB{sql: raw}, nil
}

// До смены дефолта на картинку NULL и отсутствие настроек означали кружки.
// Только при первом обновлении фиксируем их для уже подключённых чатов.
func preserveCaptchaModes(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO chat_settings (chat_id, captcha_mode)
		SELECT chat_id, 'circles' FROM chats
		WHERE NOT EXISTS (SELECT 1 FROM bot_meta WHERE key = 'image_captcha_default')
		ON CONFLICT(chat_id) DO UPDATE SET captcha_mode = 'circles'
		WHERE chat_settings.captcha_mode IS NULL;
		INSERT OR IGNORE INTO bot_meta (key, value) VALUES ('image_captcha_default', '1');
	`); err != nil {
		return err
	}
	return tx.Commit()
}

// columnExists читает PRAGMA table_info. table интерполируется в SQL —
// допустимо, потому что приходит только из констант списка миграций выше.
func columnExists(ctx context.Context, db *sql.DB, table, column string) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, fmt.Errorf("pragma table_info(%s): %w", table, err)
	}
	defer rows.Close() //nolint:errcheck // cleanup, error intentionally ignored
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return false, fmt.Errorf("scan pragma table_info(%s): %w", table, err)
		}
		if strings.EqualFold(name, column) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (d *DB) Close() error {
	return d.sql.Close()
}
