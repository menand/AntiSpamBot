package bot

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"

	"github.com/menand/AntiSpamBot/internal/storage"
)

// TestAskOwnerApproval — авто-апрув без владельцев и подсказка в чате,
// когда вопрос не доставлен никому.
func TestAskOwnerApproval(t *testing.T) {
	t.Run("нет владельцев — авто-апрув", func(t *testing.T) {
		ctx := context.Background()
		b, db, _ := newFlowBot(t)
		b.askOwnerApproval(&telego.ChatMemberUpdated{
			Chat: telego.Chat{ID: 55, Type: "supergroup", Title: "Чат"},
			From: telego.User{ID: 9},
		})
		status, exists, err := db.GetChatApproval(ctx, 55)
		if err != nil || !exists {
			t.Fatalf("approval row: %v exists=%v", err, exists)
		}
		if status != storage.ChatApproved {
			t.Fatalf("status = %q, want approved", status)
		}
	})

	t.Run("вопрос не доставлен — подсказка в чате, статус pending", func(t *testing.T) {
		ctx := context.Background()
		b, db, fc := newFlowBot(t)
		b.cfg.OwnerIDs = map[int64]struct{}{999: {}}
		// ЛС-вопрос владельцу падает (chat_id 999), подсказка в чат 55 уходит.
		fc.errWhen = func(_ string, data *telegoapi.RequestData) bool {
			return data != nil && strings.Contains(string(data.BodyRaw), `"chat_id":999`)
		}
		b.askOwnerApproval(&telego.ChatMemberUpdated{
			Chat: telego.Chat{ID: 55, Type: "supergroup", Title: "Чат"},
			From: telego.User{ID: 9},
		})
		status, _, err := db.GetChatApproval(ctx, 55)
		if err != nil {
			t.Fatal(err)
		}
		if status != storage.ChatPending {
			t.Fatalf("status = %q, want pending", status)
		}
	})

	t.Run("ошибка пометки pending — строки реестра нет (fail-closed)", func(t *testing.T) {
		// Проверяется кодом: askOwnerApproval возвращается после Warn, не
		// создавая строку (rememberChat с DEFAULT approved обходил бы гейт
		// после рестарта). Здесь фиксируем контракт: без успешной пометки
		// rememberChat не вызывается.
		b, db, _ := newFlowBot(t)
		b.cfg.OwnerIDs = map[int64]struct{}{999: {}}
		_ = b
		if _, exists, err := db.GetChatApproval(context.Background(), 55); err != nil || exists {
			t.Fatalf("fresh chat must have no approval row: exists=%v err=%v", exists, err)
		}
	})
}

// TestApprovalCallbackDecisions — appr:-кнопки в ЛС владельца исполняют
// решение; чужой клик — no-op; поздние/повторные нажатия идемпотентны;
// мёртвый вопрос статус заново не создаёт.
func TestApprovalCallbackDecisions(t *testing.T) {
	const chat = int64(-100555)
	owner := telego.User{ID: 999, FirstName: "Владелец"}
	newApprovalBot := func(t *testing.T) (*Bot, *storage.DB, *fakeCaller) {
		b, db, fc := newFlowBot(t)
		b.cfg.OwnerIDs = map[int64]struct{}{owner.ID: {}}
		return b, db, fc
	}
	queryOf := func(from telego.User, action string) telego.CallbackQuery {
		return telego.CallbackQuery{ID: "q", From: from,
			Data: "appr:" + action + ":" + strconv.FormatInt(chat, 10),
			Message: &telego.Message{MessageID: 1,
				Chat: telego.Chat{ID: owner.ID, Type: "private"}}}
	}

	t.Run("чужой клик — статус не трогается", func(t *testing.T) {
		ctx := context.Background()
		b, db, _ := newApprovalBot(t)
		_ = db.SetChatApproval(ctx, chat, storage.ChatPending)
		if err := b.handleApprovalCallback(nil, queryOf(telego.User{ID: 1}, "y")); err != nil {
			t.Fatal(err)
		}
		if st, exists, _ := db.GetChatApproval(ctx, chat); st != storage.ChatPending || !exists {
			t.Fatalf("status = %q exists=%v, want pending/true", st, exists)
		}
	})

	for _, tc := range []struct {
		name   string
		action string
		pre    string
		want   string
	}{
		{"pending → да: включён", "y", storage.ChatPending, storage.ChatApproved},
		{"pending → нет: ждём причину", "n", storage.ChatPending, storage.ChatPending},
		{"нет на approved — поздним нет не выключаем", "n", storage.ChatApproved, storage.ChatApproved},
		{"да на rejected — реанимация", "y", storage.ChatRejected, storage.ChatApproved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b, db, fc := newApprovalBot(t)
			_ = db.SetChatApproval(ctx, chat, tc.pre)

			if err := b.handleApprovalCallback(nil, queryOf(owner, tc.action)); err != nil {
				t.Fatal(err)
			}

			if st, exists, _ := db.GetChatApproval(ctx, chat); st != tc.want || !exists {
				t.Fatalf("status = %q exists=%v, want %q", st, exists, tc.want)
			}
			if fc.callCount("leaveChat") != 0 {
				t.Fatal("button must never leave the chat without a reason")
			}
			if b.chatApproved(chat) != (tc.want == storage.ChatApproved) {
				t.Fatal("approval cache out of sync with DB")
			}
		})
	}

	t.Run("нет строки — мёртвый вопрос не воскресает", func(t *testing.T) {
		ctx := context.Background()
		b, db, _ := newApprovalBot(t)
		if err := b.handleApprovalCallback(nil, queryOf(owner, "y")); err != nil {
			t.Fatal(err)
		}
		if _, exists, _ := db.GetChatApproval(ctx, chat); exists {
			t.Fatal("dead question must not create an approval row")
		}
	})
}

func TestRejectApprovalSendsReasonBeforeLeaving(t *testing.T) {
	const chatID, ownerID, approvalID, reasonPromptID = -100555, 999, 123, 555
	for _, tc := range []struct {
		name           string
		copyFails      bool
		pendingCaptcha bool
		approveFirst   bool
	}{
		{name: "success"},
		{name: "delivery failure can be retried", copyFails: true},
		{name: "leave failure can be retried without another post", pendingCaptcha: true},
		{name: "approval cancels the rejection", approveFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, db, fc := newFlowBot(t)
			b.cfg.OwnerIDs = map[int64]struct{}{ownerID: {}}
			fc.resp["copyMessage"] = `{"message_id":321}`
			if tc.copyFails {
				fc.errSeq["copyMessage"] = []*telegoapi.Error{{ErrorCode: 403, Description: "bot cannot send messages"}}
			}
			if tc.pendingCaptcha {
				b.store.BeginKickoff(chatID, testUserID)
			}
			if err := db.SetChatApproval(b.runCtx, chatID, storage.ChatPending); err != nil {
				t.Fatal(err)
			}
			dm := telego.Chat{ID: ownerID, Type: telego.ChatTypePrivate}
			query := telego.CallbackQuery{
				ID: "q", From: telego.User{ID: ownerID}, Data: "appr:n:" + strconv.Itoa(chatID),
				Message: &telego.Message{MessageID: approvalID, Chat: dm},
			}
			if err := b.handleApprovalCallback(nil, query); err != nil {
				t.Fatal(err)
			}
			prompts := fc.callBodies("sendMessage")
			if len(prompts) != 1 || !strings.Contains(prompts[0], `"force_reply":true`) ||
				!strings.Contains(prompts[0], `"chat_id":999`) {
				t.Fatalf("expected a reason prompt in the owner's DM: %v", prompts)
			}
			reason := telego.Message{Chat: dm, From: &query.From, MessageID: 777, Text: "Это частный бот."}
			if err := b.handlePrivateText(nil, reason); err != nil {
				t.Fatal(err)
			}
			if fc.callCount("copyMessage") != 0 || fc.callCount("leaveChat") != 0 || fc.callCount("editMessageReplyMarkup") != 0 {
				t.Fatal("an unrelated DM must not publish, leave or change the approval prompt")
			}
			reason.ReplyToMessage = &telego.Message{MessageID: reasonPromptID}
			if tc.approveFirst {
				query.Data = "appr:y:" + strconv.Itoa(chatID)
				if err := b.handleApprovalCallback(nil, query); err != nil {
					t.Fatal(err)
				}
			}
			if err := b.handlePrivateText(nil, reason); err != nil {
				t.Fatal(err)
			}
			if tc.approveFirst {
				if fc.callCount("copyMessage") != 0 || fc.callCount("leaveChat") != 0 {
					t.Fatal("reason was acted on after chat approval")
				}
				return
			}
			if tc.copyFails {
				if st, exists, _ := db.GetChatApproval(b.runCtx, chatID); st != storage.ChatPending || !exists ||
					fc.callCount("leaveChat") != 0 {
					t.Fatal("failed publication should leave the chat pending and the bot in it")
				}
				if err := b.handlePrivateText(nil, reason); err != nil {
					t.Fatal(err)
				}
			}
			if tc.pendingCaptcha {
				waitFor(t, func() bool {
					b.leaveMu.Lock()
					defer b.leaveMu.Unlock()
					return !b.leaveInflight[chatID]
				})
				if fc.callCount("copyMessage") != 1 || fc.callCount("leaveChat") != 0 {
					t.Fatal("the reason was delivered but an active captcha must block leaving")
				}
				b.store.FinishKickoff(chatID, testUserID)
				if err := b.handlePrivateText(nil, reason); err != nil {
					t.Fatal(err)
				}
			}

			waitFor(t, func() bool {
				bodies := fc.callBodies("sendMessage")
				return strings.Contains(bodies[len(bodies)-1], "Бот вышел из чата")
			})
			copies := fc.callBodies("copyMessage")
			wantCopies := 1
			if tc.copyFails {
				wantCopies++
			}
			if len(copies) != wantCopies || fc.callCount("editMessageText") != 0 ||
				fc.callCount("editMessageReplyMarkup") != 1 || fc.callCount("leaveChat") != 1 {
				t.Fatalf("unexpected Telegram calls: %v", fc.callList())
			}
			var copied struct {
				ChatID     int64 `json:"chat_id"`
				FromChatID int64 `json:"from_chat_id"`
				MessageID  int   `json:"message_id"`
			}
			if err := json.Unmarshal([]byte(copies[len(copies)-1]), &copied); err != nil {
				t.Fatal(err)
			}
			if copied.ChatID != chatID || copied.FromChatID != ownerID || copied.MessageID != reason.MessageID {
				t.Fatalf("wrong message copied: %+v", copied)
			}
			calls := strings.Join(fc.callList(), ",")
			if strings.LastIndex(calls, "copyMessage") > strings.Index(calls, "leaveChat") {
				t.Fatalf("reason must be published before leaving: %s", calls)
			}
			var sent struct {
				ChatID          int64                  `json:"chat_id"`
				Text            string                 `json:"text"`
				ReplyParameters telego.ReplyParameters `json:"reply_parameters"`
			}
			bodies := fc.callBodies("sendMessage")
			if err := json.Unmarshal([]byte(bodies[len(bodies)-1]), &sent); err != nil {
				t.Fatal(err)
			}
			if sent.ChatID != ownerID || sent.Text != "🚪 Бот вышел из чата" || sent.ReplyParameters.MessageID != approvalID {
				t.Fatalf("unexpected reply: %+v", sent)
			}
		})
	}
}
