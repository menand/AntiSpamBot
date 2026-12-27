package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/storage"
)

const spamVerdictRetryInterval = time.Minute

func (b *Bot) acceptTalliedSpamVerdict(v storage.SpamVote, margin int) {
	_, _ = b.acceptSpamVerdict(v, false, func(yes, no int) (bool, string, bool) {
		spam, decided := voteVerdict(yes, no, margin)
		return spam, fmt.Sprintf("голоса %d:%d", yes, no), decided
	})
}

func (b *Bot) acceptSpamVerdict(v storage.SpamVote, ownerConfirmed bool, decide func(yes, no int) (bool, string, bool)) (bool, error) {
	id, err := b.db.AcceptSpamVerdict(b.runCtx, v.ChatID, v.BotMsgID, ownerConfirmed, decide)
	if err != nil || id == 0 {
		if err != nil {
			b.log.Warn("accept spam verdict", "err", err, "chat", v.ChatID, "message", v.BotMsgID)
		}
		return false, err
	}
	b.applySpamVerdict(b.runCtx, id, v.ChatID, v.AuthorID)
	return true, nil
}

func (b *Bot) spamVerdictRetryLoop(ctx context.Context) {
	ticker := time.NewTicker(spamVerdictRetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.resumeSpamVerdicts(ctx)
		}
	}
}

func (b *Bot) resumeSpamVerdicts(ctx context.Context) {
	pending, err := b.db.ListSpamVerdicts(ctx)
	if err != nil {
		b.log.Warn("list accepted spam verdicts", "err", err)
		return
	}
	for _, v := range pending {
		if current, ready := b.prepareSpamVerdict(ctx, v.ID, v.ChatID, v.AuthorID); ready {
			b.completeSpamVerdict(ctx, current)
		}
	}
}

func (b *Bot) applySpamVerdict(ctx context.Context, id, chatID, userID int64) {
	v, ready := b.prepareSpamVerdict(ctx, id, chatID, userID)
	if !ready {
		return
	}
	if v.Outcome == storage.SpamBanApplied {
		b.goSafe("spamVerdictFanout", func() { b.completeSpamVerdict(b.runCtx, v) })
		return
	}
	b.completeSpamVerdict(ctx, v)
}

func (b *Bot) notifyDirectSpamResult(v storage.SpamVote, banned bool, verdictID int64, why string) {
	if verdictID != 0 {
		if banned {
			b.applySpamVerdict(b.runCtx, verdictID, v.ChatID, v.AuthorID)
		}
		return
	}
	targets := b.spamNotifyTargets(b.runCtx)
	b.goSafe("directSpamNotice", func() { b.notifySpamVerdict(targets, v, true, banned, why, nil, nil) })
}

func (b *Bot) prepareSpamVerdict(ctx context.Context, id, chatID, userID int64) (storage.SpamVerdict, bool) {
	unlock, err := b.rights.lock(ctx, chatID, userID, false)
	if err != nil {
		return storage.SpamVerdict{}, false
	}
	defer unlock()

	v, found, err := b.db.SpamVerdict(ctx, id)
	if err != nil || !found || v.ChatID != chatID {
		if err != nil {
			b.log.Warn("load accepted spam verdict", "err", err, "id", id)
		}
		return v, false
	}
	serviceable, err := b.chatServiceableChecked(ctx, chatID)
	if err != nil {
		b.log.Warn("check chat for accepted spam verdict", "err", err, "id", id)
		return v, false
	}
	if v.IsSpam {
		pardonChatID := chatID
		if v.Outcome == storage.SpamBanApplied {
			pardonChatID = 0 // Local permission changes do not cancel the cross-chat verdict.
		}
		current, err := b.db.SpamBanStillCurrent(ctx, pardonChatID, userID, id)
		if err != nil {
			b.log.Warn("check pardon before spam verdict", "err", err, "id", id)
			return v, false
		}
		if !current {
			if serviceable && v.BotMsgID > 0 {
				if err := b.deleteMessage(ctx, chatID, v.BotMsgID); err != nil && !isMissingDeleteTarget(err) {
					telegramErrorLog(b.log, err).Warn("delete pardoned vote message", "id", id, "chat", chatID, "message_id", v.BotMsgID)
				}
			}
			if err := b.db.CancelSpamVerdict(ctx, id); err != nil {
				b.log.Warn("cancel pardoned spam verdict", "err", err, "id", id)
			}
			return v, false
		}
	}

	if v.Outcome == "" {
		if serviceable && time.Now().UnixMilli() < v.RetryNotBefore {
			return v, false
		}
		outcome := b.executeAcceptedSpamVerdict(ctx, v, serviceable)
		if outcome == "" {
			return v, false
		}
		reason := v.BanReason
		if reason == "" {
			reason = voteReason(v.Ballots)
		}
		saved, err := b.db.RecordSpamOutcome(ctx, v, outcome, time.Now(), reason)
		if err != nil || !saved {
			if err != nil {
				b.log.Warn("record accepted spam outcome", "err", err, "id", id)
			}
			return v, false
		}
		v.Outcome = outcome
	}

	if serviceable && v.Outcome == storage.SpamBanDenied && strings.HasPrefix(v.BanReason, storage.ReasonReplySpam) {
		// Время ожидания решения Telegram не должно привести к мгновенному кику.
		deadline := time.Now().Add(b.effectiveStageInterval(b.chatSettings(ctx, v.ChatID)))
		row, released, err := b.db.ReleaseReplySpam(ctx, v.ID, deadline)
		if err != nil {
			b.log.Warn("restore declined reply spam", "err", err, "id", v.ID)
			return v, false
		}
		if released {
			p := b.replies.Put(row.ChatID, row.UserID, row.ExpiresAt, row.ThreadID, row.Stage, row.GreetingMsgID)
			b.goSafe("replyWaitLoop", func() { b.replyWaitLoop(row.ChatID, row.UserID, p) })
		}
	}
	banned := v.Outcome == storage.SpamBanApplied
	if banned && v.Fingerprint != "" && !v.FanoutReady {
		// Решение уже в SQLite. Отправка запроса не задерживает кросс-бан.
		select {
		case b.spamSampleWake <- struct{}{}:
		default:
		}
	}
	if serviceable && !v.FanoutReady {
		b.finishSpamVoteMessage(ctx, v)
		if banned {
			b.cleanUpAppliedSpamBan(v.SpamVote)
		}
		if banned || v.Outcome == storage.SpamBanDenied {
			b.deleteSpamTarget(ctx, v.SpamVote)
		}
	}
	if banned && !v.FanoutReady {
		var chatIDs []int64
		if serviceable {
			chats, err := b.db.ListChats(ctx)
			if err != nil {
				b.log.Warn("list cross-ban targets", "err", err, "id", v.ID)
				return v, false
			}
			for _, chat := range chats {
				if chat.ChatID == chatID || (chat.Type != "group" && chat.Type != "supergroup") {
					continue
				}
				allowed, err := b.chatServiceableChecked(ctx, chat.ChatID)
				if err != nil {
					b.log.Warn("check cross-ban target", "err", err, "id", v.ID, "chat", chat.ChatID)
					return v, false
				}
				if allowed {
					chatIDs = append(chatIDs, chat.ChatID)
				}
			}
		}
		if err := b.db.InitSpamFanout(ctx, v.ID, chatIDs); err != nil {
			b.log.Warn("save cross-ban targets", "err", err, "id", v.ID)
			return v, false
		}
		v.FanoutReady = true
	}
	return v, true
}

func (b *Bot) completeSpamVerdict(ctx context.Context, v storage.SpamVerdict) {
	banned := v.Outcome == storage.SpamBanApplied
	var alsoBanned []string
	if banned {
		var err error
		alsoBanned, err = b.banEverywhere(ctx, v)
		if err != nil {
			b.log.Warn("resume cross-ban", "err", err, "id", v.ID)
			return
		}
	}
	finished, err := b.db.FinishSpamVerdict(ctx, v.ID, v.ChatID)
	if err != nil || !finished {
		if err != nil {
			b.log.Warn("finish accepted spam verdict", "err", err, "id", v.ID)
		}
		return
	}
	if v.Outcome == storage.SpamUnavailable {
		b.log.Info("accepted spam verdict canceled", "id", v.ID, "chat", v.ChatID)
		return
	}
	targets := b.spamNotifyTargets(ctx)
	b.goSafe("spamVerdictNotice", func() { b.notifySpamVerdict(targets, v.SpamVote, v.IsSpam, banned, v.Why, v.Ballots, alsoBanned) })
}

func (b *Bot) executeAcceptedSpamVerdict(ctx context.Context, v storage.SpamVerdict, serviceable bool) storage.SpamOutcome {
	if !serviceable {
		return storage.SpamUnavailable
	}
	if !v.IsSpam {
		return storage.SpamCleared
	}
	applied, protected, err := b.spamBanMemberState(ctx, v.ChatID, v.AuthorID)
	if err != nil {
		b.log.Warn("check spam ban target", "err", err, "id", v.ID)
		if definitiveTelegramRejection(err) {
			return storage.SpamUnavailable
		}
		b.deferSpamVerdict(ctx, v.ID, err)
		return ""
	}
	if protected {
		return storage.SpamUnavailable
	}
	// При первом исполнении голосования чужой бан не подтверждает наш.
	if applied && v.BanReason != "" {
		if err := b.retireSpamBanAdmission(ctx, v.ChatID, v.AuthorID); err != nil {
			b.log.Warn("retire admission after recovered spam ban", "err", err, "id", v.ID)
			return ""
		}
		return storage.SpamBanApplied
	}
	if err := b.banRevokeWith(ctx, v.ChatID, v.AuthorID, tgBackoffs, isFloodWait); err != nil {
		b.log.Warn("accepted spam verdict ban", "err", err, "chat", v.ChatID, "user", v.AuthorID)
		if b.deferSpamVerdict(ctx, v.ID, err) {
			return ""
		}
		if v.BanReason != "" && definitiveTelegramRejection(err) {
			return storage.SpamBanDenied
		}
		if errors.Is(err, errBanUnconfirmed) {
			return ""
		}
		var apiErr *telegoapi.Error
		if errors.As(err, &apiErr) && (apiErr.ErrorCode == 400 || apiErr.ErrorCode == 401 || apiErr.ErrorCode == 403 || apiErr.ErrorCode == 404) {
			return storage.SpamBanDenied
		}
		return ""
	}
	return storage.SpamBanApplied
}

// A resumed attempt checks for a completed ban or a newly protected target.
func (b *Bot) spamBanMemberState(ctx context.Context, chatID, userID int64) (banned, protected bool, err error) {
	if b.isOwner(userID) {
		return false, true, nil
	}
	member, err := b.api.GetChatMember(ctx, &telego.GetChatMemberParams{ChatID: tu.ID(chatID), UserID: userID})
	if err != nil {
		return false, false, err
	}
	status := member.MemberStatus()
	if status == telego.MemberStatusCreator || status == telego.MemberStatusAdministrator {
		return false, true, nil
	}
	ban, ok := member.(*telego.ChatMemberBanned)
	return ok && ban.UntilDate == 0, false, nil
}

func (b *Bot) retireSpamBanAdmission(ctx context.Context, chatID, userID int64) error {
	admission, found, err := b.db.GetPendingAdmission(ctx, chatID, userID)
	if err != nil || !found {
		return err
	}
	return b.retireBannedAdmission(ctx, admission)
}

func definitiveTelegramRejection(err error) bool {
	var apiErr *telegoapi.Error
	return !errors.Is(err, errBanUnconfirmed) && errors.As(err, &apiErr) &&
		apiErr.ErrorCode >= 400 && apiErr.ErrorCode < 500 && apiErr.ErrorCode != 408 && apiErr.ErrorCode != 429
}

func isFloodWait(err error) bool {
	var apiErr *telegoapi.Error
	return errors.As(err, &apiErr) && apiErr.ErrorCode == 429
}

func spamBanRetryAt(err error) (time.Time, bool) {
	if !isFloodWait(err) {
		return time.Time{}, false
	}
	delay, ok := retryAfterDelay(err)
	if !ok {
		delay = spamVerdictRetryInterval
	}
	return time.Now().Add(delay), true
}

func (b *Bot) deferSpamVerdict(ctx context.Context, id int64, cause error) bool {
	retryAt, ok := spamBanRetryAt(cause)
	if !ok {
		return false
	}
	if err := b.db.DeferSpamVerdict(ctx, id, retryAt); err != nil {
		b.log.Warn("save spam ban retry", "err", err, "id", id)
	}
	return true
}

func (b *Bot) finishSpamVoteMessage(ctx context.Context, v storage.SpamVerdict) {
	if v.BotMsgID <= 0 {
		return
	}
	if v.Outcome == storage.SpamBanDenied {
		text := "Вердикт принят. Забанить пользователя не удалось. Проверь права бота."
		_, err := b.api.EditMessageText(ctx, &telego.EditMessageTextParams{
			ChatID: tu.ID(v.ChatID), MessageID: v.BotMsgID, Text: text,
			ReplyMarkup: &telego.InlineKeyboardMarkup{InlineKeyboard: [][]telego.InlineKeyboardButton{}},
		})
		if err != nil && !isNotModified(err) {
			b.log.Warn("show refused spam verdict", "err", err, "chat", v.ChatID)
			if _, err := b.api.SendMessage(ctx, tu.Message(tu.ID(v.ChatID), text)); err != nil {
				b.log.Warn("send refused spam verdict", "err", err, "chat", v.ChatID)
			}
		}
		return
	}
	b.deleteSpamMessage(ctx, v.ChatID, v.BotMsgID)
}

// executeSpamBan исполняет «спам»-полвердикта: локальный перманентный бан
// с чисткой сообщений, гашение активных проверок цели, событие spamban,
// запись в глобальную базу спамеров. Путь прямого админского репорта.
// reason — причина события
// (vote:<ids> / "vote:"), why — человекочитаемое объяснение для лога.
// ID решения возвращается после подтверждённого бана или постановки повтора.
func (b *Bot) executeSpamBan(v storage.SpamVote, reason, why string) (banned bool, verdictID int64) {
	unlock, err := b.rights.lock(b.runCtx, v.ChatID, v.AuthorID, false)
	if err != nil {
		return false, 0
	}
	defer unlock()
	id, err := b.db.BeginDirectSpamDecision(b.runCtx, v, why, reason, b.isOwner(v.InitiatorID))
	if err != nil {
		b.log.Warn("save direct spam decision", "err", err, "chat", v.ChatID, "user", v.AuthorID)
		return false, 0
	}
	return b.applyDirectSpamBan(v, reason, why, id)
}

func (b *Bot) applyDirectSpamBan(v storage.SpamVote, reason, why string, id int64) (banned bool, verdictID int64) {
	if err := b.banRevokeWith(b.runCtx, v.ChatID, v.AuthorID, tgBackoffs, isFloodWait); err != nil {
		// Бан не прошёл (обычно нет прав): юзер остаётся в чате, поэтому
		// событие spamban не пишем, его приветствие и активные проверки
		// НЕ трогаем — капча/ожидание ответа продолжают жить, иначе
		// провал бана оставил бы его в капча-мьюте навсегда без шанса
		// на восстановление (pending-строки уже не спасти).
		b.log.Warn("spam ban", "err", err, "chat", v.ChatID, "user", v.AuthorID)
		if b.deferSpamVerdict(b.runCtx, id, err) || !definitiveTelegramRejection(err) {
			return false, id
		}
		if err := b.db.CancelSpamVerdict(b.runCtx, id); err != nil {
			b.log.Warn("close refused direct spam verdict", "err", err, "id", id)
			return false, id
		}
	} else {
		banned = true
		verdict := storage.SpamVerdict{ID: id, SpamVote: v, IsSpam: true, Why: why}
		if saved, err := b.db.RecordSpamOutcome(b.runCtx, verdict, storage.SpamBanApplied, time.Now(), reason); err != nil || !saved {
			b.log.Warn("record direct spam outcome", "err", err, "chat", v.ChatID, "user", v.AuthorID)
		} else {
			verdictID = id
		}
		if verdictID == 0 {
			b.cleanUpAppliedSpamBan(v)
		}
	}
	if verdictID == 0 {
		b.deleteSpamTarget(b.runCtx, v)
	}
	b.log.Info("spam verdict: ban", "chat", v.ChatID, "user", v.AuthorID,
		"banned", banned, "why", why)
	return banned, verdictID
}

func (b *Bot) cleanUpAppliedSpamBan(v storage.SpamVote) {
	b.supersedePunishment(b.runCtx, v.ChatID, v.AuthorID)
	// Revoke уже стёр все сообщения автора, включая наблюдаемый ответ
	// на приветствие. Метка «бот» ставится сразу после бана: окно до
	// пробы минимизировано, хотя и не закрыто атомарно (метка — отдельный
	// UPDATE после успешного API-вызова).
	b.markReplyWatchesDeletedByUser(v.ChatID, v.AuthorID, replyWatchDeletedBySpam)
	// Сам спам-бан завершает вход. Таймеры больше не исполняют проверку.
	b.cancelCaptchaSilent(v.ChatID, v.AuthorID)
	b.cancelReplyWait(v.ChatID, v.AuthorID)
	// Приветствие бота для этого юзера revoke не трогает — сносим сами.
	if msgID, ok, err := b.db.TakeGreetingMsg(b.runCtx, v.ChatID, v.AuthorID); err != nil {
		b.log.Warn("take greeting of banned user", "err", err, "chat", v.ChatID, "user", v.AuthorID)
	} else if ok {
		b.cleanupMessage(b.runCtx, v.ChatID, msgID, "delete greeting of banned user")
	}
}

func (b *Bot) deleteSpamTarget(ctx context.Context, v storage.SpamVote) {
	ids, err := v.SpamMessageIDs()
	if err != nil {
		b.log.Warn("read spam message IDs", "chat", v.ChatID, "err", err)
		ids = []int{v.TargetMsgID}
	}
	seen := make(map[int]bool)
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		if b.deleteSpamMessage(ctx, v.ChatID, id) {
			b.markReplyWatchDeletedByMessage(v.ChatID, id, replyWatchDeletedBySpam)
		}
	}
}

func (b *Bot) deleteSpamMessage(ctx context.Context, chatID int64, id int) bool {
	err := retryWithStop(ctx, tgBackoffs, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return b.deleteMessage(ctx, chatID, id)
	}, definitiveTelegramRejection)
	if isMissingDeleteTarget(err) {
		b.log.Info("spam message already absent", "chat", chatID, "message", id)
		return false
	}
	if err != nil {
		b.log.Warn("delete spam message", "err", err, "chat", chatID, "message", id)
		return false
	}
	b.log.Info("deleted spam message", "chat", chatID, "message", id)
	return true
}
