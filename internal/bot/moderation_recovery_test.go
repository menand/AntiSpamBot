package bot

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"
	th "github.com/mymmrac/telego/telegohandler"

	"github.com/menand/AntiSpamBot/internal/storage"
)

func armReplyDecision(t *testing.T, b *Bot) *telego.Message {
	t.Helper()
	serviceableChat(t, b, b.db, testChatID)
	if err := b.db.SetWelcomeMode(b.runCtx, testChatID, string(welcomeReply)); err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(time.Hour)
	if err := b.db.PutPendingReply(b.runCtx, storage.PendingReply{ChatID: testChatID, UserID: testUserID, ExpiresAt: expires, Stage: 1, GreetingMsgID: 101}); err != nil {
		t.Fatal(err)
	}
	if err := b.db.PutGreeting(b.runCtx, testChatID, testUserID, 101, time.Now()); err != nil {
		t.Fatal(err)
	}
	b.replies.Put(testChatID, testUserID, expires, 0, 1, 101)
	return &telego.Message{Chat: telego.Chat{ID: testChatID, Type: "supergroup"}, MessageID: 101, From: b.me}
}

func holdMemberRights(t *testing.T, b *Bot) func() {
	t.Helper()
	unlock, err := b.rights.lock(b.runCtx, testChatID, testUserID, true)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(unlock)
	t.Cleanup(release)
	return release
}

func waitMemberRights(t *testing.T, b *Bot) {
	t.Helper()
	waitFor(t, func() bool {
		b.rights.mu.Lock()
		defer b.rights.mu.Unlock()
		return len(b.rights.lanes[chatUser{testChatID, testUserID}]) == 2
	})
}

func TestGreetingApprovalWinsAgainstQueuedSpam(t *testing.T) {
	b, fc := replyAnchorBot(t, filepath.Join(t.TempDir(), "approval.db"))
	anchor := armReplyDecision(t, b)
	unlock := holdMemberRights(t, b)
	done := startRightsAction(func() error {
		return b.handleReplySpamCallback(nil, telego.CallbackQuery{ID: "spam", From: telego.User{ID: 200}, Message: anchor, Data: "rpspamc:7"})
	})
	waitMemberRights(t, b)
	clickReplyAnchor(t, b, "rpok", anchor)
	unlock()
	waitRightsAction(t, done)
	assertReplyAnchorPassed(t, b)
	if fc.callCount("banChatMember") != 0 {
		t.Fatal("stale callback banned an approved user")
	}
}

func TestGreetingSpamRetryAfterRestart(t *testing.T) {
	shortAdmissionRetries(t)
	for _, outcome := range []string{"applied", "denied", "protected"} {
		t.Run(outcome, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "reply.db")
			b, fc := replyAnchorBot(t, path)
			anchor := armReplyDecision(t, b)
			fc.err["banChatMember"] = &telegoapi.Error{ErrorCode: 502}
			clickReplyAnchor(t, b, "rpspamc", anchor)
			if !strings.Contains(strings.Join(fc.callBodies("answerCallbackQuery"), ""), "повторит") ||
				strings.Contains(strings.Join(fc.callBodies("sendMessage"), ""), "Проверь права") {
				t.Fatal("temporary failure was reported as permanent")
			}
			if p, err := b.replyWaitSatisfied(testChatID, testUserID); err != nil || p != nil {
				t.Fatalf("answer won after saved verdict: %v / %v", p, err)
			}
			if err := b.db.Close(); err != nil {
				t.Fatal(err)
			}
			restarted, recovered := replyAnchorBot(t, path)
			if n, err := restarted.restorePendingReplies(restarted.runCtx); err != nil || n != 0 {
				t.Fatalf("wait restored before verdict: %d / %v", n, err)
			}
			if outcome == "protected" {
				restarted.cfg.OwnerIDs[testUserID] = struct{}{}
			}
			if outcome == "denied" {
				recovered.err["banChatMember"] = &telegoapi.Error{ErrorCode: 403}
			}
			restarted.resumeSpamVerdicts(restarted.runCtx)
			clickReplyAnchor(t, restarted, "rpok", anchor)
			if outcome == "denied" {
				assertReplyAnchorPassed(t, restarted)
			} else {
				k := statsKinds(t, restarted.db, testChatID, testUserID)
				if k[storage.EventSpamBan] != boolInt(outcome == "applied") || k[storage.EventAbort] != boolInt(outcome == "protected") || k[storage.EventPass] != 0 {
					t.Fatalf("wrong outcomes: %v", k)
				}
				if rows, err := restarted.db.LoadAllPendingReplies(restarted.runCtx); err != nil || len(rows) > 0 {
					t.Fatalf("wait survived verdict: %v / %v", rows, err)
				}
			}
		})
	}
}

func TestOwnerVoteAfterEditInSameBatch(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cfg.OwnerIDs = map[int64]struct{}{200: {}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	old := spamFingerprint(&telego.Message{Text: "original"})
	v := storage.SpamVote{ChatID: testChatID, BotMsgID: 120, AuthorID: testUserID, TargetMsgID: 110, Fingerprint: old, SamplePreview: "snapshot", CreatedAt: time.Now()}
	if err := db.PutSpamVote(ctx, v); err != nil {
		t.Fatal(err)
	}
	fc.respSeq["getUpdates"] = []string{`[
        {"update_id":31,"edited_message":{"message_id":110,"chat":{"id":-100100,"type":"supergroup"},"from":{"id":7},"text":"changed","edit_date":10}},
        {"update_id":32,"callback_query":{"id":"q","from":{"id":200},"message":{"date":1,"message_id":120,"reply_to_message":{"message_id":110,"text":"original"},"chat":{"id":-100100,"type":"supergroup"}},"data":"sv:1"}}
    ]`, `[]`}
	routes := &th.HandlerGroup{}
	routes.HandleCallbackQuery(b.handleSpamVoteCallback)
	polls := 0
	if err := b.pollUpdates(ctx, routes, func() {
		polls++
		if polls == 2 {
			cancel()
		}
	}); err != nil {
		t.Fatal(err)
	}
	if fc.callCount("banChatMember") != 1 {
		t.Fatalf("vote failed: %v", fc.callList())
	}
	for _, fp := range []string{old, spamFingerprint(&telego.Message{Text: "changed"})} {
		if known, err := db.TrackSpamMessage(b.runCtx, -2, 99, 1, fp); err != nil || known {
			t.Fatalf("unexpected autoban: %t / %v", known, err)
		}
	}
	if samples, err := db.DueSpamSamples(b.runCtx, testBotID, 200, time.Now()); err != nil || len(samples) != 1 || samples[0].Preview != "snapshot" {
		t.Fatalf("missing explicit approval: %v / %v", samples, err)
	}
}

func TestReconcileChatMigratesBeforeUpdate(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, migratedOldID)
	fc.err["getChatMember"] = &telegoapi.Error{ErrorCode: 400, Parameters: &telegoapi.ResponseParameters{MigrateToChatID: migratedNewID}}
	b.reconcileChats(b.runCtx)
	if !b.chatServiceable(migratedNewID) {
		t.Fatal("migration lost approval")
	}
	if err := b.migrateChatState(migratedOldID, migratedNewID); err != nil || !b.chatServiceable(migratedNewID) {
		t.Fatalf("duplicate migration lost approval: %v", err)
	}
}

func TestVoteRechecksTargetBeforeBan(t *testing.T) {
	for _, role := range []string{"owner", "admin", "unknown"} {
		t.Run(role, func(t *testing.T) {
			b, db, fc := newFlowBot(t)
			serviceableChat(t, b, db, testChatID)
			v := createVerdictVote(t, b)
			switch role {
			case "owner":
				b.cfg.OwnerIDs = map[int64]struct{}{v.AuthorID: {}}
			case "admin":
				fc.resp["getChatMember"] = `{"status":"administrator","user":{"id":7}}`
			case "unknown":
				fc.err["getChatMember"] = &telegoapi.Error{ErrorCode: 502}
			}
			b.acceptTalliedSpamVerdict(v, 1)
			if fc.callCount("banChatMember") != 0 || strings.Contains(strings.Join(fc.callBodies("deleteMessage"), ""), `"message_id":110`) {
				t.Fatal("protected or unknown target punished")
			}
			delete(fc.err, "getChatMember")
			b.resumeSpamVerdicts(b.runCtx)
			if fc.callCount("banChatMember") != boolInt(role == "unknown") {
				t.Fatalf("unexpected retry: %v", fc.callList())
			}
		})
	}
}

func TestFullUnbanResumesAfterRestart(t *testing.T) {
	for _, stop := range []string{"origin failed", "origin finished"} {
		t.Run(stop, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "unban.db")
			b, fc := replyAnchorBot(t, path)
			serviceableChat(t, b, b.db, testChatID)
			serviceableChat(t, b, b.db, migratedNewID)
			if stop == "origin failed" {
				fc.err["unbanChatMember"] = &telegoapi.Error{ErrorCode: 502}
			}
			_, err := b.execUnmod("f", testChatID, testUserID, &fullUnbanRequest{requesterID: 200})
			if (err != nil) != (stop == "origin failed") {
				t.Fatalf("unexpected initial result: %v", err)
			}
			if err := b.db.Close(); err != nil {
				t.Fatal(err)
			}
			restarted, recovered := replyAnchorBot(t, path)
			for range 2 {
				restarted.reconcileAdmissions(restarted.runCtx)
			}
			calls := strings.Join(recovered.callBodies("unbanChatMember"), "")
			if strings.Count(calls, `"chat_id":-100200`) != 1 || strings.Count(calls, `"chat_id":-100100`) != boolInt(stop == "origin failed") {
				t.Fatalf("unban calls: %s", calls)
			}
			if !strings.Contains(strings.Join(recovered.callBodies("sendMessage"), ""), `"chat_id":200`) {
				t.Fatal("requester lost on restart")
			}
		})
	}
}

func TestAutomaticMuteWaitsForManualRestriction(t *testing.T) {
	b, _, fc := newFlowBot(t)
	unlock := holdMemberRights(t, b)
	done := startRightsAction(func() error {
		b.punishNonAdmin(nil, telego.Message{Chat: telego.Chat{ID: testChatID, Type: "supergroup"}, From: &telego.User{ID: testUserID}, Text: "/ban"})
		return nil
	})
	waitMemberRights(t, b)
	fc.resp["getChatMember"] = `{"status":"restricted","is_member":true,"until_date":0,"user":{"id":7}}`
	unlock()
	waitRightsAction(t, done)
	if fc.callCount("restrictChatMember") != 0 {
		t.Fatal("automatic mute replaced existing restriction")
	}
}

func TestUnmutePreservesCaptchaUntilReleased(t *testing.T) {
	shortAdmissionRetries(t)
	b, db, fc := newFlowBot(t)
	putCaptcha(b, db, testChatID, testUserID, 101)
	fc.err["restrictChatMember"] = &telegoapi.Error{ErrorCode: 403}
	if _, err := b.execUnmod("m", testChatID, testUserID, nil); err == nil {
		t.Fatal("expected release failure")
	}
	if _, ok := b.store.Get(testChatID, testUserID); !ok || len(pendingRows(t, db)) != 1 || statsKinds(t, db, testChatID, testUserID)[storage.EventPass] != 0 {
		t.Fatal("failed release closed captcha")
	}
	delete(fc.err, "restrictChatMember")
	attempts := fc.callCount("restrictChatMember")
	if _, err := b.execUnmod("m", testChatID, testUserID, nil); err != nil {
		t.Fatal(err)
	}
	if fc.callCount("restrictChatMember") != attempts+1 || len(pendingRows(t, db)) != 0 || statsKinds(t, db, testChatID, testUserID)[storage.EventPass] != 1 {
		t.Fatal("successful release must close captcha exactly once")
	}
}

func TestFullUnbanTargetsMigrateAndRespectLaterBan(t *testing.T) {
	b, db, fc := newFlowBot(t)
	const old, other = -100300, -100400
	for _, chat := range []int64{testChatID, old, other} {
		serviceableChat(t, b, db, chat)
	}
	if _, err := b.execUnmod("f", testChatID, testUserID, &fullUnbanRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := b.migrateChatState(old, migratedNewID); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordEvent(b.runCtx, other, testUserID, storage.EventBan, time.Now(), storage.ReasonModPrefix+"200"); err != nil {
		t.Fatal(err)
	}
	b.resumeFullUnbans(b.runCtx)
	b.resumeFullUnbans(b.runCtx)
	calls := fc.callBodies("unbanChatMember")
	if len(calls) != 2 || !strings.Contains(calls[1], `"chat_id":-100200`) {
		t.Fatalf("expected origin and migrated chat only: %v", calls)
	}
}

func TestFullUnbanRetriesOnlyFailedTarget(t *testing.T) {
	old := kickUnbanBackoffs
	kickUnbanBackoffs = []time.Duration{0}
	t.Cleanup(func() { kickUnbanBackoffs = old })
	b, db, fc := newFlowBot(t)
	for _, chat := range []int64{testChatID, -100300, -100400, -100500} {
		serviceableChat(t, b, db, chat)
	}
	if _, err := b.execUnmod("f", testChatID, testUserID, &fullUnbanRequest{}); err != nil {
		t.Fatal(err)
	}
	fc.errSeq["unbanChatMember"] = []*telegoapi.Error{
		{ErrorCode: 502}, nil, {ErrorCode: 429, Parameters: &telegoapi.ResponseParameters{RetryAfter: 600}},
	}
	b.resumeFullUnbans(b.runCtx)
	b.reconcileAdmissions(b.runCtx)
	b.reconcileAdmissions(b.runCtx)
	calls := fc.callBodies("unbanChatMember")
	if len(calls) != 5 || calls[1] != calls[4] || calls[2] == calls[4] {
		t.Fatalf("unexpected retries: %v", calls)
	}
	later, err := db.DueFullUnbanTargets(b.runCtx, time.Now().Add(10*time.Minute))
	if err != nil || len(later) != 1 {
		t.Fatalf("expected one deferred target: %v / %v", later, err)
	}
}

func TestFullUnbanRetryAfterWithPendingPunishment(t *testing.T) {
	b, db, fc := newFlowBot(t)
	for _, chat := range []int64{testChatID, migratedNewID} {
		serviceableChat(t, b, db, chat)
	}
	if err := db.DeferPunishment(b.runCtx, storage.PendingPunishment{ChatID: migratedNewID, UserID: testUserID, Generation: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.execUnmod("f", testChatID, testUserID, &fullUnbanRequest{}); err != nil {
		t.Fatal(err)
	}
	fc.errSeq["unbanChatMember"] = []*telegoapi.Error{{ErrorCode: 429, Parameters: &telegoapi.ResponseParameters{RetryAfter: 600}}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	b.resumeFullUnbans(ctx)
	b.reconcileAdmissions(b.runCtx)
	row, found, err := db.GetPendingAdmission(b.runCtx, migratedNewID, testUserID)
	if err != nil || !found || row.RetryNotBefore <= time.Now().UnixMilli() || fc.callCount("unbanChatMember") != 2 {
		t.Fatalf("admission lost retry_after: %+v / %v / %v", row, err, fc.callList())
	}
}

func TestSpamEditBeforeVoteCreation(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		auto        bool
	}{
		{"unchanged", `,"reply_to_message":{"message_id":110,"text":"original"}`, true},
		{"changed", `,"reply_to_message":{"message_id":110,"text":"changed"}`, false},
		{"absent", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, db, fc := newFlowBot(t)
			serviceableChat(t, b, db, testChatID)
			fp := spamFingerprint(&telego.Message{Text: "original"})
			fc.resp["sendMessage"] = `{"message_id":120,"chat":{"id":-100100,"type":"supergroup"}` + tc.reply + "}"
			v := storage.SpamVote{ChatID: testChatID, AuthorID: testUserID, TargetMsgID: 110, Fingerprint: fp, SamplePreview: "snapshot", CreatedAt: time.Now()}
			id, out := b.createSpamPlashka("test", &telego.SendMessageParams{ChatID: telego.ChatID{ID: testChatID}, Text: "vote"}, v)
			if out != plashkaSent {
				t.Fatalf("vote failed: %v", out)
			}
			v.BotMsgID = id
			if ok, err := b.acceptSpamVerdict(v, true, func(int, int) (bool, string, bool) { return true, "owner", true }); err != nil || !ok {
				t.Fatalf("accept: %v / %v", ok, err)
			}
			if auto, err := db.TrackSpamMessage(b.runCtx, -2, 99, 1, fp); err != nil || auto != tc.auto {
				t.Fatalf("autoban: %v / %v", auto, err)
			}
		})
	}
}
