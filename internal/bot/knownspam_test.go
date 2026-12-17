package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"

	"github.com/menand/AntiSpamBot/internal/storage"
)

func TestConfirmedSpamFollowupsAndAutoban(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cfg.OwnerIDs = map[int64]struct{}{9: {}}
	m := telego.Message{Chat: telego.Chat{ID: testChatID, Type: "supergroup"}, From: &telego.User{ID: testUserID}, MessageID: 101, Text: "тестовое предложение"}
	v := storage.SpamVote{ChatID: testChatID, AuthorID: testUserID, BotMsgID: 102, TargetMsgID: 101, Fingerprint: spamFingerprint(&m), SamplePreview: b.spamSamplePreview(&m), CreatedAt: time.Now()}
	if err := db.PutSpamVote(b.runCtx, v); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{103, 103, 104} {
		m.MessageID = id
		if id == 104 {
			m.Text = "другой текст"
		}
		if b.checkKnownSpam(&m) {
			t.Fatal("unconfirmed match")
		}
	}
	m.From = &telego.User{ID: 777}
	m.MessageID = 105
	if b.checkKnownSpam(&m) {
		t.Fatal("other author")
	}
	if ok, err := b.acceptSpamVerdict(v, func(int, int) (bool, string, bool) { return true, "test", true }); err != nil || !ok {
		t.Fatalf("accept: %v %v", ok, err)
	}
	deleted := strings.Join(fc.callBodies("deleteMessage"), " ")
	for _, id := range []string{"101", "102", "103", "104"} {
		if strings.Count(deleted, `"message_id":`+id) != 1 {
			t.Fatalf("missing or duplicate %s: %s", id, deleted)
		}
	}
	if strings.Contains(deleted, "105") || b.checkKnownSpam(&m) {
		t.Fatal("unconfirmed follow-up learned or unrelated message removed")
	}
	m.Text = "тестовое предложение"
	if b.checkKnownSpam(&m) {
		t.Fatal("vote enabled autoban without owner approval")
	}
	card := receiveSampleCard(t, b, fc, "тестовое предложение")
	if err := b.handleSpamSampleCallback(nil, card); err != nil {
		t.Fatal(err)
	}
	if !b.checkKnownSpam(&m) {
		t.Fatal("known spam missed with AI disabled")
	}
	if banned, err := db.IsSpamBanned(b.runCtx, 777); err != nil || !banned || fc.callCount("sendMessage") != 1 {
		t.Fatalf("expected instant ban without vote: %v %v %v", banned, err, fc.callList())
	}
}

func TestKnownSpamGoldenReportAndProtection(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cfg.OwnerIDs = map[int64]struct{}{9: {}}
	cmd := reportCommand(9, &telego.User{ID: 777})
	cmd.ReplyToMessage.Text = "проверка скрытой ссылки"
	cmd.ReplyToMessage.Entities = []telego.MessageEntity{{Type: "text_link", URL: "https://example.org", Length: 8}}
	if err := b.handleSpamCommand(nil, cmd); err != nil {
		t.Fatal(err)
	}
	m := *cmd.ReplyToMessage
	m.Chat = cmd.Chat
	m.MessageID = 50
	m.From = &telego.User{ID: 888}
	if b.checkKnownSpam(&m) {
		t.Fatal("direct report enabled autoban without owner approval")
	}
	card := receiveSampleCard(t, b, fc, "https://example.org")
	if err := b.handleSpamSampleCallback(nil, card); err != nil {
		t.Fatal(err)
	}
	m.From = cmd.From
	if b.checkKnownSpam(&m) {
		t.Fatal("owner targeted")
	}
	m.From = &telego.User{ID: 888}
	fc.respSeq["getChatMember"] = []string{goldenAdminJSON, ""}
	if b.checkKnownSpam(&m) {
		t.Fatal("admin targeted")
	}
	fc.errSeq["getChatMember"] = []*telegoapi.Error{{ErrorCode: 403}}
	if b.checkKnownSpam(&m) {
		t.Fatal("unknown rights targeted")
	}
	m.Entities = nil
	if b.checkKnownSpam(&m) {
		t.Fatal("different link matched")
	}
	m.Entities = cmd.ReplyToMessage.Entities
	if !b.checkKnownSpam(&m) || fc.callCount("banChatMember") != 2 {
		t.Fatalf("missing direct match: %v", fc.callList())
	}
}

func TestDeleteSpamRetry(t *testing.T) {
	b, _, fc := newFlowBot(t)
	fc.errSeq["deleteMessage"] = []*telegoapi.Error{{ErrorCode: 503}, nil, {ErrorCode: 400, Description: "Bad Request: message to delete not found"}, {ErrorCode: 403}}
	if !b.deleteSpamMessage(b.runCtx, testChatID, 1) || b.deleteSpamMessage(b.runCtx, testChatID, 2) || b.deleteSpamMessage(b.runCtx, testChatID, 3) || fc.callCount("deleteMessage") != 4 {
		t.Fatalf("unexpected retries: %v", fc.callList())
	}
}

func TestSpamFingerprintMedia(t *testing.T) {
	a := telego.Message{Photo: []telego.PhotoSize{{FileUniqueID: "photo"}}}
	b := telego.Message{Photo: []telego.PhotoSize{{FileUniqueID: "other"}}}
	if spamFingerprint(&a) == "" || spamFingerprint(&a) == spamFingerprint(&b) || spamFingerprint(&telego.Message{}) != "" {
		t.Fatal("empty or ambiguous media fingerprint")
	}
}
