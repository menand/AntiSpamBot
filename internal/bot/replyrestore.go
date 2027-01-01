package bot

import (
	"context"
	"time"

	"github.com/mymmrac/telego"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/storage"
)

// Восстанавливаем срок подтверждённой карточки. Новая получает полный интервал.
func (b *Bot) restorePendingReplies(ctx context.Context) (int, error) {
	rows, err := b.db.LoadAllPendingReplies(ctx)
	if err != nil {
		return 0, err
	}
	mutes, err := b.manualMuteKeys(ctx)
	if err != nil {
		return 0, err
	}
	punishments, err := b.db.LoadPunishments(ctx)
	if err != nil {
		return 0, err
	}
	for _, p := range punishments {
		mutes[chatUser{p.ChatID, p.UserID}] = true
	}
	serviceable := make(map[int64]bool)
	for _, row := range rows {
		if mutes[chatUser{row.ChatID, row.UserID}] {
			continue
		}
		if err := b.checkPendingRestoreChat(ctx, row.ChatID, serviceable); err != nil {
			return 0, err
		}
	}
	now := time.Now()
	restored := 0
	// Проверки членства и перевыставление якорей делят бюджет старта.
	// Перед санкцией роль будет перепроверена.
	lctx, lcancel := context.WithTimeout(ctx, 30*time.Second)
	defer lcancel()
	for _, row := range rows {
		if mutes[chatUser{row.ChatID, row.UserID}] {
			continue
		}
		if !serviceable[row.ChatID] {
			if b.chatAllowed(row.ChatID) && !row.Suspended {
				if err := b.db.DeletePendingReplyIf(ctx, row.ChatID, row.UserID, row.Stage); err != nil {
					b.log.Warn("delete pending reply of unapproved chat", "err", err, "chat", row.ChatID, "user", row.UserID)
				}
			}
			continue
		}
		if row.Suspended {
			if err := b.db.FinishSuspendedReply(ctx, row); err != nil {
				b.log.Warn("finish suspended reply", "err", err, "chat", row.ChatID, "user", row.UserID)
			}
			continue
		}
		if _, active := b.replies.Get(row.ChatID, row.UserID); active {
			continue
		}
		if row.WelcomeClaimed {
			if err := b.db.FinishUnconfirmedReplyWelcome(ctx, row); err != nil {
				b.log.Warn("finish reply with unconfirmed welcome", "err", err, "chat", row.ChatID, "user", row.UserID)
			}
			continue
		}

		// Режим могли изменить до остановки, не успев снять ожидание.
		s, err := b.db.GetChatSettings(ctx, row.ChatID)
		if err != nil {
			return restored, err
		}
		if effectiveWelcomeMode(s) != welcomeReply {
			if err := b.db.FinishReplyAnswer(ctx, row.ChatID, row.UserID, row.Stage, row.GreetingMsgID); err != nil {
				return restored, err
			}
			continue
		}
		if b.restoredReplyUserDeparted(lctx, row) {
			continue
		}
		// Только подтверждённая карточка может считаться просроченной.
		anchorID := row.GreetingMsgID
		if anchorID > 0 {
			id, ok, err := b.db.GetGreetingMsg(ctx, row.ChatID, row.UserID)
			if err != nil {
				return restored, err
			}
			if !ok || id != anchorID {
				anchorID = 0
			}
		}
		expired := anchorID > 0 && row.ExpiresAt.Before(now)
		if expired {
			row.ExpiresAt = now.Add(time.Second)
			row.Stage = captchaStages
		}
		if anchorID != row.GreetingMsgID || expired {
			row.GreetingMsgID = anchorID
			if err := b.db.PutPendingReply(ctx, row); err != nil {
				return restored, err
			}
		}
		p := b.replies.Put(row.ChatID, row.UserID, row.ExpiresAt, row.ThreadID, row.Stage, anchorID)
		if anchorID == 0 && !b.sendReplyGreeting(lctx, s, p) {
			b.replies.Take(row.ChatID, row.UserID)
			p.Cancel()
			if err := b.db.FinishReplyAnswer(ctx, row.ChatID, row.UserID, row.Stage, 0); err != nil {
				return restored, err
			}
			continue
		}
		b.onPollReady(func() { b.replyWaitLoop(row.ChatID, row.UserID, p) })
		restored++
	}
	if len(rows) > 0 {
		b.log.Info("restored pending replies", "count", restored, "total", len(rows))
	}
	return restored, nil
}

// restoredReplyUserDeparted закрывает истёкшее за простой ожидание юзера,
// который за это время вышел/был убран (лево-апдейт потерян): left вместо
// фантомного кика за молчание. true — исход решён здесь. Ошибка API — false
// (наказываем по грейсу, как раньше).
func (b *Bot) restoredReplyUserDeparted(ctx context.Context, row storage.PendingReply) bool {
	m, err := b.api.GetChatMember(ctx, &telego.GetChatMemberParams{
		ChatID: tu.ID(row.ChatID),
		UserID: row.UserID,
	})
	if err != nil {
		telegramErrorLog(b.log, err).Warn("restored reply liveness",
			"chat", row.ChatID, "user", row.UserID)
		return false
	}
	if m.MemberIsMember() {
		return false
	}
	// Удаляем по исходной стадии — строка ещё с ней лежит.
	if err := b.db.DeletePendingReplyIf(ctx, row.ChatID, row.UserID, row.Stage); err != nil {
		b.log.Warn("delete expired pending reply of departed user", "err", err)
	}
	b.recordLeftEvent(ctx, row.ChatID, row.UserID, "left while offline")
	b.deleteReplyAnchor(ctx, row.ChatID, row.UserID, row.GreetingMsgID)
	b.log.Info("expired reply wait closed — user left while offline",
		"chat", row.ChatID, "user", row.UserID)
	return true
}
