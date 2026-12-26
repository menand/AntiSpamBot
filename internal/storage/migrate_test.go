package storage

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestMigrateChatPassClosesOnlySourceJoin(t *testing.T) {
	ctx := t.Context()
	db := openTest(t)
	const oldID, newID, userID = -5000, -100005, 7
	now := time.Now().Truncate(time.Second)
	for _, id := range []int64{oldID, newID} {
		at := now.Add(-time.Minute)
		if id == oldID {
			at = now.Add(-2 * time.Minute)
		}
		if err := db.RecordEvent(ctx, id, userID, EventJoin, at, ""); err != nil {
			t.Fatal(err)
		}
		if err := db.PutPendingReply(ctx, PendingReply{
			ChatID: id, UserID: userID, ExpiresAt: now.Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.MigrateChat(ctx, oldID, newID); err != nil {
		t.Fatal(err)
	}
	stats, err := db.QueryStats(ctx, newID, now.Add(-time.Minute), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if stats.Joined != 1 || stats.Funnel.Passed != 0 || stats.Pending != 1 {
		t.Fatalf("new join should still be pending: %+v", stats)
	}
}

func TestMigrateChatRollsBackApprovalAndRetries(t *testing.T) {
	ctx := t.Context()
	db := openTest(t)
	const oldID, newID, userID = -5000, -100005, 7
	now := time.Now().Truncate(time.Second)
	if err := db.SetChatApproval(ctx, oldID, ChatApproved); err != nil {
		t.Fatal(err)
	}
	if err := db.SetChatApproval(ctx, newID, ChatPending); err != nil {
		t.Fatal(err)
	}
	if err := db.SetChatBotAddedAtIfEmpty(ctx, oldID, now); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordEvent(ctx, oldID, userID, EventJoin, now, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.PutPendingReply(ctx, PendingReply{
		ChatID: oldID, UserID: userID, ExpiresAt: now.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `CREATE TRIGGER stop_move BEFORE UPDATE OF chat_id ON events
		BEGIN SELECT RAISE(ABORT, 'test migration'); END`); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateChat(ctx, oldID, newID); err == nil {
		t.Fatal("migration with trigger succeeded")
	}
	if status, _, err := db.GetChatApproval(ctx, newID); err != nil || status != ChatPending {
		t.Fatalf("destination approval after rollback = %q, err=%v", status, err)
	}
	if status, _, err := db.GetChatApproval(ctx, oldID); err != nil || status != ChatApproved {
		t.Fatalf("source approval after rollback = %q, err=%v", status, err)
	}
	if _, exists, err := db.GetChatBotAddedAt(ctx, newID); err != nil || exists {
		t.Fatalf("destination date committed despite rollback: exists=%v err=%v", exists, err)
	}
	if _, err := db.sql.ExecContext(ctx, `DROP TRIGGER stop_move`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := db.MigrateChat(ctx, oldID, newID); err != nil {
			t.Fatal(err)
		}
	}
	if status, _, err := db.GetChatApproval(ctx, newID); err != nil || status != ChatApproved {
		t.Fatalf("destination approval after retry = %q, err=%v", status, err)
	}
	if _, exists, err := db.GetChatApproval(ctx, oldID); err != nil || exists {
		t.Fatalf("source approval after retry: exists=%v err=%v", exists, err)
	}
	if at, exists, err := db.GetChatBotAddedAt(ctx, newID); err != nil || !exists || !at.Equal(now) {
		t.Fatalf("destination date after retry = %v, exists=%v err=%v", at, exists, err)
	}
	stats, err := db.QueryStats(ctx, newID, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil || stats.Joined != 1 || stats.Passed != 1 {
		t.Fatalf("destination stats after retry = %+v, err=%v", stats, err)
	}
}

func TestMigrateChat_FreshNewSide(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	old := int64(-5000)
	neu := int64(-100001)
	now := time.Now()

	_ = db.RememberChat(ctx, ChatInfo{ChatID: old, Title: "Old", Type: "group"})
	_ = db.UpsertMember(ctx, old, 1, now.Add(-48*time.Hour))
	_ = db.RecordEvent(ctx, old, 1, EventJoin, now, "")
	_ = db.RecordEvent(ctx, old, 1, EventPass, now, "")
	_, _ = db.RecordMessage(ctx, old, 1, now)
	_ = db.IncMessage(ctx, old, now, true)
	_ = db.SetGreetingEnabled(ctx, old, false)
	maxAtt, hour, mode, greet := 5, 21, "emoji", "Привет, {name}!"
	_ = db.SetMaxAttempts(ctx, old, &maxAtt)
	intervalMin := 3
	_ = db.SetCaptchaIntervalMin(ctx, old, &intervalMin)
	// Легаси-колонка таймаута в секундах: сеттера больше нет, сеем сырым
	// UPDATE — миграция данных при открытии обязана была сконвертировать её
	// в минуты интервала (см. TestLegacyCaptchaTimeoutConverted).
	_, _ = db.sql.ExecContext(ctx, `UPDATE chat_settings SET captcha_timeout_seconds = 90 WHERE chat_id = ?`, old)
	_ = db.SetDailyStatsEnabled(ctx, old, true)
	_ = db.SetDailyStatsHour(ctx, old, &hour)
	_ = db.SetCaptchaMode(ctx, old, &mode)
	greetEnts := `[{"type":"bold","offset":0,"length":6}]`
	_ = db.SetGreetingText(ctx, old, &greet, &greetEnts)
	_ = db.SetSilentAnnounceEnabled(ctx, old, false)
	_ = db.SetFuzzySpamEnabled(ctx, old, false)
	swl, svm := 10, 2
	_ = db.SetSpamCheckEnabled(ctx, old, true)
	// Легаси-колонка (сеттер выпилен вместе с порогом), но MigrateChat обязан
	// переносить и её — сеем сырым UPDATE.
	_, _ = db.sql.ExecContext(ctx, `UPDATE chat_settings SET spam_threshold = 75 WHERE chat_id = ?`, old)
	_ = db.SetSpamWhitelistMsgs(ctx, old, &swl)
	_ = db.SetSpamVoteMargin(ctx, old, &svm)
	rpls := 90
	_ = db.SetReplyCheckEnabled(ctx, old, true)
	// reply_check_seconds — легаси (серия напоминаний живёт на общем
	// интервале): колонка переносится, но в Go-структуре её больше нет.
	_, _ = db.sql.ExecContext(ctx, `UPDATE chat_settings SET reply_check_seconds = ? WHERE chat_id = ?`, rpls, old)
	wmode := "greet"
	_ = db.SetWelcomeMode(ctx, old, wmode)
	repText := "Ответь, {name}!"
	repEnts := `[{"type":"italic","offset":0,"length":6}]`
	_ = db.SetReplyText(ctx, old, &repText, &repEnts)
	_ = db.SetEphemeralEnabled(ctx, old, true)
	qh := 24
	_ = db.SetQuarantineEnabled(ctx, old, true)
	_ = db.SetQuarantineHours(ctx, old, &qh)
	_ = db.PutQuarantine(ctx, old, 1, now.Add(time.Hour), true)
	_ = db.PutGreeting(ctx, old, 1, 777, now)
	_ = db.AddTrusted(ctx, old, 1, now)
	_ = db.AppendMessages(ctx, []StoredMessage{
		{ChatID: old, UserID: 1, TGMsgID: 5, TS: now, Kind: "text", Text: "до миграции"},
	})

	if err := db.MigrateChat(ctx, old, neu); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// От старого чата не должно остаться следов.
	chats, _ := db.ListChats(ctx)
	for _, c := range chats {
		if c.ChatID == old {
			t.Errorf("old chat still in chats table: %+v", c)
		}
	}
	if _, ok, _ := db.MemberJoinedAt(ctx, old, 1); ok {
		t.Error("old member still present")
	}

	// В новом чате должны оказаться перенесённые данные.
	if _, ok, _ := db.MemberJoinedAt(ctx, neu, 1); !ok {
		t.Error("member not migrated to new chat")
	}
	if ok, _ := db.IsTrusted(ctx, neu, 1); !ok {
		t.Error("trusted user not migrated to new chat")
	}
	if ok, _ := db.IsTrusted(ctx, old, 1); ok {
		t.Error("trusted row still on old chat")
	}
	s, err := db.QueryStats(ctx, neu, now.Add(-24*time.Hour), now.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if s.Joined != 1 || s.Passed != 1 {
		t.Errorf("events not migrated: %+v", s)
	}
	if s.MsgNewcomer != 1 {
		t.Errorf("message_counts not migrated: %d", s.MsgNewcomer)
	}
	// Миграцию обязаны переживать ВСЕ колонки настроек, а не только
	// greeting_enabled — это однажды регрессировало, когда новые колонки
	// добавили в chat_settings, но не в INSERT внутри MigrateChat.
	ms, err := db.GetChatSettings(ctx, neu)
	if err != nil {
		t.Fatal(err)
	}
	if ms.GreetingEnabled {
		t.Error("greeting_enabled=false did not migrate (still shows true default)")
	}
	if !ms.MaxAttempts.Valid || ms.MaxAttempts.Int64 != 5 {
		t.Errorf("max_attempts did not migrate: %+v", ms.MaxAttempts)
	}
	if !ms.CaptchaIntervalMinutes.Valid || ms.CaptchaIntervalMinutes.Int64 != 3 {
		t.Errorf("captcha_interval_minutes did not migrate: %+v", ms.CaptchaIntervalMinutes)
	}
	if !ms.DailyStatsEnabled {
		t.Error("daily_stats_enabled did not migrate")
	}
	if !ms.DailyStatsUTCHour.Valid || ms.DailyStatsUTCHour.Int64 != 21 {
		t.Errorf("daily_stats_utc_hour did not migrate: %+v", ms.DailyStatsUTCHour)
	}
	if !ms.CaptchaMode.Valid || ms.CaptchaMode.String != "emoji" {
		t.Errorf("captcha_mode did not migrate: %+v", ms.CaptchaMode)
	}
	if !ms.GreetingText.Valid || ms.GreetingText.String != "Привет, {name}!" {
		t.Errorf("greeting_text did not migrate: %+v", ms.GreetingText)
	}
	if !ms.GreetingEntities.Valid || ms.GreetingEntities.String != greetEnts {
		t.Errorf("greeting_entities did not migrate: %+v", ms.GreetingEntities)
	}
	if ms.SilentAnnounceEnabled {
		t.Error("silent_announce_enabled=false did not migrate (still shows true default)")
	}
	if ms.FuzzySpamEnabled {
		t.Error("disabled fuzzy spam check did not migrate")
	}
	if !ms.SpamCheckEnabled {
		t.Error("spam_check_enabled did not migrate")
	}
	if !ms.SpamThreshold.Valid || ms.SpamThreshold.Int64 != 75 {
		t.Errorf("spam_threshold did not migrate: %+v", ms.SpamThreshold)
	}
	if !ms.SpamWhitelistMsgs.Valid || ms.SpamWhitelistMsgs.Int64 != 10 {
		t.Errorf("spam_whitelist_msgs did not migrate: %+v", ms.SpamWhitelistMsgs)
	}
	if !ms.SpamVoteMargin.Valid || ms.SpamVoteMargin.Int64 != 2 {
		t.Errorf("spam_vote_margin did not migrate: %+v", ms.SpamVoteMargin)
	}
	if !ms.ReplyCheckEnabled {
		t.Error("reply_check_enabled did not migrate")
	}
	if !ms.WelcomeMode.Valid || ms.WelcomeMode.String != "greet" {
		t.Errorf("welcome_mode did not migrate: %+v", ms.WelcomeMode)
	}
	if !ms.ReplyText.Valid || ms.ReplyText.String != repText {
		t.Errorf("reply_text did not migrate: %+v", ms.ReplyText)
	}
	if !ms.ReplyEntities.Valid || ms.ReplyEntities.String != repEnts {
		t.Errorf("reply_entities did not migrate: %+v", ms.ReplyEntities)
	}
	if !ms.EphemeralEnabled {
		t.Error("ephemeral_enabled did not migrate")
	}
	if !ms.QuarantineEnabled {
		t.Error("quarantine_enabled did not migrate")
	}
	if !ms.QuarantineHours.Valid || ms.QuarantineHours.Int64 != 24 {
		t.Errorf("quarantine_hours did not migrate: %+v", ms.QuarantineHours)
	}
	// Активная карантинная строка переносится, как trusted_users.
	if ok, _ := db.HasQuarantine(ctx, neu, 1, 0); !ok {
		t.Error("quarantine row not migrated to new chat")
	}
	if ok, _ := db.HasQuarantine(ctx, old, 1, 0); ok {
		t.Error("quarantine row still on old chat")
	}
	// greetings старого чата чистятся: message id мертвы вместе с чатом.
	if _, ok, _ := db.TakeGreetingMsg(ctx, old, 1); ok {
		t.Error("old-chat greeting must be dropped on migration")
	}
	// Telegram message IDs remain scoped to the source. A history
	// snapshot filtered by the new chat finds the original record.
	snapshot, err := db.OpenMessageSnapshot(ctx, MessageFilter{ChatID: neu})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = snapshot.Close() }()
	count := 0
	for m, err := range snapshot.Messages(ctx) {
		if err != nil || m.ChatID != old {
			t.Errorf("migrated history changed source identity: %+v / %v", m, err)
		}
		count++
	}
	if count != 1 {
		t.Errorf("want one migrated message, got %d", count)
	}
}

func TestMigrateChat_MergesIntoExistingNewSide(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	old := int64(-5000)
	neu := int64(-100001)
	now := time.Now()

	// Данные уже есть с ОБЕИХ сторон для одного юзера/дня.
	_ = db.UpsertMember(ctx, old, 1, now.Add(-10*24*time.Hour)) // более ранний вход
	_ = db.UpsertMember(ctx, neu, 1, now.Add(-5*24*time.Hour))  // более поздний вход

	_ = db.RecordEvent(ctx, old, 1, EventJoin, now, "")
	_ = db.RecordEvent(ctx, neu, 1, EventJoin, now, "")

	_ = db.IncMessage(ctx, old, now, true) // старый чат: 1 newcomer, 0 oldtimer
	_ = db.IncMessage(ctx, neu, now, true) // новый чат: 1 newcomer, 0 oldtimer
	_ = db.IncMessage(ctx, neu, now, false)

	_, _ = db.RecordMessage(ctx, old, 1, now.Add(-1*time.Hour))
	_, _ = db.RecordMessage(ctx, neu, 1, now)
	_, _ = db.RecordMessage(ctx, neu, 1, now.Add(time.Minute))

	if err := db.MigrateChat(ctx, old, neu); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// joined_at участника должен быть БОЛЕЕ РАННИМ (из старого чата).
	joinedAt, ok, _ := db.MemberJoinedAt(ctx, neu, 1)
	if !ok {
		t.Fatal("member missing after merge")
	}
	expected := now.Add(-10 * 24 * time.Hour).Unix()
	if joinedAt.Unix() != expected {
		t.Errorf("joined_at should be earlier one: got %d want %d", joinedAt.Unix(), expected)
	}

	// events: суммируются (2 входа).
	s, _ := db.QueryStats(ctx, neu, now.Add(-2*24*time.Hour), now.AddDate(0, 0, 1))
	if s.Joined != 2 {
		t.Errorf("joined events: got %d want 2", s.Joined)
	}

	// message_counts: суммируются (2 newcomer, 1 oldtimer).
	if s.MsgNewcomer != 2 || s.MsgOldtimer != 1 {
		t.Errorf("messages: %+v, want 2/1", s)
	}

	// user_activity сливается (message_count суммируется).
	top, _ := db.TopWriters(ctx, neu, now.Add(-2*24*time.Hour), now.AddDate(0, 0, 1), 10)
	if len(top) != 1 {
		t.Fatalf("top writers: %+v", top)
	}
	if top[0].Count != 3 { // 1 из старого + 2 из нового
		t.Errorf("top writer count: got %d want 3", top[0].Count)
	}

	// Старая сторона полностью чиста.
	s2, _ := db.QueryStats(ctx, old, time.Unix(0, 0), now.AddDate(0, 0, 1))
	if s2.Joined != 0 || s2.MsgNewcomer != 0 {
		t.Errorf("old chat still has data: %+v", s2)
	}
}

func TestMigrateChat_Idempotent(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	// Повторный запуск миграции должен быть безопасен (второй прогон — no-op).
	old := int64(-5000)
	neu := int64(-100001)
	_ = db.UpsertMember(ctx, old, 1, time.Now())

	if err := db.MigrateChat(ctx, old, neu); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateChat(ctx, old, neu); err != nil {
		t.Fatalf("second migrate: %v", err)
	}

	if _, ok, _ := db.MemberJoinedAt(ctx, neu, 1); !ok {
		t.Error("member missing after double migrate")
	}
}

func TestMigrateChat_SameIDNoop(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	_ = db.UpsertMember(ctx, 42, 1, time.Now())
	if err := db.MigrateChat(ctx, 42, 42); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := db.MemberJoinedAt(ctx, 42, 1); !ok {
		t.Error("self-migrate wiped data")
	}
}

func TestEphemeralCaptchaFailures(t *testing.T) {
	synctest.Test(t, testEphemeralCaptchaFailures)
}

func testEphemeralCaptchaFailures(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "attempts.db")
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	const chat, user, migrated = -5, 7, -10005
	const ttl = 24 * time.Hour
	if _, err := db.sql.ExecContext(ctx, `ALTER TABLE attempts DROP COLUMN public_captcha_until;
		INSERT INTO attempts(chat_id, user_id, count, updated_at) VALUES (-5, 7, 2, ?)`, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	check := func(chatID, userID int64, want bool) {
		t.Helper()
		if got, err := db.NeedsPublicCaptcha(ctx, chatID, userID); err != nil || got != want {
			t.Fatalf("public captcha (%d, %d) = %v, want %v, err=%v", chatID, userID, got, want, err)
		}
	}
	if count, err := db.AttemptCount(ctx, chat, user, ttl); err != nil || count != 2 {
		t.Fatalf("legacy attempts = %d, err=%v", count, err)
	}
	check(chat, user, false) // Про видимость старых проверок ничего не известно.
	fail := func(chatID int64, reason, detail string, ephemeral bool, outcome EventKind) {
		t.Helper()
		if reason == ReasonCaptcha {
			row := PendingRow{ChatID: chatID, UserID: user, MessageID: 11}
			if ephemeral {
				row.MessageID, row.EphemeralID = 0, 12
			}
			if err := db.PutPending(ctx, row); err != nil {
				t.Fatal(err)
			}
		}
		p, _, err := db.BeginPunishment(ctx, PendingPunishment{
			ChatID: chatID, UserID: user, Generation: t.Name(), Reason: reason, Detail: detail,
		}, 20, ttl)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := db.FinishPunishment(ctx, p, outcome); !ok || err != nil {
			t.Fatalf("finish %s: %v, %v", reason, ok, err)
		}
	}
	fail(chat, ReasonNoReply, "молчание", false, EventKick)
	fail(chat, ReasonCaptcha, "неверный ответ", true, EventKick)
	fail(chat, ReasonCaptcha, CaptchaTimeoutDetail, false, EventKick)
	fail(chat, ReasonCaptcha, CaptchaTimeoutDetail, true, EventAbort)
	check(chat, user, false)
	fail(chat, ReasonCaptcha, CaptchaTimeoutDetail, true, EventKick)
	check(chat, user, true)
	check(chat, user+1, false)
	check(migrated, user, false)
	// После суток счётчик бана сброшен, но публичная капча ещё нужна.
	time.Sleep(29*ttl + time.Hour)
	if err := db.SweepAttempts(ctx, ttl); err != nil {
		t.Fatal(err)
	}
	check(chat, user, true)
	if count, err := db.AttemptCount(ctx, chat, user, ttl); err != nil || count != 0 {
		t.Fatalf("old failures counted towards ban: %d, %v", count, err)
	}
	if _, err := db.IncrementAttempt(ctx, migrated, user, ttl); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateChat(ctx, chat, migrated); err != nil {
		t.Fatal(err)
	}
	check(chat, user, false)
	check(migrated, user, true)
	if count, err := db.AttemptCount(ctx, migrated, user, ttl); err != nil || count != 1 {
		t.Fatalf("migration revived old attempts: %d, %v", count, err)
	}
	fail(migrated, ReasonCaptcha, CaptchaTimeoutDetail, false, EventKick)
	time.Sleep(23*time.Hour - time.Second)
	check(migrated, user, true)
	time.Sleep(time.Second)
	check(migrated, user, false)
	if err := db.SweepAttempts(ctx, ttl); err != nil {
		t.Fatal(err)
	}
	if count, err := db.AttemptCount(ctx, migrated, user, ttl); err != nil || count != 2 {
		t.Fatalf("public expiry reset a fresh ban counter: %d, %v", count, err)
	}
}

func TestAdmissionBanPendingMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "admission.db")
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	old, err := db.AcceptManualAdmission(ctx, PendingAdmission{ChatID: -5, UserID: 7, Generation: "old", Action: AdmissionUnban}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `ALTER TABLE pending_admissions DROP COLUMN ban_pending`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	row, ok, err := db.GetPendingAdmission(ctx, old.ChatID, old.UserID)
	if err != nil || !ok || row != old {
		t.Fatalf("legacy admission changed: %+v, %v, %v", row, ok, err)
	}
	row.BanPending = true
	if err := db.UpdateAdmissionRights(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateChat(ctx, old.ChatID, -10005); err != nil {
		t.Fatal(err)
	}
	row.ChatID = -10005
	got, ok, err := db.GetPendingAdmission(ctx, row.ChatID, row.UserID)
	if err != nil || !ok || got != row {
		t.Fatalf("pending ban lost in migrated chat: %+v, %v, %v", got, ok, err)
	}
}

func TestSpamDecisionOrderSurvivesChatMigration(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	const old, migrated, user = -5, -10005, 7
	verdict, err := db.BeginDirectSpamDecision(ctx, SpamVote{ChatID: old, AuthorID: user}, "test", "test", false)
	if err != nil {
		t.Fatal(err)
	}
	pardon, err := db.AcceptManualAdmission(ctx, PendingAdmission{ChatID: old, UserID: user, Generation: "test", Action: AdmissionUnban}, nil)
	if err != nil || pardon.PardonID <= verdict {
		t.Fatalf("invalid pardon order: %+v / %v", pardon, err)
	}
	if err := db.MigrateChat(ctx, old, migrated); err != nil {
		t.Fatal(err)
	}
	if current, err := db.SpamBanStillCurrent(ctx, migrated, user, verdict); err != nil || current {
		t.Fatalf("migrated pardon lost its order: %t / %v", current, err)
	}
	if err := db.RememberNativeBan(ctx, migrated, user, time.Now().Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if newer, err := db.NewerSpamDecision(ctx, migrated, user, pardon.PardonID); err != nil || newer {
		t.Fatalf("old ban replay superseded the migrated pardon: %t / %v", newer, err)
	}
	next, err := db.BeginDirectSpamDecision(ctx, SpamVote{ChatID: migrated, AuthorID: user}, "test", "test", false)
	if err != nil || next <= pardon.PardonID {
		t.Fatalf("next decision=%d, pardon=%d / %v", next, pardon.PardonID, err)
	}
	if current, err := db.SpamBanStillCurrent(ctx, migrated, user, next); err != nil || !current {
		t.Fatalf("migrated pardon blocked a fresh decision: %t / %v", current, err)
	}
}

// TestLegacyCaptchaTimeoutConverted — разовая data-миграция при открытии БД:
// легаси captcha_timeout_seconds (секунды одиночного таймаута) конвертируется
// в captcha_interval_minutes (ceil до целых минут, минимум 1). Идемпотентно:
// непустое новое значение не перетирается.
func TestLegacyCaptchaTimeoutConverted(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")

	// Первый Open: сеем легаси-значения сырыми строками chat_settings.
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.sql.ExecContext(ctx, `
		INSERT INTO chat_settings (chat_id, captcha_timeout_seconds) VALUES
			(-1, 30), (-2, 60), (-3, 90), (-4, NULL)
	`)
	if err != nil {
		t.Fatalf("seed legacy: %v", err)
	}
	_ = db.Close()

	// Второй Open: миграция конвертации обязана отработать.
	db, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()                                    //nolint:errcheck // test cleanup
	want := map[int64]int64{-1: 1, -2: 1, -3: 2, -4: 0} // 0 = остался NULL
	for chatID, w := range want {
		s, err := db.GetChatSettings(ctx, chatID)
		if err != nil {
			t.Fatal(err)
		}
		if w == 0 {
			if s.CaptchaIntervalMinutes.Valid {
				t.Errorf("chat %d: interval must stay NULL, got %+v", chatID, s.CaptchaIntervalMinutes)
			}
			continue
		}
		if !s.CaptchaIntervalMinutes.Valid || s.CaptchaIntervalMinutes.Int64 != w {
			t.Errorf("chat %d: interval = %+v, want %d", chatID, s.CaptchaIntervalMinutes, w)
		}
	}

	// Идемпотентность: третий Open не перетирает уже выставленное значение.
	intervalMin := 7
	if err := db.SetCaptchaIntervalMin(ctx, -1, &intervalMin); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	db, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck // test cleanup
	s, _ := db.GetChatSettings(ctx, -1)
	if !s.CaptchaIntervalMinutes.Valid || s.CaptchaIntervalMinutes.Int64 != 7 {
		t.Errorf("re-open must not overwrite explicit interval: %+v", s.CaptchaIntervalMinutes)
	}
}

// TestLegacyReplyTextMoved — разовая data-миграция при открытии БД: у чатов
// с включённым «требовать ответа» greeting_text был текстом ПРОВЕРКИ —
// переносится в reply_text (greeting-поля очищаются). Не адресует чаты без
// reply-режима, не трёт чаты с явным welcome_mode и идемпотентна.
func TestLegacyReplyTextMoved(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")

	// Первый Open: сеем легаси-состояние сырыми строками chat_settings.
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.sql.ExecContext(ctx, `
		INSERT INTO chat_settings (chat_id, reply_check_enabled, greeting_text, greeting_entities) VALUES
			(-1, 1, 'проверка {name}', '[{"type":"bold","offset":0,"length":8}]'),
			(-2, 0, 'привет {name}', NULL),
			(-3, 1, NULL, NULL)
	`)
	if err != nil {
		t.Fatalf("seed legacy: %v", err)
	}
	// -4: чат уже переключён явным режимом — миграция не должна его задеть.
	_, err = db.sql.ExecContext(ctx, `
		INSERT INTO chat_settings (chat_id, reply_check_enabled, welcome_mode, greeting_text) VALUES
			(-4, 1, 'greet', 'оставить как есть')
	`)
	if err != nil {
		t.Fatalf("seed explicit mode: %v", err)
	}
	// -5: reply_text уже заполнен (новая версия успела записать текст до
	// срабатывания миграции) — гард reply_text IS NULL обязан защитить его
	// от перетирания легаси-текстом.
	_, err = db.sql.ExecContext(ctx, `
		INSERT INTO chat_settings (chat_id, reply_check_enabled, greeting_text, reply_text) VALUES
			(-5, 1, 'старое', 'уже новое')
	`)
	if err != nil {
		t.Fatalf("seed filled reply_text: %v", err)
	}
	_ = db.Close()

	// Второй Open: перенос обязан отработать.
	db, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck // test cleanup

	s, _ := db.GetChatSettings(ctx, -1)
	if !s.ReplyText.Valid || s.ReplyText.String != "проверка {name}" {
		t.Errorf("chat -1: reply_text = %+v, want перенос текста проверки", s.ReplyText)
	}
	if !s.ReplyEntities.Valid || !strings.Contains(s.ReplyEntities.String, "bold") {
		t.Errorf("chat -1: reply_entities = %+v, want перенос entities", s.ReplyEntities)
	}
	if s.GreetingText.Valid || s.GreetingEntities.Valid {
		t.Errorf("chat -1: greeting-поля должны быть очищены, got %+v / %+v",
			s.GreetingText, s.GreetingEntities)
	}

	if s, _ = db.GetChatSettings(ctx, -2); s.GreetingText.String != "привет {name}" || s.ReplyText.Valid {
		t.Errorf("chat -2 (без reply): не должен трогаться, got %+v / %+v", s.GreetingText, s.ReplyText)
	}
	if s, _ = db.GetChatSettings(ctx, -3); s.ReplyText.Valid {
		t.Errorf("chat -3 (нечего переносить): reply_text должен остаться NULL, got %+v", s.ReplyText)
	}
	if s, _ = db.GetChatSettings(ctx, -4); s.GreetingText.String != "оставить как есть" || s.ReplyText.Valid {
		t.Errorf("chat -4 (явный welcome_mode): не должен трогаться, got %+v / %+v", s.GreetingText, s.ReplyText)
	}
	if s, _ = db.GetChatSettings(ctx, -5); s.ReplyText.String != "уже новое" || s.GreetingText.String != "старое" {
		t.Errorf("chat -5 (reply_text уже заполнен): не должен трогаться, got reply=%+v greeting=%+v",
			s.ReplyText, s.GreetingText)
	}

	// Идемпотентность: явный текст проверки не перетирается повторным Open.
	repText := "новый текст проверки"
	if err := db.SetReplyText(ctx, -1, &repText, nil); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	db, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck // second cleanup is fine in tests
	s, _ = db.GetChatSettings(ctx, -1)
	if !s.ReplyText.Valid || s.ReplyText.String != "новый текст проверки" {
		t.Errorf("re-open must not overwrite explicit reply text: %+v", s.ReplyText)
	}
	if s.GreetingText.Valid {
		t.Errorf("re-open must not resurrect greeting text: %+v", s.GreetingText)
	}
}

func TestDeleteChat(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	_ = db.RememberChat(ctx, ChatInfo{ChatID: 1, Title: "A", Type: "group"})
	_ = db.UpsertMember(ctx, 1, 100, time.Now())

	if err := db.DeleteChat(ctx, 1); err != nil {
		t.Fatal(err)
	}

	// Чат удалён из реестра.
	chats, _ := db.ListChats(ctx)
	for _, c := range chats {
		if c.ChatID == 1 {
			t.Error("chat not removed from chats table")
		}
	}
	// Но исторические данные остаются.
	if _, ok, _ := db.MemberJoinedAt(ctx, 1, 100); !ok {
		t.Error("DeleteChat should keep historical data intact")
	}
}

func TestSpamFanoutRecoversLegacyOutcomeAndMigratesTargets(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fanout.db")
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	const oldSource, source, oldFirst, first, second, user = -1, -10001, -2, -10002, -10003, 7
	v := SpamVote{ChatID: oldSource, BotMsgID: 20, TargetMsgID: 21, AuthorID: user, CreatedAt: time.Now()}
	if ok, err := db.PutSpamVoteOnce(ctx, v); err != nil || !ok {
		t.Fatalf("insert vote: %t / %v", ok, err)
	}
	id, err := db.AcceptSpamVerdict(ctx, oldSource, v.BotMsgID, false, func(int, int) (bool, string, bool) {
		return true, "test", true
	})
	if err != nil || id == 0 {
		t.Fatalf("accept vote: %d / %v", id, err)
	}
	if saved, err := db.RecordSpamOutcome(ctx, SpamVerdict{ID: id, SpamVote: v}, SpamBanApplied, time.Now(), "test"); err != nil || !saved {
		t.Fatalf("save local outcome: %t / %v", saved, err)
	}
	// Match the schema before cross-ban progress was introduced.
	for _, q := range []string{
		"ALTER TABLE handled_telegram_updates DROP COLUMN departed_chat_id",
		"ALTER TABLE handled_telegram_updates DROP COLUMN pending_rejoin",
		"ALTER TABLE pending_punishments DROP COLUMN retry_not_before",
		"ALTER TABLE chat_spam_decisions DROP COLUMN pardon_at",
		"DROP TABLE spam_verdict_targets",
		"DROP TABLE confirmed_spam",
		"DROP TABLE spam_sample_cards",
		"DROP TABLE pending_spam_samples",
		"ALTER TABLE spam_votes DROP COLUMN sample_unverified",
		"ALTER TABLE pending_replies DROP COLUMN spam_verdict_id",
		"ALTER TABLE pending_admissions DROP COLUMN requester_id",
		"ALTER TABLE pending_admissions DROP COLUMN retry_not_before",
		"DROP TABLE full_unban_targets",
		"ALTER TABLE spam_votes DROP COLUMN sample_preview",
		"ALTER TABLE spam_verdicts DROP COLUMN sample_preview",
		"ALTER TABLE spam_verdicts DROP COLUMN owner_confirmed",
		"ALTER TABLE spam_votes DROP COLUMN fingerprint",
		"ALTER TABLE spam_votes DROP COLUMN extra_ids",
		"ALTER TABLE spam_verdicts DROP COLUMN fingerprint",
		"ALTER TABLE spam_verdicts DROP COLUMN extra_ids",
		"ALTER TABLE spam_verdicts DROP COLUMN fanout_ready",
		"ALTER TABLE spam_verdicts DROP COLUMN ban_reason",
	} {
		if _, err := db.sql.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	live, found, err := db.SpamVerdict(ctx, id)
	if err != nil || !found || live.Outcome != SpamBanApplied || live.FanoutReady || live.BanReason != "" {
		t.Fatalf("existing outcome after schema upgrade: %+v / %t / %v", live, found, err)
	}
	if err := db.InitSpamFanout(ctx, id, []int64{oldFirst, first, second}); err != nil {
		t.Fatal(err)
	}
	if started, err := db.StartCrossBan(ctx, id, oldFirst); err != nil || !started {
		t.Fatalf("start first target: %t / %v", started, err)
	}
	if err := db.FinishCrossBan(ctx, live, oldFirst, CrossBanApplied); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateChat(ctx, oldFirst, first); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateChat(ctx, oldSource, source); err != nil {
		t.Fatal(err)
	}
	live, found, err = db.SpamVerdict(ctx, id)
	if err != nil || !found || live.ChatID != source || live.BotMsgID != 0 || live.TargetMsgID != 0 || !live.FanoutReady {
		t.Fatalf("source verdict after migration: %+v / %t / %v", live, found, err)
	}
	targets, err := db.CrossBanTargets(ctx, id)
	if err != nil || len(targets) != 2 || targets[0] != (CrossBanTarget{ChatID: second, Status: CrossBanPending}) ||
		targets[1] != (CrossBanTarget{ChatID: first, Status: CrossBanApplied}) {
		t.Fatalf("target progress after migration: %+v / %v", targets, err)
	}
	if finished, err := db.FinishSpamVerdict(ctx, id, source); err != nil || finished {
		t.Fatalf("unfinished target allowed parent removal: %t / %v", finished, err)
	}
	if err := db.FinishCrossBan(ctx, live, second, CrossBanSkipped); err != nil {
		t.Fatal(err)
	}
	if finished, err := db.FinishSpamVerdict(ctx, id, source); err != nil || !finished {
		t.Fatalf("all targets terminal, could not finish parent: %t / %v", finished, err)
	}
	if targets, err := db.CrossBanTargets(ctx, id); err != nil || len(targets) != 0 {
		t.Fatalf("settled target rows were not deleted: %+v / %v", targets, err)
	}
}
