package bot

import (
	"context"
	"testing"
	"time"

	"github.com/mymmrac/telego/telegoapi"

	"github.com/menand/AntiSpamBot/internal/storage"
)

func TestRestorePendingFloodWaitDoesNotBlockMembershipChecks(t *testing.T) {
	b, db, fc := newFlowBot(t)
	b.runCtx = t.Context()
	serviceableChat(t, b, db, testChatID)
	const count = 12
	for i := range count {
		if err := db.PutPending(b.runCtx, storage.PendingRow{
			ChatID: testChatID, UserID: testUserID + int64(i), MessageID: 100 + i,
			Stage: 1, ExpiresAt: time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := db.SuspendPendingChecks(b.runCtx, testChatID); err != nil {
				t.Fatal(err)
			}
		}
	}
	fc.resp["getChatMember"] = `{"status":"kicked","user":{"id":7,"is_bot":false,"first_name":"Test"}}`
	fc.err["deleteMessage"] = &telegoapi.Error{ErrorCode: 429, Parameters: &telegoapi.ResponseParameters{RetryAfter: 30}}
	// Даже один повтор удаления исчерпал бы весь укороченный бюджет.
	startup, cancel := context.WithTimeout(b.runCtx, 2*time.Second)
	defer cancel()
	n, err := b.restorePending(startup)
	if err != nil || n != 0 || startup.Err() != nil || len(pendingRows(t, db)) != 0 {
		t.Fatalf("restore = %d, err=%v, startup=%v, calls=%v", n, err, startup.Err(), fc.callList())
	}
	cancel()
	waitFor(t, func() bool { return fc.callCount("deleteMessage") == count })
	if fc.callCount("getChatMember") != count || fc.callCount("restrictChatMember") != 0 {
		t.Fatal(fc.callList())
	}
}

// TestRestorePendingExpiredGrace — истёкшая за время простоя капча получает
// секундный грейс и наказывается как таймаут.
func TestRestorePendingExpiredGrace(t *testing.T) {
	ctx := context.Background()
	b, db, _ := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	if err := db.PutPending(ctx, storage.PendingRow{
		ChatID: testChatID, UserID: testUserID, MessageID: 10,
		CorrectIdx: 0, ExpiresAt: time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	n, err := b.restorePending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("restored = %d, want 1", n)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		kinds := statsKinds(t, db, testChatID, testUserID)
		if kinds[storage.EventKick] == 1 && kinds[storage.EventLeft] == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("grace kick did not land: %v", kinds)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if rows := pendingRows(t, db); len(rows) != 0 {
		t.Fatalf("pending rows = %d, want 0 after punishment", len(rows))
	}
}

// TestRestorePendingRepliesGrace — рестарт поднимает ожидания ответа:
// истёкшие за время простоя получают секундный грейс и наказываются как
// таймаут (noreply, якорь снесён), живые ждут своего дедлайна.
func TestRestorePendingRepliesGrace(t *testing.T) {
	ctx := context.Background()

	t.Run("истёкшая за простой — грейс и noreply-кик", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		// Серия живёт только в режиме «с ответом»: иначе restore снимает её
		// компенсирующим пассом (см. TestDisarmReplyWaits / backstop режима).
		if err := db.SetWelcomeMode(ctx, testChatID, string(welcomeReply)); err != nil {
			t.Fatal(err)
		}
		if err := db.PutGreeting(ctx, testChatID, testUserID, 500, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := db.PutPendingReply(ctx, storage.PendingReply{
			ChatID: testChatID, UserID: testUserID,
			ExpiresAt: time.Now().Add(-time.Hour), GreetingMsgID: 500,
		}); err != nil {
			t.Fatal(err)
		}

		n, err := b.restorePendingReplies(ctx)
		if err != nil || n != 1 {
			t.Fatalf("restored = %d, err = %v; want 1, nil", n, err)
		}

		deadline := time.Now().Add(5 * time.Second)
		for {
			kinds := statsKinds(t, db, testChatID, testUserID)
			if kinds[storage.EventKick] == 1 && kinds[storage.EventBan] == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("grace noreply-kick did not land: %v", kinds)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if fc.callCount("deleteMessage") == 0 {
			t.Fatal("greeting anchor must be deleted")
		}
		rows, err := db.LoadAllPendingReplies(ctx)
		if err != nil || len(rows) != 0 {
			t.Fatalf("pending_replies rows = %d, err=%v; want 0", len(rows), err)
		}
	})

	t.Run("живая — восстановлена с исходным дедлайном", func(t *testing.T) {
		b, db, _ := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		if err := db.SetWelcomeMode(ctx, testChatID, string(welcomeReply)); err != nil {
			t.Fatal(err)
		}
		if err := db.PutPendingReply(ctx, storage.PendingReply{
			ChatID: testChatID, UserID: testUserID,
			ExpiresAt: time.Now().Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}

		if n, err := b.restorePendingReplies(ctx); err != nil || n != 1 {
			t.Fatalf("restored = %d, err = %v; want 1, nil", n, err)
		}
		p, ok := b.replies.Take(testChatID, testUserID)
		if !ok {
			t.Fatal("live wait must be restored into the store")
		}
		if d := time.Until(p.ExpiresAt); d <= 30*time.Second {
			t.Fatalf("restored deadline drifted: %v, want ~1m (не грейс)", d)
		}
		p.Cancel()
	})
}

// TestRestoreServiceabilityAndLiveness — рестарт не армирует таймеры для
// необслуживаемых чатов и не карает ушедших офлайн.
func TestRestoreServiceabilityAndLiveness(t *testing.T) {
	ctx := context.Background()

	t.Run("rejected чат — строки снесены, таймеров нет", func(t *testing.T) {
		b, db, _ := newFlowBot(t)
		b.rememberChat(ctx, storage.ChatInfo{ChatID: -100999, Title: "Мёртвый", Type: "supergroup"})
		if err := db.SetChatApproval(ctx, -100999, storage.ChatRejected); err != nil {
			t.Fatal(err)
		}
		if err := db.PutPending(ctx, storage.PendingRow{
			ChatID: -100999, UserID: testUserID, MessageID: 10,
			CorrectIdx: 0, ExpiresAt: time.Now().Add(-time.Hour),
		}); err != nil {
			t.Fatal(err)
		}

		n, err := b.restorePending(ctx)
		if err != nil || n != 0 {
			t.Fatalf("restored = %d err=%v, want 0/nil", n, err)
		}
		if rows := pendingRows(t, db); len(rows) != 0 {
			t.Fatalf("pending rows of rejected chat must be dropped, got %d", len(rows))
		}
	})

	t.Run("истёкшая, юзер на месте — грейс-кик как раньше", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		fc.resp["getChatMember"] =
			`{"status":"member","user":{"id":7,"is_bot":false,"first_name":"Юзер"}}`
		if err := db.PutPending(ctx, storage.PendingRow{
			ChatID: testChatID, UserID: testUserID, MessageID: 10,
			CorrectIdx: 0, ExpiresAt: time.Now().Add(-time.Hour),
		}); err != nil {
			t.Fatal(err)
		}

		n, err := b.restorePending(ctx)
		if err != nil || n != 1 {
			t.Fatalf("restored = %d err=%v, want 1/nil", n, err)
		}
		waitFor(t, func() bool {
			k := statsKinds(t, db, testChatID, testUserID)
			return k[storage.EventKick] == 1 && k[storage.EventLeft] == 0
		})
		if rows := pendingRows(t, db); len(rows) != 0 {
			t.Fatalf("pending rows after punish = %d, want 0", len(rows))
		}
	})

	t.Run("истёкшая, юзер вышел офлайн — left и размьют без кика", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		fc.resp["getChatMember"] =
			`{"status":"left","user":{"id":7,"is_bot":false,"first_name":"Юзер"}}`
		if err := db.PutPending(ctx, storage.PendingRow{
			ChatID: testChatID, UserID: testUserID, MessageID: 10,
			CorrectIdx: 0, ExpiresAt: time.Now().Add(-time.Hour),
		}); err != nil {
			t.Fatal(err)
		}

		n, err := b.restorePending(ctx)
		if err != nil || n != 0 {
			t.Fatalf("departed user must not be armed, restored = %d err=%v", n, err)
		}
		waitFor(t, func() bool { return fc.callCount("restrictChatMember") == 1 && fc.callCount("deleteMessage") == 1 })
		k := statsKinds(t, db, testChatID, testUserID)
		if k[storage.EventLeft] != 1 || k[storage.EventKick]+k[storage.EventBan] != 0 {
			t.Fatalf("departed user punished after restore: %v", k)
		}
		if rows := pendingRows(t, db); len(rows) != 0 {
			t.Fatalf("pending rows = %d, want 0", len(rows))
		}
	})
}

// TestRestoreRepliesServiceabilityAndLiveness — то же для ожиданий ответа:
// мёртвые чаты чистятся, ушедший офлайн не получает кик за молчание.
func TestRestoreRepliesServiceabilityAndLiveness(t *testing.T) {
	ctx := context.Background()

	t.Run("rejected чат — строки снесены", func(t *testing.T) {
		b, db, _ := newFlowBot(t)
		b.rememberChat(ctx, storage.ChatInfo{ChatID: -100888, Title: "Мёртвый", Type: "supergroup"})
		if err := db.SetChatApproval(ctx, -100888, storage.ChatRejected); err != nil {
			t.Fatal(err)
		}
		if err := db.PutPendingReply(ctx, storage.PendingReply{
			ChatID: -100888, UserID: testUserID, ExpiresAt: time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}

		n, err := b.restorePendingReplies(ctx)
		if err != nil || n != 0 {
			t.Fatalf("restored = %d err=%v, want 0/nil", n, err)
		}
		rows, err := db.LoadAllPendingReplies(ctx)
		if err != nil || len(rows) != 0 {
			t.Fatalf("replies of dead chat must be dropped: %v %v", rows, err)
		}
	})

	t.Run("истёкшее, юзер вышел офлайн — left без наказания", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		// Режим «с ответом» — иначе restore снимет строку пассом ещё до
		// liveness-пробы (проверка режима в restorePendingReplies).
		if err := db.SetWelcomeMode(ctx, testChatID, string(welcomeReply)); err != nil {
			t.Fatal(err)
		}
		fc.resp["getChatMember"] =
			`{"status":"left","user":{"id":7,"is_bot":false,"first_name":"Юзер"}}`
		if err := db.PutPendingReply(ctx, storage.PendingReply{
			ChatID: testChatID, UserID: testUserID, ExpiresAt: time.Now().Add(-time.Hour), GreetingMsgID: 508,
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.PutGreeting(ctx, testChatID, testUserID, 508, time.Now()); err != nil {
			t.Fatal(err)
		}

		n, err := b.restorePendingReplies(ctx)
		if err != nil || n != 0 {
			t.Fatalf("departed user must not be armed, restored = %d err=%v", n, err)
		}
		if _, ok, err := db.GetGreetingMsg(ctx, testChatID, testUserID); err != nil || ok || fc.callCount("deleteMessage") != 1 {
			t.Fatalf("departed user's greeting survived restart: %v / %v / %v", ok, err, fc.callList())
		}
		waitFor(t, func() bool {
			k := statsKinds(t, db, testChatID, testUserID)
			return k[storage.EventLeft] == 1
		})
		k := statsKinds(t, db, testChatID, testUserID)
		if k[storage.EventKick]+k[storage.EventBan] != 0 {
			t.Fatalf("silent-user punish for departed user: %v", k)
		}
		rows, err := db.LoadAllPendingReplies(ctx)
		if err != nil || len(rows) != 0 {
			t.Fatalf("reply rows = %v err=%v, want empty", rows, err)
		}
	})
}
