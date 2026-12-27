package bot

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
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
	t.Run("same batch", func(t *testing.T) { checkMigrationBatches(t, false) })
	t.Run("split", func(t *testing.T) { checkMigrationBatches(t, true) })
}

func checkMigrationBatches(t *testing.T, split bool) {
	t.Helper()
	b, db, fc := newFlowBot(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	serviceableChat(t, b, db, migratedOldID)
	const before = `[
		{"update_id":100,"message":{"message_id":1,"chat":{"id":-100100,"type":"group"}}},
		{"update_id":101,"my_chat_member":{"chat":{"id":-100100,"type":"group"},
			"old_chat_member":{"status":"member","user":{"id":42,"is_bot":true}},
			"new_chat_member":{"status":"left","user":{"id":42,"is_bot":true}}}}`
	const after = `{"update_id":102,"message":{"message_id":2,"chat":{"id":-100100,"type":"group"},"migrate_to_chat_id":-100200}},
		{"update_id":103,"message":{"message_id":3,"chat":{"id":-100200,"type":"supergroup"}}},
		{"update_id":104,"message":{"message_id":4,"chat":{"id":-100200,"type":"supergroup"},"migrate_from_chat_id":-100100}}
	]`
	fc.respSeq["getUpdates"] = []string{before + "," + after, "[]"}
	if split {
		fc.respSeq["getUpdates"] = []string{before + "]", "[" + after, "[]"}
	}
	wantPolls := len(fc.respSeq["getUpdates"])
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
		if polls == wantPolls {
			cancel()
		}
	}); err != nil {
		t.Fatal(err)
	}
	if polls != wantPolls || statsKinds(t, db, migratedNewID, testUserID)[storage.EventJoin] != 1 {
		t.Fatal("old update was not moved exactly once")
	}
}

func TestPollingWaitsForHandlersAndSkipsSavedUpdates(t *testing.T) {
	b, db, fc := newFlowBot(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := db.MarkTelegramUpdateHandled(ctx, b.me.ID, 41, 0); err != nil {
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
	if saved, _, err := db.HandledTelegramUpdates(t.Context(), b.me.ID); err != nil || len(saved) != 0 {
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

func TestPollingReplayCountsGroupMessageOnce(t *testing.T) {
	b, db, _ := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	m := &telego.Message{Chat: telego.Chat{ID: testChatID, Type: "supergroup"}, MessageID: 5, Date: time.Now().Unix(), From: &telego.User{ID: testUserID}, Text: "test"}
	u := telego.Update{UpdateID: 11, Message: m}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	routes := &th.HandlerGroup{}
	routes.HandleMessage(func(c *th.Context, m telego.Message) error {
		err := b.handleGroupMessage(c, m)
		cancel()
		return err
	})
	b.handlePolledUpdate(ctx, routes, u)
	ids, _, err := db.HandledTelegramUpdates(b.runCtx, b.me.ID)
	if err != nil || !ids[11] {
		t.Fatalf("expected committed update, got %v %v", ids, err)
	}
	b.handlePolledUpdate(t.Context(), routes, u)
	n, err := db.UserMessageTotal(b.runCtx, testChatID, testUserID)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("one update counted %d times", n)
	}
	stats, err := db.QueryStats(b.runCtx, testChatID, time.Now().Add(-24*time.Hour), time.Now().Add(24*time.Hour))
	if err != nil || stats.MsgNewcomer+stats.MsgOldtimer != 1 {
		t.Fatalf("daily counts: %+v %v", stats, err)
	}
}

func TestPollingRestoresGroupDeparture(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, migratedOldID)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := db.MarkTelegramUpdateHandled(ctx, b.me.ID, 100, migratedOldID); err != nil {
		t.Fatal(err)
	}
	fc.respSeq["getUpdates"] = []string{"[]", "[]"}
	polls := 0
	if err := b.pollUpdates(ctx, &th.HandlerGroup{}, func() {
		polls++
		if polls == 2 {
			cancel()
		}
	}); err != nil {
		t.Fatal(err)
	}
	if polls != 2 || b.chatServiceable(migratedOldID) {
		t.Fatal("ordinary departure was lost")
	}
}

func TestGroupRejoinClearsDepartureBeforeNextPoll(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, migratedOldID)
	fc.respSeq["getUpdates"] = []string{`[
        {"update_id":100,"my_chat_member":{"chat":{"id":-100100,"type":"group"},
            "old_chat_member":{"status":"member","user":{"id":42,"is_bot":true}},
            "new_chat_member":{"status":"left","user":{"id":42,"is_bot":true}}}},
        {"update_id":101,"my_chat_member":{"chat":{"id":-100100,"type":"group"},
            "old_chat_member":{"status":"left","user":{"id":42,"is_bot":true}},
            "new_chat_member":{"status":"member","user":{"id":42,"is_bot":true}}}}
    ]`}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	routes := &th.HandlerGroup{}
	routes.Handle(func(_ *th.Context, update telego.Update) error {
		if update.UpdateID != 101 {
			t.Errorf("unexpected update %d", update.UpdateID)
		}
		cancel()
		return nil
	}, th.AnyMyChatMember())
	if err := b.pollUpdates(ctx, routes, func() {}); err != nil {
		t.Fatal(err)
	}
	handled, departures, err := db.HandledTelegramUpdates(t.Context(), b.me.ID)
	if err != nil || !handled[100] || len(departures) != 0 {
		t.Fatalf("stale departure after rejoin: %v / %v / %v", handled, departures, err)
	}
}

func TestStartupFullUnbanWaitsForQueuedBan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restart.db")
	b, _ := replyAnchorBot(t, path)
	const other = -100300
	for _, id := range []int64{testChatID, migratedNewID, other} {
		serviceableChat(t, b, b.db, id)
	}
	if _, err := b.execUnmod("f", testChatID, testUserID, &fullUnbanRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := b.db.Close(); err != nil {
		t.Fatal(err)
	}

	r, _, fc := newFlowBot(t)
	r.cfg.DBPath = path
	// Бан во второй пачке. В третьем запросе имитируем ожидание сети.
	first := make([]string, 100)
	for i := range first {
		first[i] = fmt.Sprintf(`{"update_id":%d}`, i+1)
	}
	fc.respSeq["getUpdates"] = []string{
		"[" + strings.Join(first, ",") + "]",
		fmt.Sprintf(`[{"update_id":101,"chat_member":{"chat":{"id":%d,"type":"supergroup"},
			"from":{"id":99},"date":%d,"old_chat_member":{"status":"member","user":{"id":%d}},
			"new_chat_member":{"status":"kicked","user":{"id":%d}}}}]`, migratedNewID, time.Now().Unix()+1, testUserID, testUserID),
		"[]",
	}
	fc.errSeq["getUpdates"] = []*telegoapi.Error{nil, nil, {ErrorCode: 502}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	polls := 0
	fc.errWhen = func(method string, data *telegoapi.RequestData) bool {
		switch method {
		case "getUpdates":
			polls++
			var params telego.GetUpdatesParams
			if err := json.Unmarshal(data.BodyRaw, &params); err != nil || polls <= 2 && params.Timeout != 0 {
				t.Errorf("poll %d: %+v / %v", polls, params, err)
			}
		case "unbanChatMember":
			cancel()
		}
		return false
	}
	if err := r.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if calls := fc.callBodies("unbanChatMember"); len(calls) != 1 || !strings.Contains(calls[0], `"chat_id":-100300`) {
		t.Fatalf("only unaffected chat should be unbanned: %v", calls)
	}
}

func TestGroupDepartureSurvivesFailedCleanup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "departure.db")
	b, fc := replyAnchorBot(t, path)
	serviceableChat(t, b, b.db, migratedOldID)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("CREATE TRIGGER stop_delete BEFORE DELETE ON chats BEGIN SELECT RAISE(ABORT, 'test'); END"); err != nil {
		t.Fatal(err)
	}
	if err := b.db.MarkTelegramUpdateHandled(t.Context(), b.me.ID, 100, migratedOldID); err != nil {
		t.Fatal(err)
	}
	// Повторный выход отменяет отложенный вход. После снятия сбоя
	// очистка должна закончиться в том же цикле polling, без рестарта.
	fc.respSeq["getUpdates"] = []string{`[
		{"update_id":101,"my_chat_member":{"chat":{"id":-100100,"type":"group"},
			"old_chat_member":{"status":"left","user":{"id":42,"is_bot":true}},
			"new_chat_member":{"status":"member","user":{"id":42,"is_bot":true}}}},
		{"update_id":102,"my_chat_member":{"chat":{"id":-100100,"type":"group"},
			"old_chat_member":{"status":"member","user":{"id":42,"is_bot":true}},
			"new_chat_member":{"status":"left","user":{"id":42,"is_bot":true}}}}
	]`, "[]", "[]"}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	routes := &th.HandlerGroup{}
	routes.Handle(func(_ *th.Context, u telego.Update) error {
		t.Errorf("obsolete rejoin replayed: %d", u.UpdateID)
		return nil
	})
	polls := 0
	if err := b.pollUpdates(ctx, routes, func() {
		polls++
		switch polls {
		case 2:
			if _, err := raw.Exec("DROP TRIGGER stop_delete"); err != nil {
				t.Fatal(err)
			}
			time.Sleep(pollRetry)
		case 3:
			cancel()
		}
	}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := b.db.GetChat(t.Context(), migratedOldID); err != nil || found {
		t.Fatalf("departure not retried: %v / %v", found, err)
	}
	if ids, _, err := b.db.HandledTelegramUpdates(t.Context(), b.me.ID); err != nil || len(ids) != 0 {
		t.Fatalf("stale marker: %v / %v", ids, err)
	}
}

func TestDepartureFailureIsolated(t *testing.T) {
	for _, kind := range []string{"group", "supergroup"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "chats.db")
			b, fc := replyAnchorBot(t, path)
			serviceableChat(t, b, b.db, migratedOldID)
			serviceableChat(t, b, b.db, migratedNewID)
			raw, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if _, err := raw.Exec(`CREATE TRIGGER stop_delete BEFORE DELETE ON chats
				WHEN OLD.chat_id = -100100 BEGIN SELECT RAISE(ABORT, 'test'); END`); err != nil {
				t.Fatal(err)
			}
			fc.respSeq["getUpdates"] = []string{
				fmt.Sprintf(`[{"update_id":100,"my_chat_member":{"chat":{"id":-100100,"type":%q},
				"old_chat_member":{"status":"member","user":{"id":42,"is_bot":true}},
				"new_chat_member":{"status":"kicked","user":{"id":42,"is_bot":true}}}}]`, kind),
				fmt.Sprintf(`[{"update_id":101,"my_chat_member":{"chat":{"id":-100100,"type":%q},"from":{"id":99},
				"old_chat_member":{"status":"kicked","user":{"id":42,"is_bot":true}},
				"new_chat_member":{"status":"member","user":{"id":42,"is_bot":true}}}}]`, kind),
				`[{"update_id":102,"message":{"message_id":1,"chat":{"id":-100200,"type":"supergroup"}}}]`,
				"[]", "[]",
			}
			routes := &th.HandlerGroup{}
			routes.Handle(b.handleMyChatMember, th.AnyMyChatMember())
			received := 0
			routes.HandleMessage(func(_ *th.Context, m telego.Message) error {
				if m.Chat.ID == migratedNewID && b.chatServiceable(m.Chat.ID) {
					received++
				}
				return nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			polls := 0
			if err := b.pollUpdates(ctx, routes, func() {
				polls++
				if polls == 5 {
					cancel()
				}
			}); err != nil {
				t.Fatal(err)
			}
			if received != 1 || polls != 5 || b.chatServiceable(migratedOldID) {
				t.Fatalf("other chat received %d, polls %d, departed allowed %t", received, polls, b.chatServiceable(migratedOldID))
			}
			if _, deps, err := b.db.HandledTelegramUpdates(t.Context(), b.me.ID); err != nil || deps[100] != migratedOldID {
				t.Fatalf("lost departure after confirmation: %v / %v", deps, err)
			}
			if err := b.db.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec("DROP TRIGGER stop_delete"); err != nil {
				t.Fatal(err)
			}
			// После рестарта вернувшийся чат должен запросить одобрение заново.
			r, caller := replyAnchorBot(t, path)
			caller.resp["getUpdates"] = "[]"
			restarted := &th.HandlerGroup{}
			restarted.Handle(r.handleMyChatMember, th.AnyMyChatMember())
			ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
			defer stop()
			polls = 0
			if err := r.pollUpdates(ctx, restarted, func() {
				polls++
				if polls == 3 {
					stop()
				}
			}); err != nil {
				t.Fatal(err)
			}
			if status, ok, err := r.db.GetChatApproval(t.Context(), migratedOldID); err != nil || !ok || status != storage.ChatPending {
				t.Fatalf("rejoin lost or stale approval: %s / %v / %v", status, ok, err)
			}
			if ids, _, err := r.db.HandledTelegramUpdates(t.Context(), r.me.ID); err != nil || len(ids) != 0 {
				t.Fatalf("stale updates after recovery: %v / %v", ids, err)
			}
		})
	}
}
