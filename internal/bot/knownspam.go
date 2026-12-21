package bot

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	"github.com/mymmrac/telego"

	"github.com/menand/AntiSpamBot/internal/storage"
)

// Сравниваем исходное сообщение целиком, без цитаты, автора и обрезки для ИИ.
func spamFingerprint(m *telego.Message) string {
	text, entities := m.Text, m.Entities
	if text == "" {
		text, entities = m.Caption, m.CaptionEntities
	}
	var file string
	switch {
	case m.Animation != nil:
		file = m.Animation.FileUniqueID
	case m.LivePhoto != nil:
		file = m.LivePhoto.FileUniqueID
	case len(m.Photo) > 0:
		file = m.Photo[len(m.Photo)-1].FileUniqueID
	case m.Video != nil:
		file = m.Video.FileUniqueID
	case m.VideoNote != nil:
		file = m.VideoNote.FileUniqueID
	case m.Voice != nil:
		file = m.Voice.FileUniqueID
	case m.Sticker != nil:
		file = m.Sticker.FileUniqueID
	case m.Audio != nil:
		file = m.Audio.FileUniqueID
	case m.Document != nil:
		file = m.Document.FileUniqueID
	case m.Contact != nil:
		file = fmt.Sprintf("contact:%q:%q:%q:%q", m.Contact.PhoneNumber, m.Contact.FirstName, m.Contact.LastName, m.Contact.Vcard)
	case m.Poll != nil && m.Poll.ID != "":
		file = "poll:" + m.Poll.ID
	case m.Story != nil:
		file = fmt.Sprintf("story:%d:%d", m.Story.Chat.ID, m.Story.ID)
	}
	if file == "" && strings.TrimSpace(text) == "" {
		return ""
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%q %q", text, file)
	for _, e := range entities {
		if e.URL != "" {
			_, _ = fmt.Fprintf(h, " %d %d %q", e.Offset, e.Length, e.URL)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// До маршрутизации, чтобы команды, карантин и лимит проверок правок не обходили базу.
func (b *Bot) checkKnownSpam(m *telego.Message) bool {
	if m == nil || (m.Chat.Type != "group" && m.Chat.Type != "supergroup") || m.From == nil ||
		m.From.IsBot || m.From.ID == telegramServiceUserID || m.SenderChat != nil || m.IsAutomaticForward ||
		m.MessageID <= 0 || !messageHasUserContent(m) || b.isOwner(m.From.ID) || !b.chatServiceable(m.Chat.ID) {
		return false
	}
	chatID, userID := m.Chat.ID, m.From.ID
	known, err := b.db.TrackSpamMessage(b.runCtx, chatID, userID, m.MessageID, spamFingerprint(m))
	if err != nil {
		b.log.Warn("check confirmed spam", "err", err, "chat", chatID)
		return false
	}
	why := "точное совпадение с подтверждённым спамом"
	reason := "repeat"
	if !known {
		why = b.similarSpam(m)
		if why == "" {
			return false
		}
		reason = why
	}
	bannedAlready, protected, err := b.spamBanMemberState(b.runCtx, chatID, userID)
	if err != nil {
		b.log.Warn("verify confirmed spam author", "err", err, "chat", chatID)
		return false
	}
	if protected {
		return false
	}
	v := storage.SpamVote{
		ChatID: chatID, AuthorID: userID, BotMsgID: -int(userID),
		TargetMsgID: m.MessageID, Prob: 100, CreatedAt: time.Now(),
	}
	if bannedAlready {
		b.deleteSpamTarget(b.runCtx, v)
		return true
	}
	old, claimed, err := b.db.ClaimSpamReport(b.runCtx, &v)
	if err != nil {
		b.log.Warn("claim confirmed spam", "err", err, "chat", chatID)
		return false
	}
	if !claimed {
		b.deleteSpamMessage(b.runCtx, chatID, m.MessageID)
		return true
	}
	defer func() {
		if _, err := b.db.TakeSpamVote(b.runCtx, chatID, v.BotMsgID); err != nil {
			b.log.Warn("release confirmed spam", "err", err, "chat", chatID)
		}
	}()
	if old > 0 {
		b.deleteSpamMessage(b.runCtx, chatID, old)
	}
	banned, id := b.executeSpamBan(v, reason, why)
	b.notifyDirectSpamResult(v, banned, id, why)
	return true
}
