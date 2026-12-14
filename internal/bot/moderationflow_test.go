package bot

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"
)

// seedAdminCache кладёт запись в adminCache напрямую (TTL как у живой записи).
func seedAdminCache(b *Bot, chatID, userID int64, isAdmin bool) {
	ttl := adminCacheNegTTL
	if isAdmin {
		ttl = adminCacheTTL
	}
	b.adminMu.Lock()
	b.adminCache[chatUser{chatID, userID}] = adminCacheEntry{
		isAdmin: isAdmin, until: time.Now().Add(ttl),
	}
	b.adminMu.Unlock()
}

// TestModProloguePunishRequiresFreshNegative — наказание самозванца только
// по живому «не админ»; для команды требуется подтверждённое админство.
func TestModProloguePunishRequiresFreshNegative(t *testing.T) {
	adminJSON := `{"status":"administrator","user":{"id":9,"is_bot":false,"first_name":"A"}}`
	memberJSON := `{"status":"member","user":{"id":9,"is_bot":false,"first_name":"A"}}`
	cmd := func() telego.Message {
		return telego.Message{
			MessageID: 11,
			Chat:      telego.Chat{ID: testChatID, Type: "supergroup"},
			From:      &telego.User{ID: 9, FirstName: "Аня"},
			Text:      "/kick 5",
		}
	}

	t.Run("свежий негатив — наказание", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		// 1-й вызов: бот (user_id=42) — админ с restrict; 2-й: юзер (9) — member
		fc.respSeq["getChatMember"] = []string{
			`{"status":"administrator","user":{"id":42,"is_bot":true,"first_name":"Test"},"can_restrict_members":true}`,
			memberJSON,
		}
		if _, ok := b.modPrologue(nil, cmd()); ok {
			t.Fatal("non-admin must be rejected")
		}
		if fc.callCount("restrictChatMember") == 0 {
			t.Fatal("fresh negative must punish")
		}
	})

	t.Run("кэш-негатив + живой позитив — команды админу", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		seedAdminCache(b, testChatID, 9, false) // устаревший негатив (10 мин TTL)
		fc.respSeq["getChatMember"] = []string{
			`{"status":"administrator","user":{"id":42,"is_bot":true,"first_name":"Test"},"can_restrict_members":true}`,
			adminJSON,
		}
		if _, ok := b.modPrologue(nil, cmd()); !ok {
			t.Fatal("freshly promoted admin must pass despite cached negative")
		}
		if fc.callCount("restrictChatMember") != 0 {
			t.Fatal("promoted admin must not be punished")
		}
	})

	t.Run("ошибка живой проверки + кэш-позитив — молча игнорируем", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		seedAdminCache(b, testChatID, 9, true)
		fc.respSeq["getChatMember"] = []string{
			`{"status":"administrator","user":{"id":42,"is_bot":true,"first_name":"Test"},"can_restrict_members":true}`,
			adminJSON,
		}
		// Ошибка только на втором вызове (user_id=9), первый (бот=42) проходит
		fc.errWhen = func(method string, data *telegoapi.RequestData) bool {
			if method != "getChatMember" || data == nil || data.BodyRaw == nil {
				return false
			}
			return strings.Contains(string(data.BodyRaw), `"user_id":9`)
		}
		if _, ok := b.modPrologue(nil, cmd()); ok {
			t.Fatal("cached admin must not pass on live-check error")
		}
		if fc.callCount("restrictChatMember") != 0 {
			t.Fatal("cache must not be a basis for punishment")
		}
	})

	t.Run("ошибка живой проверки без кэша — молча игнор", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		fc.respSeq["getChatMember"] = []string{
			`{"status":"administrator","user":{"id":42,"is_bot":true,"first_name":"Test"},"can_restrict_members":true}`,
			"",
		}
		fc.errSeq["getChatMember"] = []*telegoapi.Error{nil, {ErrorCode: 429, Description: "Too Many Requests"}}
		if _, ok := b.modPrologue(nil, cmd()); ok {
			t.Fatal("unknown status must not pass")
		}
		if fc.callCount("restrictChatMember") != 0 {
			t.Fatal("unknown status must not punish")
		}
	})
}

// TestUnmodGuardBlocksAdminTarget — кнопки mc: не действуют на админов.
// Инвокер и цель отвечают «administrator» живой проверкой: инвокер обязан
// пройти гейт (иначе тест был бы вакуумным — отказ пришёл бы от гейта
// нажавшего, а не от гарда цели).
func TestUnmodGuardBlocksAdminTarget(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	// Живой ответ администратора — и для нажавшего (77), и для цели (9).
	fc.resp["getChatMember"] = `{"status":"administrator","user":{"id":0,"is_bot":false,"first_name":"A"}}`

	query := telego.CallbackQuery{
		ID:   "q",
		From: telego.User{ID: 77, FirstName: "Админ"},
		Data: "mc:m:9",
		Message: &telego.Message{
			MessageID: 33,
			Chat:      telego.Chat{ID: testChatID, Type: "supergroup"},
		},
	}
	if err := b.handleModChoiceCallback(nil, query); err != nil {
		t.Fatal(err)
	}
	// release не вызывался: цель — админ.
	if fc.callCount("restrictChatMember") != 0 {
		t.Fatal("unmod action must not target an admin")
	}
	// Отказ пришёл от гарда ЦЕЛИ, а не от гейта нажавшего.
	var refusedTarget bool
	for _, body := range fc.callBodies("answerCallbackQuery") {
		if strings.Contains(body, "Это админ") {
			refusedTarget = true
		}
		if strings.Contains(body, "только для админов") {
			t.Fatalf("invoker gate refused — target guard never exercised: %s", body)
		}
	}
	if !refusedTarget {
		t.Fatalf("target-admin refusal toast not sent; bodies: %v",
			fc.callBodies("answerCallbackQuery"))
	}
}

// TestManualUnbanForgivesSpamInChat — ручной разбан чужой рукой снимает
// спам-бан только в этом чате; свои события и чужие боты — нет (кроме
// GroupAnonymousBot — рука человека-анонимного админа).
func TestManualUnbanForgivesSpamInChat(t *testing.T) {
	tests := []struct {
		name    string
		from    telego.User
		forgive bool
	}{
		{"чужая рука человека — прощение", telego.User{ID: 9, FirstName: "Админ"}, true},
		{"анонимный админ через GroupAnonymousBot — прощение",
			telego.User{ID: groupAnonymousBotID, IsBot: true, FirstName: "Аноним"}, true},
		{"сам юзер перезашёл — флаг остаётся", telego.User{ID: testUserID}, false},
		{"чужой бот — флаг остаётся",
			telego.User{ID: 123456, IsBot: true, FirstName: "Бот"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b, db, _ := newFlowBot(t)
			serviceableChat(t, b, db, testChatID)
			if err := db.AddSpamBanned(ctx, testUserID, testChatID, time.Now()); err != nil {
				t.Fatal(err)
			}

			upd := memberUpdate(testChatID, tc.from,
				telego.User{ID: testUserID, FirstName: "Юзер"}, "kicked", "member")
			if err := b.handleChatMember(nil, upd); err != nil {
				t.Fatal(err)
			}
			banned, err := db.IsSpamBannedInChat(ctx, testChatID, testUserID)
			if err != nil {
				t.Fatal(err)
			}
			if banned == tc.forgive {
				t.Fatalf("IsSpamBannedInChat=%v, want forgive=%v", banned, tc.forgive)
			}
			if other, err := db.IsSpamBannedInChat(ctx, testChatID-1, testUserID); err != nil || !other {
				t.Fatalf("other chat lost spam protection: %v / %v", other, err)
			}
		})
	}
}

// TestPunishNonAdminTexts — обещание мьюта только когда мьют реально прошёл.
func TestPunishNonAdminTexts(t *testing.T) {
	msg := func() telego.Message {
		return telego.Message{
			Chat: telego.Chat{ID: testChatID, Type: "supergroup"},
			From: &telego.User{ID: 777, FirstName: "Балуй"},
		}
	}

	t.Run("мьют прошёл — предупреждение о мьюте", func(t *testing.T) {
		b, _, fc := newFlowBot(t)
		b.punishNonAdmin(nil, msg())
		bodies := fc.callBodies("sendMessage")
		found := false
		for _, body := range bodies {
			if strings.Contains(body, "Мьют на 1 минуту") {
				found = true
			}
		}
		if !found {
			t.Fatalf("mute promise expected, bodies = %v", bodies)
		}
	})

	t.Run("рестрикт упал — без обещания мьюта", func(t *testing.T) {
		b, _, fc := newFlowBot(t)
		fc.err["restrictChatMember"] = &telegoapi.Error{ErrorCode: 400, Description: "no rights"}
		b.punishNonAdmin(nil, msg())
		bodies := fc.callBodies("sendMessage")
		foundMute, foundReply := false, false
		for _, body := range bodies {
			if strings.Contains(body, "Мьют на 1 минуту") {
				foundMute = true
			}
			if strings.Contains(body, "не балуйся") {
				foundReply = true
			}
		}
		if foundMute || !foundReply {
			t.Fatalf("honest reply without mute promise expected, bodies = %v", bodies)
		}
	})
}

// TestResolveModTargetHygiene — автофорварды/сервисные отправители/боты целью
// модкоманд не становятся (как у /spam).
func TestResolveModTargetHygiene(t *testing.T) {
	tests := []struct {
		name string
		r    *telego.Message
		want bool
	}{
		{"автофорвард канала — отказ", &telego.Message{
			IsAutomaticForward: true,
			From:               &telego.User{ID: telegramServiceUserID, FirstName: "Telegram"},
		}, false},
		{"сервисный 777000 — отказ", &telego.Message{
			From: &telego.User{ID: telegramServiceUserID, FirstName: "Telegram"},
		}, false},
		{"бот — отказ", &telego.Message{
			From: &telego.User{ID: 555, IsBot: true, FirstName: "Бот"},
		}, false},
		{"обычный юзер — цель", &telego.Message{
			From:      &telego.User{ID: 555, FirstName: "Юзер"},
			MessageID: 42,
		}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, _, _ := newFlowBot(t)
			message := telego.Message{ReplyToMessage: tc.r}
			id, msgID, ok := b.resolveModTarget(message)
			if ok != tc.want {
				t.Fatalf("ok = %v, want %v (id=%d msgID=%d)", ok, tc.want, id, msgID)
			}
			if ok && (id != 555 || msgID != 42) {
				t.Fatalf("target = (%d,%d), want (555,42)", id, msgID)
			}
		})
	}
}

// TestUnmuteNonSupergroupRefusalDeletesCommand — отказ /unmute в обычной
// группе симметричен /mute: реплей якорится на команду, затем команда
// удаляется — служебной команде нечего висеть в чате.
func TestUnmuteNonSupergroupRefusalDeletesCommand(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cfg.OwnerIDs = map[int64]struct{}{999: {}}

	msg := telego.Message{
		MessageID: 11,
		Chat:      telego.Chat{ID: testChatID, Type: "group"},
		From:      &telego.User{ID: 999, FirstName: "Хозяин"},
		Text:      "/unmute",
	}
	if err := b.handleUnmuteCommand(nil, msg); err != nil {
		t.Fatal(err)
	}

	bodies := fc.callBodies("sendMessage")
	if len(bodies) != 1 || !strings.Contains(bodies[0], "супергруппах") {
		t.Fatalf("отказ не отправлен или текст не тот: %v", bodies)
	}
	if n := fc.callCount("deleteMessage"); n != 1 {
		t.Fatalf("deleteMessage = %d, want 1 — команда не должна висеть в чате", n)
	}
}
