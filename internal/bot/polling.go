package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
)

const (
	pollTimeout = 30
	pollRetry   = 2 * time.Second
)

type chatDeparture struct {
	ids     []int
	rejoins []telego.Update
	retryAt time.Time
}

// До успешной очистки не применяем вход поверх старого одобрения.
// Маркеры выхода гасим перед входом, чтобы рестарт не удалил новый чат.
func (b *Bot) finishDeparture(ctx context.Context, routes *th.HandlerGroup, chatID int64, d *chatDeparture, migrating bool) bool {
	if !migrating && len(d.ids) > 0 {
		if time.Now().Before(d.retryAt) {
			return false
		}
		if err := b.dropChat(ctx, chatID, "bot left/kicked"); err != nil {
			b.log.Warn("defer chat cleanup", "err", err, "chat", chatID)
			d.retryAt = time.Now().Add(pollRetry)
			return false
		}
	}
	for _, id := range d.ids {
		b.markPolledUpdateHandled(ctx, id, 0)
	}
	for _, u := range d.rejoins {
		if migrating {
			b.markPolledUpdateHandled(ctx, u.UpdateID, 0)
		} else {
			b.handlePolledUpdate(ctx, routes, u)
		}
	}
	return true
}

// Telegram confirms the current batch on the next call with a higher offset.
// Keep that call behind the handlers, so a crash can replay an unfinished batch.
func (b *Bot) pollUpdates(ctx context.Context, routes *th.HandlerGroup, polled func()) error {
	handled, departures, err := b.db.HandledTelegramUpdates(ctx, b.me.ID)
	if err != nil {
		return fmt.Errorf("load completed Telegram updates: %w", err)
	}
	saved, err := b.db.TelegramRejoins(ctx, b.me.ID)
	if err != nil {
		return fmt.Errorf("load deferred chat rejoins: %w", err)
	}
	pending := make(map[int64]*chatDeparture)
	queue := func(chatID int64) *chatDeparture {
		if pending[chatID] == nil {
			pending[chatID] = &chatDeparture{}
			b.setApprovalCache(chatID, false)
		}
		return pending[chatID]
	}
	for _, id := range slices.Sorted(maps.Keys(departures)) {
		d := queue(departures[id])
		d.ids = append(d.ids, id)
	}
	for _, id := range slices.Sorted(maps.Keys(saved)) {
		var member telego.ChatMemberUpdated
		if err := json.Unmarshal(saved[id], &member); err != nil {
			return fmt.Errorf("decode deferred chat rejoin %d: %w", id, err)
		}
		d := queue(member.Chat.ID)
		d.rejoins = append(d.rejoins, telego.Update{UpdateID: id, MyChatMember: &member})
	}
	params := telego.GetUpdatesParams{
		Timeout:        pollTimeout,
		AllowedUpdates: []string{"message", "edited_message", "callback_query", "chat_member", "my_chat_member"},
	}
	if len(b.restoredTimers) > 0 || len(pending) > 0 {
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
		// Сигнал об уходе бота из basic-группы не должен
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

		// При переносе группа может отправить left последним в предыдущей пачке.
		finished := false
		for chatID, d := range pending {
			if len(updates) > 0 && len(d.ids) > 0 && updates[0].UpdateID <= d.ids[len(d.ids)-1] {
				continue
			}
			if b.finishDeparture(ctx, routes, chatID, d, migratingChats[chatID]) {
				delete(pending, chatID)
				finished = true
			}
		}
		if params.Offset > 0 || (len(updates) == 0 && (len(handled) > 0 || finished)) {
			if err := b.db.ForgetConfirmedTelegramUpdates(ctx, b.me.ID, params.Offset); err != nil {
				b.log.Warn("forget confirmed Telegram updates", "err", err)
			}
			for id := range handled {
				if params.Offset == 0 || id < params.Offset {
					delete(handled, id)
				}
			}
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
			// Отмечаем правку до запуска следующих голосов из этой же пачки.
			if m := update.EditedMessage; m != nil && m.MessageID > 0 && (m.Chat.Type == "group" || m.Chat.Type == "supergroup") {
				fingerprint := spamFingerprint(m)
				for ctx.Err() == nil {
					if err := b.db.MarkSpamEdit(ctx, m.Chat.ID, m.MessageID, fingerprint); err == nil {
						break
					} else {
						b.log.Warn("mark edited spam sample", "err", err, "chat", m.Chat.ID)
					}
					_ = sleepCtx(ctx, pollRetry)
				}
			}
			if membership := update.MyChatMember; membership != nil {
				before, migrating := migratingChats[membership.Chat.ID]
				if migrating && (!before || departedChat(membership.NewChatMember)) {
					b.markPolledUpdateHandled(ctx, update.UpdateID, 0)
					continue
				}
				handlers.Wait()
				chatID := membership.Chat.ID
				if departedChat(membership.NewChatMember) {
					b.invalidateAdminCache(chatID, b.me.ID)
					d := queue(chatID)
					// Новый выход отменяет ещё не обработанный повторный вход.
					for _, u := range d.rejoins {
						b.markPolledUpdateHandled(ctx, u.UpdateID, 0)
					}
					d.rejoins = nil
					d.ids = append(d.ids, update.UpdateID)
					b.markPolledUpdateHandled(ctx, update.UpdateID, chatID)
					if membership.Chat.Type != "group" && b.finishDeparture(ctx, routes, chatID, d, false) {
						delete(pending, chatID)
					}
					continue
				}
				if d := pending[chatID]; d != nil && !b.finishDeparture(ctx, routes, chatID, d, false) {
					member := *membership
					member.InviteLink = nil
					data, err := json.Marshal(member)
					if err != nil {
						return fmt.Errorf("encode deferred chat rejoin: %w", err)
					}
					if err := b.db.DeferTelegramRejoin(ctx, b.me.ID, update.UpdateID, data); err != nil {
						return fmt.Errorf("save deferred chat rejoin: %w", err)
					}
					d.rejoins = append(d.rejoins, update)
					continue
				}
				delete(pending, chatID)
				b.handlePolledUpdate(ctx, routes, update)
				continue
			}
			if m := update.ChatMember; m != nil && m.NewChatMember != nil && m.NewChatMember.MemberStatus() == telego.MemberStatusBanned {
				handlers.Wait()
				b.handlePolledUpdate(ctx, routes, update)
				continue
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
		}
		params.Timeout = pollTimeout
		for _, d := range pending {
			if d.retryAt.IsZero() {
				params.Timeout = 0 // проверить перенос группы в следующей пачке
				break
			}
			params.Timeout = int(pollRetry / time.Second)
		}
		if len(b.restoredTimers) > 0 {
			params.Timeout = 0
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
	b.markPolledUpdateHandled(ctx, update.UpdateID, 0)
}

func (b *Bot) markPolledUpdateHandled(ctx context.Context, updateID int, departedChatID int64) {
	for ctx.Err() == nil {
		err := b.db.MarkTelegramUpdateHandled(ctx, b.me.ID, updateID, departedChatID)
		if err == nil {
			return
		}
		b.log.Warn("save completed Telegram update", "update", updateID, "err", err)
		_ = sleepCtx(ctx, pollRetry)
	}
}
