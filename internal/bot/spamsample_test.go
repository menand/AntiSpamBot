package bot

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"
)

func receiveSampleCard(t *testing.T, b *Bot, fc *fakeCaller, preview string) telego.CallbackQuery {
	t.Helper()
	select {
	case <-b.spamSampleWake:
	case <-time.After(time.Second):
		t.Fatal("missing prompt after ban")
	}
	b.sendPendingSpamSamples(b.runCtx)
	for _, raw := range fc.callBodies("sendMessage") {
		var m struct {
			ChatID int64                       `json:"chat_id"`
			Text   string                      `json:"text"`
			Markup telego.InlineKeyboardMarkup `json:"reply_markup"`
		}
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		if m.ChatID != 9 || !strings.Contains(m.Text, preview) || len(m.Markup.InlineKeyboard) == 0 {
			continue
		}
		row := m.Markup.InlineKeyboard[0]
		if len(row) != 2 || !strings.HasPrefix(row[0].CallbackData, "sample:y:") ||
			row[1].CallbackData != strings.Replace(row[0].CallbackData, ":y:", ":n:", 1) {
			t.Fatalf("invalid sample keyboard: %+v", row)
		}
		return telego.CallbackQuery{ID: "test", From: telego.User{ID: 9}, Data: row[0].CallbackData,
			Message: &telego.Message{MessageID: 555, Chat: telego.Chat{ID: 9, Type: telego.ChatTypePrivate}}}
	}
	t.Fatal("missing sample card")
	return telego.CallbackQuery{}
}

func TestSpamSampleOwnerCanDecline(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cfg.OwnerIDs = map[int64]struct{}{9: {}, 10: {}}
	fc.respSeq["getChatMember"] = []string{strings.Replace(goldenAdminJSON, `"id":9`, `"id":8`, 1), ""}
	cmd := reportCommand(8, &telego.User{ID: 777})
	cmd.ReplyToMessage.Text = "<test> & 👍"
	if err := b.handleSpamCommand(nil, cmd); err != nil {
		t.Fatal(err)
	}
	card := receiveSampleCard(t, b, fc, "&lt;test&gt; &amp; 👍")
	b.sendPendingSpamSamples(b.runCtx)
	if got := strings.Count(strings.Join(fc.callBodies("sendMessage"), ""), "sample:y:"); got != 2 {
		t.Fatalf("expected one prompt per owner, got %d", got)
	}
	click := func(id int64, chatType string, msgID int, data string) {
		t.Helper()
		q := card
		q.From.ID = id
		q.Data = data
		q.Message = &telego.Message{MessageID: msgID, Chat: telego.Chat{ID: id, Type: chatType}}
		if err := b.handleSpamSampleCallback(nil, q); err != nil {
			t.Fatal(err)
		}
	}
	click(9, "group", 555, card.Data)
	click(9, "private", 554, card.Data)
	click(11, "private", 555, card.Data)
	click(9, "private", 555, card.Data+":x")
	b.setApprovalCache(testChatID, false)
	click(9, "private", 555, card.Data)
	b.setApprovalCache(testChatID, true)
	if fc.callCount("editMessageText") != 0 {
		t.Fatal("unexpected decision on invalid callback")
	}
	click(9, "private", 555, strings.Replace(card.Data, ":y:", ":n:", 1))
	click(10, "private", 555, card.Data)
	if n := fc.callCount("editMessageText"); n != 2 {
		t.Fatalf("both cards should be closed exactly once, got %d", n)
	}
	if known, err := db.TrackSpamMessage(b.runCtx, -2, 99, 1, spamFingerprint(cmd.ReplyToMessage)); err != nil || known {
		t.Fatalf("declined sample caused autoban: %t %v", known, err)
	}
	if banned, err := db.IsSpamBanned(b.runCtx, 777); err != nil || !banned {
		t.Fatalf("decline canceled the ban: %t %v", banned, err)
	}
}

func TestSpamSampleStickerAndRetry(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cfg.OwnerIDs = map[int64]struct{}{9: {}}
	fc.respSeq["getChatMember"] = []string{strings.Replace(goldenAdminJSON, `"id":9`, `"id":8`, 1), ""}
	cmd := reportCommand(8, &telego.User{ID: 777})
	cmd.ReplyToMessage.Sticker = &telego.Sticker{FileID: "preview", FileUniqueID: "fingerprint"}
	fc.err["sendSticker"] = &telegoapi.Error{ErrorCode: 429, Parameters: &telegoapi.ResponseParameters{RetryAfter: 300}}
	if err := b.handleSpamCommand(nil, cmd); err != nil {
		t.Fatal(err)
	}
	b.sendPendingSpamSamples(b.runCtx)
	b.sendPendingSpamSamples(b.runCtx)
	if fc.callCount("sendSticker") != 1 || !strings.Contains(fc.callBodies("sendSticker")[0], "preview") {
		t.Fatal("sticker preview missing or retried before retry_after")
	}
	samples, err := db.DueSpamSamples(b.runCtx, testBotID, 9, time.Now().Add(6*time.Minute))
	if err != nil || len(samples) != 1 {
		t.Fatalf("failed delivery not retried: %+v %v", samples, err)
	}
	if known, err := db.TrackSpamMessage(b.runCtx, -2, 99, 1, spamFingerprint(cmd.ReplyToMessage)); err != nil || known {
		t.Fatal("failed delivery enabled autoban")
	}
}

func TestSpamSampleKeepsFullCaption(t *testing.T) {
	b, _, _ := newFlowBot(t)
	b.cfg.OwnerIDs = map[int64]struct{}{9: {}}
	m := &telego.Message{From: &telego.User{ID: 777}, Caption: strings.Repeat("я", 1500), CaptionEntities: []telego.MessageEntity{{URL: "https://example.org", Length: 1}}}
	var p samplePreview
	if err := json.Unmarshal([]byte(b.spamSamplePreview(m)), &p); err != nil || p.Original == nil || *p.Original != m.Caption || len(p.Links) != 1 || p.Links[0] != m.CaptionEntities[0].URL || strings.Contains(p.Text, m.Caption) {
		t.Fatalf("full caption or preview incorrect: %v", err)
	}
}
