package bot

import (
	"context"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/storage"
)

// spamNotifyTargets — владельцы, включившие ЛС-уведомления о спаме. Один
// запрос на всех; пересечение с OWNER_IDS отсеивает строки бывших владельцев.
func (b *Bot) spamNotifyTargets(ctx context.Context) []int64 {
	ids, err := b.db.SpamNotifyOwners(ctx)
	if err != nil {
		b.log.Warn("spam notify owners", "err", err)
		return nil
	}
	var out []int64
	for _, id := range ids {
		if b.isOwner(id) {
			out = append(out, id)
		}
	}
	return out
}

// notifySpamSuspicion шлёт подписанным владельцам форвард подозрительного
// сообщения + карточку. source — кто поднял подозрение («🤖 ИИ-антиспам» или
// «🚩 Жалоба от …», содержит пользовательские имена — потому экранируется).
// Best effort: ошибки только в Warn.
func (b *Bot) notifySpamSuspicion(message telego.Message, source string, botMsgID int) {
	targets := b.spamNotifyTargets(b.runCtx)
	if len(targets) == 0 {
		return
	}
	chatID := message.Chat.ID
	baseInfo := fmt.Sprintf("🚨 %s — подозрение на спам в %s",
		html.EscapeString(source),
		chatLinkHTML(storage.ChatInfo{
			ChatID:   chatID,
			Title:    message.Chat.Title,
			Username: message.Chat.Username,
		}))
	var authorInfo string
	var keyboard *telego.InlineKeyboardMarkup
	if botMsgID > 0 {
		keyboard = spamVoteKeyboard(botMsgID)
	} else {
		authorInfo = "Автор: " + html.EscapeString(userLabel(*message.From))
	}
	// Уведомление о добавлении нельзя переслать как сообщение спамера.
	if len(message.NewChatMembers) == 1 && message.NewChatMembers[0].IsBot {
		info := baseInfo + "\nДобавленный бот: " + mentionHTML(message.NewChatMembers[0])
		for _, ownerID := range targets {
			if card := b.sendNotificationOne(b.runCtx, ownerID, info, "notify bot spam report", keyboard); card != nil && botMsgID > 0 {
				b.linkOwnerDMSource(ownerID, card.MessageID, chatID, threadOf(message), message.MessageID, false)
			}
		}
		return
	}

	// Текст сообщения для фоллбека, если пересылка запрещена
	msgText := message.Text
	if msgText == "" {
		msgText = message.Caption
	}

	threadID := threadOf(message)
	original := spamFingerprint(&message)
	for _, ownerID := range targets {
		sent, forwardErr := b.api.ForwardMessage(b.runCtx, &telego.ForwardMessageParams{
			ChatID:     tu.ID(ownerID),
			FromChatID: tu.ID(chatID),
			MessageID:  message.MessageID,
		})
		info := baseInfo
		var forwarded string
		if forwardErr == nil && sent != nil {
			forwarded = spamFingerprint(sent)
			// Ответ реплаем на форвард = ответ на сообщение нарушителя.
			b.linkOwnerDMSource(ownerID, sent.MessageID, chatID, threadID, message.MessageID, true)
		}
		// Владелец голосует по пересылке, которая могла измениться после отправки плашки.
		if botMsgID > 0 && forwarded != original {
			if err := b.db.MarkSpamEdit(b.runCtx, chatID, message.MessageID, forwarded); err != nil {
				b.log.Warn("mark unverified spam forward", "err", err, "chat", chatID)
				keyboard = nil
			}
		}
		if authorInfo == "" {
			ctx, cancel := context.WithTimeout(b.runCtx, 5*time.Second)
			authorInfo = renderUserInfoCard(b.buildUserInfoCard(ctx, chatID, *message.From)) +
				b.otherUserChatsInfo(ctx, chatID, message.From.ID)
			cancel()
		}
		details := "\n\n" + authorInfo + ownerDMReplyHint
		if forwardErr != nil {
			b.log.Warn("forward spam suspicion", "err", forwardErr, "owner", ownerID)
			info += "\n\n🔒 <b>Защищённый контент</b> (пересылка запрещена)"
			switch {
			case msgText == "":
				info += ". Текста нет."
			case utf16Units(info+details+msgText)+2 <= ownerDMMessageLimit:
				info += ":\n" + html.EscapeString(msgText)
			default:
				// Текст Telegram уже ограничил при отправке оригинала.
				copied, err := b.api.SendMessage(b.runCtx, tu.Message(tu.ID(ownerID), msgText).
					WithLinkPreviewOptions(&telego.LinkPreviewOptions{IsDisabled: true}))
				if err != nil {
					b.log.Warn("send spam suspicion text", "err", err, "owner", ownerID)
					info += ". Не удалось прислать текст."
				} else if copied != nil {
					info += ". Текст в предыдущем сообщении."
					b.linkOwnerDMSource(ownerID, copied.MessageID, chatID, threadID, message.MessageID, false)
				}
			}
		}
		info += details
		if card := b.sendNotificationOne(b.runCtx, ownerID, info, "notify spam suspicion", keyboard); card != nil {
			// Карточка тоже пригодна для ответа (без частичной цитаты).
			b.linkOwnerDMSource(ownerID, card.MessageID, chatID, threadID, message.MessageID, false)
		}
	}
}

// notifySpamVerdict шлёт подписанным владельцам итог голосования: кто решил,
// раскладку голосов по именам и список чатов, где спамер добанен.
// banned — удался ли локальный бан: вердикт без исполнения честно помечается,
// иначе владельцы получают «забанен» ровно в том случае, где нужно бежать
// проверять права.
func (b *Bot) notifySpamVerdict(targets []int64, v storage.SpamVote, spam, banned bool, why string,
	ballots []storage.Ballot, alsoBanned []string) {
	if len(targets) == 0 {
		return
	}
	ids := []int64{v.AuthorID}
	for _, bl := range ballots {
		ids = append(ids, bl.VoterID)
	}
	infos, err := b.db.GetUserInfos(b.runCtx, ids)
	if err != nil {
		b.log.Warn("verdict notify: user infos", "err", err)
		infos = map[int64]storage.UserInfo{}
	}

	var sb strings.Builder
	greetingSpam := v.TargetMsgID == 0 && v.InitiatorID != 0 && spam
	switch {
	case greetingSpam:
		sb.WriteString("🚫 Вердикт: <b>решение админа</b>")
	case v.TargetMsgID == 0 && spam:
		sb.WriteString("⚖️ Вердикт: <b>спам-профиль</b>")
	case v.TargetMsgID == 0:
		sb.WriteString("⚖️ Вердикт: <b>профиль оставлен</b>")
	case spam:
		sb.WriteString("⚖️ Вердикт: <b>спам</b>")
	default:
		sb.WriteString("⚖️ Вердикт: <b>не спам</b>")
	}
	switch {
	case !spam:
	case banned:
		if v.TargetMsgID == 0 {
			sb.WriteString(", участник забанен")
		} else {
			sb.WriteString(", автор забанен")
		}
	default:
		sb.WriteString(", но забанить не удалось — проверь права бота в чате")
	}
	fmt.Fprintf(&sb, "\nЧат: %s", b.chatLink(b.runCtx, v.ChatID))
	author := mentionWithUsername(infos, v.AuthorID)
	if greetingSpam {
		fmt.Fprintf(&sb, "\nНовичок: %s\nРешение: %s нажал(а) «Спам» под приветствием.", author, html.EscapeString(why))
		sb.WriteString("\nНа момент нажатия кнопки ответ новичка ещё не был засчитан. Конкретное сообщение не отмечалось как спам.")
	} else {
		fmt.Fprintf(&sb, "\nАвтор: %s\nРешение: %s", author, html.EscapeString(why))
	}
	var yes, no []string
	for _, bl := range ballots {
		if bl.IsSpam {
			yes = append(yes, mentionWithUsername(infos, bl.VoterID))
		} else {
			no = append(no, mentionWithUsername(infos, bl.VoterID))
		}
	}
	if len(yes) > 0 {
		sb.WriteString("\nЗа спам: " + strings.Join(yes, ", "))
	}
	if len(no) > 0 {
		sb.WriteString("\nПротив: " + strings.Join(no, ", "))
	}
	if len(alsoBanned) > 0 {
		// Элементы — готовый HTML из chatLinkHTML, не экранировать повторно.
		sb.WriteString("\nБан также действует в следующих чатах: " + strings.Join(alsoBanned, ", "))
	}
	text := sb.String()
	for _, ownerID := range targets {
		if _, err := b.api.SendMessage(b.runCtx, tu.Message(tu.ID(ownerID), text).
			WithParseMode(telego.ModeHTML).
			WithLinkPreviewOptions(&telego.LinkPreviewOptions{IsDisabled: true})); err != nil {
			b.log.Warn("notify spam verdict", "err", err, "owner", ownerID)
		}
	}
}
