package bot

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"
	th "github.com/mymmrac/telego/telegohandler"

	"github.com/menand/AntiSpamBot/internal/storage"
)

func TestPollingOrdersUpdatesAcrossMigration(t *testing.T) {
	b, db, fc := newFlowBot(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	serviceableChat(t, b, db, migratedOldID)
	fc.respSeq["getUpdates"] = []string{`[
		{"update_id":100,"message":{"message_id":1,"chat":{"id":-100100,"type":"group"}}},
		{"update_id":101,"my_chat_member":{"chat":{"id":-100100,"type":"group"},
			"old_chat_member":{"status":"member","user":{"id":42,"is_bot":true}},
			"new_chat_member":{"status":"left","user":{"id":42,"is_bot":true}}}},
		{"update_id":102,"message":{"message_id":2,"chat":{"id":-100100,"type":"group"},"migrate_to_chat_id":-100200}},
		{"update_id":103,"message":{"message_id":3,"chat":{"id":-100200,"type":"supergroup"}}},
		{"update_id":104,"message":{"message_id":4,"chat":{"id":-100200,"type":"supergroup"},"migrate_from_chat_id":-100100}}
	]`, `[]`}
	routes := &th.HandlerGroup{}
	routes.Handle(b.handleMyChatMember, th.AnyMyChatMember())
	routes.HandleMessage(func(thCtx *th.Context, msg telego.Message) error {
		switch msg.MessageID {
		case 1:
			if !b.chatServiceable(migratedOldID) || b.chatServiceable(migratedNewID) {
				t.Error("old update handled after migration")
			}
			return db.RecordEvent(ctx, migratedOldID, testUserID, storage.EventJoin, time.Now(), "")
		case 3:
			if b.chatServiceable(migratedOldID) || !b.chatServiceable(migratedNewID) {
				t.Error("new update handled before migration")
			}
			return nil
		default:
			return b.handleGroupMessage(thCtx, msg)
		}
	})
	polls := 0
	if err := b.pollUpdates(ctx, routes, func() {
		polls++
		if polls == 2 {
			cancel()
		}
	}); err != nil {
		t.Fatal(err)
	}
	if polls != 2 || statsKinds(t, db, migratedNewID, testUserID)[storage.EventJoin] != 1 {
		t.Fatal("old update was not moved exactly once")
	}
}

func TestPollingWaitsForHandlersAndSkipsSavedUpdates(t *testing.T) {
	b, db, fc := newFlowBot(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := db.MarkTelegramUpdateHandled(ctx, b.me.ID, 41); err != nil {
		t.Fatal(err)
	}
	fc.errSeq["getUpdates"] = []*telegoapi.Error{{ErrorCode: 409}, nil}
	fc.respSeq["getUpdates"] = []string{`[]`, `[{"update_id":41},{"update_id":42}]`, `[]`}
	requests := make(chan telego.GetUpdatesParams, 4)
	var requestsMade int
	fc.errWhen = func(method string, data *telegoapi.RequestData) bool {
		if method == "getUpdates" {
			requestsMade++
			var params telego.GetUpdatesParams
			if err := json.Unmarshal(data.BodyRaw, &params); err != nil {
				t.Error(err)
			}
			requests <- params
			if requestsMade == 4 {
				cancel()
			}
		}
		return false
	}
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var successes atomic.Int32
	routes := &th.HandlerGroup{}
	routes.Handle(func(_ *th.Context, update telego.Update) error {
		if update.UpdateID != 42 {
			t.Errorf("already completed update replayed: %d", update.UpdateID)
			return nil
		}
		close(entered)
		<-release
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- b.pollUpdates(ctx, routes, func() { successes.Add(1) }) }()
	read := func() telego.GetUpdatesParams {
		t.Helper()
		select {
		case p := <-requests:
			return p
		case <-ctx.Done():
			t.Fatal("getUpdates request timed out")
			return telego.GetUpdatesParams{}
		}
	}
	if first, second := read(), read(); first.Timeout <= 0 || first.Offset != 0 || second.Offset != 0 {
		t.Fatalf("wrong request after retry: %+v / %+v", first, second)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("handler did not receive update")
	}
	if n := successes.Load(); n != 1 {
		t.Fatalf("a rejected poll counted as ready: %d successful polls", n)
	}
	select {
	case p := <-requests:
		t.Fatalf("unfinished update was confirmed: %+v", p)
	default:
	}
	unblock()
	if ack, idle := read(), read(); ack.Offset != 43 || idle.Offset != 0 {
		t.Fatalf("wrong confirmation or idle offset: %+v / %+v", ack, idle)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if saved, err := db.HandledTelegramUpdates(t.Context(), b.me.ID); err != nil || len(saved) != 0 {
		t.Fatalf("confirmed update IDs were retained: %v / %v", saved, err)
	}
}

func TestQueuedAnswerPrecedesRestoredTimer(t *testing.T) {
	b, db, fc := newFlowBot(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	b.runCtx = ctx
	serviceableChat(t, b, db, testChatID)
	if err := db.SetWelcomeMode(ctx, testChatID, string(welcomeReply)); err != nil {
		t.Fatal(err)
	}
	if err := db.PutGreeting(ctx, testChatID, testUserID, 101, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := db.PutPendingReply(ctx, storage.PendingReply{ChatID: testChatID, UserID: testUserID, Stage: 3, GreetingMsgID: 101, ExpiresAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	b.restoredTimers = make([]func(), 0)
	if n, err := b.restorePendingReplies(ctx); n != 1 || err != nil {
		t.Fatalf("restore %d: %v", n, err)
	}
	if len(b.restoredTimers) != 1 {
		t.Fatal("timer did not wait for polling")
	}
	fc.respSeq["getUpdates"] = []string{`[{"update_id":42}]`, `[]`}
	polls := 0
	fc.errWhen = func(method string, _ *telegoapi.RequestData) bool {
		if method == "getUpdates" {
			polls++
			if polls == 2 {
				cancel()
			}
		}
		return false
	}
	r := &th.HandlerGroup{}
	r.Handle(func(_ *th.Context, _ telego.Update) error {
		if len(b.restoredTimers) != 1 {
			t.Error("timer started before backlog was processed")
		}
		if p, err := b.replyWaitSatisfied(testChatID, testUserID); err != nil || p == nil {
			t.Errorf("queued answer: %v / %v", p, err)
		}
		return nil
	})
	if err := b.pollUpdates(ctx, r, func() {}); err != nil {
		t.Fatal(err)
	}
	if len(b.restoredTimers) != 0 || fc.callCount("banChatMember") != 0 || statsKinds(t, db, testChatID, testUserID)[storage.EventPass] != 1 {
		t.Fatal("queued answer was not applied before timer")
	}
}
