package bot

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"

	"github.com/menand/AntiSpamBot/internal/storage"
)

// TestPunishReasonColumns — наказания пишут машиночитаемый reason в events:
// капча — «captcha», молчание — «noreply». По этим значениям /unmute и
// /whitelist строят списки «10 последних» (RecentEventUsers с фильтром
// причин), потеря значения ломает их молча.
func TestPunishReasonColumns(t *testing.T) {
	tests := []struct {
		name        string
		noreply     bool // true — путь replyWaitLoop, false — onFail
		preAttempts int
		wantKind    storage.EventKind
	}{
		{"капча: тихий кик", false, 0, storage.EventKick},
		{"капча: бан", false, 2, storage.EventBan},
		{"молчание: тихий кик", true, 0, storage.EventKick},
		{"молчание: бан", true, 2, storage.EventBan},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b, db, _ := newFlowBot(t)
			for range tc.preAttempts {
				if _, err := db.IncrementAttempt(ctx, testChatID, testUserID, attemptsTTL); err != nil {
					t.Fatal(err)
				}
			}
			wantReason := storage.ReasonCaptcha
			if tc.noreply {
				wantReason = storage.ReasonNoReply
				// Серия существует только в «с ответом»: цикл сверяет режим
				// перед карой и без него снял бы ожидание пассом.
				if err := db.SetWelcomeMode(ctx, testChatID, string(welcomeReply)); err != nil {
					t.Fatal(err)
				}
				if err := db.PutGreeting(ctx, testChatID, testUserID, 500, time.Now()); err != nil {
					t.Fatal(err)
				}
				// Серия исчерпана: финальная стадия с истёкшим дедлайном —
				// цикл карает за молчание (noreply), как прежний waitReplyTimeout.
				p := b.replies.Put(testChatID, testUserID,
					time.Now().Add(-time.Millisecond), 0, captchaStages, 0)
				b.replyWaitLoop(testChatID, testUserID, p)
			} else if err := b.onFail(ctx, putCaptcha(b, db, testChatID, testUserID, 77), "таймаут"); err != nil {
				t.Fatal(err)
			}

			list, err := db.RecentEventUsers(ctx, testChatID, 10,
				[]storage.EventKind{tc.wantKind}, []string{wantReason})
			if err != nil || len(list) != 1 || list[0].UserID != testUserID {
				t.Fatalf("event %s/%s not recorded: list=%+v err=%v",
					tc.wantKind, wantReason, list, err)
			}
			wrong := storage.ReasonNoReply
			if tc.noreply {
				wrong = storage.ReasonCaptcha
			}
			if list, _ := db.RecentEventUsers(ctx, testChatID, 10,
				[]storage.EventKind{tc.wantKind}, []string{wrong}); len(list) != 0 {
				t.Fatalf("event carried wrong reason %q: %+v", wrong, list)
			}
		})
	}
}

// TestRunCaptchaAborts — карательные обрывы до персистенса не оставляют
// капчи и снимают мьют; ушедший до отправки юзер получает left вместо
// фантомного кика; счастливый путь пишет pending-строку.
func TestRunCaptchaAborts(t *testing.T) {
	user := telego.User{ID: testUserID, FirstName: "Юзер"}

	t.Run("restrict упал — abort + releaseOnAbort, капчи нет", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		fc.err["restrictChatMember"] = &telegoapi.Error{ErrorCode: 400, Description: "no rights"}

		b.runCaptcha(testChatID, user, 0)

		kinds := statsKinds(t, db, testChatID, testUserID)
		if kinds[storage.EventAbort] != 1 || kinds[storage.EventLeft] != 0 ||
			kinds[storage.EventKick]+kinds[storage.EventBan] != 0 {
			t.Fatalf("kinds = %v, want exactly one abort (не «вышли сами»)", kinds)
		}
		if _, ok := b.store.Get(testChatID, testUserID); ok {
			t.Fatal("captcha must not survive a restrict failure")
		}
		if rows := pendingRows(t, db); len(rows) != 0 {
			t.Fatalf("pending rows = %d, want 0", len(rows))
		}
	})

	t.Run("отправка упала после ретраев — abort + releaseOnAbort", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		fc.err["sendPhoto"] = &telegoapi.Error{ErrorCode: 400, Description: "chat not found"}

		b.runCaptcha(testChatID, user, 0)

		kinds := statsKinds(t, db, testChatID, testUserID)
		if kinds[storage.EventAbort] != 1 || kinds[storage.EventLeft] != 0 {
			t.Fatalf("kinds = %v, funnel must close with abort", kinds)
		}
		if _, ok := b.store.Get(testChatID, testUserID); ok || len(pendingRows(t, db)) != 0 {
			t.Fatal("nothing may persist after a send failure")
		}
	})

	t.Run("юзер вышел до доставки — left, без наказания", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		fc.resp["getChatMember"] = `{"status":"left","user":{"id":7,"is_bot":false,"first_name":"Юзер"}}`

		b.runCaptcha(testChatID, user, 0)

		kinds := statsKinds(t, db, testChatID, testUserID)
		if kinds[storage.EventLeft] != 1 || kinds[storage.EventKick]+kinds[storage.EventBan] != 0 {
			t.Fatalf("departed user punished: %v", kinds)
		}
		if n := fc.callCount("deleteMessage"); n == 0 {
			t.Fatal("just-sent captcha message must be deleted")
		}
		if _, ok := b.store.Get(testChatID, testUserID); ok || len(pendingRows(t, db)) != 0 {
			t.Fatal("departed user must not get a live captcha")
		}
	})

	t.Run("промоушен в окне kickoff — пасс и release, серии нет", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		// К моменту live-чека отправки юзер уже администратор: ветка
		// промоушена в handleChatMember серию ещё не видит — в store её нет
		// (рестрикт уже лёг, Put ещё не было).
		fc.resp["getChatMember"] = `{"status":"administrator","user":{"id":7,"is_bot":false,"first_name":"Юзер"}}`

		b.runCaptcha(testChatID, user, 0)

		kinds := statsKinds(t, db, testChatID, testUserID)
		if kinds[storage.EventPass] != 1 || kinds[storage.EventKick]+kinds[storage.EventBan] != 0 {
			t.Fatalf("promoted admin must be passed, not punished: %v", kinds)
		}
		if n := fc.callCount("deleteMessage"); n == 0 {
			t.Fatal("just-sent captcha message must be deleted")
		}
		if _, ok := b.store.Get(testChatID, testUserID); ok || len(pendingRows(t, db)) != 0 {
			t.Fatal("series must not persist for a promoted admin")
		}
		// Первоначальный restrict + releaseOnAbort: мьют не переживает промоушен.
		if n := fc.callCount("restrictChatMember"); n < 2 {
			t.Fatalf("initial restrict + release expected, calls: %v", fc.callList())
		}
	})

	t.Run("счастливый путь — restrict, store, pending-строка", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)

		b.runCaptcha(testChatID, user, 0)

		if _, ok := b.store.Get(testChatID, testUserID); !ok {
			t.Fatal("captcha must be live in the store")
		}
		rows := pendingRows(t, db)
		if len(rows) != 1 {
			t.Fatalf("pending rows = %d, want 1", len(rows))
		}
		if fc.callCount("restrictChatMember") == 0 {
			t.Fatal("user must be restricted before the keyboard goes out")
		}
		b.cancelCaptchaSilent(testChatID, testUserID) // прибираем captchaStageLoop
	})

	t.Run("подготовка не записалась — права не меняются", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		_ = db.Close() // все записи падают — коррелирует с близким рестартом

		b.runCaptcha(testChatID, user, 0)

		if _, ok := b.store.Get(testChatID, testUserID); ok {
			t.Fatal("unpersistable captcha must be dropped")
		}
		if fc.callCount("restrictChatMember") != 0 {
			t.Fatalf("failed preparation must not change permissions, calls: %v", fc.callList())
		}
	})
}

// TestHandleApproveCallbackTakeMatch — capok: тот же stale-guard, что у cap:,
// и тот же success-путь (пасс, release, чистка pending).
func TestHandleApproveCallbackTakeMatch(t *testing.T) {
	approveQuery := func(from telego.User, msgID int) telego.CallbackQuery {
		return telego.CallbackQuery{
			ID:   "a1",
			From: from,
			Data: "capok:" + strconv.FormatInt(testUserID, 10),
			Message: &telego.Message{
				MessageID: msgID,
				Chat:      telego.Chat{ID: testChatID, Type: "supergroup"},
			},
		}
	}

	t.Run("клик по мёртвой клавиатуре не впускает живую капчу", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		live := putCaptcha(b, db, testChatID, testUserID, 100)

		if err := b.handleApproveCallback(nil, approveQuery(leftActor, 999)); err != nil {
			t.Fatal(err)
		}
		if p, ok := b.store.Get(testChatID, testUserID); !ok || p != live {
			t.Fatal("stale approve must leave the live captcha")
		}
		if fc.callCount("restrictChatMember") != 0 {
			t.Fatal("stale approve must not release")
		}
	})

	t.Run("живое «Впустить» выпускает юзера", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		fc.resp["getChatMember"] = `{"status":"administrator","user":{"id":9,"is_bot":false,"first_name":"Аня"}}`
		putCaptcha(b, db, testChatID, testUserID, 100)

		if err := b.handleApproveCallback(nil, approveQuery(leftActor, 100)); err != nil {
			t.Fatal(err)
		}
		if _, ok := b.store.Get(testChatID, testUserID); ok {
			t.Fatal("captcha must be taken by the approve")
		}
		if fc.callCount("restrictChatMember") == 0 {
			t.Fatal("approve must release the user")
		}
		if rows := pendingRows(t, db); len(rows) != 0 {
			t.Fatalf("pending rows = %d, want 0", len(rows))
		}
		kinds := statsKinds(t, db, testChatID, testUserID)
		if kinds[storage.EventPass] != 1 {
			t.Fatalf("pass events = %d, want 1 (%v)", kinds[storage.EventPass], kinds)
		}
	})
}

// TestOnFailBrokenCounterNeverBans — запрет санкции без сохранённого решения.
func TestOnFailBrokenCounterNeverBans(t *testing.T) {
	tests := []struct {
		name       string
		breakDB    bool // сломать IncrementAttempt (закрыть БД перед onFail)
		wantUnbans int  // kick = ban+unban; permaban = banShort без unban
	}{
		{"рабочий счётчик, последняя попытка — бан", false, 0},
		{"сломанный счётчик — санкция отложена", true, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b, db, fc := newFlowBot(t)
			serviceableChat(t, b, db, testChatID)
			b.cfg.MaxAttempts = 3
			for range 2 { // две попытки уже были
				if _, err := db.IncrementAttempt(ctx, testChatID, testUserID, attemptsTTL); err != nil {
					t.Fatal(err)
				}
			}
			p := putCaptcha(b, db, testChatID, testUserID, 77)
			if tc.breakDB {
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}

			if err := b.onFail(ctx, p, "тест"); (err != nil) != tc.breakDB {
				t.Fatalf("onFail error inconsistent with DB availability: %v", err)
			}
			if got := fc.callCount("unbanChatMember"); got != tc.wantUnbans {
				t.Fatalf("unban calls = %d, want %d (calls: %v)", got, tc.wantUnbans, fc.callList())
			}
			wantBans := 1
			if tc.breakDB {
				wantBans = 0
			}
			if n := fc.callCount("banChatMember"); n != wantBans {
				t.Fatalf("ban calls = %d, want %d", n, wantBans)
			}
		})
	}
}

// TestRunCaptchaShutdownInDelay — shutdown внутри окна CaptchaDelay: мьют
// снят, воронка закрыта abort'ом (join уже записан), капча не осталась.
func TestRunCaptchaShutdownInDelay(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cfg.CaptchaDelay = 80 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	b.runCtx = ctx
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	b.runCaptcha(testChatID, telego.User{ID: testUserID, FirstName: "Юзер"}, 0)

	kinds := statsKinds(t, db, testChatID, testUserID)
	if kinds[storage.EventAbort] != 1 || kinds[storage.EventLeft] != 0 {
		t.Fatalf("kinds = %v, want funnel closed with abort", kinds)
	}
	if _, ok := b.store.Get(testChatID, testUserID); ok || len(pendingRows(t, db)) != 0 {
		t.Fatal("shutdown must not leave a live captcha")
	}
	if n := fc.callCount("restrictChatMember"); n < 2 {
		t.Fatalf("restrict + release expected, restrict calls = %d (%v)",
			n, fc.callList())
	}
}

// TestOnUserJoinedTrustedAndSpammer — специальные входы: доверенный без капчи
// с дедупом дубль-доставки, известный спамер с мгновенным banRevoke, спамер
// при упавшем бане — обычная капча.
func TestOnUserJoinedTrustedAndSpammer(t *testing.T) {
	user := telego.User{ID: testUserID, FirstName: "Юзер"}
	chat := telego.Chat{ID: testChatID, Type: "supergroup"}

	t.Run("доверенный — join+pass без капчи и рестрикта", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		if err := db.AddTrusted(context.Background(), testChatID, testUserID, time.Now()); err != nil {
			t.Fatal(err)
		}

		b.onUserJoined(chat, user, 0)
		waitFor(t, func() bool {
			k := statsKinds(t, db, testChatID, testUserID)
			return k[storage.EventJoin] == 1 && k[storage.EventPass] == 1
		})
		if _, ok := b.store.Get(testChatID, testUserID); ok {
			t.Fatal("trusted user must not get a captcha")
		}
		if fc.callCount("restrictChatMember") != 0 {
			t.Fatal("trusted user must not be restricted")
		}

		// Дубль-доставка в течение минуты — событий больше нет.
		b.onUserJoined(chat, user, 0)
		k := statsKinds(t, db, testChatID, testUserID)
		if k[storage.EventJoin] != 1 || k[storage.EventPass] != 1 {
			t.Fatalf("duplicate delivery double-counted: %v", k)
		}
	})

	t.Run("известный спамер — мгновенный banRevoke + spamban", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		if err := db.AddSpamBanned(context.Background(), testUserID, testChatID, time.Now()); err != nil {
			t.Fatal(err)
		}

		b.onUserJoined(chat, user, 0)
		waitFor(t, func() bool {
			return statsKinds(t, db, testChatID, testUserID)[storage.EventSpamBan] == 1
		})
		bodies := fc.callBodies("banChatMember")
		if len(bodies) != 1 || !strings.Contains(bodies[0], `"revoke_messages":true`) {
			t.Fatalf("banChatMember bodies = %v, want one with revoke_messages:true", bodies)
		}
		if n := fc.callCount("unbanChatMember"); n != 0 {
			t.Fatalf("spammer ban must be permanent, unban calls = %d", n)
		}
		k := statsKinds(t, db, testChatID, testUserID)
		if k[storage.EventKick]+k[storage.EventBan] != 0 {
			t.Fatalf("captcha punish events leaked into instant ban: %v", k)
		}
	})

	t.Run("спамер и неудавшийся бан — фолбэк на капчу", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		if err := db.AddSpamBanned(context.Background(), testUserID, testChatID, time.Now()); err != nil {
			t.Fatal(err)
		}
		fc.err["banChatMember"] = &telegoapi.Error{ErrorCode: 400, Description: "no rights"}

		b.onUserJoined(chat, user, 0)
		// Фолбэк стартует только после полной лестницы ретраев banRevoke
		// (~7 c) — ждём дольше дефолтного waitFor.
		deadline := time.Now().Add(15 * time.Second)
		for len(pendingRows(t, db)) != 1 {
			if time.Now().After(deadline) {
				t.Fatal("fallback captcha never armed")
			}
			time.Sleep(200 * time.Millisecond)
		}
		if _, ok := b.store.Get(testChatID, testUserID); !ok {
			t.Fatal("fallback captcha must be live in the store")
		}
		k := statsKinds(t, db, testChatID, testUserID)
		if k[storage.EventJoin] != 1 || k[storage.EventSpamBan] != 0 {
			t.Fatalf("failed-ban fallback must record plain join, got %v", k)
		}
		b.cancelCaptchaSilent(testChatID, testUserID) // прибираем captchaStageLoop
	})
}

// TestCaptchaCallbacksServiceabilityGate — капча в необслуживаемом чате не
// решается и не наказывает (стартовое окно после рестарта).
func TestCaptchaCallbacksServiceabilityGate(t *testing.T) {
	ctx := context.Background()
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	putCaptcha(b, db, testChatID, testUserID, 100)
	if err := db.SetChatApproval(ctx, testChatID, storage.ChatRejected); err != nil {
		t.Fatal(err)
	}
	b.delApprovalCache(testChatID)

	if err := b.handleCallback(nil, captchaQuery("q10", testUserID, 2, 100)); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.store.Get(testChatID, testUserID); !ok {
		t.Fatal("captcha in unserviceable chat must not be resolvable")
	}
	if n := fc.callCount("restrictChatMember"); n != 0 {
		t.Fatalf("unserviceable chat must not trigger release/punish, calls: %v", fc.callList())
	}

	// «Впустить» — тот же гейт, до живой проверки админства.
	b.cfg.OwnerIDs = map[int64]struct{}{9: {}}
	approve := telego.CallbackQuery{
		ID:   "q11",
		From: telego.User{ID: 9, FirstName: "Владелец"},
		Data: "capok:" + itoa64(testUserID),
		Message: &telego.Message{
			MessageID: 100,
			Chat:      telego.Chat{ID: testChatID, Type: "supergroup"},
		},
	}
	before := len(fc.callList())
	if err := b.handleApproveCallback(nil, approve); err != nil {
		t.Fatal(err)
	}
	for _, m := range fc.callList()[before:] {
		if m == "restrictChatMember" || m == "getChatMember" {
			t.Fatalf("approve in dead chat must not call %s", m)
		}
	}
	if _, ok := b.store.Get(testChatID, testUserID); !ok {
		t.Fatal("captcha in unserviceable chat must not be approvable")
	}
}

// TestHandleCallbackInaccessibleMessageStale — недоступное сообщение
// (InaccessibleMessage) считается устаревшей клавиатурой: живую капчу оно
// не решает.
func TestHandleCallbackInaccessibleMessageStale(t *testing.T) {
	t.Run("ответ юзера", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		live := putCaptcha(b, db, testChatID, testUserID, 100)

		query := telego.CallbackQuery{
			ID:   "q12",
			From: telego.User{ID: testUserID, FirstName: "Юзер"},
			Data: "cap:" + itoa64(testUserID) + ":2", // верный индекс, но сообщение недоступно
			Message: &telego.InaccessibleMessage{
				Chat:      telego.Chat{ID: testChatID, Type: "supergroup"},
				MessageID: 999,
			},
		}
		if err := b.handleCallback(nil, query); err != nil {
			t.Fatal(err)
		}
		if p, ok := b.store.Get(testChatID, testUserID); !ok || p != live {
			t.Fatal("inaccessible message must not resolve the live captcha")
		}
		if n := fc.callCount("restrictChatMember"); n != 0 {
			t.Fatalf("stale click must not release the user, calls: %v", fc.callList())
		}
	})

	t.Run("кнопка админа", func(t *testing.T) {
		b, db, _ := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		live := putCaptcha(b, db, testChatID, testUserID, 100)
		b.cfg.OwnerIDs = map[int64]struct{}{9: {}}

		query := telego.CallbackQuery{
			ID:   "q13",
			From: telego.User{ID: 9, FirstName: "Владелец"},
			Data: "capok:" + itoa64(testUserID),
			Message: &telego.InaccessibleMessage{
				Chat:      telego.Chat{ID: testChatID, Type: "supergroup"},
				MessageID: 999,
			},
		}
		if err := b.handleApproveCallback(nil, query); err != nil {
			t.Fatal(err)
		}
		if p, ok := b.store.Get(testChatID, testUserID); !ok || p != live {
			t.Fatal("inaccessible message must not approve the live captcha")
		}
	})
}

// TestJoinedLinePrecedence — цепочка фолбэков строки входа в карточке.
func TestJoinedLinePrecedence(t *testing.T) {
	ctx := context.Background()
	const chat = int64(-300)
	const user = int64(42)
	old := time.Now().Add(-30 * 24 * time.Hour)

	cases := []struct {
		name    string
		setup   func(db *storage.DB)
		wantHas string
		wantNot string
	}{
		{"строка members главнее всего", func(db *storage.DB) {
			db.UpsertMember(ctx, chat, user, old) //nolint:errcheck // test setup
		}, "Последний вход", "видимо"},
		{"bot_added_at второй", func(db *storage.DB) {
			db.RememberChat(ctx, storage.ChatInfo{ChatID: chat, Title: "C", Type: "supergroup"}) //nolint:errcheck // test setup
			db.SetChatBotAddedAtIfEmpty(ctx, chat, old)                                          //nolint:errcheck // test setup
		}, "дата моего добавления", ""},
		{"раннее событие третий", func(db *storage.DB) {
			db.RememberChat(ctx, storage.ChatInfo{ChatID: chat, Title: "C", Type: "supergroup"}) //nolint:errcheck // test setup
			db.RecordEvent(ctx, chat, user, storage.EventJoin, old, "")                          //nolint:errcheck // test setup
		}, "самое раннее событие", ""},
		{"ничего не известно — последний", func(*storage.DB) {}, "Дата входа неизвестна", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, db, _ := newFlowBot(t)
			tc.setup(db)
			got := b.joinedLine(chat, user)
			if !strings.Contains(got, tc.wantHas) {
				t.Errorf("line %q must contain %q", got, tc.wantHas)
			}
			if tc.wantNot != "" && strings.Contains(got, tc.wantNot) {
				t.Errorf("line %q must NOT contain %q", got, tc.wantNot)
			}
		})
	}
}

func TestNotifyCaptchaFail(t *testing.T) {
	t.Run("captcha_notify only count=1", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		ctx := context.Background()
		chatID := int64(testChatID)
		serviceableChat(t, b, db, chatID)
		b.cfg.OwnerIDs = map[int64]struct{}{10: {}, 20: {}}

		// Owner 10 has captcha_notify only.
		_ = db.SetCaptchaNotify(ctx, 10, true)
		// Owner 20 has mod_notify only.
		_ = db.SetModNotify(ctx, 20, true)

		b.notifyCaptchaFail(chatID, 999, storage.EventKick, "не прошёл капчу", 1)

		deadline := time.Now().Add(3 * time.Second)
		for fc.callCount("sendMessage") == 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}

		// count=1: only captcha_notify subscriber (owner 10), NOT mod_notify (owner 20).
		sends := sendsTo(fc)
		if len(sends) != 1 {
			t.Fatalf("count=1: expected 1 sendMessage, got %d", len(sends))
		}
		if !sendsToUser(sends, 10) {
			t.Fatal("count=1: must notify captcha_notify subscriber (owner 10)")
		}
	})

	t.Run("count>=2 merges captcha_notify + mod_notify", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		ctx := context.Background()
		chatID := int64(testChatID)
		serviceableChat(t, b, db, chatID)
		b.cfg.OwnerIDs = map[int64]struct{}{10: {}, 20: {}, 30: {}}

		// Owner 10: captcha_notify only.
		_ = db.SetCaptchaNotify(ctx, 10, true)
		// Owner 20: mod_notify only.
		_ = db.SetModNotify(ctx, 20, true)
		// Owner 30: both.
		_ = db.SetCaptchaNotify(ctx, 30, true)
		_ = db.SetModNotify(ctx, 30, true)

		b.notifyCaptchaFail(chatID, 999, storage.EventKick, "не прошёл капчу", 2)

		deadline := time.Now().Add(3 * time.Second)
		for fc.callCount("sendMessage") == 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}

		// count=2: captcha_notify (10, 30) + mod_notify (20) — 30 deduped.
		sends := sendsTo(fc)
		if len(sends) != 3 {
			t.Fatalf("count=2: expected 3 sendMessage calls, got %d", len(sends))
		}
		for _, id := range []int64{10, 20, 30} {
			if !sendsToUser(sends, id) {
				t.Errorf("count=2: must notify owner %d", id)
			}
		}
	})

	t.Run("no subscribers sends nothing", func(t *testing.T) {
		b, db, fc := newFlowBot(t)
		chatID := int64(testChatID)
		serviceableChat(t, b, db, chatID)
		b.cfg.OwnerIDs = map[int64]struct{}{10: {}}
		// No notify settings for owner 10.

		b.notifyCaptchaFail(chatID, 999, storage.EventKick, "не прошёл капчу", 1)

		deadline := time.Now().Add(3 * time.Second)
		for fc.callCount("sendMessage") == 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if n := fc.callCount("sendMessage"); n != 0 {
			t.Fatalf("no subscribers: expected 0 sendMessage, got %d", n)
		}
	})
}

// Смена стадии удерживает kickoff до сетевого удаления старого сообщения.
func TestCaptchaTransitionHoldsKickoffBeforeDeletingOldMessage(t *testing.T) {
	ctx := context.Background()
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)

	if err := db.PutPending(ctx, storage.PendingRow{
		ChatID: testChatID, UserID: testUserID, MessageID: 10,
		CorrectIdx: 2, ExpiresAt: time.Now().Add(1500 * time.Millisecond), Stage: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := b.restorePending(ctx); err != nil || n != 1 {
		t.Fatalf("restored = %d err=%v, want 1/nil", n, err)
	}

	// Попытка дубликата попадает точно в прежнее окно Take → BeginKickoff.
	var dupOnce sync.Once
	fc.errWhen = func(method string, _ *telegoapi.RequestData) bool {
		if method == "deleteMessage" {
			dupOnce.Do(func() {
				if b.store.BeginKickoff(testChatID, testUserID) {
					t.Error("duplicate acquired the transitioning captcha")
				}
			})
		}
		return false
	}
	defer b.cancelCaptchaSilent(testChatID, testUserID)

	// Stage меняется ещё до отправки фото. Ждём активации той же
	// карточки и в БД, и в памяти после проверки членства.
	waitFor(t, func() bool {
		rows := pendingRows(t, db)
		p, ok := b.store.Get(testChatID, testUserID)
		return ok && p.Stage == 2 && p.MessageID > 0 && len(rows) == 1 &&
			rows[0].Stage == 2 && rows[0].MessageID == p.MessageID
	})
	k := statsKinds(t, db, testChatID, testUserID)
	for kind, n := range k {
		if n != 0 {
			t.Fatalf("смена стадии не должна писать события (%s): %v", kind, k)
		}
	}
	if n := fc.callCount("sendPhoto"); n != 1 {
		t.Fatalf("sendPhoto = %d, want one next stage", n)
	}
}
