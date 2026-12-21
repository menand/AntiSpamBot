package storage

import (
	"context"
	"path/filepath"
	"testing"
)

func TestChatSettingsDefaults(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	s, err := db.GetChatSettings(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !s.GreetingEnabled {
		t.Error("default greeting should be ON")
	}
	if s.MaxAttempts.Valid {
		t.Error("default max_attempts should be NULL")
	}
	if s.CaptchaIntervalMinutes.Valid {
		t.Error("default captcha_interval_minutes should be NULL")
	}
	if s.DailyStatsEnabled {
		t.Error("default daily_stats_enabled should be OFF")
	}
}

func TestSetMaxAttempts(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	five := 5
	if err := db.SetMaxAttempts(ctx, 1, &five); err != nil {
		t.Fatal(err)
	}
	s, _ := db.GetChatSettings(ctx, 1)
	if !s.MaxAttempts.Valid || s.MaxAttempts.Int64 != 5 {
		t.Errorf("got %+v, want 5", s.MaxAttempts)
	}

	// Сброс через nil → обратно в NULL.
	if err := db.SetMaxAttempts(ctx, 1, nil); err != nil {
		t.Fatal(err)
	}
	s, _ = db.GetChatSettings(ctx, 1)
	if s.MaxAttempts.Valid {
		t.Errorf("expected NULL after clear, got %+v", s.MaxAttempts)
	}
}

func TestSetCaptchaMode(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	s, _ := db.GetChatSettings(ctx, 1)
	if s.CaptchaMode.Valid {
		t.Error("default captcha_mode should be NULL")
	}

	v := "emoji"
	if err := db.SetCaptchaMode(ctx, 1, &v); err != nil {
		t.Fatal(err)
	}
	s, _ = db.GetChatSettings(ctx, 1)
	if !s.CaptchaMode.Valid || s.CaptchaMode.String != "emoji" {
		t.Errorf("got %+v, want emoji", s.CaptchaMode)
	}

	// Сброс.
	if err := db.SetCaptchaMode(ctx, 1, nil); err != nil {
		t.Fatal(err)
	}
	s, _ = db.GetChatSettings(ctx, 1)
	if s.CaptchaMode.Valid {
		t.Errorf("expected NULL after clear, got %+v", s.CaptchaMode)
	}
}

func TestSetCaptchaIntervalMin(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	mins := 3
	if err := db.SetCaptchaIntervalMin(ctx, 1, &mins); err != nil {
		t.Fatal(err)
	}
	s, _ := db.GetChatSettings(ctx, 1)
	if !s.CaptchaIntervalMinutes.Valid || s.CaptchaIntervalMinutes.Int64 != 3 {
		t.Errorf("got %+v, want 3", s.CaptchaIntervalMinutes)
	}

	// Сброс через nil → обратно в NULL.
	if err := db.SetCaptchaIntervalMin(ctx, 1, nil); err != nil {
		t.Fatal(err)
	}
	s, _ = db.GetChatSettings(ctx, 1)
	if s.CaptchaIntervalMinutes.Valid {
		t.Errorf("expected NULL after clear, got %+v", s.CaptchaIntervalMinutes)
	}
}

func TestSettingsAreIndependent(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	// Установка одного поля не должна затирать остальные.
	_ = db.SetGreetingEnabled(ctx, 1, false)
	five := 5
	_ = db.SetMaxAttempts(ctx, 1, &five)
	_ = db.SetDailyStatsEnabled(ctx, 1, true)

	s, _ := db.GetChatSettings(ctx, 1)
	if s.GreetingEnabled {
		t.Error("greeting wiped by MaxAttempts/Daily upserts")
	}
	if !s.MaxAttempts.Valid || s.MaxAttempts.Int64 != 5 {
		t.Error("MaxAttempts wiped")
	}
	if !s.DailyStatsEnabled {
		t.Error("DailyStats wiped")
	}
}

func TestSetGreetingText(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	s, _ := db.GetChatSettings(ctx, 1)
	if s.GreetingText.Valid {
		t.Error("default greeting_text should be NULL")
	}

	text := "Привет, {name}! Прочти правила."
	if err := db.SetGreetingText(ctx, 1, &text, nil); err != nil {
		t.Fatal(err)
	}
	s, _ = db.GetChatSettings(ctx, 1)
	if !s.GreetingText.Valid || s.GreetingText.String != text {
		t.Errorf("got %+v, want %q", s.GreetingText, text)
	}

	// Сброс через nil → обратно в NULL (встроенный дефолт).
	if err := db.SetGreetingText(ctx, 1, nil, nil); err != nil {
		t.Fatal(err)
	}
	s, _ = db.GetChatSettings(ctx, 1)
	if s.GreetingText.Valid {
		t.Errorf("expected NULL after clear, got %+v", s.GreetingText)
	}
}

func TestSetReplyText(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	s, _ := db.GetChatSettings(ctx, 1)
	if s.ReplyText.Valid || s.ReplyEntities.Valid {
		t.Error("default reply_text/reply_entities must be NULL")
	}

	text := "привет {name}! скажи, как тебя занесло?"
	ents := `[{"type":"bold","offset":0,"length":5}]`
	if err := db.SetReplyText(ctx, 1, &text, &ents); err != nil {
		t.Fatal(err)
	}
	s, _ = db.GetChatSettings(ctx, 1)
	if !s.ReplyText.Valid || s.ReplyText.String != text {
		t.Errorf("got %+v, want %q", s.ReplyText, text)
	}
	if !s.ReplyEntities.Valid || s.ReplyEntities.String != ents {
		t.Errorf("got %+v, want %q", s.ReplyEntities, ents)
	}

	// Сброс через nil → обратно в NULL (встроенный дефолт).
	if err := db.SetReplyText(ctx, 1, nil, nil); err != nil {
		t.Fatal(err)
	}
	s, _ = db.GetChatSettings(ctx, 1)
	if s.ReplyText.Valid || s.ReplyEntities.Valid {
		t.Errorf("expected NULL after clear, got %+v / %+v", s.ReplyText, s.ReplyEntities)
	}
}

func TestSetWelcomeMode(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	s, _ := db.GetChatSettings(ctx, 1)
	if s.WelcomeMode.Valid {
		t.Error("default welcome_mode must be NULL (derived from legacy flags)")
	}

	if err := db.SetWelcomeMode(ctx, 1, "reply"); err != nil {
		t.Fatal(err)
	}
	s, _ = db.GetChatSettings(ctx, 1)
	if !s.WelcomeMode.Valid || s.WelcomeMode.String != "reply" {
		t.Errorf("got %+v, want reply", s.WelcomeMode)
	}

	// Смена режима перезаписывает значение (не апсерт-мусор).
	if err := db.SetWelcomeMode(ctx, 1, "none"); err != nil {
		t.Fatal(err)
	}
	s, _ = db.GetChatSettings(ctx, 1)
	if !s.WelcomeMode.Valid || s.WelcomeMode.String != "none" {
		t.Errorf("got %+v, want none", s.WelcomeMode)
	}

	// Режим не трогает тексты: welcome_mode — отдельная колонка.
	text := "привет {name}"
	if err := db.SetGreetingText(ctx, 1, &text, nil); err != nil {
		t.Fatal(err)
	}
	s, _ = db.GetChatSettings(ctx, 1)
	if s.WelcomeMode.String != "none" || !s.GreetingText.Valid {
		t.Errorf("mode/text interfere: mode=%+v text=%+v", s.WelcomeMode, s.GreetingText)
	}
}

func TestChatsNeedingDailyStats(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	_ = db.SetDailyStatsEnabled(ctx, 100, true)
	_ = db.SetDailyStatsEnabled(ctx, 200, true)
	_ = db.SetDailyStatsEnabled(ctx, 300, false) // не участвует
	_ = db.MarkDailyStatsSent(ctx, 100, "2026-04-22")

	// Час ХРАНИТСЯ в UTC, гейт сравнивается в МСК: (utc+3)%24. Дефолт 6 UTC =
	// 9 МСК. Спрашиваем в 12 МСК — оба включённых чата проходят проверку
	// часа, но 100 уже получил сегодняшний дайджест.
	ids, err := db.ChatsNeedingDailyStats(ctx, 12, 6, "2026-04-22")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != 200 {
		t.Errorf("got %v, want [200]", ids)
	}

	// В 7 МСК (до дефолтных 9 МСК) ни один чат ещё не готов.
	ids, _ = db.ChatsNeedingDailyStats(ctx, 7, 6, "2026-04-22")
	if len(ids) != 0 {
		t.Errorf("got %v, want 0 chats before default hour", ids)
	}

	// Пер-чатовый override: чат 200 хочет 21 UTC = 0 МСК. В 0 МСК готов —
	// граница «полночь МСК» работает без сползания.
	v := 21
	_ = db.SetDailyStatsHour(ctx, 200, &v)
	ids, _ = db.ChatsNeedingDailyStats(ctx, 0, 6, "2026-04-23")
	if len(ids) != 1 || ids[0] != 200 {
		t.Errorf("at 0 MSK chat 200 (21 UTC override) should be ready, got %v", ids)
	}

	// Override 10 UTC = 13 МСК: в 12 МСК ещё не готов, в 13 МСК — готов.
	v = 10
	_ = db.SetDailyStatsHour(ctx, 200, &v)
	ids, _ = db.ChatsNeedingDailyStats(ctx, 12, 6, "2026-04-22")
	if len(ids) != 0 {
		t.Errorf("chat 200 should wait until 13 MSK (10 UTC), got %v", ids)
	}
	ids, _ = db.ChatsNeedingDailyStats(ctx, 13, 6, "2026-04-22")
	if len(ids) != 1 || ids[0] != 200 {
		t.Errorf("at 13 MSK chat 200 should be ready, got %v", ids)
	}

	// Следующий день в 23 МСК: оба чата снова в очереди (100 по дефолтным
	// 9 МСК, 200 по override 13 МСК, за 23 апреля ещё никому не отправляли).
	ids, _ = db.ChatsNeedingDailyStats(ctx, 23, 6, "2026-04-23")
	if len(ids) != 2 {
		t.Errorf("new day at 23 MSK: got %v, want 2 chats", ids)
	}
}

func TestSetSpamSettings(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	s, err := db.GetChatSettings(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if s.SpamCheckEnabled || s.SpamThreshold.Valid || s.SpamWhitelistMsgs.Valid || s.SpamVoteMargin.Valid {
		t.Fatalf("defaults must be off/NULL/NULL/NULL, got %+v", s)
	}

	wl, vm := 20, 5
	if err := db.SetSpamCheckEnabled(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSpamWhitelistMsgs(ctx, 1, &wl); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSpamVoteMargin(ctx, 1, &vm); err != nil {
		t.Fatal(err)
	}

	s, _ = db.GetChatSettings(ctx, 1)
	if !s.SpamCheckEnabled ||
		s.SpamWhitelistMsgs.Int64 != 20 || s.SpamVoteMargin.Int64 != 5 {
		t.Fatalf("round-trip mismatch: %+v", s)
	}

	// nil сбрасывает override на NULL.
	if err := db.SetSpamWhitelistMsgs(ctx, 1, nil); err != nil {
		t.Fatal(err)
	}
	s, _ = db.GetChatSettings(ctx, 1)
	if s.SpamWhitelistMsgs.Valid {
		t.Fatalf("nil must clear the whitelist override: %+v", s.SpamWhitelistMsgs)
	}
}

func TestPreserveCaptchaModesOnUpgrade(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "captcha.db")
	open := func() *DB {
		t.Helper()
		db, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	// Состояние до смены дефолта. Есть чат без настроек, чат с NULL
	// и два чата с явно выбранным режимом.
	if _, err := db.sql.ExecContext(ctx, `
		DELETE FROM bot_meta WHERE key = 'image_captcha_default';
		INSERT INTO chats (chat_id, updated_at) VALUES (-1, 0), (-2, 0), (-3, 0), (-4, 0);
		INSERT INTO chat_settings (chat_id, captcha_mode, max_attempts)
		VALUES (-2, NULL, 7), (-3, 'emoji', 3), (-4, 'image', 2);
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	if err := db.RememberChat(ctx, ChatInfo{ChatID: -5}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	for id, mode := range map[int64]string{-1: "circles", -2: "circles", -3: "emoji", -4: "image", -5: ""} {
		s, err := db.GetChatSettings(ctx, id)
		if err != nil || s.CaptchaMode.String != mode || s.CaptchaMode.Valid != (mode != "") {
			t.Fatalf("chat %d: mode=%+v want %q, err=%v", id, s.CaptchaMode, mode, err)
		}
		if id == -2 && s.MaxAttempts.Int64 != 7 {
			t.Fatal("lost other chat settings")
		}
	}
}

func TestFuzzySpamUpgrade(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "settings.db")
	for step := 0; step < 3; step++ {
		db, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		switch step {
		case 0:
			_, err = db.sql.ExecContext(ctx, `INSERT INTO chat_settings(chat_id) VALUES (-1);
    ALTER TABLE chat_settings DROP COLUMN fuzzy_spam_enabled`)
		case 1, 2:
			for _, id := range []int64{-1, -2} {
				s, readErr := db.GetChatSettings(ctx, id)
				if readErr != nil || s.FuzzySpamEnabled != (id == -2 || step == 1) {
					t.Fatalf("step %d chat %d: enabled=%v err=%v", step, id, s.FuzzySpamEnabled, readErr)
				}
			}
			if step == 1 {
				err = db.SetFuzzySpamEnabled(ctx, -1, false)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
