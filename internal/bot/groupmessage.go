package bot

import (
	"context"
	"fmt"
	"time"

	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/storage"
)

func (b *Bot) handleGroupMessage(ctx *th.Context, message telego.Message) error {
	if message.Chat.Type != "group" && message.Chat.Type != "supergroup" {
		return nil
	}

	// Сервис-сообщение: basic-группа апгрейднулась до супергруппы. Telegram
	// шлёт MigrateToChatID в старую группу и MigrateFromChatID в новую;
	// обрабатываем оба для подстраховки. MigrateChat идемпотентен — двойное
	// срабатывание безвредно.
	if message.MigrateToChatID != 0 {
		return b.migrateChatState(message.Chat.ID, message.MigrateToChatID)
	}
	if message.MigrateFromChatID != 0 {
		return b.migrateChatState(message.MigrateFromChatID, message.Chat.ID)
	}

	// Всё дальше — обслуживание чата: реестр, капчи по сервис-сообщениям,
	// статистика, анонсы, спам-чек. Посторонние чаты (вне ALLOWED_CHATS) и
	// чаты, не подтверждённые владельцем (pending/rejected), не обслуживаем —
	// иначе первое же сообщение заносит чат в реестр и открывает его админам
	// DM-меню (вплоть до включения ИИ-антиспама за счёт владельца). Ветки
	// миграции выше гейта: MigrateFromChatID приходит уже с НОВЫМ chat_id,
	// которого в ALLOWED_CHATS ещё нет.
	if !b.chatServiceable(message.Chat.ID) {
		return nil
	}

	// Сервис-сообщение: вошли новые участники. Это фолбэк для случаев, когда
	// Telegram не шлёт chat_member-апдейт (некоторые типы групп, некоторые
	// сценарии повторного входа). startCaptcha дедупит через in-memory store,
	// так что даже если chat_member тоже придёт для того же юзера, капча
	// будет одна.
	if len(message.NewChatMembers) > 0 {
		// В форум-супергруппах сервис-сообщение о входе падает в топик; шлём
		// капчу туда же, чтобы юзер её реально увидел.
		threadID := 0
		if message.IsTopicMessage {
			threadID = message.MessageThreadID
		}
		hadHuman := false
		for _, nm := range message.NewChatMembers {
			if nm.IsBot {
				if err := b.recordBotJoinMessage(message.Chat.ID, &message, nm); err != nil {
					return err
				}
				continue
			}
			if b.me != nil && nm.ID == b.me.ID {
				continue
			}
			hadHuman = true
			b.log.Info("new_chat_members service message",
				"chat", message.Chat.ID, "user", nm.ID)
			b.onUserJoined(message.Chat, nm, threadID)
		}
		// Сносим телеграмное «X вошёл в чат» — засоряет чат, а капчу мы уже
		// показываем.
		if hadHuman {
			if err := b.deleteMessage(b.runCtx, message.Chat.ID, message.MessageID); err != nil {
				b.log.Warn("delete join service message",
					"err", err, "chat", message.Chat.ID, "msg", message.MessageID)
			}
		}
		return nil
	}

	// Сервис-сообщение: участник вышел или был кикнут. Удаляем (по той же
	// причине, что и new_chat_members — спам «бот исключил X» / «X вышел»).
	if message.LeftChatMember != nil {
		if err := b.deleteMessage(b.runCtx, message.Chat.ID, message.MessageID); err != nil {
			b.log.Warn("delete leave service message",
				"err", err, "chat", message.Chat.ID, "msg", message.MessageID)
		}
		return nil
	}

	if message.From == nil {
		return nil
	}
	if message.From.IsBot {
		if message.SenderChat == nil {
			b.rememberChatBot(*message.From)
		}
		return nil
	}
	// Автофорварды из привязанного канала приходят от сервис-юзера 777000
	// («Telegram», is_bot=false) — без этого фильтра редко постящий канал
	// зарабатывал бы анонсы «молчаливого возвращенца» и засорял топ
	// писателей.
	if message.From.ID == telegramServiceUserID || message.IsAutomaticForward {
		return nil
	}
	// Сервис-сообщения (смена названия/фото, пины, варианты опросов, старты
	// видеочатов, создание групп и т.п.) — не пользовательский контент: в
	// статистику, детектор тишины и LLM они идти не должны с пустым текстом.
	// Позитивный фильтр надёжнее перечисления того, что пропустить: новый вид
	// сервис-сообщения Telegram не проскочит молча.
	if !messageHasUserContent(&message) {
		return nil
	}

	// Юзер в окне задержки перед капчей (или у него активная капча, а
	// сообщение как-то проскочило мимо рестрикта): удаляем всё, что он
	// написал. К статистике/детектору тишины эти сообщения не идут.
	if b.store.IsCaptchaActive(message.Chat.ID, message.From.ID) {
		if err := b.deleteMessage(b.runCtx, message.Chat.ID, message.MessageID); err != nil {
			b.log.Warn("delete pre-captcha message",
				"err", err, "chat", message.Chat.ID, "user", message.From.ID)
		} else {
			b.markReplyWatchDeletedByMessage(message.Chat.ID,
				message.MessageID, replyWatchDeletedByCaptcha)
		}
		return nil
	}

	chatID := message.Chat.ID
	user := *message.From
	when := time.Unix(message.Date, 0)

	b.rememberChat(b.runCtx, storage.ChatInfo{
		ChatID:   chatID,
		Title:    message.Chat.Title,
		Type:     message.Chat.Type,
		Username: message.Chat.Username,
	})
	b.rememberUser(b.runCtx, storage.UserInfo{
		UserID:    user.ID,
		FirstName: user.FirstName,
		LastName:  user.LastName,
		Username:  user.Username,
	})

	// Расширенный сбор статистики: сохраняем полную запись сообщения (текст +
	// цитата). Non-blocking (канал), горячий путь модерации не ждёт БД.
	b.captureMessage(&message, captureKindFor(&message))

	newcomer := b.isNewcomer(b.runCtx, chatID, user.ID, when)
	if err := b.db.IncMessage(b.runCtx, chatID, when, newcomer); err != nil {
		b.log.Warn("inc message", "err", err)
	}

	rec, err := b.db.RecordMessage(b.runCtx, chatID, user.ID, when)
	if err != nil {
		b.log.Warn("record message", "err", err)
		return nil
	}
	b.maybeAnnounceReturn(ctx, message, user, rec)
	b.maybeSpamCheck(message, rec.MessageCount)
	return nil
}

// handleEditedGroupMessage — правки сообщений. Единственная задача — прогнать
// отредактированный текст через ИИ-антиспам: «невинное сообщение → правка в
// спам» иначе полностью обходит проверку (она видит только первые N сообщений
// автора). Счётчики и анонсы не трогаем — оригинал уже посчитан при отправке,
// иначе правки накручивали бы статистику и ускоряли выход в белый список.
func (b *Bot) handleEditedGroupMessage(ctx *th.Context, message telego.Message) error {
	if message.Chat.Type != "group" && message.Chat.Type != "supergroup" {
		return nil
	}
	if !b.chatServiceable(message.Chat.ID) {
		return nil
	}
	if message.From == nil || message.From.IsBot {
		return nil
	}
	if message.From.ID == telegramServiceUserID || message.IsAutomaticForward {
		return nil
	}
	// Live-локация шлёт edited_message каждые несколько секунд всю трансляцию —
	// это не «правка текста», жечь на неё LLM-запросы нельзя.
	if message.Location != nil {
		return nil
	}
	// Сервис-сообщения об изменении вариантов опроса (если придут как правка) —
	// проверять нечего.
	if message.PollOptionAdded != nil || message.PollOptionDeleted != nil {
		return nil
	}
	// Правка в спам мид-капча (сообщение проскочило в секунды до рестрикта):
	// удаляем, как handleGroupMessage удаляет оригиналы.
	if b.store.IsCaptchaActive(message.Chat.ID, message.From.ID) {
		if err := b.deleteMessage(b.runCtx, message.Chat.ID, message.MessageID); err != nil {
			b.log.Warn("delete edited pre-captcha message",
				"err", err, "chat", message.Chat.ID, "user", message.From.ID)
		} else {
			b.markReplyWatchDeletedByMessage(message.Chat.ID,
				message.MessageID, replyWatchDeletedByCaptcha)
		}
		return nil
	}
	// Правки карантинного юзера: ссылка могла прийти именно правкой
	// («невинный текст → правка в спам» — тот же обход, что лечит ИИ-чек).
	// Удаляем через тот же цензор, что и обычные сообщения (первое нарушение
	// = эфемерное пояснение, дальше тихо). Админ/владелец карантину не цель —
	// та же льгота, что в цензор-middleware бота.
	if e, ok := b.quar.Get(message.Chat.ID, message.From.ID); ok {
		// Льгота НЕ цензурит — правка остаётся видимой, значит её надо и в
		// захват (иначе след статистики дырявится под админами/владельцем).
		// А вот ветка quarantineViolates ниже ЦЕНЗУРИТ правку — удалённое
		// из Telegram в архив не пишем (иначе содержимое жило бы в двух
		// местах, одно из которых официально стёрто).
		if b.isOwner(message.From.ID) {
			b.captureMessage(&message, "edit")
			b.maybeHandleReplyWatchEdit(&message)
			return nil
		}
		isAdmin, sure := b.isChatAdminVerified(ctx, message.Chat.ID, message.From.ID)
		// !sure (API-ошибка) карантину не наследует: удалять сообщение «на
		// всякий случай» по одному 429 нечестно к админу — ошибка никогда не
		// отбирает льготу (тот же трейд-офф, что у punishNonAdmin).
		if isAdmin || !sure {
			b.captureMessage(&message, "edit")
			b.maybeHandleReplyWatchEdit(&message)
			return nil
		}
		if quarantineViolates(&message) {
			// Снимок обновляем ДО цензора: удаление пометит строку
			// bot:quarantine, и отчёт об удалении покажет уже новую
			// (нарушающую) версию, а не старую. Отчёт о правке уходит
			// отдельно — владелец видит, во что юзер правил ответ.
			b.maybeHandleReplyWatchEdit(&message)
			b.goSafe("quarantineCensorEdited", func() { b.censorQuarantineMessage(&message, e) })
			return nil
		}
	}
	// Правка может быть первым осмысленным ответом на приветствие.
	// Сначала фиксируем его, чтобы при повторе апдейта не продублировать правку.
	var passed *replyPending
	if replyCountsAsAnswer(&message) {
		var err error
		passed, err = b.replyWaitSatisfied(message.Chat.ID, message.From.ID)
		if err != nil {
			return err
		}
	}
	// Расширенный сбор статистики: правка сохраняется отдельной записью
	// (kind='edit') — оригинальное сообщение уже записано при отправке, обе
	// версии связаны общим tg_msg_id. Стоит ДО бюджет-предохранителя LLM:
	// захват не зависит от квоты ИИ, и серия быстрых правок не должна теряться
	// из-за editCheckCooldown.
	b.captureMessage(&message, "edit")
	// Наблюдаемый ответ на приветствие отредактировали — отчёт «было → стало»
	// уходит сразу, независимо от reply-wait-фильтра: правка уже прошедшего
	// ответа не должна теряться из-за осмысленности новой версии.
	b.maybeHandleReplyWatchEdit(&message)
	if passed != nil {
		b.startReplyWatch(&message)
		b.goSafe("notifyReplyAnswered", func() { b.notifyReplyAnswered(&message, passed) })
	}
	// Бюджет-предохранитель: правки не растят счётчик сообщений, поэтому
	// новичок (total ≤ whitelist) мог бы бесконечными правками одного
	// сообщения гонять LLM-запросы без всякого самоограничения — обычный
	// путь ограничивает себя сам ростом счётчика до белого списка. Не чаще
	// одной проверки правок на (chat, user) в editCheckCooldown; правка в
	// спам сразу после проверенной benign-правки проскочит окно — осознанный
	// трейд-офф против выжигания квоты.
	k := chatUser{message.Chat.ID, message.From.ID}
	b.spamMu.Lock()
	// Обновление ожидающей версии не требует нового запроса и не тратит кулдаун.
	if b.updateQueuedSpamMessage(k, message) {
		b.spamMu.Unlock()
		return nil
	}
	last, seen := b.editChecked[k]
	if seen && time.Since(last) < editCheckCooldown {
		b.spamMu.Unlock()
		return nil
	}
	b.editChecked[k] = time.Now()
	b.spamMu.Unlock()
	b.maybeSpamCheck(message, 0)
	return nil
}

func (b *Bot) maybeAnnounceReturn(ctx *th.Context, message telego.Message, user telego.User, rec storage.MessageRecord) {
	if b.cfg.SilentAnnounceDays == 0 || !rec.HasBaseline {
		return
	}
	threshold := time.Duration(b.cfg.SilentAnnounceDays) * 24 * time.Hour
	if rec.Silence < threshold {
		return
	}
	// Пер-чатовый тумблер; проверяется ПОСЛЕ порога, чтобы запрос настроек
	// шёл только на редких анонсо-достойных сообщениях, а не на каждом.
	if !b.chatSettings(b.runCtx, message.Chat.ID).SilentAnnounceEnabled {
		return
	}
	days := int(rec.Silence / (24 * time.Hour))
	mention := mentionHTML(user)
	var text string
	switch {
	case rec.WasFirstMessage:
		text = fmt.Sprintf("🎉 Смотрите-ка! %s уже <b>%s</b> в чате, а пишет впервые!",
			mention, humanDaysRU(days))
	case days >= 365:
		text = fmt.Sprintf("🎊 Сенсация! %s снова пишет после <b>%s</b> молчания!",
			mention, humanDaysGenRU(days))
	case days >= 90:
		text = fmt.Sprintf("👀 Ого! %s снова в эфире после <b>%s</b> тишины.",
			mention, humanDaysGenRU(days))
	default:
		text = fmt.Sprintf("✨ %s снова с нами после <b>%s</b> молчания.",
			mention, humanDaysGenRU(days))
	}
	params := tu.Message(tu.ID(message.Chat.ID), text).
		WithParseMode(telego.ModeHTML).
		WithReplyParameters(&telego.ReplyParameters{MessageID: message.MessageID})
	if message.IsTopicMessage {
		params = params.WithMessageThreadID(message.MessageThreadID)
	}
	_, err := b.api.SendMessage(ctx, params)
	if err != nil {
		b.log.Warn("announce return", "err", err, "chat", message.Chat.ID, "user", user.ID)
	}
}

func (b *Bot) isNewcomer(ctx context.Context, chatID, userID int64, when time.Time) bool {
	joinedAt, ok, err := b.db.MemberJoinedAt(ctx, chatID, userID)
	if err != nil {
		b.log.Warn("member joined_at", "err", err)
		return false
	}
	if !ok {
		// Участник, состоявший в чате ещё до добавления бота.
		return false
	}
	window := time.Duration(b.cfg.NewcomerDays) * 24 * time.Hour
	return when.Sub(joinedAt) < window
}
