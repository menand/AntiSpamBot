package storage

import (
	"context"
	"testing"
	"time"
)

func TestRecordMessageFirstEver(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	now := time.Now().Truncate(time.Second)
	rec, err := db.RecordMessage(ctx, 1, 100, now)
	if err != nil {
		t.Fatal(err)
	}
	if rec.HasBaseline {
		t.Fatalf("expected no baseline for first-ever sighting, got %+v", rec)
	}
}

func TestRecordMessageOutOfOrderKeepsLatestActivity(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	now := time.Now().Truncate(time.Second)
	for _, at := range []time.Time{now, now.Add(-60 * 24 * time.Hour)} {
		if _, err := db.RecordMessage(ctx, 1, 100, at); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := db.RecordMessage(ctx, 1, 100, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if !rec.HasBaseline || rec.Silence != time.Second {
		t.Fatalf("out-of-order update moved last activity back: %+v", rec)
	}
	var first, last int64
	if err := db.sql.QueryRowContext(ctx, `SELECT first_message_at, last_message_at FROM user_activity WHERE chat_id=1 AND user_id=100`).Scan(&first, &last); err != nil {
		t.Fatal(err)
	}
	if first != now.Add(-60*24*time.Hour).Unix() || last != now.Add(time.Second).Unix() {
		t.Fatalf("activity range = %d..%d", first, last)
	}
}

func TestRecordMessageFirstAfterJoin(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	joined := time.Now().Add(-45 * 24 * time.Hour)
	_ = db.UpsertMember(ctx, 1, 100, joined)

	now := time.Now()
	rec, err := db.RecordMessage(ctx, 1, 100, now)
	if err != nil {
		t.Fatal(err)
	}
	if !rec.HasBaseline || !rec.WasFirstMessage {
		t.Fatalf("expected baseline + first message, got %+v", rec)
	}
	if rec.Silence < 44*24*time.Hour {
		t.Fatalf("silence too small: %v", rec.Silence)
	}
}

func TestRecordMessageReturnAfterSilence(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	long := time.Now().Add(-200 * 24 * time.Hour)
	if _, err := db.RecordMessage(ctx, 1, 100, long); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	rec, err := db.RecordMessage(ctx, 1, 100, now)
	if err != nil {
		t.Fatal(err)
	}
	if !rec.HasBaseline || rec.WasFirstMessage {
		t.Fatalf("expected baseline + non-first, got %+v", rec)
	}
	if rec.Silence < 199*24*time.Hour {
		t.Fatalf("silence too small: %v", rec.Silence)
	}
}

func TestTopWritersAndFailers(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	now := time.Now()
	for i, n := range []int{15, 10, 7, 3, 1, 1} {
		uid := int64(100 + i)
		for range n {
			_, _ = db.RecordMessage(ctx, 1, uid, now)
		}
	}

	top, err := db.TopWriters(ctx, 1, now.Add(-time.Hour), now.AddDate(0, 0, 1), 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(top) != 3 {
		t.Fatalf("got %d, want 3", len(top))
	}
	if top[0].UserID != 100 || top[0].Count != 15 {
		t.Errorf("#1: %+v", top[0])
	}
	if top[1].UserID != 101 || top[1].Count != 10 {
		t.Errorf("#2: %+v", top[1])
	}
	if top[2].UserID != 102 || top[2].Count != 7 {
		t.Errorf("#3: %+v", top[2])
	}

	// Провалившие капчу.
	_ = db.RecordEvent(ctx, 1, 500, EventKick, now, "")
	_ = db.RecordEvent(ctx, 1, 500, EventBan, now, "")
	_ = db.RecordEvent(ctx, 1, 501, EventKick, now, "")
	_ = db.RecordEvent(ctx, 1, 502, EventPass, now, "") // не провал

	fails, err := db.TopFailers(ctx, 1, now.Add(-time.Hour), now.Add(time.Hour), 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(fails) != 2 {
		t.Fatalf("got %d, want 2", len(fails))
	}
	if fails[0].UserID != 500 || fails[0].Count != 2 {
		t.Errorf("fails #1: %+v", fails[0])
	}
	if fails[1].UserID != 501 || fails[1].Count != 1 {
		t.Errorf("fails #2: %+v", fails[1])
	}
}

func TestGetUserInfos(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	_ = db.RememberUser(ctx, UserInfo{UserID: 1, FirstName: "Vasya", Username: "vasya"})
	_ = db.RememberUser(ctx, UserInfo{UserID: 2, FirstName: "", LastName: "", Username: ""})

	got, err := db.GetUserInfos(ctx, []int64{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d, want 2", len(got))
	}
	if got[1].FirstName != "Vasya" || got[1].Username != "vasya" {
		t.Errorf("user 1: %+v", got[1])
	}
	if _, ok := got[3]; ok {
		t.Error("user 3 should be absent")
	}

	// Пустой список.
	empty, err := db.GetUserInfos(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Errorf("empty: %v %v", empty, err)
	}
}

func TestEventUsers(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	base := time.Now().Add(-time.Hour)
	// Хронология: 300 прошёл первым, 100 — вторым (дважды), 200 забанен.
	_ = db.RecordEvent(ctx, 1, 300, EventPass, base, "")
	_ = db.RecordEvent(ctx, 1, 100, EventPass, base.Add(time.Minute), "")
	_ = db.RecordEvent(ctx, 1, 100, EventPass, base.Add(2*time.Minute), "")
	_ = db.RecordEvent(ctx, 1, 200, EventBan, base.Add(3*time.Minute), "")
	_ = db.RecordEvent(ctx, 2, 999, EventPass, base, "") // другой чат — не должен попасть

	passed, err := db.EventUsers(ctx, 1, base.Add(-time.Minute), time.Now(), EventPass)
	if err != nil {
		t.Fatal(err)
	}
	if len(passed) != 2 || passed[0].UserID != 300 || passed[1].UserID != 100 {
		t.Fatalf("expected [300 100] in join order, got %+v", passed)
	}
	if passed[1].Count != 2 {
		t.Fatalf("user 100 passed twice, got count %d", passed[1].Count)
	}

	banned, err := db.EventUsers(ctx, 1, base.Add(-time.Minute), time.Now(), EventBan)
	if err != nil {
		t.Fatal(err)
	}
	if len(banned) != 1 || banned[0].UserID != 200 {
		t.Fatalf("expected [200], got %+v", banned)
	}

	// Верхняя граница экслюзивна и по диапазону ничего лишнего.
	none, err := db.EventUsers(ctx, 1, base.Add(-2*time.Hour), base, EventPass)
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Fatalf("expected empty result before range, got %+v", none)
	}
}

func TestPassedUsers(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	// 300: join → pass за 12 сек.
	_ = db.RecordEvent(ctx, 1, 300, EventJoin, base, "")
	_ = db.RecordEvent(ctx, 1, 300, EventPass, base.Add(12*time.Second), "")
	// 100: два прохождения (30 и 8 сек) — берётся лучшее.
	_ = db.RecordEvent(ctx, 1, 100, EventJoin, base.Add(time.Minute), "")
	_ = db.RecordEvent(ctx, 1, 100, EventPass, base.Add(time.Minute+30*time.Second), "")
	_ = db.RecordEvent(ctx, 1, 100, EventJoin, base.Add(2*time.Minute), "")
	_ = db.RecordEvent(ctx, 1, 100, EventPass, base.Add(2*time.Minute+8*time.Second), "")
	// 200: pass без join (старые данные) — время неизвестно.
	_ = db.RecordEvent(ctx, 1, 200, EventPass, base.Add(3*time.Minute), "")

	got, err := db.PassedUsers(ctx, 1, base.Add(-time.Minute), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 users, got %+v", got)
	}
	if got[0].UserID != 300 || got[1].UserID != 100 || got[2].UserID != 200 {
		t.Fatalf("wrong chronological order: %+v", got)
	}
	if got[0].Secs != 12 {
		t.Fatalf("user 300: want 12 sec, got %d", got[0].Secs)
	}
	if got[1].Secs != 8 || got[1].Count != 2 {
		t.Fatalf("user 100: want best 8 sec of 2 passes, got %+v", got[1])
	}
	if got[2].Secs != -1 {
		t.Fatalf("user 200: want -1 (no join recorded), got %d", got[2].Secs)
	}
}

func TestRecentEventUsers(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	base := time.Now().Add(-time.Hour)

	// Юзер 1: два бана — в списке один раз, по свежему событию.
	_ = db.RecordEvent(ctx, 1, 1, EventBan, base.Add(1*time.Minute), ReasonCaptcha)
	_ = db.RecordEvent(ctx, 1, 1, EventBan, base.Add(5*time.Minute), ReasonCaptcha)
	// Юзер 2: спам-бан (для /unban оба вида в списке).
	_ = db.RecordEvent(ctx, 1, 2, EventSpamBan, base.Add(3*time.Minute), ReasonGlobal)
	// Юзер 3: кик за капчу — под фильтр kinds=ban|spamban не попадает.
	_ = db.RecordEvent(ctx, 1, 3, EventKick, base.Add(4*time.Minute), ReasonCaptcha)
	// Чужой чат не подмешивается.
	_ = db.RecordEvent(ctx, 2, 4, EventBan, base.Add(6*time.Minute), ReasonCaptcha)

	got, err := db.RecentEventUsers(ctx, 1, 10,
		[]EventKind{EventBan, EventSpamBan}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].UserID != 1 || got[1].UserID != 2 {
		t.Fatalf("want [1 2] freshest first, got %+v", got)
	}
	if !got[0].At.Equal(base.Add(5 * time.Minute).Truncate(time.Second)) {
		t.Fatalf("user 1: want freshest event time, got %v", got[0].At)
	}

	// Фильтр по причинам: только провалы проверки (captcha|noreply).
	_ = db.RecordEvent(ctx, 1, 5, EventKick, base.Add(7*time.Minute), ReasonNoReply)
	_ = db.RecordEvent(ctx, 1, 6, EventKick, base.Add(8*time.Minute), "mod:42")
	got, err = db.RecentEventUsers(ctx, 1, 10,
		[]EventKind{EventKick, EventBan}, []string{ReasonCaptcha, ReasonNoReply})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].UserID != 5 || got[1].UserID != 1 || got[2].UserID != 3 {
		t.Fatalf("reason filter: want [5 1 3] freshest first, got %+v", got)
	}

	// Лимит режет хвост, свежие остаются.
	got, _ = db.RecentEventUsers(ctx, 1, 1, []EventKind{EventBan, EventSpamBan}, nil)
	if len(got) != 1 || got[0].UserID != 1 {
		t.Fatalf("limit: want [1], got %+v", got)
	}
}

func TestTrusted(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	if ok, err := db.IsTrusted(ctx, 1, 10); err != nil || ok {
		t.Fatalf("empty: ok=%v err=%v, want false", ok, err)
	}
	if err := db.AddTrusted(ctx, 1, 10, time.Now()); err != nil {
		t.Fatal(err)
	}
	// Повторное добавление — no-op.
	if err := db.AddTrusted(ctx, 1, 10, time.Now()); err != nil {
		t.Fatal(err)
	}
	if ok, _ := db.IsTrusted(ctx, 1, 10); !ok {
		t.Fatal("added user must be trusted")
	}
	// Доверие пер-чатовое.
	if ok, _ := db.IsTrusted(ctx, 2, 10); ok {
		t.Fatal("trust must not leak to another chat")
	}
}

func TestUserIDByUsernameLatestWins(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	// updated_at живёт с точностью до секунды — между записями дожидаемся
	// её границы, иначе ORDER BY updated_at DESC на равных значениях
	// недетерминирован.
	first := time.Now().Unix()
	_ = db.RememberUser(ctx, UserInfo{UserID: 1, Username: "foo"})
	for time.Now().Unix() == first {
		time.Sleep(5 * time.Millisecond)
	}
	_ = db.RememberUser(ctx, UserInfo{UserID: 2, Username: "FOO"})

	id, ok, err := db.UserIDByUsername(ctx, "foo")
	if err != nil || !ok {
		t.Fatalf("lookup failed: %v %v", ok, err)
	}
	// Ник перешёл новому аккаунту — цель модкоманды тоже новая.
	if id != 2 {
		t.Fatalf("username must resolve to the latest owner, got id=%d", id)
	}
	if _, ok, _ := db.UserIDByUsername(ctx, "nobody"); ok {
		t.Fatal("unknown username must miss")
	}
}

func TestEventUsersPage(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	base := time.Now().Add(-time.Hour)
	for i := range 5 {
		_ = db.RecordEvent(ctx, 1, int64(100+i), EventPass, base.Add(time.Duration(i)*time.Minute), "")
	}

	// LIMIT 2, OFFSET 0 — первые двое по хронологии.
	page1, err := db.EventUsersPage(ctx, 1, base.Add(-time.Minute), time.Now(), 2, 0, EventPass)
	if err != nil {
		t.Fatal(err)
	}
	if len(page1) != 2 {
		t.Fatalf("page1: got %d, want 2", len(page1))
	}
	if page1[0].UserID != 100 || page1[1].UserID != 101 {
		t.Fatalf("page1 order: %+v", page1)
	}

	// LIMIT 2, OFFSET 2 — следующие двое.
	page2, err := db.EventUsersPage(ctx, 1, base.Add(-time.Minute), time.Now(), 2, 2, EventPass)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2) != 2 {
		t.Fatalf("page2: got %d, want 2", len(page2))
	}
	if page2[0].UserID != 102 || page2[1].UserID != 103 {
		t.Fatalf("page2 order: %+v", page2)
	}

	// LIMIT 2, OFFSET 4 — последний.
	page3, err := db.EventUsersPage(ctx, 1, base.Add(-time.Minute), time.Now(), 2, 4, EventPass)
	if err != nil {
		t.Fatal(err)
	}
	if len(page3) != 1 || page3[0].UserID != 104 {
		t.Fatalf("page3: got %+v, want [104]", page3)
	}

	// Пустые kinds — nil.
	empty, err := db.EventUsersPage(ctx, 1, base.Add(-time.Minute), time.Now(), 2, 0)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty kinds: %v %v", empty, err)
	}
}

func TestTopWritersPage(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	now := time.Now()
	for i, n := range []int{15, 10, 7} {
		uid := int64(100 + i)
		for range n {
			_, _ = db.RecordMessage(ctx, 1, uid, now)
		}
	}

	// LIMIT 2 — двое первых.
	page1, err := db.TopWritersPage(ctx, 1, now.Add(-time.Hour), now.AddDate(0, 0, 1), 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page1) != 2 || page1[0].UserID != 100 || page1[1].UserID != 101 {
		t.Fatalf("page1: %+v", page1)
	}

	// LIMIT 2, OFFSET 2 — третий.
	page2, err := db.TopWritersPage(ctx, 1, now.Add(-time.Hour), now.AddDate(0, 0, 1), 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2) != 1 || page2[0].UserID != 102 || page2[0].Count != 7 {
		t.Fatalf("page2: %+v", page2)
	}
}

func TestPassedUsersPage(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	_ = db.RecordEvent(ctx, 1, 300, EventJoin, base, "")
	_ = db.RecordEvent(ctx, 1, 300, EventPass, base.Add(12*time.Second), "")
	_ = db.RecordEvent(ctx, 1, 100, EventJoin, base.Add(time.Minute), "")
	_ = db.RecordEvent(ctx, 1, 100, EventPass, base.Add(time.Minute+8*time.Second), "")
	_ = db.RecordEvent(ctx, 1, 200, EventPass, base.Add(3*time.Minute), "")

	// LIMIT 2, OFFSET 0 — первые двое.
	page1, err := db.PassedUsersPage(ctx, 1, base.Add(-time.Minute), time.Now(), 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page1) != 2 {
		t.Fatalf("page1: got %d, want 2", len(page1))
	}
	if page1[0].UserID != 300 || page1[1].UserID != 100 {
		t.Fatalf("page1 order: %+v", page1)
	}
	if page1[0].Secs != 12 || page1[1].Secs != 8 {
		t.Fatalf("page1 secs: %+v", page1)
	}

	// LIMIT 2, OFFSET 2 — третий.
	page2, err := db.PassedUsersPage(ctx, 1, base.Add(-time.Minute), time.Now(), 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2) != 1 || page2[0].UserID != 200 || page2[0].Secs != -1 {
		t.Fatalf("page2: %+v", page2)
	}
}

func TestCountEventUsersForPasses(t *testing.T) {
	db := openTest(t)
	from := time.Now().Truncate(time.Second)
	until := from.Add(time.Hour)
	for _, event := range []struct {
		id   int64
		kind EventKind
		at   time.Time
	}{
		{1, EventPass, from}, {1, EventPass, from.Add(time.Minute)}, {2, EventKick, from}, {3, EventPass, until},
	} {
		if err := db.RecordEvent(t.Context(), -1, event.id, event.kind, event.at, ""); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := db.CountEventUsers(t.Context(), -1, from, until, EventPass); err != nil || n != 1 {
		t.Fatalf("passed: %d %v", n, err)
	}
}

func TestMessageFailureRollsBackCountersAndUpdate(t *testing.T) {
	db := openTest(t)
	ctx := t.Context()
	now := time.Now()
	if _, err := db.sql.ExecContext(ctx, `CREATE TRIGGER reject_message BEFORE INSERT ON user_activity BEGIN SELECT RAISE(ABORT,'test'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordTelegramMessage(ctx, -1, 7, now, 42, 123, true); err == nil {
		t.Fatal("expected activity failure")
	}
	if _, err := db.sql.ExecContext(ctx, "DROP TRIGGER reject_message"); err != nil {
		t.Fatal(err)
	}
	if rec, err := db.RecordTelegramMessage(ctx, -1, 7, now, 42, 123, true); err != nil || rec.MessageCount != 1 {
		t.Fatalf("retry: %+v %v", rec, err)
	}
	stats, err := db.QueryStats(ctx, -1, now.Add(-24*time.Hour), now.Add(24*time.Hour))
	if err != nil || stats.MsgNewcomer != 1 {
		t.Fatalf("daily count: %+v %v", stats, err)
	}
}
