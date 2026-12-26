package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/mymmrac/telego"
)

func TestBotInfoTracksAdditions(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cfg.OwnerIDs = map[int64]struct{}{9: {}}
	target := telego.User{ID: 555, IsBot: true, FirstName: "Bot", Username: "ExampleBot"}
	actor := telego.User{ID: 111, FirstName: "A<&>", Username: "alice"}
	chat := telego.Chat{ID: testChatID, Type: telego.ChatTypeSupergroup}
	at := time.Date(2026, 12, 17, 22, 10, 0, 0, time.UTC).Unix()
	added := telego.Message{Chat: chat, From: &actor, MessageID: 42, Date: at, NewChatMembers: []telego.User{target}}
	info := func(text string, reply *telego.Message, want ...string) {
		t.Helper()
		cmd := telego.Message{Chat: chat, From: &telego.User{ID: 9}, MessageID: 65, Text: text, ReplyToMessage: reply}
		before := fc.callCount("sendMessage")
		if err := b.handleGroupInfoCommand(nil, cmd); err != nil {
			t.Fatal(err)
		}
		sent := fc.callBodies("sendMessage")
		if len(sent) != before+1 {
			t.Fatalf("sent=%v", sent)
		}
		body := jsonBody(t, sent[before])["text"].(string)
		for _, s := range append(want, "🤖", "@ExampleBot") {
			if !strings.Contains(body, s) {
				t.Fatalf("missing %q in %s", s, body)
			}
		}
		if strings.Contains(body, "Вероятно") || strings.Contains(body, "Сообщения: сегодня") {
			t.Fatalf("human stats in %s", body)
		}
	}
	info("/info", &telego.Message{From: &target}, "Неизвестно, кто и когда")
	info("/info", &added, "18.12.2026 01:10 МСК", "tg://user?id=111", "A&lt;&amp;&gt;", "@alice")
	member := &telego.ChatMemberMember{Status: "member", User: target}
	update := telego.ChatMemberUpdated{Chat: chat, From: telego.User{ID: 222, FirstName: "Bob"}, Date: at + 3600, OldChatMember: member, NewChatMember: &telego.ChatMemberAdministrator{Status: "administrator", User: target}}
	apply := func() {
		t.Helper()
		if err := b.handleChatMember(nil, telego.Update{ChatMember: &update}); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	info("/info", &telego.Message{From: &target}, "tg://user?id=111", "01:10 МСК")
	update.OldChatMember = &telego.ChatMemberLeft{Status: "left", User: target}
	apply()
	info("/info", &added, "tg://user?id=222", "Bob", "02:10 МСК")
	added.Date = at + 7200
	added.From = &telego.User{ID: groupAnonymousBotID, IsBot: true}
	added.SenderChat = &chat
	if err := b.handleGroupMessage(nil, added); err != nil {
		t.Fatal(err)
	}
	fc.respSeq["getChatMember"] = []string{botAdminJSON(), `{"status":"member","user":{"id":555,"is_bot":true,"username":"ExampleBot","first_name":"Bot"}}`}
	info("/info @examplebot", nil, "03:10 МСК", "Кто добавил: неизвестно")
	if fc.callCount("restrictChatMember") != 0 {
		t.Fatal("bot sent through captcha")
	}
}

func TestBotSpamReportTargetsBot(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cfg.OwnerIDs = map[int64]struct{}{9: {}}
	other := &telego.User{ID: 777, IsBot: true, FirstName: "Other"}
	cmd := reportCommand(9, other)
	cmd.ReplyToMessage.Text = "sample"
	if err := b.handleSpamCommand(nil, cmd); err != nil {
		t.Fatal(err)
	}
	assertGoldenBanned(t, b, db, fc)
	if hash, preview := b.reportSample(cmd.ReplyToMessage, 777); hash == "" || preview == "" {
		t.Fatal("missing bot sample")
	}
	if hash, preview := b.reportSample(cmd.ReplyToMessage, 444); hash != "" || preview != "" {
		t.Fatal("sample for wrong author")
	}
}

func TestBotSpamVoteOnJoin(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cfg.OwnerIDs = map[int64]struct{}{99: {}}
	if err := db.SetSpamNotify(t.Context(), 99, true); err != nil {
		t.Fatal(err)
	}
	for range defaultSpamWhitelist + 1 {
		if _, err := db.RecordMessage(t.Context(), testChatID, 9, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	cmd := reportCommand(9, &telego.User{ID: 111, FirstName: "Inviter"})
	cmd.ReplyToMessage.Chat = cmd.Chat
	cmd.ReplyToMessage.NewChatMembers = []telego.User{{ID: 777, IsBot: true, FirstName: "Other"}}
	if err := b.handleSpamCommand(nil, cmd); err != nil {
		t.Fatal(err)
	}
	v, found, err := db.GetSpamVote(t.Context(), testChatID, 555)
	if err != nil || !found || v.AuthorID != 777 || v.InitiatorID != 9 || v.Fingerprint != "" || v.SamplePreview != "" {
		t.Fatalf("vote=%+v found=%v err=%v", v, found, err)
	}
	if cmd.ReplyToMessage.From.ID != 111 || fc.callCount("banChatMember") != 0 || fc.callCount("forwardMessage") != 0 {
		t.Fatalf("unwanted side effects: %v", fc.callList())
	}
	sent := fc.callBodies("sendMessage")
	if len(sent) != 2 {
		t.Fatalf("expected vote and notification, got %v", sent)
	}
	for _, body := range sent {
		if strings.Contains(body, "Inviter") || !strings.Contains(body, "tg://user?id=777") {
			t.Fatalf("wrong suspect in %s", body)
		}
	}

	if err := b.handleSpamVoteCallback(nil, telego.CallbackQuery{ID: "vote", From: telego.User{ID: 99}, Message: &telego.Message{MessageID: 555, Chat: telego.Chat{ID: 99, Type: "private"}}, Data: "sv:1:555"}); err != nil {
		t.Fatal(err)
	}
	if bans := fc.callBodies("banChatMember"); len(bans) != 1 || !strings.Contains(bans[0], `"user_id":777`) {
		t.Fatalf("wrong DM vote target: %v", bans)
	}
}
