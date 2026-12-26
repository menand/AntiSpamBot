package bot

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/menand/AntiSpamBot/internal/storage"
)

// serviceableGroupChatsExcept — все обслуживаемые group/supergroup реестра,
// кроме исходного чата, для полного разбана.
func (b *Bot) serviceableGroupChatsExcept(originChatID int64) ([]storage.ChatInfo, error) {
	chats, err := b.db.ListChats(b.runCtx)
	if err != nil {
		return nil, err
	}
	out := make([]storage.ChatInfo, 0, len(chats))
	for _, c := range chats {
		if c.ChatID == originChatID || (c.Type != "group" && c.Type != "supergroup") {
			continue
		}
		allowed, err := b.chatServiceableChecked(b.runCtx, c.ChatID)
		if err != nil {
			return nil, err
		}
		if allowed {
			out = append(out, c)
		}
	}
	return out, nil
}

// banEverywhere обрабатывает только сохранённые цели, включая повтор после рестарта.
func (b *Bot) banEverywhere(ctx context.Context, v storage.SpamVerdict) ([]string, error) {
	targets, err := b.db.CrossBanTargets(ctx, v.ID)
	if err != nil {
		return nil, err
	}
	var pendingErr error
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if target.Status < storage.CrossBanSkipped {
			if err := b.reconcileCrossBan(ctx, v, target.ChatID); err != nil {
				pendingErr = errors.Join(pendingErr, fmt.Errorf("cross-ban in chat %d: %w", target.ChatID, err))
			}
		}
	}
	if pendingErr != nil {
		return nil, pendingErr
	}
	targets, err = b.db.CrossBanTargets(ctx, v.ID)
	if err != nil {
		return nil, err
	}
	var banned []string
	for _, target := range targets {
		if target.Status != storage.CrossBanApplied {
			continue
		}
		info, found, err := b.db.GetChat(ctx, target.ChatID)
		if err != nil {
			return nil, err
		}
		if found {
			banned = append(banned, chatLinkHTML(info))
		}
	}
	return banned, nil
}

func (b *Bot) reconcileCrossBan(ctx context.Context, v storage.SpamVerdict, chatID int64) error {
	userID := v.AuthorID
	unlock, err := b.rights.lock(ctx, chatID, userID, false)
	if err != nil {
		return err
	}
	defer unlock()
	live, exists, err := b.db.SpamVerdict(ctx, v.ID)
	if err != nil || !exists || live.ChatID != v.ChatID {
		return err
	}
	target, found, err := b.db.CrossBanTarget(ctx, v.ID, chatID)
	if err != nil || !found || target.Status >= storage.CrossBanSkipped {
		return err
	}
	for _, id := range []int64{v.ChatID, chatID} {
		allowed, err := b.chatServiceableChecked(ctx, id)
		if err != nil {
			return err
		}
		if !allowed || v.ChatID == chatID {
			return b.db.FinishCrossBan(ctx, v, chatID, storage.CrossBanSkipped)
		}
	}
	current, err := b.db.SpamBanStillCurrent(ctx, chatID, userID, v.ID)
	if err != nil {
		return err
	}
	// Пер-чатовое доверие защищает участника даже после ожидания очереди.
	trusted, err := b.db.IsTrusted(ctx, chatID, userID)
	if err != nil {
		return err
	}
	if !current || trusted || b.isOwner(userID) {
		return b.db.FinishCrossBan(ctx, v, chatID, storage.CrossBanSkipped)
	}
	if time.Now().UnixMilli() < target.RetryNotBefore {
		return nil
	}

	applied, protected, err := b.spamBanMemberState(ctx, chatID, userID)
	if err != nil {
		if retryAt, ok := spamBanRetryAt(err); ok {
			return b.db.DeferCrossBan(ctx, v.ID, chatID, retryAt)
		}
		if definitiveTelegramRejection(err) {
			return b.db.FinishCrossBan(ctx, v, chatID, storage.CrossBanSkipped)
		}
		return err
	}
	if protected || (applied && target.Status == storage.CrossBanPending) {
		return b.db.FinishCrossBan(ctx, v, chatID, storage.CrossBanSkipped)
	}
	if target.Status == storage.CrossBanPending {
		if started, err := b.db.StartCrossBan(ctx, v.ID, chatID); err != nil || !started {
			return err
		}
	}
	if !applied {
		if err := b.banRevokeWith(ctx, chatID, userID, []time.Duration{0}, nil); err != nil {
			if retryAt, ok := spamBanRetryAt(err); ok {
				return b.db.DeferCrossBan(ctx, v.ID, chatID, retryAt)
			}
			if definitiveTelegramRejection(err) {
				b.log.Warn("cross-chat ban rejected", "err", err, "chat", chatID, "user", userID)
				return b.db.FinishCrossBan(ctx, v, chatID, storage.CrossBanSkipped)
			}
			return err
		}
	}
	if err := b.retireSpamBanAdmission(ctx, chatID, userID); err != nil {
		return err
	}
	b.supersedePunishment(ctx, chatID, userID)
	b.markReplyWatchesDeletedByUser(chatID, userID, replyWatchDeletedBySpam)
	b.cancelCaptchaSilent(chatID, userID)
	b.cancelReplyWait(chatID, userID)
	return b.db.FinishCrossBan(ctx, v, chatID, storage.CrossBanApplied)
}
