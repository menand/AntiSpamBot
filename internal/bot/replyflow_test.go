package bot

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"

	"github.com/menand/AntiSpamBot/internal/storage"
)

// TestGreetingFailureDisarmsReplyWait — приветствие не ушло после ретраев:
// ожидание ответа снято, воронка закрыта пассом (кик за молчание невозможен).
func TestGreetingFailureDisarmsReplyWait(t *testing.T) {
	ctx := context.Background()
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	shortAdmissionRetries(t)
	if err := db.SetWelcomeMode(ctx, testChatID, string(welcomeReply)); err != nil {
		t.Fatal(err)
	}
	fc.err["sendMessage"] = &telegoapi.Error{ErrorCode: 429, Description: "Too Many Requests"}
	completeReplyAdmission(t, b, 0)

	if _, ok := b.replies.Take(testChatID, testUserID); ok {
		t.Fatal("reply wait must be disarmed after greeting failure")
	}
	rows, err := db.LoadAllPendingReplies(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("pending_replies rows = %d, want 0", len(rows))
	}
	kinds := statsKinds(t, db, testChatID, testUserID)
	if kinds[storage.EventPass] != 1 {
		t.Fatalf("pass events = %d, want 1 (%v)", kinds[storage.EventPass], kinds)
	}
	if kinds[storage.EventKick]+kinds[storage.EventBan] != 0 {
		t.Fatalf("user must not be punished for infra failure: %v", kinds)
	}
}

// TestMessageHasUserContent — позитивный фильтр сервис-сообщений.
func TestMessageHasUserContent(t *testing.T) {
	tests := []struct {
		name string
		m    telego.Message
		want bool
	}{
		{"текст", telego.Message{Text: "привет"}, true},
		{"подпись у фото", telego.Message{Caption: "смотри"}, true},
		{"фото без подписи", telego.Message{Photo: []telego.PhotoSize{{}}}, true},
		{"смена названия", telego.Message{NewChatTitle: "Новое"}, false},
		{"пин", telego.Message{PinnedMessage: &telego.Message{}}, false},
		{"создание группы", telego.Message{GroupChatCreated: true}, false},
		{"голое сервисное", telego.Message{}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := messageHasUserContent(&tc.m); got != tc.want {
				t.Fatalf("messageHasUserContent(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// TestOnSuccessRealDisarm — прогон через НАСТОЯЩИЙ onSuccess: двухфакторный
// режим откладывает пасс до ответа; упавшее приветствие снимает ожидание с
// компенсирующим пассом; однофакторный пишет пасс сразу. Заодно фиксируем
// порядок «ожидание взводится ДО отправки приветствия».
func TestOnSuccessRealDisarm(t *testing.T) {
	tests := []struct {
		name          string
		replyCheck    bool
		breakGreeting bool
		wantPasses    int
	}{
		{"двухфакторный: приветствие ушло — пасс ждёт ответа", true, false, 0},
		{"двухфакторный: приветствие упало — disarm + компенсация", true, true, 1},
		{"однофакторный: пасс сразу", false, false, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b, db, fc := newFlowBot(t)
			serviceableChat(t, b, db, testChatID)
			if tc.breakGreeting {
				// 400 — не ретраится по смыслу, но лестница всё равно
				// прогоняется; берём ошибку, чтобы не ждать 7 секунд 429.
				fc.err["sendMessage"] = &telegoapi.Error{ErrorCode: 400, Description: "chat not found"}
			}
			if tc.replyCheck {
				if err := db.SetReplyCheckEnabled(ctx, testChatID, true); err != nil {
					t.Fatal(err)
				}
			}

			pend := putCaptcha(b, db, testChatID, testUserID, 77)
			if err := completeTestCaptcha(ctx, b, pend); err != nil {
				t.Fatal(err)
			}

			kinds := statsKinds(t, db, testChatID, testUserID)
			if got := kinds[storage.EventPass]; got != tc.wantPasses {
				t.Fatalf("pass events = %d, want %d (%v)", got, tc.wantPasses, kinds)
			}
			if fc.callCount("restrictChatMember") == 0 {
				t.Fatal("release must lift the captcha mute")
			}
			if _, ok, _ := db.MemberJoinedAt(ctx, testChatID, testUserID); !ok {
				t.Fatal("member row must be upserted on pass")
			}

			p, armed := b.replies.Take(testChatID, testUserID)
			if tc.replyCheck && !tc.breakGreeting {
				if !armed {
					t.Fatal("reply wait must be armed before the greeting send")
				}
				p.Cancel() // прибираем горутину replyWaitLoop
				return
			}
			if armed {
				t.Fatal("no reply wait may survive onSuccess here")
			}
			rows, err := db.LoadAllPendingReplies(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 0 {
				t.Fatalf("pending_replies rows = %d, want 0", len(rows))
			}
		})
	}
}

// TestDisarmGreetInputOnCommand — ЛС-команда разряжает взведённый ввод
// приветствия с честным подтверждением; некомандные сообщения не трогает.
func TestDisarmGreetInputOnCommand(t *testing.T) {
	privateMsg := func(text string) telego.Message {
		return telego.Message{
			Chat: telego.Chat{ID: testUserID, Type: "private"},
			From: &telego.User{ID: testUserID, FirstName: "Админ"},
			Text: text,
		}
	}

	t.Run("/help отменяет ввод", func(t *testing.T) {
		b, _, fc := newFlowBot(t)
		b.setGreetingInputPending(testUserID, testChatID, welcomeGreet, 0)

		b.cancelGreetingInputOnCommand(context.Background(), privateMsg("/help"))

		if len(b.greetInput) != 0 {
			t.Fatal("command must disarm the greeting input")
		}
		bodies := fc.callBodies("sendMessage")
		if len(bodies) != 1 || !strings.Contains(bodies[0], "отменён") {
			t.Fatalf("confirmation expected, bodies = %v", bodies)
		}
	})

	t.Run("обычный текст не трогает состояние", func(t *testing.T) {
		b, _, fc := newFlowBot(t)
		b.setGreetingInputPending(testUserID, testChatID, welcomeGreet, 0)

		b.cancelGreetingInputOnCommand(context.Background(), privateMsg("привет"))

		if len(b.greetInput) != 1 {
			t.Fatal("plain text must keep the input armed")
		}
		if n := fc.callCount("sendMessage"); n != 0 {
			t.Fatalf("no confirmation expected, sends = %d", n)
		}
	})

	t.Run("истёкший запрос — честное «устарел»", func(t *testing.T) {
		b, _, fc := newFlowBot(t)
		b.greetInput[testUserID] = greetInputState{
			chatID: testChatID, kind: welcomeGreet, armedAt: time.Now().Add(-greetInputTTL - time.Minute),
		}

		b.cancelGreetingInputOnCommand(context.Background(), privateMsg("/stats"))

		if len(b.greetInput) != 0 {
			t.Fatal("expired state must be consumed")
		}
		bodies := fc.callBodies("sendMessage")
		if len(bodies) != 1 || !strings.Contains(bodies[0], "устарел") {
			t.Fatalf("expiry notice expected, bodies = %v", bodies)
		}
	})
}

// TestReplyWaitReminderFailLoserNoSecondPass — напоминание не ушло после
// ретраев, но пока оно уходило, ожидание разрешил победитель (ответ юзера,
// прилетевший в окно ретраев): терминальное событие пишет только он. Второй
// пасс поверх чужого исхода ломал бы воронку. Ответ закрывает и строку
// следующей стадии, записанную перед отправкой напоминания.
func TestReplyWaitReminderFailLoserNoSecondPass(t *testing.T) {
	ctx := context.Background()
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cfg.CaptchaStageInterval = 40 * time.Millisecond
	if err := db.SetReplyCheckEnabled(ctx, testChatID, true); err != nil {
		t.Fatal(err)
	}

	// Победитель срабатывает внутри ПЕРВОЙ попытки отправки напоминания —
	// синхронно в окне ретраев, детерминированно раньше финального Take цикла.
	var winnerOnce sync.Once
	fc.errWhen = func(_ string, data *telegoapi.RequestData) bool {
		if data != nil && strings.Contains(string(data.BodyRaw), "Напоминание") {
			winnerOnce.Do(func() { b.replyWaitSatisfied(testChatID, testUserID) })
			return true
		}
		return false
	}

	completeReplyAdmission(t, b, 0)

	// Лестница ретраев 400 (0+1+2+4 c) длиннее стандартных пяти секунд.
	waitForWithin(t, 20*time.Second, func() bool {
		rows, err := db.LoadAllPendingReplies(ctx)
		return err == nil && len(rows) == 0
	})

	k := statsKinds(t, db, testChatID, testUserID)
	if k[storage.EventPass] != 1 {
		t.Fatalf("pass events = %d, want 1 — второй пасс поверх satisfier'а: %v",
			k[storage.EventPass], k)
	}
	if k[storage.EventKick]+k[storage.EventBan] != 0 {
		t.Fatalf("юзер наказан за недоставленное требование: %v", k)
	}
	if _, ok := b.replies.Take(testChatID, testUserID); ok {
		t.Fatal("reply wait must be gone")
	}
}
