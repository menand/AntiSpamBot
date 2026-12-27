package bot

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
)

func TestFuzzySpamScoring(t *testing.T) {
	if got := string(spamLetters("ПpИBЕT, 12\u2060 МИР! 🎉")); got != "приветмир" {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		text      string
		points    int
		move, job bool
	}{
		{"чат пeреносится, нажмите кнопку", 55, true, false},
		{"подработка ,оплата 1000 рублей ,пишите в лс", 45, false, true},
		{"без знаков  и3цифры,слово", 16, false, false},
		{"\u2060\u2060текст", 30, false, false},
		{"english название чата", 0, false, false},
	} {
		got := scoreSpam(tc.text)
		if got.points != tc.points || got.move != tc.move || got.job != tc.job {
			t.Errorf("%q: %+v", tc.text, got)
		}
	}
	for _, tc := range []struct {
		length, score int
		template      bool
		want          int
	}{
		{19, 100, true, 0}, {20, 9, false, 0}, {20, 10, false, 100}, {49, 29, false, 100},
		{49, 30, false, 95}, {49, 49, false, 95}, {49, 50, true, 85},
		{50, 0, false, 100}, {50, 19, false, 100}, {50, 20, false, 95}, {50, 39, false, 95},
		{50, 40, false, 85}, {50, 54, true, 85}, {50, 55, false, 85}, {50, 55, true, 65},
	} {
		if got := (spamSignals{points: tc.score}).minSimilarity(tc.length, tc.template); got != tc.want {
			t.Errorf("%+v: %d", tc, got)
		}
	}
}

func TestSpamDistanceCutoff(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"", "ёж", 2}, {"один", "один", 0}, {"папа", "мама", 2}, {"кот", "крот", 1},
		{"kitten", "sitting", 3}, {"домик", "дом", 2}, {"абвгде", "бавгед", 4}, {"абвгде", "бвгдеа", 2},
	} {
		for limit := 0; limit <= tc.want+1; limit++ {
			d := spamDistance([]rune(tc.a), []rune(tc.b), limit)
			if (tc.want <= limit && d != tc.want) || (tc.want > limit && d <= limit) {
				t.Fatalf("%+v limit=%d: %d", tc, limit, d)
			}
		}
	}
}

func TestFuzzySpamMenuAndBan(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cfg.OwnerIDs = map[int64]struct{}{9: {}}
	cmd := reportCommand(9, &telego.User{ID: 777})
	cmd.ReplyToMessage.Text = "Срочная подработка за 5000 рублей"
	if got := b.similarSpam(cmd.ReplyToMessage); got != "" {
		t.Fatal(got)
	}
	if err := b.handleSpamCommand(nil, cmd); err != nil {
		t.Fatal(err)
	}
	m := telego.Message{Chat: cmd.Chat, MessageID: 42, From: &telego.User{ID: 778}, Text: "Срочная подработка за 9000 рублей!"}
	if got := b.similarSpam(&m); !strings.Contains(got, "100.00%") {
		t.Fatalf("default: %q", got)
	}
	first := &b.fuzzySamples[0]
	if b.similarSpam(&m) == "" || first != &b.fuzzySamples[0] {
		t.Fatal("unchanged samples reloaded")
	}
	router, err := th.NewBotHandler(b.api, nil)
	if err != nil {
		t.Fatal(err)
	}
	router.HandleCallbackQuery(b.handleMenuCallback, th.CallbackDataPrefix("menu:"))
	press := func(user int64) {
		t.Helper()
		q := menuAICheckQuery(user, 201)
		q.Data = fmt.Sprintf("menu:fuzzy:%d", testChatID)
		if err := router.BaseGroup().HandleUpdate(t.Context(), b.api, telego.Update{CallbackQuery: &q}); err != nil {
			t.Fatal(err)
		}
	}
	press(11)
	if b.similarSpam(&m) == "" {
		t.Fatal("non-admin disabled filter")
	}
	press(9)
	if b.checkKnownSpam(&m) {
		t.Fatal("disabled filter banned a similar message")
	}
	if !strings.Contains(strings.Join(fc.callBodies("editMessageText"), ""), toggleLabel("Автобан за похожий спам", false)) {
		t.Fatal("missing menu status")
	}
	other := m
	other.Chat.ID = -12345
	if b.similarSpam(&other) == "" {
		t.Fatal("disabled in unrelated chat")
	}
	exact := m
	exact.Text = cmd.ReplyToMessage.Text
	exact.From = &telego.User{ID: 779}
	if !b.checkKnownSpam(&exact) {
		t.Fatal("disabled exact match")
	}
	press(9)
	m.EditDate = 123
	if !b.checkKnownSpam(&m) || fc.callCount("banChatMember") != 3 {
		t.Fatalf("ban on edited message: %v", fc.callList())
	}
	if known, err := db.TrackSpamMessage(t.Context(), testChatID, 800, 50, spamFingerprint(&m)); err != nil || known {
		t.Fatalf("match promoted itself: %t %v", known, err)
	}
}

func TestFuzzySpamContext(t *testing.T) {
	b, db, _ := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cfg.OwnerIDs = map[int64]struct{}{9: {}}
	cmd := reportCommand(9, &telego.User{ID: 777})
	cmd.ReplyToMessage.Text = "Чат большого клуба путешественников переносится. Нажмите кнопку ниже для перехода в новую группу"
	if err := b.handleSpamCommand(nil, cmd); err != nil {
		t.Fatal(err)
	}
	m := telego.Message{Chat: cmd.Chat, Text: "Чат большого клуба путешественников переносится! Нажмите кнопку ниже для перехода в новую группу"}
	if b.similarSpam(&m) == "" {
		t.Fatal("normalized repeat missed")
	}
	m.Text = "Чат большого клуба любителей гор пeреносится. Нажмите кнопку ниже для перехода в новую группу"
	if b.similarSpam(&m) == "" {
		t.Fatal("matching move template missed")
	}
	m.Text = "Чат большого клуба путешественников переносится. Не нажимайте кнопку ниже для перехода в новую группу"
	if b.similarSpam(&m) != "" {
		t.Fatal("negated call to action banned")
	}
	m.Text = "Осторожно, " + cmd.ReplyToMessage.Text
	if b.similarSpam(&m) != "" {
		t.Fatal("warning text banned")
	}
	m.Text = cmd.ReplyToMessage.Text + "!"
	m.Entities = []telego.MessageEntity{{Type: "text_link", URL: "https://example.org", Length: 3}}
	if b.similarSpam(&m) != "" {
		t.Fatal("changed hidden link ignored")
	}
	m.Caption, m.Text = m.Text, ""
	m.Photo = []telego.PhotoSize{{FileUniqueID: "other"}}
	if b.similarSpam(&m) != "" {
		t.Fatal("different media ignored")
	}
}
