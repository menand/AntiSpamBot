package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"
	th "github.com/mymmrac/telego/telegohandler"
	tu "github.com/mymmrac/telego/telegoutil"
)

// /del и /delete молчат при успехе. Без явного ответа удаляем только команду:
// в форуме Telegram может подставить в reply_to_message корень темы.
func (b *Bot) handleDeleteCommand(ctx *th.Context, message telego.Message) error {
	chatID, ok := b.checkModAccess(ctx, message, true)
	if !ok {
		return nil
	}
	mctx, cancel := b.liveCtx()
	defer cancel()
	var targetErr error
	if r := message.ReplyToMessage; r != nil && r.ForumTopicCreated == nil {
		targetErr = b.deleteMessage(mctx, chatID, r.MessageID)
		if targetErr == nil {
			b.markReplyWatchDeletedByMessage(chatID, r.MessageID, replyWatchDeletedByDel)
		} else {
			b.deleteFailure(message, "target", "Не удалось удалить сообщение. "+deleteReason(targetErr, r.Date), targetErr)
		}
	}
	// Другой модератор мог уже убрать команду. Если не удались оба
	// удаления, администратору достаточно сообщения об основной ошибке.
	if err := b.deleteMessage(mctx, chatID, message.MessageID); err != nil && !isMissingDeleteTarget(err) {
		if targetErr != nil {
			b.logDeleteError(message, "command", deleteReason(err, message.Date), err)
		} else {
			b.deleteFailure(message, "command", "Не удалось убрать саму команду. "+deleteReason(err, message.Date), err)
		}
		return nil
	}
	if targetErr == nil {
		b.log.Info("del command", "chat", chatID, "by", message.From.ID)
	}
	return nil
}

func deleteReason(err error, sentAt int64) string {
	var apiErr *telegoapi.Error
	switch {
	case isMissingDeleteTarget(err):
		return "Telegram не нашёл сообщение. Возможно, его уже удалили."
	case isFloodWait(err):
		return "Telegram временно ограничил частоту запросов. Попробуй позже."
	case errors.Is(err, context.DeadlineExceeded):
		return "Telegram не ответил вовремя. Проверь, осталось ли сообщение в чате."
	case !errors.As(err, &apiErr) || apiErr.ErrorCode >= 500:
		return "Нет подтверждения от Telegram. Проверь, осталось ли сообщение в чате."
	}
	desc := strings.ToLower(apiErr.Description)
	switch {
	case strings.Contains(desc, "not enough rights"), strings.Contains(desc, "chat_admin_required"):
		return "Проверь моё право «Удаление сообщений»."
	case apiErr.ErrorCode == 403:
		return "Telegram отказал в доступе. Проверь мои права в чате."
	case sentAt > 0 && time.Since(time.Unix(sentAt, 0)) >= 48*time.Hour:
		return "С момента отправки прошло 48 часов или больше."
	case strings.Contains(desc, "can't be deleted"):
		return "Telegram запрещает удалять это сообщение."
	default:
		return fmt.Sprintf("Telegram отклонил запрос (код %d).", apiErr.ErrorCode)
	}
}

// В журнал не попадают текст команды, цитата и сетевые ошибки с URL бота.
func (b *Bot) logDeleteError(m telego.Message, stage, reason string, err error) {
	log := b.log.With("chat", m.Chat.ID, "by", m.From.ID, "command", m.MessageID, "stage", stage)
	if r := m.ReplyToMessage; r != nil && r.ForumTopicCreated == nil {
		log = log.With("target", r.MessageID)
	}
	var apiErr *telegoapi.Error
	if errors.As(err, &apiErr) {
		log = log.With("code", apiErr.ErrorCode, "description", apiErr.Description)
		if delay, ok := retryAfterDelay(err); ok {
			log = log.With("retry_after", int(delay.Seconds()))
		}
	}
	log.Warn("del command failed", "reason", reason)
}

func (b *Bot) deleteFailure(m telego.Message, stage, reason string, err error) {
	b.logDeleteError(m, stage, reason, err)
	ctx, cancel := b.liveCtx()
	defer cancel()
	if delay, ok := retryAfterDelay(err); ok {
		if sleepCtx(ctx, delay) != nil {
			return
		}
	}
	// Анонимному админу нельзя адресовать эфемерный ответ. Публично
	// ошибки не отправляем даже при отключённом эфемерном режиме чата.
	if m.SenderChat != nil || m.From.IsBot || m.From.ID <= 0 {
		return
	}
	notice := tu.Message(tu.ID(m.Chat.ID), reason).
		WithEphemeralMessageParameters(&telego.EphemeralMessageParameters{ReceiverUserID: int(m.From.ID)})
	if threadID := threadOf(m); threadID != 0 {
		notice = notice.WithMessageThreadID(threadID)
	}
	if _, sendErr := b.api.SendMessage(ctx, notice); sendErr != nil {
		b.logDeleteError(m, "notice", "Не удалось доставить уведомление об ошибке.", sendErr)
	}
}
