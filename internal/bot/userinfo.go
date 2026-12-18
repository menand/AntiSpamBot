package bot

import (
	"context"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/storage"
)

// handleGroupInfoCommand — /info в группе/супергруппе: карточка участника по
// цели resolveTargetUser (text_mention → @username → реплай → реплай на
// приветствие). Админская команда: modPrologue даёт все ворота и наказывает
// самозванцев punishNonAdmin. Read-only: guardModTarget НЕ применяем — инфо
// о себе и об админах разрешена, запрещён только сам бот.
func (b *Bot) handleGroupInfoCommand(ctx *th.Context, message telego.Message) error {
	chatID, ok := b.modPrologue(ctx, message)
	if !ok {
		return nil
	}
	target, _, ok := b.resolveTargetUser(message, true)
	if !ok {
		b.refuseAndDelete(ctx, message,
			"Не понял, о ком показать информацию."+modTargetHint)
		return nil
	}
	if b.me != nil && target.ID == b.me.ID {
		b.refuseAndDelete(ctx, message, "Себя я знаю наизусть 🙂")
		return nil
	}
	// Ответ на старое уведомление позволяет восстановить пропущенное событие.
	if r := message.ReplyToMessage; target.IsBot && r != nil && !r.IsAutomaticForward {
		for _, added := range r.NewChatMembers {
			if added.ID == target.ID {
				if err := b.recordBotJoinMessage(chatID, r, added); err != nil {
					return err
				}
			}
		}
	}

	// Само сообщение-команду убираем для чистоты чата (best effort) —
	// карточка и так адресована вызвавшему.
	if err := b.deleteMessage(b.runCtx, chatID, message.MessageID); err != nil {
		b.log.Debug("delete /info command", "err", err, "chat", chatID)
	}

	card := b.buildUserInfoCard(b.runCtx, chatID, target)
	b.sendHTML(chatID, threadOf(message), b.modReceiver(chatID, message), renderUserInfoCard(card))
	b.log.Info("user info card", "chat", chatID, "target", target.ID, "by", message.From.ID)
	return nil
}

// userInfoCard — собранные данные карточки; рендер отделён для тестов.
type userInfoCard struct {
	header     string
	joined     string
	messages   string // "" — не удалось посчитать
	violations []string
	flags      []string
	live       string
}

// buildUserInfoCard собирает все данные одним проходом; каждая секция
// отказоустойчива независимо — ошибка одной не убивает карточку.
func (b *Bot) buildUserInfoCard(ctx context.Context, chatID int64, target telego.User) userInfoCard {
	c := userInfoCard{}
	targetID := target.ID

	infos, err := b.db.GetUserInfos(b.runCtx, []int64{targetID})
	if err != nil {
		b.log.Warn("info card: user infos", "err", err, "target", targetID)
	}
	icon := "👤 "
	if target.IsBot {
		icon = "🤖 "
		c.joined = b.botAdditionLine(ctx, chatID, targetID)
	} else {
		c.joined = b.joinedLine(chatID, targetID)
		c.messages = b.messagesLine(chatID, targetID)
	}
	c.header = icon + mentionOrID(infos, targetID)
	if info, ok := infos[targetID]; ok && info.Username != "" {
		c.header += " · @" + html.EscapeString(info.Username)
	}

	c.violations = b.violationParts(chatID, targetID)

	// Флаги доверия.
	if trusted, err := b.db.IsTrusted(b.runCtx, chatID, targetID); err == nil && trusted {
		c.flags = append(c.flags, "✅ доверенный (/whitelist)")
	} else if err != nil {
		b.log.Warn("info card: is trusted", "err", err, "target", targetID)
	}
	if banned, err := b.db.IsSpamBanned(b.runCtx, targetID); err == nil && banned {
		c.flags = append(c.flags, "🚫 в глобальной базе спамеров")
	} else if err != nil {
		b.log.Warn("info card: is spam banned", "err", err, "target", targetID)
	}

	// Живой статус членства тем же запросом даёт и текущий мьют.
	m, err := b.api.GetChatMember(ctx, &telego.GetChatMemberParams{
		ChatID: tu.ID(chatID),
		UserID: targetID,
	})
	if err != nil {
		b.log.Debug("info card: get chat member", "err", err, "chat", chatID)
		return c
	}
	switch cm := m.(type) {
	case *telego.ChatMemberRestricted:
		// Ограничение может быть и невидимым капча-мьютом на время проверки —
		// не надо называть его наказанием.
		if b.store.IsCaptchaActive(chatID, targetID) {
			c.live = "🔒 Сейчас проходит капчу"
		} else if cm.UntilDate == 0 {
			c.live = "🔇 Бессрочный мьют"
		} else if until := time.Unix(cm.UntilDate, 0); until.After(time.Now()) {
			c.live = "🔇 Мьют до " + dateTimeMSK(until) + " МСК"
		}
	case *telego.ChatMemberLeft, *telego.ChatMemberBanned:
		c.live = "👤 Сейчас не в чате"
	}
	return c
}

func (b *Bot) botAdditionLine(ctx context.Context, chatID, botID int64) string {
	at, by, err := b.db.BotAddition(ctx, chatID, botID)
	if err != nil {
		b.log.Warn("info card: bot addition", "err", err, "chat", chatID, "bot", botID)
		return "🗓 Не удалось проверить, кто и когда добавил бота."
	}
	if at.IsZero() {
		return "🗓 Неизвестно, кто и когда добавил бота. Если сохранилось сообщение о добавлении, ответь на него командой /info."
	}
	actor := "неизвестно"
	if by != 0 {
		infos, _ := b.db.GetUserInfos(ctx, []int64{by})
		actor = mentionWithUsername(infos, by)
	}
	return "🗓 Последнее добавление: <b>" + dateTimeMSK(at) + " МСК</b>\nКто добавил: " + actor
}

// otherUserChatsInfo дополняет карточку владельца живыми данными о членстве
// в других обслуживаемых чатах и локальной историей активности.
func (b *Bot) otherUserChatsInfo(ctx context.Context, sourceChatID, userID int64) string {
	chats, err := b.db.ListChats(ctx)
	if err != nil {
		return "\n\nДругие чаты бота: не удалось проверить."
	}
	totals, err := b.db.UserMessageTotalsByChat(ctx, userID)
	if err != nil {
		b.log.Warn("info card: message totals by chat", "err", err, "user", userID)
	}

	var lines strings.Builder
	incomplete, truncated := false, false
	for _, chat := range chats {
		if chat.ChatID == sourceChatID {
			continue
		}
		if ctx.Err() != nil {
			incomplete = true
			break
		}
		serviceable, err := b.chatServiceableChecked(ctx, chat.ChatID)
		if err != nil {
			incomplete = true
			continue
		}
		if !serviceable {
			continue
		}
		member, err := b.api.GetChatMember(ctx, &telego.GetChatMemberParams{ChatID: tu.ID(chat.ChatID), UserID: userID})
		if err != nil || member == nil {
			incomplete = true
			continue
		}
		if !member.MemberIsMember() {
			continue
		}

		joined := "дата входа неизвестна"
		if at, ok, err := b.db.MemberJoinedAt(ctx, chat.ChatID, userID); err == nil && ok {
			joined = "последний вход " + dateMSK(at)
		}
		messages := "нет данных о сообщениях"
		if totals != nil {
			n := totals[chat.ChatID]
			messages = fmt.Sprintf("%d %s", n, pluralRU(n, "сообщение", "сообщения", "сообщений"))
		}
		line := fmt.Sprintf("\n• %s · %s · %s", chatLinkHTML(chat), joined, messages)
		// shortcut: список ограничен размером карточки; для больших списков понадобится разбиение на сообщения.
		if lines.Len()+len(line) > 2000 {
			truncated = true
			break
		}
		lines.WriteString(line)
	}
	if lines.Len() == 0 && !incomplete {
		return "\n\nВ других чатах бота участник не найден."
	}
	if truncated {
		lines.WriteString("\n… Остальные чаты не поместились в карточку.")
	}
	if incomplete {
		lines.WriteString("\nЧасть чатов проверить не удалось.")
	}
	return "\n\n<b>Другие чаты бота</b>" + lines.String()
}

// joinedLine — строка про вход. members.joined_at пишется при каждом
// прохождении капчи, так что это дата ПОСЛЕДНЕГО входа. Нет записи — юзер
// состоял в чате до бота: показываем нижнюю границу из chats.bot_added_at,
// а для старых чатов без неё — самое раннее событие чата (приблизительно).
func (b *Bot) joinedLine(chatID, targetID int64) string {
	if joinedAt, ok, err := b.db.MemberJoinedAt(b.runCtx, chatID, targetID); err != nil {
		b.log.Warn("info card: member joined at", "err", err, "target", targetID)
	} else if ok {
		return "🗓 Последний вход: <b>" + dateMSK(joinedAt) + "</b>"
	}

	botAt, hasBotAt, err := b.db.GetChatBotAddedAt(b.runCtx, chatID)
	if err != nil {
		b.log.Warn("info card: bot added at", "err", err, "chat", chatID)
	}
	if !hasBotAt {
		earliest, ok, err := b.db.ChatEarliestEventAt(b.runCtx, chatID)
		if err != nil {
			b.log.Warn("info card: earliest event", "err", err, "chat", chatID)
		}
		if ok {
			return "🗓 Дата входа неизвестна. Вероятно, до <b>" + dateMSK(earliest) +
				"</b> (самое раннее событие, которое я видел)"
		}
		return "🗓 Дата входа неизвестна"
	}
	return "🗓 Дата входа неизвестна. Вероятно, до <b>" + dateMSK(botAt) +
		"</b> (дата моего добавления в чат)"
}

// messagesLine — счётчики сообщений за окна статистики (те же границы, что у
// кнопок периодов DM-меню: календарные сутки МСК).
func (b *Bot) messagesLine(chatID, userID int64) string {
	now := time.Now()
	todayFrom, _ := statsRange(periodDay, now)
	yestFrom, _ := statsRange(periodYesterday, now)
	weekFrom, _ := statsRange(periodWeek, now)
	monthFrom, _ := statsRange(periodMonth, now)
	w, err := b.db.UserMessageWindowCounts(b.runCtx, chatID, userID,
		storage.DayOf(todayFrom), storage.DayOf(yestFrom),
		storage.DayOf(weekFrom), storage.DayOf(monthFrom))
	if err != nil {
		b.log.Warn("info card: message windows", "err", err, "chat", chatID, "user", userID)
		return ""
	}
	return fmt.Sprintf("💬 Сообщения: сегодня <b>%d</b> · вчера %d · за неделю %d · за месяц %d · всего %d",
		w.Today, w.Yesterday, w.Week, w.Month, w.Total)
}

// violationParts — ненулевые бакеты событий; пустой список = «чисто».
func (b *Bot) violationParts(chatID, userID int64) []string {
	c, err := b.db.UserEventCounts(b.runCtx, chatID, userID)
	if err != nil {
		b.log.Warn("info card: event counts", "err", err, "chat", chatID, "user", userID)
		return nil
	}
	var parts []string
	if c.CaptchaFails > 0 {
		parts = append(parts, fmt.Sprintf("капча не пройдена: %d", c.CaptchaFails))
	}
	if c.NoReply > 0 {
		parts = append(parts, fmt.Sprintf("молчание после приветствия: %d", c.NoReply))
	}
	if c.GlobalBans > 0 {
		parts = append(parts, fmt.Sprintf("мгновенный бан по базе спамеров: %d", c.GlobalBans))
	}
	if c.Suspects > 0 {
		parts = append(parts, fmt.Sprintf("подозрения на спам: %d", c.Suspects))
	}
	if c.SpamBanned > 0 {
		parts = append(parts, fmt.Sprintf("бан по спам-вердикту: %d", c.SpamBanned))
	}
	if c.ModKicked > 0 {
		parts = append(parts, fmt.Sprintf("кикнут админом: %d", c.ModKicked))
	}
	if c.ModBanned > 0 {
		parts = append(parts, fmt.Sprintf("забанен админом: %d", c.ModBanned))
	}
	if c.Mutes > 0 {
		parts = append(parts, fmt.Sprintf("мьюты: %d", c.Mutes))
	}
	return parts
}

// renderUserInfoCard — чистый рендер карточки в HTML.
func renderUserInfoCard(c userInfoCard) string {
	var sb strings.Builder
	sb.WriteString(c.header)
	sb.WriteString("\n")
	sb.WriteString(c.joined)
	if c.messages != "" {
		sb.WriteString("\n")
		sb.WriteString(c.messages)
	}
	if len(c.violations) > 0 {
		fmt.Fprintf(&sb, "\n⚠️ За ~180 дней: %s", strings.Join(c.violations, " · "))
	} else {
		sb.WriteString("\n🧼 Нарушений и проверок не было")
	}
	if len(c.flags) > 0 {
		fmt.Fprintf(&sb, "\n🏷 %s", strings.Join(c.flags, " · "))
	}
	if c.live != "" {
		sb.WriteString("\n")
		sb.WriteString(c.live)
	}
	return sb.String()
}

// dateMSK/dateTimeMSK — даты для пользовательских строк, пояс статистики.
func dateMSK(t time.Time) string {
	return t.In(storage.StatsLocation).Format("02.01.2006")
}

func dateTimeMSK(t time.Time) string {
	return t.In(storage.StatsLocation).Format("02.01.2006 15:04")
}
