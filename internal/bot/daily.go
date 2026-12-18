package bot

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/storage"
)

// dailyDigestLoop — фоновая горутина на всё время жизни бота. Раз в 5 минут
// проверяет, есть ли чаты с включённой ежедневной сводкой, ещё не получившие
// сегодняшнюю, и постит её. Сводка охватывает последние сутки: топ писателей,
// топ провалов капчи и т.д.
//
// Время первой отправки задаёт DAILY_STATS_UTC_HOUR (дефолт 06:00 UTC ≈
// 09:00 МСК). Тикер крутится безусловно; гейтом служит проверка часа внутри.
func (b *Bot) dailyDigestLoop(ctx context.Context) {
	// Один быстрый прогон на старте, чтобы свежевключённые чаты не ждали
	// первого тика до 5 минут.
	b.maybeSendDigests(ctx)
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			b.maybeSendDigests(ctx)
		}
	}
}

func (b *Bot) maybeSendDigests(ctx context.Context) {
	// Час хранится в UTC, но гейт сравнивается в МСК-часах — почему это
	// обязательно, объяснено у SQL-сдвига в ChatsNeedingDailyStats.
	now := time.Now().In(storage.StatsLocation)
	today := storage.DayOf(now)
	// Окно дайджеста — ровно то же «вчера», что у кнопки «Вчера» в меню:
	// один источник, расхождение цифр структурно невозможно.
	from, until := statsRange(periodYesterday, now)
	chatIDs, err := b.db.ChatsNeedingDailyStats(ctx, now.Hour(), b.cfg.DailyStatsUTCHour, today)
	if err != nil {
		b.log.Warn("daily digest: query chats", "err", err)
		return
	}
	for _, chatID := range chatIDs {
		// Сводка — пер-чатовая активность: только для обслуживаемых чатов
		// (ALLOWED_CHATS + подтверждён владельцем). Защита от призрачных
		// рассылок, если chat_settings пережили уход бота или запись
		// отключения сводки при reject не прошла.
		if !b.chatServiceable(chatID) {
			continue
		}
		b.sendDailyDigest(ctx, chatID, from, until)
	}
	b.maybeSendDMReports(ctx, now, from, until, today)
}

// maybeSendDMReports — утренняя ЛС-сводка за вчера подписчикам (тумблер
// «📬 Итог дня в ЛС»): владельцу — по всем чатам, админу — по его чатам.
// Час общий с чат-дайджестом (DAILY_STATS_UTC_HOUR), окно то же «вчера».
func (b *Bot) maybeSendDMReports(ctx context.Context, now time.Time, from, until time.Time, today string) {
	if now.Hour() < (b.cfg.DailyStatsUTCHour+storage.MSKOffsetHours)%24 {
		return
	}
	subs, err := b.db.DailyReportSubscribers(ctx)
	if err != nil {
		b.log.Warn("dm report: query subscribers", "err", err)
		return
	}
	for _, sub := range subs {
		if sub.LastDay == today {
			continue
		}
		b.sendDMReport(ctx, sub.UserID, from, until, today)
	}
}

// reportRuneBudget — потолок длины ЛС-отчёта (лимит Telegram 4096; запас на
// заголовок, «и ещё N» и итог). Без него владелец с десятками чатов ловил бы
// MESSAGE_TOO_LONG, а неотмеченный день ретраил бы ту же ошибку весь день.
const reportRuneBudget = 3500

func (b *Bot) sendDMReport(ctx context.Context, userID int64, from, until time.Time, today string) {
	chats, incomplete, err := b.dailyReportChats(ctx, userID)
	if err != nil {
		b.log.Warn("dm report: user chats", "err", err, "user", userID)
		return
	}
	messageID, lastHash, err := b.db.DailyReportProgress(ctx, userID, today)
	if err != nil {
		b.log.Warn("dm report: progress", "err", err, "user", userID)
		return
	}

	var sb strings.Builder
	sb.WriteString("📬 <b>Итоги по чатам за вчерашний день</b>\n")
	budget := reportRuneBudget
	var total storage.Stats
	lines, hidden := 0, 0
	for _, c := range chats {
		s, err := b.db.QueryStats(ctx, c.ChatID, from, until)
		if err != nil {
			b.log.Warn("dm report: query stats", "err", err, "chat", c.ChatID)
			incomplete = true
			continue
		}
		// В итог входят и чаты, не поместившиеся в сообщение.
		total.Joined += s.Joined
		total.Passed += s.Passed
		total.Left += s.Left
		total.Kicked += s.Kicked
		total.Banned += s.Banned
		total.SpamBanned += s.SpamBanned
		total.ModKicked += s.ModKicked
		total.ModBanned += s.ModBanned
		total.Aborted += s.Aborted
		total.Pending += s.Pending
		total.LegacyPendingEstimate = total.LegacyPendingEstimate || s.LegacyPendingEstimate
		total.MsgNewcomer += s.MsgNewcomer
		total.MsgOldtimer += s.MsgOldtimer
		total.MsgAI += s.MsgAI

		line := "\n" + reportLine(c, s)
		if n := len([]rune(line)); hidden > 0 || n > budget {
			hidden++
			continue
		} else {
			budget -= n
		}
		lines++
		sb.WriteString(line)
	}
	if lines > 0 {
		if hidden > 0 {
			fmt.Fprintf(&sb, "\n… и ещё %d %s", hidden, pluralRU(hidden, "чат", "чата", "чатов"))
		}
		label := "Итого"
		if incomplete {
			label = "Итого по доступным данным"
		}
		fmt.Fprintf(&sb, "\n\n<b>%s</b> — %s", label, reportSummary(total, true))
		text := sb.String()
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
		if lastHash != hash {
			if !b.deliverDMReport(ctx, userID, today, messageID, text, hash) {
				return
			}
		}
	}
	if !incomplete {
		if err := b.db.MarkDailyReportSent(ctx, userID, today); err != nil {
			b.log.Warn("dm report: mark complete", "err", err, "user", userID)
		}
	}
}

func (b *Bot) deliverDMReport(ctx context.Context, userID int64, day string, messageID int, text, hash string) bool {
	preview := &telego.LinkPreviewOptions{IsDisabled: true}
	var err error
	var apiErr *telegoapi.Error
	if messageID > 0 {
		_, err = b.api.EditMessageText(ctx, &telego.EditMessageTextParams{
			ChatID: tu.ID(userID), MessageID: messageID, Text: text,
			ParseMode: telego.ModeHTML, LinkPreviewOptions: preview,
		})
		if isNotModified(err) {
			err = nil
		} else if errors.As(err, &apiErr) && apiErr.ErrorCode == 400 &&
			strings.TrimPrefix(apiErr.Description, "Bad Request: ") == "message to edit not found" {
			messageID, err = 0, nil
		}
	}
	if messageID <= 0 && err == nil {
		var sent *telego.Message
		sent, err = b.api.SendMessage(ctx, tu.Message(tu.ID(userID), text).
			WithParseMode(telego.ModeHTML).WithLinkPreviewOptions(preview))
		if err == nil {
			if sent == nil || sent.MessageID <= 0 {
				err = errors.New("telegram did not return a report message ID")
			} else {
				messageID = sent.MessageID
			}
		}
	}
	if err != nil {
		if errors.As(err, &apiErr) && apiErr.ErrorCode == 403 {
			b.log.Info("dm report: user blocked bot, unsubscribing", "user", userID)
			if err := b.db.SetDailyReport(ctx, userID, false); err != nil {
				b.log.Warn("dm report: unsubscribe", "err", err, "user", userID)
			}
		} else {
			b.log.Warn("dm report: deliver", "err", err, "user", userID)
		}
		return false
	}
	saveCtx, cancel := b.liveCtx()
	defer cancel()
	if err := b.db.SaveDailyReportProgress(saveCtx, userID, day, messageID, hash); err != nil {
		b.log.Warn("dm report: save progress", "err", err, "user", userID)
		return false
	}
	return true
}

// reportLine — однострочная сводка чата для ЛС-отчёта: только счётчики, без
// имён и топов («без излишних деталей»). Бан = обычные + спам-вердикты.
// Хвост — «ещё на проверке: N» (тот же показатель, что на экране статистики)
// и «сообщений: M» всегда. Пустота — как в digestHasContent: день с
// сообщениями, но без событий воронки не называется «без событий».
func reportLine(c storage.ChatInfo, s storage.Stats) string {
	c.Title = truncateLabel(titleOrID(c), 60) // рун-безопасно; простыня в названии чата не съест бюджет отчёта
	return chatLinkHTML(c) + " — " + reportSummary(s, false)
}

func reportSummary(s storage.Stats, total bool) string {
	banned := s.Banned + s.SpamBanned
	modActs := s.ModKicked + s.ModBanned
	msgs := fmt.Sprintf("сообщений: %d (%d в AI)", s.MsgNewcomer+s.MsgOldtimer, s.MsgAI)
	funnel := s.Joined + s.Passed + s.Kicked + s.Left + banned + modActs + s.Aborted
	if !total && funnel == 0 {
		if s.MsgNewcomer+s.MsgOldtimer+s.MsgAI == 0 {
			return "без событий"
		}
		return msgs + ", других событий нет"
	}
	line := fmt.Sprintf("вступили: %d, прошли проверку: %d, вышли сами: %d, киков: %d, банов: %d",
		s.Joined, s.Passed, s.Left, s.Kicked, banned)
	// Скобка «за спам» — сразу за «банов: N» (к нему и относится), дальше
	// хвосты воронки и счётчик сообщений.
	if s.SpamBanned > 0 {
		line += fmt.Sprintf(" (за спам: %d)", s.SpamBanned)
	}
	if modActs > 0 {
		line += fmt.Sprintf(", киков и банов по команде админа: %d", modActs)
	}
	if s.Aborted > 0 {
		line += fmt.Sprintf(", не удалось проверить: %d", s.Aborted)
	}
	if s.Pending > 0 || s.LegacyPendingEstimate {
		line += fmt.Sprintf(", ещё на проверке: %d", s.Pending)
		if s.LegacyPendingEstimate {
			line += " (оценка по истории)"
		}
	}
	return line + ", " + msgs
}

// sendDailyDigest постит сводку за московские сутки [from, until) —
// окно вычислено ОДИН раз в maybeSendDigests из того же показания часов,
// что и гейт-маркер (повторный time.Now() здесь когда-то отправлял один
// день дважды, если 5-минутный тик пересекал полночь). Маркер отправки —
// день `until`: полночь МСК принадлежит наступившим суткам.
func (b *Bot) sendDailyDigest(ctx context.Context, chatID int64, from, until time.Time) {
	// In-process дедуп: сводка за этот день уже уходила в текущем процессе.
	b.digestMu.Lock()
	sent := b.digestSent[chatID]
	b.digestMu.Unlock()
	today := storage.DayOf(until)
	if sent == today {
		return
	}

	v, err := b.loadStatsView(ctx, chatID, from, until)
	if err != nil {
		b.log.Warn("daily digest: query stats", "err", err, "chat", chatID)
		return
	}

	// Нечего рассказывать — чат затих, не спамим пустой сводкой.
	if !digestHasContent(v.s, v.topWriters, v.topFailers, v.newMembers, v.banned) {
		// Но помечаем отправленной, чтобы не перепроверять десятки раз за день.
		if err := b.db.MarkDailyStatsSent(ctx, chatID, today); err != nil {
			b.log.Warn("daily digest: mark sent (empty)", "err", err, "chat", chatID)
		}
		b.digestMu.Lock()
		b.digestSent[chatID] = today
		b.digestMu.Unlock()
		return
	}

	header := "🌅 <b>Сводка за сутки</b>\n\n"
	body := renderStats(periodYesterday, "вчерашний день", v.s, b.cfg.NewcomerDays,
		0, v.newMembers, v.topWriters, v.topFailers, v.banned, v.infos)

	_, err = b.api.SendMessage(ctx,
		tu.Message(tu.ID(chatID), header+body).
			WithParseMode(telego.ModeHTML))
	if err != nil {
		b.log.Warn("daily digest: send", "err", err, "chat", chatID)
		// Не помечаем отправленной — ретрай на следующем тике. Если чат
		// навсегда заблокировал бота, сработает чистка по my_chat_member.
		return
	}
	if err := b.db.MarkDailyStatsSent(ctx, chatID, today); err != nil {
		b.log.Warn("daily digest: mark sent", "err", err, "chat", chatID)
	}
	// In-process маркер поверх БД: если запись маркера упала после успешной
	// отправки, следующий тик (5 мин) без него разослал бы тот же дайджест
	// заново — до полуночи. БД остаётся авторитетом между рестартами.
	b.digestMu.Lock()
	b.digestSent[chatID] = today
	b.digestMu.Unlock()
	b.log.Info("daily digest sent",
		"chat", chatID,
		"messages", v.s.MsgNewcomer+v.s.MsgOldtimer,
		"joined", v.s.Joined)
}

// digestHasContent отвечает, покажет ли сводка хоть что-нибудь. Обязан
// покрывать каждый счётчик и список, которые печатает renderStats: день, где
// единственное событие — прохождение капчи или спам-бан, всё равно
// заслуживает сводки (join мог остаться за окном: вошёл в 23:59, прошёл
// капчу в 00:01).
func digestHasContent(s storage.Stats, topWriters, topFailers, newMembers, banned []storage.UserCount) bool {
	return s.Joined+s.Passed+s.Kicked+s.Banned+s.ModKicked+s.ModBanned+s.SpamBanned+s.Left+s.Aborted+
		s.MsgNewcomer+s.MsgOldtimer+s.Pending+
		len(topWriters)+len(topFailers)+len(newMembers)+len(banned) > 0
}
