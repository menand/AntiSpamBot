package bot

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
)

const (
	pollTimeout = 30
	pollRetry   = 2 * time.Second
)

// Telegram confirms the current batch on the next call with a higher offset.
// Keep that call behind the handlers, so a crash can replay an unfinished batch.
func (b *Bot) pollUpdates(ctx context.Context, routes *th.HandlerGroup, polled func()) error {
	handled, err := b.db.HandledTelegramUpdates(ctx, b.me.ID)
	if err != nil {
		return fmt.Errorf("load completed Telegram updates: %w", err)
	}
	params := telego.GetUpdatesParams{
		Timeout:        pollTimeout,
		AllowedUpdates: []string{"message", "edited_message", "callback_query", "chat_member", "my_chat_member"},
	}
	if len(b.restoredTimers) > 0 {
		params.Timeout = 0
	}
	for ctx.Err() == nil {
		request, cancel := context.WithTimeout(ctx, (pollTimeout+10)*time.Second)
		updates, err := b.api.GetUpdates(request, &params)
		cancel()
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			b.log.Warn("get updates", "err", err)
			delay := pollRetry
			if retryAfter, ok := retryAfterDelay(err); ok {
				delay = max(delay, retryAfter)
			}
			_ = sleepCtx(ctx, delay)
			continue
		}
		polled()
		if params.Offset > 0 || (len(updates) == 0 && len(handled) > 0) {
			if err := b.db.ForgetConfirmedTelegramUpdates(ctx, b.me.ID, params.Offset); err != nil {
				b.log.Warn("forget confirmed Telegram updates", "err", err)
			}
			for id := range handled {
				if params.Offset == 0 || id < params.Offset {
					delete(handled, id)
				}
			}
		}

		// Сигнал об уходе бота из basic-группы в той же пачке не должен
		// стереть её реестр перед переносом.
		var migratingChats map[int64]bool
		for _, update := range updates {
			oldID := migrationSource(update.Message)
			if oldID == 0 {
				continue
			}
			if migratingChats == nil {
				migratingChats = make(map[int64]bool)
			}
			migratingChats[oldID] = true
		}

		var handlers sync.WaitGroup
		for _, update := range updates {
			// Старые сообщения должны успеть записаться до переноса.
			// Новые обработчики увидят одобрение и настройки после него.
			if oldID := migrationSource(update.Message); oldID != 0 {
				handlers.Wait()
				if !handled[update.UpdateID] {
					b.handlePolledUpdate(ctx, routes, update)
				}
				migratingChats[oldID] = false
				continue
			}
			if handled[update.UpdateID] {
				continue
			}
			if membership := update.MyChatMember; membership != nil {
				before, migrating := migratingChats[membership.Chat.ID]
				if migrating && (!before || departedChat(membership.NewChatMember)) {
					b.markPolledUpdateHandled(ctx, update.UpdateID)
					continue
				}
			}
			handlers.Add(1)
			b.goSafe("handleUpdate", func() {
				defer handlers.Done()
				b.handlePolledUpdate(ctx, routes, update)
			})
		}
		handlers.Wait()
		if len(b.restoredTimers) > 0 && len(updates) < 100 && ctx.Err() == nil {
			b.startRestoredTimers()
			params.Timeout = pollTimeout
		}

		// An empty successful response has already confirmed the previous batch.
		// Clear the offset so Telegram can choose a fresh update ID after a long idle.
		params.Offset = 0
		for _, update := range updates {
			params.Offset = max(params.Offset, update.UpdateID+1)
		}
	}
	return nil //nolint:nilerr // cancellation is normal during shutdown
}

func departedChat(member telego.ChatMember) bool {
	if member == nil {
		return false
	}
	status := member.MemberStatus()
	return status == telego.MemberStatusLeft || status == telego.MemberStatusBanned
}

func migrationSource(message *telego.Message) int64 {
	if message == nil {
		return 0
	}
	if message.MigrateToChatID != 0 {
		return message.Chat.ID
	}
	return message.MigrateFromChatID
}

func (b *Bot) handlePolledUpdate(ctx context.Context, routes *th.HandlerGroup, update telego.Update) {
	for ctx.Err() == nil {
		err := routes.HandleUpdate(ctx, b.api, update)
		if err == nil {
			break
		}
		b.log.Warn("handle update", "update", update.UpdateID, "err", err)
		_ = sleepCtx(ctx, pollRetry)
	}
	b.markPolledUpdateHandled(ctx, update.UpdateID)
}

func (b *Bot) markPolledUpdateHandled(ctx context.Context, updateID int) {
	for ctx.Err() == nil {
		err := b.db.MarkTelegramUpdateHandled(ctx, b.me.ID, updateID)
		if err == nil {
			return
		}
		b.log.Warn("save completed Telegram update", "update", updateID, "err", err)
		_ = sleepCtx(ctx, pollRetry)
	}
}
