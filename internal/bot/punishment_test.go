package bot

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"

	"github.com/menand/AntiSpamBot/internal/storage"
)

func TestKickRecoveryKeepsAttemptAndBanOwnership(t *testing.T) {
	for _, reason := range []string{storage.ReasonCaptcha, storage.ReasonNoReply} {
		for _, scenario := range []struct {
			name, fail           string
			crash, newer         bool
			wantBans, wantUnbans int
		}{
			{name: "ban rejected", fail: "banChatMember", wantBans: 1, wantUnbans: 1},
			{name: "unban rejected", fail: "unbanChatMember", wantUnbans: 1},
			{name: "crash after ban succeeded", crash: true, wantUnbans: 1},
			{name: "new manual ban before unban", fail: "unbanChatMember", newer: true},
		} {
			t.Run(reason+"/"+scenario.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "punishment.db")
				b, fc := replyAnchorBot(t, path)
				ctx := b.runCtx
				serviceableChat(t, b, b.db, testChatID)
				if err := b.db.SetWelcomeMode(ctx, testChatID, string(welcomeReply)); err != nil {
					t.Fatal(err)
				}
				run := expirePunishmentCheck(t, b, reason)
				old := kickUnbanBackoffs
				kickUnbanBackoffs = []time.Duration{0, time.Millisecond}
				t.Cleanup(func() { kickUnbanBackoffs = old })
				if scenario.crash {
					interruptAfterKickBan(t, b, fc, run)
				} else {
					fc.err[scenario.fail] = &telegoapi.Error{ErrorCode: 403, Description: "no rights"}
					run()
				}
				p, ok, err := b.db.GetPunishment(ctx, testChatID, testUserID)
				if err != nil || !ok || p.Attempt != 1 || p.Kind != storage.EventKick ||
					p.BanConfirmed != (scenario.fail == "unbanChatMember") {
					t.Fatalf("durable phase: %+v, %v, %v", p, ok, err)
				}
				if k := statsKinds(t, b.db, testChatID, testUserID); k[storage.EventKick] != 0 {
					t.Fatalf("kick recorded before completion: %v", k)
				}
				if err := b.db.Close(); err != nil {
					t.Fatal(err)
				}

				restarted, recovered := replyAnchorBot(t, path)
				ctx = restarted.runCtx
				if scenario.wantBans == 0 {
					until := p.BanUntil
					if scenario.newer {
						until = 0
					}
					recovered.resp["getChatMember"] = fmt.Sprintf(
						`{"status":"kicked","until_date":%d,"user":{"id":7}}`, until)
				}
				if n, err := restarted.restorePending(ctx); err != nil || n != 0 {
					t.Fatalf("old captcha armed instead of using its decision: %d, %v", n, err)
				}
				if n, err := restarted.restorePendingReplies(ctx); err != nil || n != 0 {
					t.Fatalf("old reply armed instead of using its decision: %d, %v", n, err)
				}
				restarted.reconcilePunishments(ctx)
				restarted.reconcilePunishments(ctx)
				if recovered.callCount("banChatMember") != scenario.wantBans ||
					recovered.callCount("unbanChatMember") != scenario.wantUnbans {
					t.Fatalf("wrong phase replay: %v", recovered.callList())
				}
				if scenario.wantBans > 0 && !strings.Contains(recovered.callBodies("banChatMember")[0],
					fmt.Sprintf(`"until_date":%d`, p.BanUntil)) {
					t.Fatalf("retry changed the temporary ban's identity: %v", recovered.callList())
				}
				if count, err := restarted.db.AttemptCount(ctx, testChatID, testUserID, attemptsTTL); err != nil || count != 1 {
					t.Fatalf("recovery counted one failure as %d attempts, err=%v", count, err)
				}
				if rows, err := restarted.db.LoadPunishments(ctx); err != nil || len(rows) != 0 {
					t.Fatalf("decision did not settle: %+v, %v", rows, err)
				}
				if k := statsKinds(t, restarted.db, testChatID, testUserID); k[storage.EventKick] != scenario.wantUnbans ||
					k[storage.EventBan] != 0 {
					t.Fatalf("unexpected terminal event: %v", k)
				}
			})
		}
	}
}

func TestDeferredEphemeralCaptchaOutcomeSurvivesRestart(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(fmt.Sprintf("timeout=%t", timeout), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ephemeral.db")
			b, fc := replyAnchorBot(t, path)
			ctx := b.runCtx
			serviceableChat(t, b, b.db, testChatID)
			p := b.store.Put(testChatID, testUserID, 0, 1, time.Now(), 0, 77, captchaStages)
			if err := b.db.PutPending(ctx, storage.PendingRow{ChatID: testChatID, UserID: testUserID,
				EphemeralID: p.EphemeralID, Stage: p.Stage, ExpiresAt: p.ExpiresAt}); err != nil {
				t.Fatal(err)
			}
			fc.err["getChatMember"] = &telegoapi.Error{ErrorCode: 500}
			if timeout {
				b.advanceCaptchaStage(ctx, testChatID, testUserID, p)
			} else {
				q := captchaQuery("wrong", testUserID, 0, 0)
				q.Message.Message().EphemeralMessageID = p.EphemeralID
				if err := b.handleCallback(nil, q); err != nil {
					t.Fatal(err)
				}
			}
			if public, err := b.db.NeedsPublicCaptcha(ctx, testChatID, testUserID); err != nil || public {
				t.Fatalf("public before confirmed kick: %v, %v", public, err)
			}
			if err := b.db.Close(); err != nil {
				t.Fatal(err)
			}
			restarted, _ := replyAnchorBot(t, path)
			restarted.reconcilePunishments(restarted.runCtx)
			if public, err := restarted.db.NeedsPublicCaptcha(ctx, testChatID, testUserID); err != nil || public != timeout {
				t.Fatalf("public after recovery: %v, %v", public, err)
			}
			if statsKinds(t, restarted.db, testChatID, testUserID)[storage.EventKick] != 1 {
				t.Fatal("expected a single confirmed kick")
			}
		})
	}
}

func TestManualKickWithGlobalSpamFlag(t *testing.T) {
	for _, scenario := range []string{"success", "status unavailable", "already banned", "recover temporary ban", "preserve newer ban"} {
		t.Run(scenario, func(t *testing.T) {
			shortAdmissionRetries(t)
			old := kickUnbanBackoffs
			kickUnbanBackoffs = []time.Duration{0}
			t.Cleanup(func() { kickUnbanBackoffs = old })
			path := filepath.Join(t.TempDir(), "kick.db")
			b, fc := replyAnchorBot(t, path)
			ctx := b.runCtx
			serviceableChat(t, b, b.db, testChatID)
			if err := b.db.AddSpamBanned(ctx, testUserID, -100500, time.Now()); err != nil {
				t.Fatal(err)
			}
			banned := func(until int64) string {
				return fmt.Sprintf(`{"status":"kicked","until_date":%d,"user":{"id":%d}}`, until, testUserID)
			}
			if scenario == "already banned" {
				fc.respSeq["getChatMember"] = []string{defaultChatMember(&telegoapi.RequestData{BodyRaw: []byte(fmt.Sprintf(`{"user_id":%d}`, testBotID))}), banned(0)}
			}
			if scenario == "status unavailable" {
				// The command's target guard succeeds before the kick's own status lookup fails.
				fc.errSeq["getChatMember"] = []*telegoapi.Error{nil, nil, {ErrorCode: 429}}
			}
			recovering := scenario == "recover temporary ban" || scenario == "preserve newer ban"
			if recovering {
				fc.err["unbanChatMember"] = &telegoapi.Error{ErrorCode: 502}
			}
			msg := telego.Message{MessageID: 99, Text: "/kick", Chat: telego.Chat{ID: testChatID, Type: telego.ChatTypeSupergroup},
				From: &telego.User{ID: 200}, ReplyToMessage: &telego.Message{MessageID: 98, From: &telego.User{ID: testUserID}}}
			if err := b.handleKickCommand(nil, msg); err != nil {
				t.Fatal(err)
			}
			text := strings.Join(fc.callBodies("sendMessage"), "")
			p, pending, err := b.db.GetPunishment(ctx, testChatID, testUserID)
			if err != nil || pending != (recovering || scenario == "status unavailable") {
				t.Fatalf("wrong durable result: %+v / %t / %v", p, pending, err)
			}
			wantBan, wantUnban, wantEvent := 0, 0, 0
			switch {
			case scenario == "success":
				wantBan, wantUnban, wantEvent = 1, 1, 1
				if !strings.Contains(text, "кикнут") {
					t.Fatalf("kick success missing from response: %s", text)
				}
			case recovering:
				wantBan, wantUnban = 1, 1
			case scenario == "already banned":
				if strings.Contains(text, "сверит заявку") || strings.Contains(text, "кикнут") {
					t.Fatalf("a dropped kick should not be reported as pending or complete: %s", text)
				}
			}
			if pending && !strings.Contains(text, "сверит заявку") {
				t.Fatalf("pending kick status missing from response: %s", text)
			}
			if fc.callCount("banChatMember") != wantBan || fc.callCount("unbanChatMember") != wantUnban {
				t.Fatalf("wrong kick phases: %v", fc.callList())
			}
			if recovering {
				if err := b.db.Close(); err != nil {
					t.Fatal(err)
				}
				b, fc = replyAnchorBot(t, path)
				ctx = b.runCtx
				until := int64(0)
				if scenario == "recover temporary ban" {
					until, wantEvent = p.BanUntil, 1
				}
				fc.resp["getChatMember"] = banned(until)
				b.reconcilePunishments(ctx)
				b.reconcilePunishments(ctx)
				if fc.callCount("banChatMember") != 0 || fc.callCount("unbanChatMember") != wantEvent {
					t.Fatalf("restart touched a foreign ban or repeated kick work: %v", fc.callList())
				}
			}
			if s, err := b.db.QueryStats(ctx, testChatID, time.Now().Add(-time.Minute), time.Now().Add(time.Minute)); err != nil || s.ModKicked != wantEvent {
				t.Fatalf("wrong manual kick event count: %d / %v", s.ModKicked, err)
			}
			if marked, err := b.db.IsSpamBanned(ctx, testUserID); err != nil || !marked {
				t.Fatalf("manual kick changed the global flag: %t / %v", marked, err)
			}
		})
	}
}

func expirePunishmentCheck(t *testing.T, b *Bot, reason string) func() {
	t.Helper()
	ctx := b.runCtx
	expired := time.Now().Add(-time.Second)
	if reason == storage.ReasonCaptcha {
		p := b.store.Put(testChatID, testUserID, 77, 0, expired, 0, 0, captchaStages)
		if err := b.db.PutPending(ctx, storage.PendingRow{ChatID: testChatID, UserID: testUserID,
			MessageID: p.MessageID, Stage: p.Stage, ExpiresAt: expired}); err != nil {
			t.Fatal(err)
		}
		return func() { b.advanceCaptchaStage(ctx, testChatID, testUserID, p) }
	}
	p := b.replies.Put(testChatID, testUserID, expired, 0, captchaStages, 0)
	if err := b.db.PutPendingReply(ctx, storage.PendingReply{ChatID: testChatID, UserID: testUserID,
		Stage: p.Stage, ExpiresAt: expired}); err != nil {
		t.Fatal(err)
	}
	return func() { b.advanceReplyWait(ctx, testChatID, testUserID, p) }
}

func TestFullUnbanCancelsOldPunishmentsAfterRestart(t *testing.T) {
	old := kickUnbanBackoffs
	kickUnbanBackoffs = []time.Duration{0}
	t.Cleanup(func() { kickUnbanBackoffs = old })
	path := filepath.Join(t.TempDir(), "punishment.db")
	b, fc := replyAnchorBot(t, path)
	const other = -100200
	chats := []int64{testChatID, other}
	fc.err["banChatMember"] = &telegoapi.Error{ErrorCode: 502}
	for _, chatID := range chats {
		serviceableChat(t, b, b.db, chatID)
		p, _, err := b.beginPunishment(b.runCtx, chatID, testUserID, storage.ReasonCaptcha, "", 1)
		if err == nil || p.Kind != storage.EventBan || p.Attempt != 1 {
			t.Fatalf("expected a pending permanent captcha ban in chat %d: %+v / %v", chatID, p, err)
		}
	}
	msg := telego.Message{MessageID: 99, Text: "/fullunban",
		Chat: telego.Chat{ID: testChatID, Type: telego.ChatTypeSupergroup}, From: &telego.User{ID: 200},
		ReplyToMessage: &telego.Message{MessageID: 98, From: &telego.User{ID: testUserID}}}
	if err := b.handleFullunbanCommand(nil, msg); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return fc.callCount("sendMessage") >= 2 })
	if fc.callCount("unbanChatMember") != 2 || !strings.Contains(strings.Join(fc.callBodies("sendMessage"), ""), "попытки сброшены") {
		t.Fatalf("full unban did not finish in both chats: %v / %v", fc.callList(), fc.callBodies("sendMessage"))
	}
	if err := b.db.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, recovered := replyAnchorBot(t, path)
	ctx := restarted.runCtx
	restarted.reconcilePunishments(ctx)
	restarted.reconcilePunishments(ctx)
	if recovered.callCount("banChatMember") != 0 || recovered.callCount("unbanChatMember") != 0 {
		t.Fatalf("old punishment replayed after confirmed full unban: %v", recovered.callList())
	}
	for _, chatID := range chats {
		if n, err := restarted.db.AttemptCount(ctx, chatID, testUserID, attemptsTTL); err != nil || n != 0 {
			t.Fatalf("attempts after full unban in chat %d = %d / %v", chatID, n, err)
		}
		p, kind, err := restarted.beginPunishment(ctx, chatID, testUserID, storage.ReasonCaptcha, "new violation", 3)
		if err != nil || p.Attempt != 1 || kind != storage.EventKick {
			t.Fatalf("new violation in chat %d was not handled with a fresh counter: %+v / %s / %v", chatID, p, kind, err)
		}
	}
	if recovered.callCount("banChatMember") != 2 || recovered.callCount("unbanChatMember") != 2 {
		t.Fatalf("only the new violations should produce kick phases: %v", recovered.callList())
	}
}

func TestFullUnbanResumesAfterConfirmationWriteIsInterrupted(t *testing.T) {
	old := kickUnbanBackoffs
	kickUnbanBackoffs = []time.Duration{0}
	t.Cleanup(func() { kickUnbanBackoffs = old })
	for _, origin := range []bool{true, false} {
		t.Run(fmt.Sprintf("origin=%t", origin), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "punishment.db")
			b, fc := replyAnchorBot(t, path)
			serviceableChat(t, b, b.db, testChatID)
			fc.err["banChatMember"] = &telegoapi.Error{ErrorCode: 502}
			if _, _, err := b.beginPunishment(b.runCtx, testChatID, testUserID, storage.ReasonCaptcha, "", 1); err == nil {
				t.Fatal("expected an old pending punishment")
			}
			ctx, stop := context.WithCancel(b.runCtx)
			defer stop()
			fc.errWhen = func(method string, _ *telegoapi.RequestData) bool {
				if method == "unbanChatMember" {
					stop()
				}
				return false
			}
			text, err := b.execFullUnban(ctx, testChatID, testUserID, origin, &fullUnbanRequest{})
			if err != nil || !strings.Contains(text, "Разбан подтверждён") || !strings.Contains(text, "сброс попыток ещё не завершены") {
				t.Fatalf("partial result was not reported: %q / %v", text, err)
			}
			if err := b.db.Close(); err != nil {
				t.Fatal(err)
			}
			restarted, recovered := replyAnchorBot(t, path)
			ctx = restarted.runCtx
			for range 2 {
				restarted.reconcilePunishments(ctx)
				restarted.reconcileAdmissions(ctx)
			}
			if recovered.callCount("banChatMember") != 0 || recovered.callCount("unbanChatMember") != 1 {
				t.Fatalf("restart should only reconcile the new unban: %v", recovered.callList())
			}
			if n, err := restarted.db.AttemptCount(ctx, testChatID, testUserID, attemptsTTL); err != nil || n != 0 {
				t.Fatalf("attempt reset did not survive restart: %d / %v", n, err)
			}
		})
	}
}

func TestFullUnbanFanoutPreservesActiveCaptchaWithoutPunishment(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	putCaptcha(b, db, testChatID, testUserID, 77)
	if text, err := b.execFullUnban(b.runCtx, testChatID, testUserID, false, &fullUnbanRequest{}); err != nil || !strings.Contains(text, "попытки сброшены") {
		t.Fatalf("full unban failed: %q", text)
	}
	if _, ok := b.store.Get(testChatID, testUserID); !ok || len(pendingRows(t, db)) != 1 || fc.callCount("restrictChatMember") != 0 {
		t.Fatalf("cross-chat unban interfered with the active captcha: %v", fc.callList())
	}
}

type afterKickCaller struct {
	*fakeCaller
	stop *int
}

func (c afterKickCaller) Call(ctx context.Context, url string, data *telegoapi.RequestData) (*telegoapi.Response, error) {
	r, err := c.fakeCaller.Call(ctx, url, data)
	if strings.HasSuffix(url, "/banChatMember") && err == nil {
		panic(c.stop)
	}
	return r, err
}

func interruptAfterKickBan(t *testing.T, b *Bot, fc *fakeCaller, run func()) {
	t.Helper()
	stop := new(int)
	api, err := telego.NewBot("123456789:ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghi",
		telego.WithAPICaller(afterKickCaller{fakeCaller: fc, stop: stop}), telego.WithDiscardLogger())
	if err != nil {
		t.Fatal(err)
	}
	b.api = api
	defer func() {
		if recovered := recover(); recovered != stop {
			t.Errorf("want stop after successful ban, got %v", recovered)
		}
	}()
	run()
}

func TestFullUnbanSkipsLaterNativeBan(t *testing.T) {
	b, db, fc := newFlowBot(t)
	for _, chat := range []int64{testChatID, migratedNewID} {
		serviceableChat(t, b, db, chat)
	}
	if _, err := b.execUnmod("f", testChatID, testUserID, &fullUnbanRequest{}); err != nil {
		t.Fatal(err)
	}
	u := telego.User{ID: testUserID}
	err := b.handleChatMember(nil, telego.Update{ChatMember: &telego.ChatMemberUpdated{
		Chat: telego.Chat{ID: migratedNewID, Type: "supergroup"}, From: telego.User{ID: 99}, Date: time.Now().Unix() + 1,
		OldChatMember: &telego.ChatMemberMember{Status: "member", User: u},
		NewChatMember: &telego.ChatMemberBanned{Status: "kicked", User: u},
	}})
	if err != nil {
		t.Fatal(err)
	}
	b.resumeFullUnbans(b.runCtx)
	if fc.callCount("unbanChatMember") > 1 {
		t.Error("later native ban overridden", fc.callBodies("unbanChatMember"))
	}
}

func TestLocalUnbanPreservesPendingFullUnban(t *testing.T) {
	for _, action := range []string{"u", "w"} {
		t.Run(action, func(t *testing.T) {
			checkPendingFullUnban(t, action)
		})
	}
}

func checkPendingFullUnban(t *testing.T, action string) {
	b, db, fc := newFlowBot(t)
	for _, chat := range []int64{testChatID, migratedNewID} {
		serviceableChat(t, b, db, chat)
	}
	if err := db.AddSpamBanned(b.runCtx, testUserID, testChatID, time.Now()); err != nil {
		t.Fatal(err)
	}
	fc.errSeq["unbanChatMember"] = []*telegoapi.Error{spamTestFloodWait()}
	if _, err := b.execUnmod("f", testChatID, testUserID, &fullUnbanRequest{}); err == nil {
		t.Fatal("wanted delay")
	}
	row, found, err := db.GetPendingAdmission(b.runCtx, testChatID, testUserID)
	if err != nil || !found || row.Action != storage.AdmissionUnban {
		t.Fatal(err)
	}
	before := row
	if _, err := b.execUnmod(action, testChatID, testUserID, nil); err == nil {
		t.Fatal("expected ongoing delay")
	}
	row, found, err = db.GetPendingAdmission(b.runCtx, testChatID, testUserID)
	if err != nil || !found {
		t.Fatal(err)
	}
	if row != before {
		t.Fatalf("full unban was replaced: %+v", row)
	}
	if trusted, err := db.IsTrusted(b.runCtx, testChatID, testUserID); err != nil || trusted != (action == "w") {
		t.Fatalf("trust after %s: %v / %v", action, trusted, err)
	}
	row.RetryNotBefore = 0
	if err = db.UpdateAdmissionRights(b.runCtx, row); err != nil {
		t.Fatal(err)
	}
	if _, err := b.execUnmod(action, testChatID, testUserID, nil); !errors.Is(err, errAdmissionBusy) || fc.callCount("unbanChatMember") != 1 {
		t.Fatalf("local command started pending full unban: %v / %v", fc.callList(), err)
	}
	b.reconcileAdmissions(b.runCtx)
	b.reconcileAdmissions(b.runCtx)
	flag, err := db.IsSpamBanned(b.runCtx, testUserID)
	if err != nil {
		t.Fatal(err)
	}
	if flag || fc.callCount("unbanChatMember") != 3 {
		t.Error("lost full unban")
	}
}

func TestPunishmentRespectsMemberRetryAfter(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	fc.errSeq["getChatMember"] = []*telegoapi.Error{spamTestFloodWait()}
	_, _, err := b.decideAutomaticPunishment(b.runCtx, testChatID, testUserID, storage.ReasonCaptcha, "")
	if err == nil {
		t.Fatal("wanted delay")
	}
	b.reconcilePunishments(b.runCtx)
	p, found, err := db.GetPunishment(b.runCtx, testChatID, testUserID)
	if err != nil || !found || p.RetryNotBefore < time.Now().Add(4*time.Minute).UnixMilli() || fc.callCount("getChatMember") != 1 {
		t.Fatalf("retry_after lost: %+v, %v, %v", p, err, fc.callList())
	}
}

func TestPunishmentBanRetryAfterSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "punishment.db")
	b, fc := replyAnchorBot(t, path)
	serviceableChat(t, b, b.db, testChatID)
	fc.errSeq["banChatMember"] = []*telegoapi.Error{spamTestFloodWait()}
	now := time.Now()
	if _, _, err := b.beginPunishment(b.runCtx, testChatID, testUserID, storage.ReasonCaptcha, "", 1); !isFloodWait(err) {
		t.Fatalf("expected 429 on ban, got %v", err)
	}
	if err := b.db.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, recovered := replyAnchorBot(t, path)
	restarted.reconcilePunishments(restarted.runCtx)
	p, found, err := restarted.db.GetPunishment(restarted.runCtx, testChatID, testUserID)
	if err != nil || !found || p.Kind != storage.EventBan || p.Attempt != 1 || p.RetryNotBefore < now.Add(300*time.Second).UnixMilli() {
		t.Fatalf("pending ban lost on restart: %+v / %v", p, err)
	}
	if recovered.callCount("getChatMember") != 0 || recovered.callCount("banChatMember") != 0 {
		t.Fatalf("early retry: %v", recovered.callList())
	}
}

func TestWhitelistRetryKeepsLaterNativeBan(t *testing.T) {
	b, db, fc := newFlowBot(t)
	ctx := b.runCtx
	serviceableChat(t, b, db, testChatID)
	if err := db.AddSpamBanned(ctx, testUserID, testChatID, time.Now()); err != nil {
		t.Fatal(err)
	}
	fc.errSeq["unbanChatMember"] = []*telegoapi.Error{spamTestFloodWait()}
	if _, err := b.execUnmod("w", testChatID, testUserID, nil); !isFloodWait(err) {
		t.Fatalf("expected delayed whitelist: %v", err)
	}
	row, found, err := db.GetPendingAdmission(ctx, testChatID, testUserID)
	if err != nil || !found || row.PardonID == 0 {
		t.Fatalf("missing whitelist decision: %+v / %v", row, err)
	}
	update := memberUpdate(testChatID, leftActor, telego.User{ID: testUserID}, "member", "kicked")
	update.ChatMember.Date = time.Now().Unix() + 1
	if err := b.handleChatMember(nil, update); err != nil {
		t.Fatal(err)
	}
	row.RetryNotBefore = 0
	if err := db.UpdateAdmissionRights(ctx, row); err != nil {
		t.Fatal(err)
	}
	b.reconcileAdmissions(ctx)
	if _, found, err := db.GetPendingAdmission(ctx, testChatID, testUserID); err != nil || found || fc.callCount("unbanChatMember") != 1 {
		t.Fatalf("whitelist retried after a new ban: %v / %v", fc.callList(), err)
	}
	if trusted, err := db.IsTrusted(ctx, testChatID, testUserID); err != nil || !trusted {
		t.Fatalf("local trust lost: %v", err)
	}
	if banned, err := db.IsSpamBanned(ctx, testUserID); err != nil || !banned {
		t.Fatalf("global ban lost: %v", err)
	}
}
