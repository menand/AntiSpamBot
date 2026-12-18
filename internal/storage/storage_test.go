package storage

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTest(t *testing.T) *DB {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestPendingRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	exp := time.Now().Add(30 * time.Second).Truncate(time.Second)
	p := PendingRow{ChatID: 1, UserID: 2, MessageID: 100, CorrectIdx: 3, ExpiresAt: exp}
	if err := db.PutPending(ctx, p); err != nil {
		t.Fatal(err)
	}

	loaded, err := db.LoadAllPending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 {
		t.Fatalf("got %d rows, want 1", len(loaded))
	}
	got := loaded[0]
	if got.ChatID != 1 || got.UserID != 2 || got.MessageID != 100 || got.CorrectIdx != 3 {
		t.Fatalf("unexpected row: %+v", got)
	}
	if !got.ExpiresAt.Equal(exp) {
		t.Fatalf("expires_at mismatch: got %v, want %v", got.ExpiresAt, exp)
	}

	if err := db.DeletePending(ctx, 1, 2); err != nil {
		t.Fatal(err)
	}
	loaded, _ = db.LoadAllPending(ctx)
	if len(loaded) != 0 {
		t.Fatalf("after delete: got %d rows, want 0", len(loaded))
	}
}

func TestPendingThreadIDAndDeleteChat(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	exp := time.Now().Add(30 * time.Second).Truncate(time.Second)
	_ = db.PutPending(ctx, PendingRow{ChatID: 1, UserID: 2, MessageID: 10, CorrectIdx: 0, ExpiresAt: exp, ThreadID: 77})
	_ = db.PutPending(ctx, PendingRow{ChatID: 1, UserID: 3, MessageID: 11, CorrectIdx: 1, ExpiresAt: exp})
	_ = db.PutPending(ctx, PendingRow{ChatID: 2, UserID: 4, MessageID: 12, CorrectIdx: 2, ExpiresAt: exp})

	loaded, err := db.LoadAllPending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byUser := map[int64]PendingRow{}
	for _, p := range loaded {
		byUser[p.UserID] = p
	}
	if byUser[2].ThreadID != 77 {
		t.Errorf("thread_id lost in roundtrip: %+v", byUser[2])
	}
	if byUser[3].ThreadID != 0 {
		t.Errorf("default thread_id should be 0: %+v", byUser[3])
	}

	// DeletePendingChat вычищает только чат 1.
	if err := db.DeletePendingChat(ctx, 1); err != nil {
		t.Fatal(err)
	}
	loaded, _ = db.LoadAllPending(ctx)
	if len(loaded) != 1 || loaded[0].ChatID != 2 {
		t.Fatalf("after DeletePendingChat: %+v", loaded)
	}
}

func TestGetChat(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	if _, ok, _ := db.GetChat(ctx, 5); ok {
		t.Fatal("unknown chat should not be found")
	}
	_ = db.RememberChat(ctx, ChatInfo{ChatID: 5, Title: "Тестовый чат", Type: "supergroup", Username: "testchat"})
	c, ok, err := db.GetChat(ctx, 5)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if c.Title != "Тестовый чат" || c.Type != "supergroup" || c.Username != "testchat" {
		t.Errorf("unexpected chat: %+v", c)
	}
}

func TestQueryStatsExcludesUntilDay(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	// Сообщения в два соседних дня; запрос [day1, day2) должен посчитать
	// только day1 — на этом держится окно «вчера» у дайджеста.
	day1 := time.Date(2026, 6, 10, 15, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 6, 11, 1, 0, 0, 0, time.UTC)
	_ = db.IncMessage(ctx, 1, day1, false)
	_ = db.IncMessage(ctx, 1, day2, false)

	from := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 6, 11, 0, 0, 0, 0, time.UTC)
	s, err := db.QueryStats(ctx, 1, from, until)
	if err != nil {
		t.Fatal(err)
	}
	if s.MsgOldtimer != 1 {
		t.Errorf("got %d messages, want 1 (day2 must be excluded)", s.MsgOldtimer)
	}
}

func TestQueryStatsSplitsModReasons(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	now := time.Now()

	// Воронка капчи.
	_ = db.RecordEvent(ctx, 1, 10, EventKick, now, "captcha")
	_ = db.RecordEvent(ctx, 1, 11, EventBan, now, "noreply")
	// Команды админов поверх старожилов: в Kicked/Banned воронки не идут,
	// иначе «% от Joined» считал бы бан старожила провалом новичка.
	_ = db.RecordEvent(ctx, 1, 12, EventKick, now, ReasonModPrefix+"42")
	_ = db.RecordEvent(ctx, 1, 13, EventBan, now, ReasonModPrefix+"43")

	s, err := db.QueryStats(ctx, 1, now.Add(-time.Minute), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if s.Kicked != 1 || s.Banned != 1 {
		t.Errorf("funnel kicked=%d banned=%d, want 1/1 (mod reasons excluded)", s.Kicked, s.Banned)
	}
	if s.ModKicked != 1 || s.ModBanned != 1 {
		t.Errorf("mod kicked=%d banned=%d, want 1/1", s.ModKicked, s.ModBanned)
	}
}

func TestAttempts(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	n, err := db.IncrementAttempt(ctx, 1, 10, time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("first: n=%d err=%v", n, err)
	}
	n, _ = db.IncrementAttempt(ctx, 1, 10, time.Hour)
	if n != 2 {
		t.Fatalf("second: n=%d want 2", n)
	}
	_ = db.ResetAttempts(ctx, 1, 10)
	n, _ = db.IncrementAttempt(ctx, 1, 10, time.Hour)
	if n != 1 {
		t.Fatalf("after reset: n=%d want 1", n)
	}

	// Сброс по TTL: руками отматываем запись в таблице назад во времени,
	// затем инкрементируем снова — счётчик должен сброситься в 1.
	n, _ = db.IncrementAttempt(ctx, 2, 20, time.Hour)
	if n != 1 {
		t.Fatalf("fresh: n=%d want 1", n)
	}
	pastUnix := time.Now().Add(-2 * time.Hour).Unix()
	if _, err := db.sql.ExecContext(ctx,
		`UPDATE attempts SET updated_at = ? WHERE chat_id = 2 AND user_id = 20`,
		pastUnix); err != nil {
		t.Fatal(err)
	}
	n, _ = db.IncrementAttempt(ctx, 2, 20, time.Hour)
	if n != 1 {
		t.Fatalf("ttl-reset: n=%d want 1", n)
	}

	// SweepAttempts тоже вычищает записи старше ttl.
	if _, err := db.sql.ExecContext(ctx,
		`UPDATE attempts SET updated_at = ? WHERE chat_id = 2 AND user_id = 20`,
		pastUnix); err != nil {
		t.Fatal(err)
	}
	if err := db.SweepAttempts(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	n, _ = db.IncrementAttempt(ctx, 2, 20, time.Hour)
	if n != 1 {
		t.Fatalf("after sweep: n=%d want 1", n)
	}
}

func TestAttemptCount(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	// Нет записи — 0 без ошибки.
	if n, err := db.AttemptCount(ctx, 1, 10, time.Hour); err != nil || n != 0 {
		t.Fatalf("empty: n=%d err=%v, want 0", n, err)
	}
	// Чтение не инкрементит.
	_, _ = db.IncrementAttempt(ctx, 1, 10, time.Hour)
	_, _ = db.IncrementAttempt(ctx, 1, 10, time.Hour)
	if n, _ := db.AttemptCount(ctx, 1, 10, time.Hour); n != 2 {
		t.Fatalf("fresh: n=%d want 2", n)
	}
	if n, _ := db.AttemptCount(ctx, 1, 10, time.Hour); n != 2 {
		t.Fatalf("read must not increment: n=%d want 2", n)
	}
	// Протухшая запись читается как 0.
	if _, err := db.sql.ExecContext(ctx,
		`UPDATE attempts SET updated_at = ? WHERE chat_id = 1 AND user_id = 10`,
		time.Now().Add(-2*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if n, _ := db.AttemptCount(ctx, 1, 10, time.Hour); n != 0 {
		t.Fatalf("stale: n=%d want 0", n)
	}
}

func TestDayOf(t *testing.T) {
	// День режется по МСК (UTC+3): поздний вечер UTC — уже следующие
	// московские сутки, полночь МСК — их начало.
	tests := []struct {
		in   time.Time
		want string
	}{
		{time.Date(2026, 7, 11, 23, 30, 0, 0, time.UTC), "2026-07-12"},
		{time.Date(2026, 7, 11, 20, 59, 0, 0, time.UTC), "2026-07-11"},
		{time.Date(2026, 7, 11, 21, 0, 0, 0, time.UTC), "2026-07-12"},
		{time.Date(2026, 7, 12, 0, 0, 0, 0, StatsLocation), "2026-07-12"},
	}
	for _, tc := range tests {
		if got := DayOf(tc.in); got != tc.want {
			t.Errorf("DayOf(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestStats(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	now := time.Now()
	_ = db.RecordEvent(ctx, 100, 1, EventJoin, now, "")
	_ = db.RecordEvent(ctx, 100, 1, EventPass, now, "")
	_ = db.RecordEvent(ctx, 100, 2, EventJoin, now, "")
	_ = db.RecordEvent(ctx, 100, 2, EventKick, now, "")
	_ = db.RecordEvent(ctx, 100, 3, EventJoin, now, "")
	_ = db.RecordEvent(ctx, 100, 3, EventBan, now, "")
	_ = db.RecordEvent(ctx, 100, 4, EventJoin, now, "")
	_ = db.RecordEvent(ctx, 100, 4, EventLeft, now, "")

	_ = db.UpsertMember(ctx, 100, 1, now.Add(-1*time.Hour))
	_ = db.IncMessage(ctx, 100, now, true)
	_ = db.IncMessage(ctx, 100, now, true)
	_ = db.IncMessage(ctx, 100, now, false)

	s, err := db.QueryStats(ctx, 100, now.Add(-24*time.Hour), now.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if s.Joined != 4 {
		t.Errorf("Joined=%d want 4", s.Joined)
	}
	if s.Passed != 1 {
		t.Errorf("Passed=%d want 1", s.Passed)
	}
	if s.Kicked != 1 {
		t.Errorf("Kicked=%d want 1", s.Kicked)
	}
	if s.Banned != 1 {
		t.Errorf("Banned=%d want 1", s.Banned)
	}
	if s.Left != 1 {
		t.Errorf("Left=%d want 1", s.Left)
	}
	if s.MsgNewcomer != 2 {
		t.Errorf("MsgNewcomer=%d want 2", s.MsgNewcomer)
	}
	if s.MsgOldtimer != 1 {
		t.Errorf("MsgOldtimer=%d want 1", s.MsgOldtimer)
	}

	// Другой чат — изоляция.
	s2, _ := db.QueryStats(ctx, 999, now.Add(-24*time.Hour), now.AddDate(0, 0, 1))
	if s2.Joined != 0 || s2.MsgNewcomer != 0 {
		t.Errorf("chat isolation broken: %+v", s2)
	}
}

func TestMemberJoinedAt(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	if _, ok, _ := db.MemberJoinedAt(ctx, 1, 2); ok {
		t.Fatal("unexpected: new db returned member")
	}
	ts := time.Now().Truncate(time.Second)
	_ = db.UpsertMember(ctx, 1, 2, ts)
	got, ok, err := db.MemberJoinedAt(ctx, 1, 2)
	if err != nil || !ok {
		t.Fatalf("get after upsert: ok=%v err=%v", ok, err)
	}
	if !got.Equal(ts) {
		t.Fatalf("ts mismatch: got %v want %v", got, ts)
	}
}

func TestPruneEvents(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	now := time.Now()
	_ = db.RecordEvent(ctx, 1, 10, EventJoin, now.Add(-200*24*time.Hour), "")
	_ = db.RecordEvent(ctx, 1, 10, EventPass, now.Add(-200*24*time.Hour), "")
	_ = db.RecordEvent(ctx, 1, 11, EventJoin, now.Add(-10*24*time.Hour), "")
	_ = db.RecordEvent(ctx, 1, 12, EventJoin, now, "")

	n, err := db.PruneEvents(ctx, now.Add(-180*24*time.Hour), 1)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if n != 2 {
		t.Fatalf("pruned %d, want 2 (batch=1 forces several chunks)", n)
	}
	var left int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM events`).Scan(&left); err != nil {
		t.Fatalf("count: %v", err)
	}
	if left != 2 {
		t.Fatalf("left %d rows, want 2 (fresh events survive)", left)
	}
}

// TestEventsAtIndexUsedByPruneShape — прунинг PruneEvents фильтрует и сортирует
// по at: без idx_events_at план падает в SCAN + TEMP B-TREE и прунинг большой
// таблицы деградирует до полного прохода с сортировкой.
func TestEventsAtIndexUsedByPruneShape(t *testing.T) {
	db := openTest(t)
	rows, err := db.sql.Query(`EXPLAIN QUERY PLAN
		SELECT id FROM events WHERE at < ? ORDER BY at LIMIT 100`, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close() //nolint:errcheck // cleanup, error intentionally ignored
	plan := ""
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "idx_events_at") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("prune shape must use idx_events_at (no temp b-tree):\n%s", plan)
	}
}

func TestDeletePendingIfMsg(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	exp := time.Now().Add(30 * time.Second).Truncate(time.Second)

	if err := db.PutPending(ctx, PendingRow{ChatID: 1, UserID: 2, MessageID: 100, CorrectIdx: 1, ExpiresAt: exp}); err != nil {
		t.Fatal(err)
	}
	// Чужой message_id — удаление обязано промахнуться (строка новой капчи).
	if err := db.DeletePendingIfMsg(ctx, 1, 2, 999, 0); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_captchas`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("guarded delete must not remove a different captcha, left %d", n)
	}
	// Совпавший message_id удаляет.
	if err := db.DeletePendingIfMsg(ctx, 1, 2, 100, 0); err != nil {
		t.Fatal(err)
	}
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_captchas`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("matching delete must remove the row, left %d", n)
	}
}

func TestDeletePendingReplyIf(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	if err := db.PutPendingReply(ctx, PendingReply{ChatID: 1, UserID: 2,
		ExpiresAt: time.Now().Add(30 * time.Second), Stage: 1}); err != nil {
		t.Fatal(err)
	}
	// Чужая стадия (переход уже персистил следующую) — не трогаем.
	if err := db.DeletePendingReplyIf(ctx, 1, 2, 2); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_replies`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("guarded delete must not remove a next-stage row, left %d", n)
	}
	if err := db.DeletePendingReplyIf(ctx, 1, 2, 1); err != nil {
		t.Fatal(err)
	}
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_replies`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("matching delete must remove the row, left %d", n)
	}
}

// TestPendingEphemeralRoundTripAndGuardedDelete — ephemeral_msg_id обязан
// переживать round-trip (restorePending восстанавливает по нему удаление
// эфемерки) и участвовать в guard-удалении наравне с обычным message_id.
func TestPendingEphemeralRoundTripAndGuardedDelete(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	exp := time.Now().Add(30 * time.Second).Truncate(time.Second)
	if err := db.PutPending(ctx, PendingRow{
		ChatID: 1, UserID: 2, MessageID: 0, CorrectIdx: 1,
		ExpiresAt: exp, EphemeralID: 55,
	}); err != nil {
		t.Fatal(err)
	}

	rows, err := db.LoadAllPending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].EphemeralID != 55 {
		t.Fatalf("ephemeral_msg_id lost in roundtrip: %+v", rows)
	}

	var n int
	count := func() {
		if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_captchas`).Scan(&n); err != nil {
			t.Fatal(err)
		}
	}
	// Чужой обычный message_id эфемерную строку не трогает.
	if err := db.DeletePendingIfMsg(ctx, 1, 2, 999, 0); err != nil {
		t.Fatal(err)
	}
	count()
	if n != 1 {
		t.Fatalf("regular-id guard must keep ephemeral row, left %d", n)
	}
	// Чужой ephemeral id — тоже.
	if err := db.DeletePendingIfMsg(ctx, 1, 2, 0, 56); err != nil {
		t.Fatal(err)
	}
	count()
	if n != 1 {
		t.Fatalf("wrong ephemeral id must not delete the row, left %d", n)
	}
	// Свой ephemeral id удаляет.
	if err := db.DeletePendingIfMsg(ctx, 1, 2, 0, 55); err != nil {
		t.Fatal(err)
	}
	count()
	if n != 0 {
		t.Fatalf("matching ephemeral delete missed, left %d", n)
	}
}

func TestFunnelEntriesFollowIndividualJoinsAcrossMidnight(t *testing.T) {
	db := openTest(t)
	ctx := t.Context()
	midnight := time.Date(2026, 11, 20, 0, 0, 0, 0, StatsLocation)
	from := midnight.AddDate(0, 0, -1)
	const chat, waiting, oldtimer = 10, 30, 90
	record := func(user int64, kind EventKind, at time.Time) {
		t.Helper()
		if err := db.RecordEvent(ctx, chat, user, kind, at, ""); err != nil {
			t.Fatal(err)
		}
	}
	record(waiting, EventJoin, midnight.Add(-time.Minute))
	record(oldtimer, EventSpamBan, midnight.Add(-time.Second))
	stats, err := db.QueryStats(ctx, chat, from, midnight)
	if err != nil || stats.Pending != 1 || stats.SpamBanned != 1 || stats.LegacyPendingEstimate {
		t.Fatalf("oldtimer ban affected a different user's entry: %+v / %v", stats, err)
	}
	record(waiting, EventSpamBan, midnight)
	record(waiting, EventJoin, midnight.Add(time.Minute))
	stats, err = db.QueryStats(ctx, chat, from, midnight)
	if err != nil || stats.Pending != 1 {
		t.Fatalf("boundary outcome leaked into yesterday: %+v / %v", stats, err)
	}
	stats, err = db.QueryStats(ctx, chat, midnight, midnight.AddDate(0, 0, 1))
	if err != nil || stats.Pending != 1 || stats.Joined != 1 {
		t.Fatalf("repeat join did not get its own entry: %+v / %v", stats, err)
	}
	stats, err = db.QueryStats(ctx, chat, from, midnight.AddDate(0, 0, 1))
	if err != nil || stats.Pending != 1 || stats.Joined != 2 {
		t.Fatalf("completion and new entry were conflated: %+v / %v", stats, err)
	}
}

func TestLegacyFunnelEstimateKeepsHistory(t *testing.T) {
	db := openTest(t)
	now := time.Now()
	ctx := t.Context()
	if err := db.RecordEvent(ctx, 1, 2, EventJoin, now, ""); err != nil {
		t.Fatal(err)
	}
	// Model the join row written before the entry table existed.
	if _, err := db.sql.ExecContext(ctx, "DELETE FROM funnel_entries"); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordEvent(ctx, 1, 9, EventSpamBan, now.Add(time.Second), ""); err != nil {
		t.Fatal(err)
	}
	s, err := db.QueryStats(ctx, 1, now.Add(-time.Minute), now.Add(time.Minute))
	if err != nil || s.Joined != 1 || s.Pending != 1 || !s.LegacyPendingEstimate {
		t.Fatalf("legacy history or uncertainty lost: %+v / %v", s, err)
	}
	if err := db.RecordEvent(ctx, 1, 2, EventSpamBan, now.Add(2*time.Second), ""); err != nil {
		t.Fatal(err)
	}
	s, err = db.QueryStats(ctx, 1, now.Add(-time.Minute), now.Add(time.Minute))
	if err != nil || s.Joined != 1 || s.Pending != 0 || !s.LegacyPendingEstimate {
		t.Fatalf("legacy outcome is no longer estimated: %+v / %v", s, err)
	}
}

func TestFunnelOutcomesSeparateJoinsFromPeriodEvents(t *testing.T) {
	db := openTest(t)
	ctx := t.Context()
	midnight := time.Date(2026, 11, 20, 0, 0, 0, 0, StatsLocation)
	for _, userID := range []int64{2, 3} {
		if err := db.RecordEvent(ctx, 1, userID, EventJoin, midnight.Add(-time.Minute), ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RecordEvent(ctx, 1, 2, EventJoin, midnight.Add(-time.Second), ""); err != nil {
		t.Fatal(err)
	}
	// These joins predate funnel entries. The rejoin keeps their single pass from being counted twice.
	if _, err := db.sql.ExecContext(ctx, `DELETE FROM funnel_entries
		WHERE join_event_id IN (SELECT id FROM events WHERE chat_id = 1 AND user_id = 2 AND kind = 'join')`); err != nil {
		t.Fatal(err)
	}
	for _, userID := range []int64{2, 3} {
		if err := db.RecordEvent(ctx, 1, userID, EventPass, midnight, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RecordEvent(ctx, 1, 2, EventJoin, midnight.Add(time.Minute), ""); err != nil {
		t.Fatal(err)
	}
	start := midnight.AddDate(0, 0, -1)
	end := midnight.AddDate(0, 0, 1)
	for _, tc := range []struct {
		name                                     string
		from, until                              time.Time
		joined, periodPasses, cohortPasses, open int
		legacy                                   bool
	}{
		{"yesterday", start, midnight, 3, 0, 0, 2, true},
		{"today", midnight, end, 1, 2, 0, 1, false},
		{"both days", start, end, 4, 2, 2, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := db.QueryStats(ctx, 1, tc.from, tc.until)
			if err != nil || s.Joined != tc.joined || s.Passed != tc.periodPasses ||
				s.Funnel != (FunnelOutcomes{Passed: tc.cohortPasses}) || s.Pending != tc.open || s.LegacyPendingEstimate != tc.legacy {
				t.Fatalf("unexpected period or cohort counts: %+v / %v", s, err)
			}
		})
	}
}

func TestAIMessageCounts(t *testing.T) {
	ctx := t.Context()
	db := openTest(t)
	until := time.Date(2026, 12, 17, 21, 0, 0, 0, time.UTC) // полночь МСК
	from := until.Add(-24 * time.Hour)
	for _, id := range []int64{-1, -2} {
		for _, at := range []time.Time{from, from, until.Add(-time.Second), until} {
			if err := db.RecordAIMessage(ctx, id, 11, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func(id int64, want int) {
		t.Helper()
		stats, err := db.QueryStats(ctx, id, from, until)
		if err != nil || stats.MsgAI != want {
			t.Fatalf("chat %d: AI messages=%d, want %d, err=%v", id, stats.MsgAI, want, err)
		}
	}
	check(-1, 1)
	for range 2 {
		if err := db.MigrateChat(ctx, -1, -2); err != nil {
			t.Fatal(err)
		}
		check(-1, 0)
		check(-2, 2)
	}
}
