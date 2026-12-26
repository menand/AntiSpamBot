package bot

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/storage"
)

// handleReplyApproveCallback обрабатывает кнопку «✅ Впустить» на
// приветствии-якоре reply-check (callback data "rpok:<userID>"). Админ чата
// или владелец бота может впустить юзера вручную — эффект тот же, что у
// ответа на приветствие.
func (b *Bot) handleReplyApproveCallback(ctx *th.Context, query telego.CallbackQuery) error {
	if query.Message == nil {
		return nil
	}
	targetUserID, err := strconv.ParseInt(strings.TrimPrefix(query.Data, "rpok:"), 10, 64)
	if err != nil {
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
		return nil //nolint:nilerr // intentional fail-open: invalid callback data
	}
	chatID := query.Message.GetChat().ID

	if !b.chatServiceable(chatID) {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Эта проверка уже завершена.").
				WithShowAlert())
		return nil
	}

	if !b.canManageChat(ctx, query.From.ID, chatID) {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Эта кнопка только для админов чата.").
				WithShowAlert())
		return nil
	}

	// Изъятие ожидания и проверка актуального якоря происходят под одним lock.
	greetingMsgID := 0
	if msg := query.Message.Message(); msg != nil {
		greetingMsgID = msg.MessageID
	}
	saveCtx, cancel := b.liveCtx()
	defer cancel()
	var saveErr error
	p, ok := b.replies.TakeMatch(chatID, targetUserID, func(rp *replyPending) bool {
		if !rp.matchesGreeting(greetingMsgID) {
			return false
		}
		saveErr = b.db.FinishReplyAnswer(saveCtx, chatID, targetUserID, rp.Stage, greetingMsgID)
		return saveErr == nil
	})
	if saveErr != nil {
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID).
			WithText("Не удалось сохранить допуск. Бот повторит попытку.").WithShowAlert())
		return saveErr
	}
	if !ok {
		text := "Эта проверка уже завершена."
		if _, still := b.replies.Get(chatID, targetUserID); still {
			text = "Это сообщение устарело. Используй последнее сообщение бота."
		}
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).WithText(text).WithShowAlert())
		return nil
	}
	p.Cancel()
	b.deleteReplyAnchor(b.runCtx, chatID, targetUserID, greetingMsgID)
	_ = b.api.AnswerCallbackQuery(ctx,
		tu.CallbackQuery(query.ID).WithText("Пользователь впущен."))

	b.notifyModAction(chatID, targetUserID, storage.EventPass,
		storage.ReasonReplyApprove+strconv.FormatInt(query.From.ID, 10))
	b.log.Info("reply-wait approved by admin",
		"chat", chatID, "user", targetUserID, "admin", query.From.ID)

	return nil
}

// handleReplySpamCallback обрабатывает кнопку «🚫 Спам» на
// приветствии-якоре reply-check (callback data "rpspam:<userID>") и
// подтверждающие/отменяющие кнопки (rpspamc: / rpspamx:).
// Админ может пометить юзера как спамера — с подтверждением, бан во всех чатах.
func (b *Bot) handleReplySpamCallback(ctx *th.Context, query telego.CallbackQuery) error {
	if query.Message == nil {
		return nil
	}
	data := query.Data
	switch {
	case strings.HasPrefix(data, "rpspamc:"):
		return b.replySpamConfirm(ctx, query)
	case strings.HasPrefix(data, "rpspamx:"):
		return b.replySpamCancel(ctx, query)
	case strings.HasPrefix(data, "rpspam:"):
		return b.replySpamFirstClick(ctx, query)
	}
	return nil
}

// replySpamFirstClick — первый клик «🚫 Спам»: показать подтверждение.
func (b *Bot) replySpamFirstClick(ctx *th.Context, query telego.CallbackQuery) error {
	targetUserID, err := strconv.ParseInt(strings.TrimPrefix(query.Data, "rpspam:"), 10, 64)
	if err != nil {
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
		return nil //nolint:nilerr // intentional fail-open: invalid callback data
	}
	chatID := query.Message.GetChat().ID

	if !b.chatServiceable(chatID) {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Эта проверка уже завершена.").
				WithShowAlert())
		return nil
	}

	if !b.isGoldenVoice(chatID, query.From.ID) {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Эта кнопка только для админов чата.").
				WithShowAlert())
		return nil
	}

	// Stale-guard: проверяем что pending ещё активен и якорь актуален.
	// Get (без изъятия) — не мешаем replyWaitLoop.
	msg := query.Message.Message()
	if msg == nil {
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
		return nil
	}
	if b.replies.MatchGreeting(chatID, targetUserID, msg.MessageID) == nil {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Эта проверка уже завершена.").
				WithShowAlert())
		return nil
	}

	_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))

	// Редактируем якорь: текст — предупреждение, клавиатура — подтверждение.
	confirmText := "⚠️ Подтверждаешь, что это спамер?\n\n" +
		"Бан будет <b>глобальным</b> и затронет все чаты, которые обслуживает бот."
	confirmKB := &telego.InlineKeyboardMarkup{InlineKeyboard: [][]telego.InlineKeyboardButton{{
		tu.InlineKeyboardButton("🚫 Да, это спам").
			WithCallbackData(fmt.Sprintf("rpspamc:%d", targetUserID)),
		tu.InlineKeyboardButton("⬅️ Отмена").
			WithCallbackData(fmt.Sprintf("rpspamx:%d", targetUserID)),
	}}}
	if _, err := b.api.EditMessageText(ctx, &telego.EditMessageTextParams{
		ChatID:      tu.ID(chatID),
		MessageID:   msg.MessageID,
		Text:        confirmText,
		ParseMode:   telego.ModeHTML,
		ReplyMarkup: confirmKB,
	}); err != nil && !isNotModified(err) {
		telegramErrorLog(b.log, err).Warn("edit spam confirmation", "chat", chatID, "message_id", msg.MessageID)
	}
	return nil
}

// replySpamConfirm — подтверждение «Да, это спам»: бан юзера во всех чатах.
// Сохраняем ожидание для возврата при окончательном отказе Telegram.
func (b *Bot) replySpamConfirm(ctx *th.Context, query telego.CallbackQuery) error {
	targetUserID, err := strconv.ParseInt(strings.TrimPrefix(query.Data, "rpspamc:"), 10, 64)
	if err != nil {
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
		return nil //nolint:nilerr // intentional fail-open: invalid callback data
	}
	chatID := query.Message.GetChat().ID

	if !b.chatServiceable(chatID) {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Эта проверка уже завершена.").
				WithShowAlert())
		return nil
	}

	if !b.isGoldenVoice(chatID, query.From.ID) {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Эта кнопка только для админов чата.").
				WithShowAlert())
		return nil
	}

	// Первичная проверка до запроса роли. После очереди сверяем карточку ещё раз.
	msg := query.Message.Message()
	greetingMsgID := 0
	if msg != nil {
		greetingMsgID = msg.MessageID
	}
	p := b.replies.MatchGreeting(chatID, targetUserID, greetingMsgID)
	if p == nil {
		text := "Эта проверка уже завершена."
		if _, still := b.replies.Get(chatID, targetUserID); still {
			text = "Это сообщение устарело. Используй последнее сообщение бота."
		}
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).WithText(text).WithShowAlert())
		return nil
	}

	admin, verified := b.chatManager(ctx, targetUserID, chatID)
	if !verified || admin {
		text := "Не удалось проверить роль участника. Попробуй позже."
		if admin {
			text = "Это админ — не трону."
		}
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID).WithText(text).WithShowAlert())
		return nil
	}

	role := "админ"
	if b.isOwner(query.From.ID) {
		role = "владелец"
	}
	why := role + " " + userLabel(query.From)
	reason := storage.ReasonReplySpam + strconv.FormatInt(query.From.ID, 10)

	b.log.Info("reply-spam confirmed by admin",
		"chat", chatID, "user", targetUserID, "admin", query.From.ID)

	// Сингл-лайн-замок через синтетическую запись: параллельный репорт не
	// дублирует spamban/уведомления. bot_msg_id = -targetUserID: ключ уникален
	// НА АВТОРА (репорты разных спамеров не конфликтуют, как при общем нуле),
	// повторный репорт по тому же ловится WHERE NOT EXISTS у PutSpamVoteOnce,
	// а с реальными id сообщений (> 0) пересечений нет.
	v := storage.SpamVote{
		ChatID:      chatID,
		BotMsgID:    -int(targetUserID),
		TargetMsgID: 0,
		AuthorID:    targetUserID,
		InitiatorID: query.From.ID,
		Prob:        100,
		CreatedAt:   time.Now(),
	}
	inserted, err := b.db.PutSpamVoteOnce(b.runCtx, v)
	if err != nil {
		b.log.Warn("reply-spam: claim", "err", err, "chat", chatID, "target", targetUserID)
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
		b.sendPlain(chatID, 0, 0,
			"Не получилось сохранить решение — попробуй ещё раз.")
		return nil
	}
	if !inserted {
		b.log.Info("reply-spam lost race", "chat", chatID, "target", targetUserID)
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
		if msg != nil {
			b.sendPlain(chatID, threadOf(*msg), b.modReceiver(chatID, *msg),
				"Я уже обрабатываю жалобу на этого участника.")
		}
		return nil
	}

	banned, verdictID, stale := b.banFromGreeting(v, reason, why, p, greetingMsgID)
	if _, err := b.db.TakeSpamVote(b.runCtx, chatID, v.BotMsgID); err != nil {
		b.log.Warn("reply-spam: release claim", "err", err, "chat", chatID)
	}
	if stale {
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID).WithText("Это сообщение устарело. Используй последнее сообщение бота.").WithShowAlert())
		return nil
	}

	if banned {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).WithText("Пользователь забанен."))
	} else if verdictID != 0 {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).WithText("Решение принято. Бот повторит бан позже."))
	} else {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).WithText("Забанить не удалось — проверь права бота и повтори попытку.").
				WithShowAlert())
	}

	b.notifyDirectSpamResult(v, banned, verdictID, why)

	threadID := 0
	if msg != nil {
		threadID = threadOf(*msg)
	}
	text := "🚫 " + b.mentionFor(targetUserID) + " забанен за спам. Сообщения удалены.\nКто подтвердил спам: " + b.mentionFor(query.From.ID)
	if !banned && verdictID != 0 {
		text = "🚫 Решение принято. Бот проверит результат и при необходимости повторит бан позже."
	} else if !banned {
		text = "🚫 Забанить не удалось. Проверь права бота и повтори попытку."
	}
	var receiverID int64
	if msg != nil {
		receiverID = b.modReceiver(chatID, *msg)
	}
	b.sendHTML(chatID, threadID, receiverID, text)
	return nil
}

// replySpamCancel — отмена: восстановить оригинальное приветствие с кнопками.
func (b *Bot) replySpamCancel(ctx *th.Context, query telego.CallbackQuery) error {
	targetUserID, err := strconv.ParseInt(strings.TrimPrefix(query.Data, "rpspamx:"), 10, 64)
	if err != nil {
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
		return nil //nolint:nilerr // intentional fail-open: invalid callback data
	}
	chatID := query.Message.GetChat().ID

	if !b.chatServiceable(chatID) {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Эта проверка уже завершена.").
				WithShowAlert())
		return nil
	}

	if !b.isGoldenVoice(chatID, query.From.ID) {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Эта кнопка только для админов чата.").
				WithShowAlert())
		return nil
	}

	msg := query.Message.Message()
	if msg == nil {
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
		return nil
	}

	p := b.replies.MatchGreeting(chatID, targetUserID, msg.MessageID)
	if p == nil {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Эта проверка уже завершена.").
				WithShowAlert())
		return nil
	}

	_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))

	// Восстанавливаем оригинальный текст и клавиатуру.
	settings := b.chatSettings(b.runCtx, chatID)
	infos, ierr := b.db.GetUserInfos(b.runCtx, []int64{targetUserID})
	if ierr != nil {
		b.log.Warn("fetch user info for greeting restore", "err", ierr)
	}
	mention := mentionOrID(infos, targetUserID)
	// Якорь серии — всегда тело ПРОВЕРКИ стадии (серия живёт только в режиме
	// «с ответом»; после одноразовой миграции текстов оно лежит в reply_*):
	// общий рендер welcomeAnchorText добавляет и строку-требование, и
	// карантинную сноску — вручную собранная копия их теряла.
	greetingText := welcomeAnchorText(settings, welcomeReply, p.Stage,
		int(b.effectiveStageInterval(settings).Minutes()), mention)

	origKB := &telego.InlineKeyboardMarkup{InlineKeyboard: [][]telego.InlineKeyboardButton{
		{tu.InlineKeyboardButton("✅ Впустить (для админов)").
			WithCallbackData(fmt.Sprintf("rpok:%d", targetUserID))},
		{tu.InlineKeyboardButton("🚫 Спам (для админов)").
			WithCallbackData(fmt.Sprintf("rpspam:%d", targetUserID))},
	}}
	if _, err := b.api.EditMessageText(ctx, &telego.EditMessageTextParams{
		ChatID:      tu.ID(chatID),
		MessageID:   msg.MessageID,
		Text:        greetingText,
		ParseMode:   telego.ModeHTML,
		ReplyMarkup: origKB,
	}); err != nil && !isNotModified(err) {
		telegramErrorLog(b.log, err).Warn("restore greeting after spam cancel", "chat", chatID, "message_id", msg.MessageID)
	}
	return nil
}

func (b *Bot) banFromGreeting(v storage.SpamVote, reason, why string, expected *replyPending, greetingID int) (banned bool, verdictID int64, stale bool) {
	unlock, err := b.rights.lock(b.runCtx, v.ChatID, v.AuthorID, false)
	if err != nil {
		return false, 0, false
	}
	defer unlock()
	var id int64
	p, ok := b.replies.TakeMatch(v.ChatID, v.AuthorID, func(live *replyPending) bool {
		if live != expected || !live.matchesGreeting(greetingID) {
			return false
		}
		id, err = b.db.BeginReplySpamDecision(b.runCtx, v, why, reason, greetingID)
		return err == nil && id > 0
	})
	if err != nil {
		b.log.Warn("save greeting spam verdict", "err", err, "chat", v.ChatID)
		return false, 0, false
	}
	if !ok {
		return false, 0, true
	}
	banned, verdictID = b.applyDirectSpamBan(v, reason, why, id)
	if !banned && verdictID == 0 {
		// Таймер этой стадии ещё ждёт ту же очередь прав.
		b.replies.putBack(p)
	} else {
		p.Cancel()
	}
	return banned, verdictID, false
}
