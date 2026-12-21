package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/storage"
)

// Telegram удаляет оригинал при бане. Сохраняем превью той же версии, что и отпечаток.
type samplePreview struct {
	Original *string
	Links    []string
	Kind     string
	Text     string
	Photo    string
	Sticker  string
}

func (b *Bot) spamSamplePreview(m *telego.Message) string {
	if len(b.cfg.OwnerIDs) == 0 || m.From == nil || (b.me != nil && m.From.ID == b.me.ID) {
		return ""
	}
	text, entities := m.Text, m.Entities
	if text == "" {
		text, entities = m.Caption, m.CaptionEntities
	}
	var links []string
	for _, e := range entities {
		if e.URL != "" {
			links = append(links, e.URL)
		}
	}
	p := samplePreview{Original: &text, Links: links, Kind: attachmentKindRU(*m), Text: truncateLabel(text, 1100)}
	if len(links) > 0 {
		p.Text += "\nСкрытые ссылки: " + truncateLabel(strings.Join(links, ", "), 400)
	}
	if kind := p.Kind; kind != "" {
		p.Text = "Вложение: " + kind + "\n" + p.Text
	}
	if !m.HasProtectedContent {
		switch {
		case m.Sticker != nil:
			p.Sticker = m.Sticker.FileID
		case len(m.Photo) > 0:
			p.Photo = m.Photo[len(m.Photo)-1].FileID
		}
	}
	data, _ := json.Marshal(p)
	return string(data)
}

// Один отправитель на бота. Сигнал ускоряет доставку, после перезапуска
// или сбоя Telegram восстанавливаем неотправленные карточки из SQLite.
func (b *Bot) spamSampleLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		b.sendPendingSpamSamples(ctx)
		select {
		case <-ctx.Done():
			return
		case <-b.spamSampleWake:
		case <-ticker.C:
		}
	}
}

func (b *Bot) sendPendingSpamSamples(ctx context.Context) {
	now := time.Now()
	if err := b.db.PruneSpamSamples(ctx, now); err != nil {
		b.log.Warn("prune spam samples", "err", err)
		return
	}
	for ownerID := range b.cfg.OwnerIDs {
		if ownerID <= 0 {
			continue
		}
		samples, err := b.db.DueSpamSamples(ctx, b.me.ID, ownerID, now)
		if err != nil {
			b.log.Warn("list spam samples", "err", err)
			continue
		}
		for _, sample := range samples {
			if ctx.Err() != nil {
				return
			}
			if !b.chatServiceable(sample.ChatID) {
				continue
			}
			card := storage.SpamSampleCard{OwnerID: ownerID}
			var retry time.Time
			msg, err := b.sendSpamSample(ctx, ownerID, sample)
			if err != nil || msg == nil || msg.MessageID <= 0 {
				delay := time.Minute
				if wait, ok := retryAfterDelay(err); ok {
					delay = max(delay, wait)
				} else if definitiveTelegramRejection(err) {
					delay = 24 * time.Hour
				}
				retry = time.Now().Add(delay + time.Second)
				b.log.Warn("send spam sample", "err", err, "id", sample.ID)
			} else {
				card.MessageID = msg.MessageID
			}
			saved, err := b.db.SaveSpamSampleCard(ctx, sample.ID, b.me.ID, card, retry)
			if err != nil {
				b.log.Warn("save spam sample card", "err", err, "id", sample.ID)
			} else if !saved && card.MessageID > 0 {
				b.closeSpamSampleCard(ctx, card, "Заявка уже закрыта.")
			}
		}
	}
}

func (b *Bot) sendSpamSample(ctx context.Context, ownerID int64, sample storage.SpamSample) (*telego.Message, error) {
	var p samplePreview
	if json.Unmarshal([]byte(sample.Preview), &p) != nil || p.Text == "" {
		p.Text = "Предпросмотр недоступен."
	}
	var media *telego.Message
	var err error
	switch {
	case p.Sticker != "":
		media, err = b.api.SendSticker(ctx, tu.Sticker(tu.ID(ownerID), tu.FileFromID(p.Sticker)).WithProtectContent())
	case p.Photo != "":
		media, err = b.api.SendPhoto(ctx, tu.Photo(tu.ID(ownerID), tu.FileFromID(p.Photo)).WithProtectContent())
	}
	if err != nil {
		if !definitiveTelegramRejection(err) {
			return nil, err
		}
		p.Text += "\nВложение недоступно."
	}
	infos, _ := b.db.GetUserInfos(ctx, []int64{sample.AuthorID})
	text := fmt.Sprintf("<b>Добавить сообщение в базу спама?</b>\nЧат: %s\nАвтор: %s\n\n<pre>%s</pre>\n\n"+
		"Автор уже забанен. Если добавить образец, бот будет банить за точные повторы во всех чатах и за похожий спам там, где это включено.",
		b.chatLink(ctx, sample.ChatID), mentionOrID(infos, sample.AuthorID), html.EscapeString(p.Text))
	id := strconv.FormatInt(sample.ID, 10)
	kb := tu.InlineKeyboard(tu.InlineKeyboardRow(
		tu.InlineKeyboardButton(truncateLabelWidth("✅ Добавить", labelBudget(2))).WithCallbackData("sample:y:"+id),
		tu.InlineKeyboardButton(truncateLabelWidth("Не добавлять", labelBudget(2))).WithCallbackData("sample:n:"+id)))
	params := tu.Message(tu.ID(ownerID), text).WithParseMode(telego.ModeHTML).WithReplyMarkup(kb).
		WithProtectContent().WithLinkPreviewOptions(&telego.LinkPreviewOptions{IsDisabled: true})
	if media != nil {
		params.WithReplyParameters(&telego.ReplyParameters{MessageID: media.MessageID, AllowSendingWithoutReply: true})
	}
	return b.api.SendMessage(ctx, params)
}

func parseSpamSampleCallback(data string) (int64, bool, bool) {
	parts := strings.Split(data, ":")
	if len(parts) != 3 || parts[0] != "sample" || (parts[1] != "y" && parts[1] != "n") {
		return 0, false, false
	}
	id, err := strconv.ParseInt(parts[2], 10, 64)
	return id, parts[1] == "y", err == nil && id > 0 && strconv.FormatInt(id, 10) == parts[2]
}

func (b *Bot) handleSpamSampleCallback(ctx *th.Context, q telego.CallbackQuery) error {
	answer := func(text string) {
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(q.ID).WithText(text))
	}
	if q.Message == nil || b.me == nil || !b.isOwner(q.From.ID) || !isOwnPrivateChat(q.Message.GetChat(), q.From.ID) {
		answer("Решение доступно владельцу бота в ЛС.")
		return nil
	}
	id, approve, ok := parseSpamSampleCallback(q.Data)
	if !ok {
		answer("Некорректная кнопка.")
		return nil
	}
	chatID, err := b.db.SpamSampleChat(b.runCtx, id)
	if err != nil {
		return err
	}
	if chatID == 0 {
		answer("Заявка уже закрыта.")
		return nil
	}
	allowed, err := b.chatServiceableChecked(b.runCtx, chatID)
	if err != nil {
		return err
	}
	if !allowed {
		answer("Заявка закрыта или чат недоступен.")
		return nil
	}
	source := storage.SpamSampleCard{OwnerID: q.From.ID, MessageID: q.Message.GetMessageID()}
	cards, err := b.db.DecideSpamSample(b.runCtx, id, chatID, b.me.ID, source, approve)
	if err != nil {
		return err
	}
	if len(cards) == 0 {
		answer("Заявка уже закрыта или карточка недействительна.")
		return nil
	}
	result := "Образец не добавлен. Бан автора сохранён."
	if approve {
		result = "Образец добавлен в базу спама."
	}
	answer(result)
	for _, card := range cards {
		if b.isOwner(card.OwnerID) {
			b.closeSpamSampleCard(b.runCtx, card, result)
		}
	}
	return nil
}

func (b *Bot) closeSpamSampleCard(ctx context.Context, card storage.SpamSampleCard, result string) {
	if _, err := b.api.EditMessageText(ctx, &telego.EditMessageTextParams{
		ChatID: tu.ID(card.OwnerID), MessageID: card.MessageID, Text: result, ReplyMarkup: emptyKeyboard(),
	}); err != nil && !isNotModified(err) {
		b.log.Warn("close spam sample card", "err", err)
	}
}
