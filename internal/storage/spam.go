package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// SpamVote — активное голосование «спам/не спам» под подозрительным
// сообщением ИЛИ «забанить по профилю?» для подозрительного профиля новичка.
type SpamVote struct {
	ChatID   int64
	BotMsgID int
	// TargetMsgID — подозрительное сообщение; 0 = ПРОФИЛЬНАЯ плашка
	// (голосование о бане по профилю, целевого сообщения не существует).
	TargetMsgID      int
	Fingerprint      string
	SamplePreview    string
	SampleUnverified bool // При создании карточки Telegram не подтвердил версию образца.
	extraIDs         string
	AuthorID         int64
	// InitiatorID — кто запустил голосование командой /spam; 0 = плашка ИИ.
	// Инициатор (как и автор) не голосует в своём репорте.
	InitiatorID int64
	Prob        int
	CreatedAt   time.Time
}

const spamVoteColumns = `chat_id, bot_msg_id, target_msg_id, author_id, initiator_id, prob, created_at, fingerprint, extra_ids, sample_preview`

const insertVote = `
		INSERT INTO spam_votes (` + spamVoteColumns + `, sample_unverified)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, coalesce(nullif(?, ''), '[]'), ?, ?
		WHERE NOT EXISTS (
			SELECT 1 FROM spam_votes WHERE chat_id = ? AND author_id = ?
		) AND NOT EXISTS (
			SELECT 1 FROM spam_verdicts WHERE chat_id = ? AND author_id = ?
		)
	`

func (v SpamVote) insertArgs() []any {
	return []any{v.ChatID, v.BotMsgID, v.TargetMsgID, v.AuthorID, v.InitiatorID,
		v.Prob, v.CreatedAt.Unix(), v.Fingerprint, v.extraIDs, v.SamplePreview, v.SampleUnverified, v.ChatID, v.AuthorID, v.ChatID, v.AuthorID}
}

// WatchSpamEdits закрывает окно между отправкой карточки и записью её Telegram ID.
func (d *DB) WatchSpamEdits(v *SpamVote) func() {
	d.voteMu.Lock()
	if d.sendingVotes == nil {
		d.sendingVotes = make(map[*SpamVote]bool)
	}
	d.sendingVotes[v] = false
	d.voteMu.Unlock()
	return func() {
		d.voteMu.Lock()
		delete(d.sendingVotes, v)
		d.voteMu.Unlock()
	}
}

// PutSpamVoteOnce создаёт голосование ТОЛЬКО если у автора ещё нет живой
// плашки — атомарно, одним INSERT…WHERE NOT EXISTS (check-then-act гонка
// двух создателей исключена: проигравший получает ok=false и сносит свою
// только что отправленную плашку). Синтетические lock-строки golden- и
// reply-spam-репортов ключуются bot_msg_id = -authorID (userspam.go,
// replycallback.go): ключ уникален НА АВТОРА, поэтому репорты на разных спамеров
// не конфликтуют между собой, а повторный репорт на того же автора ловится
// WHERE NOT EXISTS. ON CONFLICT сознательно нет: при живом WHERE NOT EXISTS
// конфликт PK возможен только багом — честная ошибка (вызывающий предложит
// повторить) лучше тихой лжи «дубль не нужен».
// Инвариант «одна активная плашка на автора» общий для всех трёх путей
// создания: ИИ-спам-чек, профиль-чек и ручной репорт /spam.
func (d *DB) PutSpamVoteOnce(ctx context.Context, v SpamVote) (bool, error) {
	d.voteMu.Lock()
	defer d.voteMu.Unlock()
	for pending, edited := range d.sendingVotes {
		if edited && pending.ChatID == v.ChatID && pending.TargetMsgID == v.TargetMsgID && pending.Fingerprint == v.Fingerprint {
			v.SampleUnverified = true
		}
	}
	res, err := d.sql.ExecContext(ctx, insertVote, v.insertArgs()...)
	if err != nil {
		return false, fmt.Errorf("put spam vote once: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("put spam vote once rows: %w", err)
	}
	return n == 1, nil
}

func (d *DB) PutSpamVote(ctx context.Context, v SpamVote) error {
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO spam_votes (`+spamVoteColumns+`, sample_unverified)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, '[]', ?, ?)
		ON CONFLICT(chat_id, bot_msg_id) DO NOTHING
	`, v.ChatID, v.BotMsgID, v.TargetMsgID, v.AuthorID, v.InitiatorID, v.Prob, v.CreatedAt.Unix(), v.Fingerprint, v.SamplePreview, v.SampleUnverified)
	if err != nil {
		return fmt.Errorf("put spam vote: %w", err)
	}
	return nil
}

func scanSpamVote(scanner interface{ Scan(dest ...any) error }) (SpamVote, error) {
	var v SpamVote
	var at int64
	if err := scanner.Scan(&v.ChatID, &v.BotMsgID, &v.TargetMsgID, &v.AuthorID,
		&v.InitiatorID, &v.Prob, &at, &v.Fingerprint, &v.extraIDs, &v.SamplePreview); err != nil {
		return v, err
	}
	v.CreatedAt = time.Unix(at, 0)
	return v, nil
}

func (d *DB) GetSpamVote(ctx context.Context, chatID int64, botMsgID int) (SpamVote, bool, error) {
	row := d.sql.QueryRowContext(ctx, `
		SELECT `+spamVoteColumns+` FROM spam_votes WHERE chat_id = ? AND bot_msg_id = ?
	`, chatID, botMsgID)
	v, err := scanSpamVote(row)
	if errors.Is(err, sql.ErrNoRows) {
		return SpamVote{}, false, nil
	}
	if err != nil {
		return SpamVote{}, false, fmt.Errorf("get spam vote: %w", err)
	}
	return v, true, nil
}

// TakeSpamVote атомарно забирает голосование: первый успешный вызов получает
// true и право исполнить вердикт, все последующие — false (гонки коллбэков и
// двойные клики отсекаются здесь). Бюллетени чистятся в той же транзакции —
// крэш между DELETE'ами не оставляет бюллетеней-сирот.
func (d *DB) TakeSpamVote(ctx context.Context, chatID int64, botMsgID int) (bool, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("take spam vote: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	res, err := tx.ExecContext(ctx,
		`DELETE FROM spam_votes WHERE chat_id = ? AND bot_msg_id = ?`, chatID, botMsgID)
	if err != nil {
		return false, fmt.Errorf("take spam vote: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("take spam vote rows: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM spam_ballots WHERE chat_id = ? AND bot_msg_id = ?`, chatID, botMsgID); err != nil {
		return false, fmt.Errorf("clear spam ballots: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("take spam vote: commit: %w", err)
	}
	return n > 0, nil
}

// HasPendingVoteForAuthor не даёт открыть второе голосование на того же автора.
func (d *DB) HasPendingVoteForAuthor(ctx context.Context, chatID, authorID int64) (bool, error) {
	var one int
	err := d.sql.QueryRowContext(ctx,
		`SELECT 1 FROM spam_votes WHERE chat_id = ? AND author_id = ? LIMIT 1`,
		chatID, authorID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("pending vote for author: %w", err)
	}
	return true, nil
}

// UpsertBallot записывает голос; повторное нажатие того же юзера меняет
// голос. Живость голосования перепроверяется В ТОЙ ЖЕ транзакции: клик,
// заехавший в окне между чтением плашки и записью бюллетеня, иначе навсегда
// осиротил бы строку (сирот никто не чистит) и получил бы ложное «Голос
// учтён». ok=false — голосование уже закрыто.
func (d *DB) UpsertBallot(ctx context.Context, chatID int64, botMsgID int, voterID int64, isSpam bool, ttl time.Duration) (bool, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("upsert ballot: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // откат после Commit — no-op
	var one int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM spam_votes WHERE chat_id = ? AND bot_msg_id = ? AND created_at > unixepoch() - ?`,
		chatID, botMsgID, int64(ttl/time.Second)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("upsert ballot: vote check: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO spam_ballots (chat_id, bot_msg_id, voter_id, is_spam)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(chat_id, bot_msg_id, voter_id) DO UPDATE SET is_spam = excluded.is_spam
	`, chatID, botMsgID, voterID, boolToInt(isSpam)); err != nil {
		return false, fmt.Errorf("upsert ballot: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("upsert ballot: commit: %w", err)
	}
	return true, nil
}

func (d *DB) CountBallots(ctx context.Context, chatID int64, botMsgID int) (yes, no int, err error) {
	err = d.sql.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(is_spam), 0), COALESCE(SUM(1 - is_spam), 0)
		FROM spam_ballots WHERE chat_id = ? AND bot_msg_id = ?
	`, chatID, botMsgID).Scan(&yes, &no)
	if err != nil {
		return 0, 0, fmt.Errorf("count ballots: %w", err)
	}
	return yes, no, nil
}

// YoungSpamVotes — живые голосования (не старше cutoff): для стартовой
// реконсиляции кворума, набранного прямо перед крахом процесса.
func (d *DB) YoungSpamVotes(ctx context.Context, cutoff time.Time) ([]SpamVote, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT `+spamVoteColumns+` FROM spam_votes WHERE created_at >= ?
	`, cutoff.Unix())
	if err != nil {
		return nil, fmt.Errorf("young spam votes: %w", err)
	}
	defer rows.Close() //nolint:errcheck // cleanup, error intentionally ignored
	var out []SpamVote
	for rows.Next() {
		v, err := scanSpamVote(rows)
		if err != nil {
			return nil, fmt.Errorf("scan young vote: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ExpiredSpamVotes — голосования старше olderThan (для часового свипера:
// после 48 ч Telegram не даст удалить плашку, тянуть нельзя).
func (d *DB) ExpiredSpamVotes(ctx context.Context, olderThan time.Time) ([]SpamVote, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT `+spamVoteColumns+` FROM spam_votes WHERE created_at < ?
	`, olderThan.Unix())
	if err != nil {
		return nil, fmt.Errorf("expired spam votes: %w", err)
	}
	defer rows.Close() //nolint:errcheck // cleanup, error intentionally ignored
	var out []SpamVote
	for rows.Next() {
		v, err := scanSpamVote(rows)
		if err != nil {
			return nil, fmt.Errorf("scan expired vote: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Ballot — один голос в голосовании «спам/не спам».
type Ballot struct {
	VoterID int64
	IsSpam  bool
}

// ListBallots — все голоса активного голосования. Вызывать ДО TakeSpamVote:
// он удаляет бюллетени в своей транзакции.
func (d *DB) ListBallots(ctx context.Context, chatID int64, botMsgID int) ([]Ballot, error) {
	return readBallots(ctx, d.sql, chatID, botMsgID)
}

func readBallots(ctx context.Context, query interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, chatID int64, botMsgID int) ([]Ballot, error) {
	rows, err := query.QueryContext(ctx,
		`SELECT voter_id, is_spam FROM spam_ballots WHERE chat_id = ? AND bot_msg_id = ?`,
		chatID, botMsgID)
	if err != nil {
		return nil, fmt.Errorf("list ballots: %w", err)
	}
	defer rows.Close() //nolint:errcheck // cleanup, error intentionally ignored
	var out []Ballot
	for rows.Next() {
		var bl Ballot
		var isSpam int
		if err := rows.Scan(&bl.VoterID, &isSpam); err != nil {
			return nil, fmt.Errorf("scan ballot: %w", err)
		}
		bl.IsSpam = isSpam != 0
		out = append(out, bl)
	}
	return out, rows.Err()
}

// AddSpamBanned заносит юзера в общую базу спамеров. Повторный вердикт в
// другом чате не перезаписывает первоисточник.
func (d *DB) AddSpamBanned(ctx context.Context, userID, chatID int64, at time.Time) error {
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO spam_banned (user_id, chat_id, at) VALUES (?, ?, ?)
		ON CONFLICT(user_id) DO NOTHING
	`, userID, chatID, at.Unix())
	if err != nil {
		return fmt.Errorf("add spam banned: %w", err)
	}
	return nil
}

func (d *DB) IsSpamBanned(ctx context.Context, userID int64) (bool, error) {
	var one int
	err := d.sql.QueryRowContext(ctx,
		`SELECT 1 FROM spam_banned WHERE user_id = ?`, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("is spam banned: %w", err)
	}
	return true, nil
}

// DeleteSpamBanned — прощение: ручной разбан админом в любом чате снимает
// глобальный флаг, иначе ошибочный вердикт был бы неисправим (join-хук банил
// бы заново при каждом входе). Возвращает, была ли запись.
func (d *DB) DeleteSpamBanned(ctx context.Context, userID int64) (bool, error) {
	res, err := d.sql.ExecContext(ctx,
		`DELETE FROM spam_banned WHERE user_id = ?`, userID)
	if err != nil {
		return false, fmt.Errorf("delete spam banned: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("delete spam banned rows: %w", err)
	}
	return n > 0, nil
}

// UserMessageTotal — сколько всего сообщений юзер написал в чате (для белого
// списка антиспама). Считается по дневным агрегатам, копится исторически.
func (d *DB) UserMessageTotal(ctx context.Context, chatID, userID int64) (int, error) {
	var n int
	err := d.sql.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(count), 0) FROM user_message_counts
		WHERE chat_id = ? AND user_id = ?
	`, chatID, userID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("user message total: %w", err)
	}
	return n, nil
}

// UserMessageTotalsByChat — сколько сообщений юзер написал в каждом чате
// бота. Кросс-чатовое доверие: наговорил на белый список в одном чате —
// доверяем и в остальных (максимум по чатам, не сумма: 3+3 — ещё не доверие);
// фильтр по ALLOWED_CHATS применяет вызывающий — это конфиг, не БД.
func (d *DB) UserMessageTotalsByChat(ctx context.Context, userID int64) (map[int64]int, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT chat_id, SUM(count) FROM user_message_counts
		WHERE user_id = ? GROUP BY chat_id
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("user message totals by chat: %w", err)
	}
	defer rows.Close() //nolint:errcheck // cleanup, error intentionally ignored
	out := make(map[int64]int)
	for rows.Next() {
		var chatID int64
		var n int
		if err := rows.Scan(&chatID, &n); err != nil {
			return nil, fmt.Errorf("scan user message totals: %w", err)
		}
		out[chatID] = n
	}
	return out, rows.Err()
}

// ownerFlagEnabled читает булев флаг owner_settings; нет строки — false.
// col валидируется через allowlist — защита от SQL-инъекции на уровне кода.
var ownerCols = map[string]struct{}{
	"spam_notify":       {},
	"mod_notify":        {},
	"captcha_notify":    {},
	"version_notify":    {},
	"daily_report":      {},
	"last_stats_period": {},
	"last_report_day":   {},
}

func (d *DB) validateOwnerCol(col string) {
	if _, ok := ownerCols[col]; !ok {
		panic("invalid owner_settings column: " + col)
	}
}

func (d *DB) ownerFlagEnabled(ctx context.Context, ownerID int64, col string) (bool, error) {
	d.validateOwnerCol(col)
	var on int
	err := d.sql.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT %s FROM owner_settings WHERE owner_id = ?`, col), ownerID).Scan(&on)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%s enabled: %w", col, err)
	}
	return on != 0, nil
}

// ownerFlagUsers — все юзеры со взведённым флагом одним запросом (вместо
// точечного SELECT на каждого при каждом событии).
func (d *DB) ownerFlagUsers(ctx context.Context, col string) ([]int64, error) {
	d.validateOwnerCol(col)
	rows, err := d.sql.QueryContext(ctx,
		fmt.Sprintf(`SELECT owner_id FROM owner_settings WHERE %s != 0`, col))
	if err != nil {
		return nil, fmt.Errorf("%s users: %w", col, err)
	}
	defer rows.Close() //nolint:errcheck // cleanup, error intentionally ignored
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan %s user: %w", col, err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// setOwnerCol апсертит одну колонку owner_settings — общее тело Set*-тогглов
// и маркера отправки сводки.
func (d *DB) setOwnerCol(ctx context.Context, ownerID int64, col string, v any) error {
	d.validateOwnerCol(col)
	_, err := d.sql.ExecContext(ctx, fmt.Sprintf(`
		INSERT INTO owner_settings (owner_id, %[1]s) VALUES (?, ?)
		ON CONFLICT(owner_id) DO UPDATE SET %[1]s = excluded.%[1]s
	`, col), ownerID, v)
	if err != nil {
		return fmt.Errorf("set %s: %w", col, err)
	}
	return nil
}

// LastStatsPeriod — последний выбранный юзером период статистики DM-меню;
// нет строки/NULL — "". Валидацию значения делает вызывающий (parsePeriod).
func (d *DB) LastStatsPeriod(ctx context.Context, userID int64) (string, error) {
	var p string
	err := d.sql.QueryRowContext(ctx,
		`SELECT COALESCE(last_stats_period, '') FROM owner_settings WHERE owner_id = ?`,
		userID).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("last stats period: %w", err)
	}
	return p, nil
}

// SetLastStatsPeriod запоминает период статистики, выбранный юзером в DM-меню.
func (d *DB) SetLastStatsPeriod(ctx context.Context, userID int64, p string) error {
	return d.setOwnerCol(ctx, userID, "last_stats_period", p)
}

// SpamNotifyEnabled — включены ли у владельца ЛС-уведомления о спаме.
func (d *DB) SpamNotifyEnabled(ctx context.Context, ownerID int64) (bool, error) {
	return d.ownerFlagEnabled(ctx, ownerID, "spam_notify")
}

// SpamNotifyOwners — все владельцы с включёнными уведомлениями о спаме.
func (d *DB) SpamNotifyOwners(ctx context.Context) ([]int64, error) {
	return d.ownerFlagUsers(ctx, "spam_notify")
}

func (d *DB) SetSpamNotify(ctx context.Context, ownerID int64, on bool) error {
	return d.setOwnerCol(ctx, ownerID, "spam_notify", boolToInt(on))
}

// ModNotifyEnabled — включены ли у владельца ЛС-уведомления о киках/банах.
func (d *DB) ModNotifyEnabled(ctx context.Context, ownerID int64) (bool, error) {
	return d.ownerFlagEnabled(ctx, ownerID, "mod_notify")
}

// ModNotifyOwners — все владельцы с включёнными уведомлениями о модерации.
func (d *DB) ModNotifyOwners(ctx context.Context) ([]int64, error) {
	return d.ownerFlagUsers(ctx, "mod_notify")
}

func (d *DB) SetModNotify(ctx context.Context, ownerID int64, on bool) error {
	return d.setOwnerCol(ctx, ownerID, "mod_notify", boolToInt(on))
}

// CaptchaNotifyEnabled — включены ли у владельца ЛС-уведомления о КАЖДОМ
// провале капчи (mod_notify шлёт провалы только со второй попытки).
func (d *DB) CaptchaNotifyEnabled(ctx context.Context, ownerID int64) (bool, error) {
	return d.ownerFlagEnabled(ctx, ownerID, "captcha_notify")
}

// CaptchaNotifyOwners — все владельцы с подпиской на все провалы капчи.
func (d *DB) CaptchaNotifyOwners(ctx context.Context) ([]int64, error) {
	return d.ownerFlagUsers(ctx, "captcha_notify")
}

func (d *DB) SetCaptchaNotify(ctx context.Context, ownerID int64, on bool) error {
	return d.setOwnerCol(ctx, ownerID, "captcha_notify", boolToInt(on))
}

// VersionNotifyEnabled — слать ли юзеру ЛС «бот обновлён». Единственный
// OPT-OUT тумблер owner_settings: НЕТ строки = ВКЛЮЧЕНО (колонка DEFAULT 1) —
// поэтому не ownerFlagEnabled, у которого дефолт false.
func (d *DB) VersionNotifyEnabled(ctx context.Context, userID int64) (bool, error) {
	var on int
	err := d.sql.QueryRowContext(ctx,
		`SELECT version_notify FROM owner_settings WHERE owner_id = ?`, userID).Scan(&on)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("version_notify enabled: %w", err)
	}
	return on != 0, nil
}

func (d *DB) SetVersionNotify(ctx context.Context, userID int64, on bool) error {
	return d.setOwnerCol(ctx, userID, "version_notify", boolToInt(on))
}

// VersionNotifyOptOuts — юзеры, ЯВНО выключившие оповещения о версиях:
// фильтр рассылки одним запросом (инверсия ownerFlagUsers — тумблер opt-out).
func (d *DB) VersionNotifyOptOuts(ctx context.Context) ([]int64, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT owner_id FROM owner_settings WHERE version_notify = 0`)
	if err != nil {
		return nil, fmt.Errorf("version_notify opt-outs: %w", err)
	}
	defer rows.Close() //nolint:errcheck // cleanup, error intentionally ignored
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan version_notify opt-out: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// DailyReportEnabled — включена ли у юзера утренняя ЛС-сводка по его чатам.
// В отличие от spam/mod_notify доступна не только владельцам, но и админам.
func (d *DB) DailyReportEnabled(ctx context.Context, userID int64) (bool, error) {
	return d.ownerFlagEnabled(ctx, userID, "daily_report")
}

func (d *DB) SetDailyReport(ctx context.Context, userID int64, on bool) error {
	return d.setOwnerCol(ctx, userID, "daily_report", boolToInt(on))
}

// ReportSub — подписчик ЛС-сводки и день последней отправки ("" = ещё не слали).
type ReportSub struct {
	UserID  int64
	LastDay string
}

// DailyReportSubscribers — все подписчики сводки одним запросом.
func (d *DB) DailyReportSubscribers(ctx context.Context) ([]ReportSub, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT owner_id, COALESCE(last_report_day, '') FROM owner_settings WHERE daily_report != 0`)
	if err != nil {
		return nil, fmt.Errorf("daily report subscribers: %w", err)
	}
	defer rows.Close() //nolint:errcheck // cleanup, error intentionally ignored
	var out []ReportSub
	for rows.Next() {
		var s ReportSub
		if err := rows.Scan(&s.UserID, &s.LastDay); err != nil {
			return nil, fmt.Errorf("scan daily report subscriber: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// MarkDailyReportSent помечает день отправленным (аналог MarkDailyStatsSent,
// но per-user): гейт в maybeSendDMReports не пошлёт сводку дважды.
func (d *DB) MarkDailyReportSent(ctx context.Context, userID int64, day string) error {
	return d.setOwnerCol(ctx, userID, "last_report_day", day)
}

func (d *DB) DailyReportProgress(ctx context.Context, userID int64, day string) (messageID int, bodyHash string, err error) {
	err = d.sql.QueryRowContext(ctx, `
		SELECT message_id, body_hash FROM daily_report_progress WHERE user_id = ? AND day = ?
	`, userID, day).Scan(&messageID, &bodyHash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	return messageID, bodyHash, err
}

func (d *DB) SaveDailyReportProgress(ctx context.Context, userID int64, day string, messageID int, bodyHash string) error {
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO daily_report_progress (user_id, day, message_id, body_hash) VALUES (?, ?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET day = excluded.day, message_id = excluded.message_id, body_hash = excluded.body_hash
	`, userID, day, messageID, bodyHash)
	return err
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

const putGreetingSQL = `
	INSERT INTO greetings (chat_id, user_id, message_id, sent_at)
	VALUES (?, ?, ?, ?)
	ON CONFLICT(chat_id, user_id) DO UPDATE SET
		message_id = excluded.message_id, sent_at = excluded.sent_at
`

// PutGreeting запоминает message_id приветствия для (chat, user), чтобы при
// спам-бане снести и его. Повторный вход перезаписывает.
func (d *DB) PutGreeting(ctx context.Context, chatID, userID int64, messageID int, at time.Time) error {
	_, err := d.sql.ExecContext(ctx, putGreetingSQL, chatID, userID, messageID, at.Unix())
	if err != nil {
		return fmt.Errorf("put greeting: %w", err)
	}
	return nil
}

// TakeGreetingMsg атомарно изымает запомненное приветствие юзера:
// DELETE ... RETURNING делает SELECT+DELETE одной инструкцией — двойной
// вызов (гонка /kick и спам-вердикта) больше не возвращает ok=true обоим.
func (d *DB) TakeGreetingMsg(ctx context.Context, chatID, userID int64) (int, bool, error) {
	var msgID int
	err := d.sql.QueryRowContext(ctx,
		`DELETE FROM greetings WHERE chat_id = ? AND user_id = ? RETURNING message_id`,
		chatID, userID).Scan(&msgID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("take greeting: %w", err)
	}
	return msgID, true, nil
}

// DeleteGreetingIfMsg убирает ссылку только на конкретное приветствие.
func (d *DB) DeleteGreetingIfMsg(ctx context.Context, chatID, userID int64, msgID int) error {
	_, err := d.sql.ExecContext(ctx, `DELETE FROM greetings WHERE chat_id = ? AND user_id = ? AND message_id = ?`,
		chatID, userID, msgID)
	if err != nil {
		return fmt.Errorf("delete greeting by message: %w", err)
	}
	return nil
}

// GetGreetingMsg возвращает message_id приветствия БЕЗ удаления строки.
// При восстановлении ожидания сверяется с привязкой текущей стадии.
func (d *DB) GetGreetingMsg(ctx context.Context, chatID, userID int64) (int, bool, error) {
	var msgID int
	err := d.sql.QueryRowContext(ctx,
		`SELECT message_id FROM greetings WHERE chat_id = ? AND user_id = ?`,
		chatID, userID).Scan(&msgID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("get greeting: %w", err)
	}
	return msgID, true, nil
}

// GreetingUserByMsg находит юзера по message_id его приветствия — резолв
// цели для /kick|/ban реплаем на «Добро пожаловать». (0, false, nil) — нет.
func (d *DB) GreetingUserByMsg(ctx context.Context, chatID int64, messageID int) (int64, bool, error) {
	var userID int64
	err := d.sql.QueryRowContext(ctx,
		`SELECT user_id FROM greetings WHERE chat_id = ? AND message_id = ?`,
		chatID, messageID).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("greeting user by msg: %w", err)
	}
	return userID, true, nil
}

// TakeSpamVoteByAuthor удаляет активную ПЛАШКУ голосования по автору и
// возвращает её bot_msg_id — чтобы снести само сообщение при /kick|/ban.
// Бюллетени чистятся в той же транзакции. (0, false, nil) — плашки нет.
// Синтетические lock-строки (bot_msg_id = -authorID, репорт в исполнении)
// не берутся: это не сообщение, а координация «один исполнитель» — украсть
// замок в окне исполнения значило бы открыть второму репорту второй бан.
func (d *DB) TakeSpamVoteByAuthor(ctx context.Context, chatID, authorID int64) (int, bool, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, fmt.Errorf("take vote by author: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	vote, err := takeAuthorVote(ctx, tx, chatID, authorID)
	if err != nil {
		return 0, false, err
	}
	return vote.BotMsgID, vote.BotMsgID > 0, tx.Commit()
}

func takeAuthorVote(ctx context.Context, tx *sql.Tx, chatID, authorID int64) (SpamVote, error) {
	vote, err := scanSpamVote(tx.QueryRowContext(ctx, `SELECT `+spamVoteColumns+` FROM spam_votes
        WHERE chat_id = ? AND author_id = ? AND bot_msg_id > 0 LIMIT 1`, chatID, authorID))
	botMsgID := vote.BotMsgID
	if errors.Is(err, sql.ErrNoRows) {
		return SpamVote{}, nil
	}
	if err != nil {
		return SpamVote{}, fmt.Errorf("take vote by author: select: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM spam_votes WHERE chat_id = ? AND bot_msg_id = ?`, chatID, botMsgID); err != nil {
		return SpamVote{}, fmt.Errorf("take vote by author: delete vote: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM spam_ballots WHERE chat_id = ? AND bot_msg_id = ?`, chatID, botMsgID); err != nil {
		return SpamVote{}, fmt.Errorf("take vote by author: delete ballots: %w", err)
	}
	return vote, nil
}

// ClaimSpamReport заменяет голосование прямым решением без окна для второго репорта.
func (d *DB) ClaimSpamReport(ctx context.Context, v *SpamVote) (int, bool, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback() //nolint:errcheck
	old, err := takeAuthorVote(ctx, tx, v.ChatID, v.AuthorID)
	if err != nil {
		return 0, false, err
	}
	if old.BotMsgID > 0 {
		ids, err := old.SpamMessageIDs()
		if err != nil {
			return 0, false, err
		}
		raw, err := json.Marshal(ids)
		if err != nil {
			return 0, false, err
		}
		v.extraIDs = string(raw)
	}
	r, err := tx.ExecContext(ctx, insertVote, v.insertArgs()...)
	if err != nil {
		return 0, false, err
	}
	n, err := r.RowsAffected()
	if err != nil || n == 0 {
		return 0, false, err
	}
	return old.BotMsgID, true, tx.Commit()
}

func (v SpamVote) SpamMessageIDs() ([]int, error) {
	ids := []int{}
	if v.extraIDs != "" {
		if err := json.Unmarshal([]byte(v.extraIDs), &ids); err != nil {
			return nil, err
		}
	}
	if v.TargetMsgID > 0 {
		ids = append(ids, v.TargetMsgID)
	}
	return ids, nil
}

// После правки голос на карточке уже не подтверждает исходный образец.
func (d *DB) MarkSpamEdit(ctx context.Context, chatID int64, msgID int, fingerprint string) error {
	d.voteMu.Lock()
	for v := range d.sendingVotes {
		if v.ChatID == chatID && v.TargetMsgID == msgID && v.Fingerprint != fingerprint {
			d.sendingVotes[v] = true
		}
	}
	d.voteMu.Unlock()
	_, err := d.sql.ExecContext(ctx, `UPDATE spam_votes SET sample_unverified = 1
		WHERE chat_id = ? AND target_msg_id = ? AND bot_msg_id > 0 AND fingerprint <> '' AND fingerprint <> ?`,
		chatID, msgID, fingerprint)
	return err
}

// TrackSpamMessage не зависит от захвата переписки и настроек ИИ.
func (d *DB) TrackSpamMessage(ctx context.Context, chatID, authorID int64, msgID int, fingerprint string) (bool, error) {
	var known, pending bool
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck
	err = tx.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM confirmed_spam WHERE fingerprint = ?),
			EXISTS(SELECT 1 FROM spam_votes WHERE chat_id = ? AND author_id = ? AND bot_msg_id > 0 AND target_msg_id <> ?)`,
		fingerprint, chatID, authorID, msgID).Scan(&known, &pending)
	if err != nil || !pending {
		return known, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE spam_votes SET extra_ids = json_insert(extra_ids, '$[#]', ?)
		WHERE chat_id = ? AND author_id = ? AND bot_msg_id > 0 AND target_msg_id <> ?
		AND NOT EXISTS(SELECT 1 FROM json_each(extra_ids) WHERE value = ?)`, msgID, chatID, authorID, msgID, msgID)
	if err != nil {
		return false, err
	}
	return known, tx.Commit()
}

// DeleteSpamLocks сносит синтетические lock-строки (bot_msg_id <= 0) — место
// вызова: Run, СИНХРОННО и строго до приёма апдейтов (th.Start и вечных
// горутин). Координация «один исполнитель» живёт только внутри процесса:
// крах между claim и release некому завершить, а пережившая крах строка
// блокировала бы новые репорты этого автора до суточного свипа и врала бы
// «дубль не нужен». Ноль — тоже синтетика: общий sentinel прежних версий,
// след краха до перехода на ключ -authorID. Из reconcile-горутины вызов
// запрещён: она идёт параллельно приёму, и DELETE снёс бы замок живого
// репорта — второму исполнителю открылся бы второй бан. Реальных
// bot_msg_id <= 0 не бывает (id сообщений положительны), поэтому строки
// плашек не задеты, а target_msg_id = 0 у профиль-плашки — другое поле.
// Исполнение крахнувшего репорта не продолжается — новая попытка начнётся
// с чистого замка.
func (d *DB) DeleteSpamLocks(ctx context.Context) (int64, error) {
	res, err := d.sql.ExecContext(ctx, `DELETE FROM spam_votes WHERE bot_msg_id <= 0`)
	if err != nil {
		return 0, fmt.Errorf("delete spam locks: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete spam locks rows: %w", err)
	}
	return n, nil
}

// PruneGreetings выкидывает записи старше olderThan — сообщения старше 48 ч
// Telegram боту удалять не даёт, хранить их id незачем.
func (d *DB) PruneGreetings(ctx context.Context, olderThan time.Time) error {
	_, err := d.sql.ExecContext(ctx,
		`DELETE FROM greetings WHERE sent_at < ?`, olderThan.Unix())
	if err != nil {
		return fmt.Errorf("prune greetings: %w", err)
	}
	return nil
}

// DeleteChatSpamVotes сносит все голосования и бюллетени чата. Вызывается,
// когда бот покидает чат (dropChat): оставшаяся плашка жила бы до суточного
// свипа, и золотой голос в мёртвом чате выдал бы глобальный бан. Транзакция —
// как в TakeSpamVote: краш посреди двух DELETE не должен оставлять сирот.
func (d *DB) DeleteChatSpamVotes(ctx context.Context, chatID int64) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete chat spam votes: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // откат после успешного Commit — no-op
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM spam_ballots WHERE chat_id = ?`, chatID); err != nil {
		return fmt.Errorf("delete chat spam ballots: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM spam_votes WHERE chat_id = ?`, chatID); err != nil {
		return fmt.Errorf("delete chat spam votes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pending_spam_samples WHERE chat_id = ?`, chatID); err != nil {
		return fmt.Errorf("delete pending spam samples: %w", err)
	}
	return tx.Commit()
}
