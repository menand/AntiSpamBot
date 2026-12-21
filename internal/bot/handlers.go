package bot

import (
	"fmt"
	"html"
	"strings"

	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/storage"
)

// handleHelpCommand — /help: полный список ВСЕХ команд с пояснениями. В ЛС —
// helpText с кнопкой «Назад» (она отредактирует сообщение в главное меню —
// обычная editWithMenu-механика); в группе — прежняя всегда-эфемерная
// справка handleGroupHelpCommand.
func (b *Bot) handleHelpCommand(ctx *th.Context, message telego.Message) error {
	if message.Chat.Type != "private" {
		return b.handleGroupHelpCommand(ctx, message)
	}
	if _, err := b.sendScreen(ctx, message.Chat.ID, screenPanel, helpText, true, backKeyboard()); err != nil {
		b.log.Warn("help send", "err", err, "user", message.Chat.ID)
	}
	return nil
}

func (b *Bot) handlePrivateStart(ctx *th.Context, message telego.Message) error {
	if message.Chat.Type != "private" {
		// /start в группе молчит; /help живёт в своём handleHelpCommand.
		return nil
	}

	userID := int64(0)
	if message.From != nil {
		userID = message.From.ID
	}

	text := b.mainMenuText(userID)
	if message.From != nil {
		text += fmt.Sprintf("\n\n<i>Твой Telegram ID: <code>%d</code></i>", message.From.ID)
	}

	if _, err := b.sendScreen(ctx, message.Chat.ID, screenPanel, text, true, b.mainMenuKeyboard(userID)); err != nil {
		telegramErrorLog(b.log, err).Warn("start menu send", "user", userID)
	}
	// Владелец мог не получить ЛС-вопрос о pending-чате (закрытая личка на
	// момент добавления): его /start — единственная дверь, которая
	// открывается со стороны владельца. Переспрашиваем все ждущие чаты.
	// Гейт обязателен: /start в ЛС может послать кто угодно, а переспрос
	// рассылает кнопки appr: всем владельцам и раскрывает титулы
	// pending-чатов — чужакам туда хода нет.
	if b.isOwner(userID) {
		b.reAskOwnerApprovals(message.Chat.ID)
	}
	return nil
}

// reAskOwnerApprovals повторно рассылает вопросы по всем pending-чатам —
// выполняет обещание подсказки «напиши мне /start». Вызывается из
// handlePrivateStart ПОД гейтом isOwner: чужой /start не должен ни
// генерировать владельцам кнопки, ни видеть титулы ожидающих чатов.
func (b *Bot) reAskOwnerApprovals(dmChatID int64) {
	pending, err := b.db.PendingChats(b.runCtx)
	if err != nil {
		b.log.Warn("re-ask approvals: list pending", "err", err)
		return
	}
	for _, c := range pending {
		info := storage.ChatInfo{
			ChatID: c.ChatID, Title: c.Title, Type: c.Type, Username: c.Username,
		}
		adderLabel := "Кто добавил: неизвестно (повторный запрос по команде /start)"
		configured, delivered := b.sendOwnerApprovalPrompt(b.runCtx, c.ChatID, info, adderLabel)
		if configured && !delivered {
			// Личка по-прежнему закрыта — честно скажем об этом в ЛС-меню.
			if _, err := b.api.SendMessage(b.runCtx, tu.Message(tu.ID(dmChatID),
				fmt.Sprintf("🤖 Чат «%s» всё ещё ждёт подтверждения, но мне не удалось отправить запрос в этот диалог.",
					html.EscapeString(titleOrID(c))))); err != nil {
				telegramErrorLog(b.log, err).Warn("re-ask delivery notice", "chat", c.ChatID, "user", dmChatID)
			}
			continue
		}
		b.log.Info("approval prompt re-sent on start", "chat", c.ChatID)
	}
}

func mentionHTML(u telego.User) string {
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if name == "" {
		name = fmt.Sprintf("id%d", u.ID)
	}
	return fmt.Sprintf(`<a href="tg://user?id=%d">%s</a>`, u.ID, html.EscapeString(name))
}
