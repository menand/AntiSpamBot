package bot

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"
	th "github.com/mymmrac/telego/telegohandler"

	"github.com/menand/AntiSpamBot/internal/storage"
)

const (
	migratedOldID = -100100
	migratedNewID = -100200
)

const migratedCaptchaMember = `{"status":"restricted","is_member":true,"until_date":0,"user":{"id":7,"first_name":"Member"}}`

func TestMigrationUpdateRetriesAfterRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "migration.db")
	b, fc := replyAnchorBot(t, path)
	ctx := b.runCtx
	serviceableChat(t, b, b.db, migratedOldID)
	captcha := putCaptcha(b, b.db, migratedOldID, testUserID, 50)
	if err := b.db.RecordEvent(ctx, migratedOldID, testUserID, storage.EventJoin, time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(ctx, `CREATE TRIGGER stop_move BEFORE UPDATE OF chat_id ON events
		BEGIN SELECT RAISE(ABORT, 'test migration'); END`); err != nil {
		t.Fatal(err)
	}
	routes := &th.HandlerGroup{}
	routes.HandleMessage(b.handleGroupMessage)
	update := telego.Update{UpdateID: 123, Message: &telego.Message{
		Chat: telego.Chat{ID: migratedOldID, Type: "group"}, MigrateToChatID: migratedNewID,
	}}
	failed, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	b.handlePolledUpdate(failed, routes, update)
	if handled, _, err := b.db.HandledTelegramUpdates(ctx, b.me.ID); err != nil || handled[update.UpdateID] {
		t.Fatalf("failed migration marked handled: %v, err=%v", handled, err)
	}
	if !b.chatServiceable(migratedOldID) || b.chatServiceable(migratedNewID) {
		t.Fatal("approval changed despite rollback")
	}
	select {
	case <-captcha.Done():
	default:
		t.Fatal("old timer survived migration failure")
	}
	if _, exists, err := b.db.GetPendingCaptcha(ctx, migratedOldID, testUserID); err != nil || !exists {
		t.Fatalf("rollback lost the pending restriction: exists=%v err=%v", exists, err)
	}
	if _, err := raw.ExecContext(ctx, `DROP TRIGGER stop_move`); err != nil {
		t.Fatal(err)
	}
	fc.err["getChatMember"] = &telegoapi.Error{ErrorCode: 429}
	b.handlePolledUpdate(ctx, routes, update)
	if handled, _, err := b.db.HandledTelegramUpdates(ctx, b.me.ID); err != nil || !handled[update.UpdateID] {
		t.Fatalf("committed migration not marked handled: %v, err=%v", handled, err)
	}
	if row, exists, err := b.db.GetPendingCaptcha(ctx, migratedNewID, testUserID); err != nil ||
		!exists || !row.Suspended || row.Stage != 0 || row.MessageID != 0 {
		t.Fatalf("failed release lost migration checkpoint: %+v, exists=%v err=%v", row, exists, err)
	}
	delete(fc.err, "getChatMember")
	fc.resp["getChatMember"] = migratedCaptchaMember
	fc.resp["getChat"] = `{"permissions":{"can_send_messages":true}}`
	b.reconcileCaptchaRestorations(ctx)
	b.reconcileCaptchaRestorations(ctx)
	if fc.callCount("restrictChatMember") != 1 || fc.callCount("banChatMember") != 0 {
		t.Fatalf("unexpected rights mutations: %v", fc.callList())
	}
	if kinds := statsKinds(t, b.db, migratedNewID, testUserID); kinds[storage.EventJoin] != 1 || kinds[storage.EventPass] != 1 {
		t.Fatalf("unexpected migrated outcomes: %v", kinds)
	}
}

// TestMigrationReleasesCaptchas — апгрейд basic→supergroup гасит живые
// капчи/reply-wait старого chat_id и снимает капча-мьют в НОВОМ.
func TestMigrationReleasesCaptchas(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message telego.Message // ветка MigrateFromChatID или MigrateToChatID
	}{
		{"MigrateFromChatID (новый id в Chat)", telego.Message{
			Chat:              telego.Chat{ID: migratedNewID, Type: "supergroup"},
			MigrateFromChatID: migratedOldID,
		}},
		{"MigrateToChatID (старый id в Chat)", telego.Message{
			Chat:            telego.Chat{ID: migratedOldID, Type: "group"},
			MigrateToChatID: migratedNewID,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b, db, fc := newFlowBot(t)
			fc.resp["getChatMember"] = migratedCaptchaMember
			fc.resp["getChat"] = `{"permissions":{"can_send_messages":true}}`
			serviceableChat(t, b, db, migratedOldID)
			putCaptcha(b, db, migratedOldID, testUserID, 50)
			if err := db.PutPendingReply(ctx, storage.PendingReply{
				ChatID: migratedOldID, UserID: 8, ExpiresAt: time.Now().Add(time.Minute),
			}); err != nil {
				t.Fatal(err)
			}
			b.replies.Put(migratedOldID, 8, time.Now().Add(time.Minute), 0, 1, 0)

			if err := b.handleGroupMessage(nil, tc.message); err != nil {
				t.Fatal(err)
			}

			if _, ok := b.store.Get(migratedOldID, testUserID); ok {
				t.Fatal("old-id captcha must be cancelled")
			}
			if rows := pendingRows(t, db); len(rows) != 0 {
				t.Fatalf("pending_captchas rows = %d, want 0", len(rows))
			}
			if got := b.replies.TakeChat(migratedOldID); len(got) != 0 {
				t.Fatalf("reply waits of old chat = %d, want 0", len(got))
			}
			rows, err := db.LoadAllPendingReplies(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 0 {
				t.Fatalf("pending_replies rows = %d, want 0", len(rows))
			}
			// Капча-мьют снят в НОВОМ чате: getChat (дефолтные права) + restrict.
			if fc.callCount("getChat") == 0 || fc.callCount("restrictChatMember") == 0 {
				t.Fatalf("release in new chat expected, calls: %v", fc.callList())
			}
		})
	}
}

// TestMigrationReleaseClosesFunnel — миграция выпускает юзера с записью
// пасса ПОД НОВЫЙ id (события после MigrateChat), а не оставляет «В процессе».
func TestMigrationReleaseClosesFunnel(t *testing.T) {
	ctx := context.Background()
	b, db, fc := newFlowBot(t)
	fc.resp["getChatMember"] = migratedCaptchaMember
	fc.resp["getChat"] = `{"permissions":{"can_send_messages":true}}`
	serviceableChat(t, b, db, migratedOldID)
	putCaptcha(b, db, migratedOldID, testUserID, 50)

	msg := telego.Message{
		Chat:              telego.Chat{ID: migratedNewID, Type: "supergroup"},
		MigrateFromChatID: migratedOldID,
	}
	if err := b.handleGroupMessage(nil, msg); err != nil {
		t.Fatal(err)
	}

	// Пасс записан в новом чате (старые события переехали MigrateChat'ом).
	s, err := db.QueryStats(ctx, migratedNewID, time.Unix(0, 0), time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if s.Passed != 1 {
		t.Fatalf("pass events in new chat = %d, want 1 (%+v)", s.Passed, s)
	}
	// release целится в НОВЫЙ чат, не в старый.
	for _, body := range fc.callBodies("restrictChatMember") {
		if strings.Contains(body, strconv.FormatInt(migratedOldID, 10)) {
			t.Fatalf("release targeted the dead old chat: %s", body)
		}
	}
	if len(fc.callBodies("restrictChatMember")) == 0 {
		t.Fatal("release must restrict in the new chat")
	}
}

// TestMigrateChatStateCarriesBotAddedAt — дата появления бота переживает
// апгрейд basic group → supergroup; легаси-чат дату не изобретает.
func TestMigrateChatStateCarriesBotAddedAt(t *testing.T) {
	ctx := context.Background()
	oldID, newID := int64(-5000), int64(-100001)
	at := time.Now().Add(-72 * time.Hour).Truncate(time.Second)

	t.Run("дата переносится write-once", func(t *testing.T) {
		b, db, _ := newFlowBot(t)
		if err := db.RememberChat(ctx, storage.ChatInfo{ChatID: oldID, Title: "Old", Type: "group"}); err != nil {
			t.Fatal(err)
		}
		if err := db.SetChatBotAddedAtIfEmpty(ctx, oldID, at); err != nil {
			t.Fatal(err)
		}
		b.migrateChatState(oldID, newID)
		got, ok, err := db.GetChatBotAddedAt(ctx, newID)
		if err != nil || !ok || !got.Equal(at) {
			t.Fatalf("bot_added_at not carried: got %v ok=%v err=%v", got, ok, err)
		}
		if _, ok, _ := db.GetChatBotAddedAt(ctx, oldID); ok {
			t.Error("old chat row must be gone")
		}
	})

	t.Run("легаси-чат остаётся NULL", func(t *testing.T) {
		b, db, _ := newFlowBot(t)
		if err := db.RememberChat(ctx, storage.ChatInfo{ChatID: oldID, Title: "Old", Type: "group"}); err != nil {
			t.Fatal(err)
		}
		b.migrateChatState(oldID, newID)
		if _, ok, _ := db.GetChatBotAddedAt(ctx, newID); ok {
			t.Error("legacy chat must not invent an added-at date")
		}
	})
}
