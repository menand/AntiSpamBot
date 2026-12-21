package storage

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func sampleBan(t *testing.T, db *DB, user int64, fingerprint string) int64 {
	t.Helper()
	ctx := t.Context()
	v := SpamVote{ChatID: -1, TargetMsgID: 19, AuthorID: user, Fingerprint: fingerprint, SamplePreview: "preview", CreatedAt: time.Now()}
	id, err := db.BeginDirectSpamDecision(ctx, v, "admin", "test", false)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := db.RecordSpamOutcome(ctx, SpamVerdict{ID: id, SpamVote: v}, SpamBanApplied, time.Now(), "test"); err != nil || !ok {
		t.Fatalf("local ban: %t %v", ok, err)
	}
	if err := db.InitSpamFanout(ctx, id, nil); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.FinishSpamVerdict(ctx, id, v.ChatID); err != nil || !ok {
		t.Fatalf("finish: %t %v", ok, err)
	}
	return id
}

func TestSpamSampleSurvivesRestartAndMigration(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "samples.db")
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	id := sampleBan(t, db, 7, "same")
	sampleBan(t, db, 8, "same")
	sampleBan(t, db, 9, "")
	card := SpamSampleCard{OwnerID: 10, MessageID: 55}
	if ok, err := db.SaveSpamSampleCard(ctx, id, 42, card, time.Time{}); err != nil || !ok {
		t.Fatalf("save: %t %v", ok, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	if err := db.MigrateChat(ctx, -1, -10001); err != nil {
		t.Fatal(err)
	}
	if rows, err := db.DueSpamSamples(ctx, 42, 10, time.Now()); err != nil || len(rows) != 0 {
		t.Fatalf("duplicate prompt after restart: %v %v", rows, err)
	}
	rows, err := db.DueSpamSamples(ctx, 42, 11, time.Now())
	if err != nil || len(rows) != 1 || rows[0].ID != id || rows[0].ChatID != -10001 || rows[0].Preview != "preview" {
		t.Fatalf("pending after migration: %v %v", rows, err)
	}
	if cards, err := db.DecideSpamSample(ctx, id, -10001, 43, card, true); err != nil || len(cards) != 0 {
		t.Fatal("wrong bot accepted")
	}
	if cards, err := db.DecideSpamSample(ctx, id, -10001, 42, card, true); err != nil || len(cards) != 1 {
		t.Fatalf("approve: %v %v", cards, err)
	}
	if known, err := db.TrackSpamMessage(ctx, -3, 77, 5, "same"); err != nil || !known {
		t.Fatal("missing approved sample")
	}
	var message string
	var approved int64
	if err := db.sql.QueryRowContext(ctx, "SELECT message_json, approved_at FROM confirmed_spam WHERE fingerprint = 'same'").Scan(&message, &approved); err != nil || message != "preview" || approved <= 0 {
		t.Fatalf("approved message: %q %d %v", message, approved, err)
	}
	sampleBan(t, db, 12, "same")
	if rows, err := db.DueSpamSamples(ctx, 42, 11, time.Now()); err != nil || len(rows) != 0 {
		t.Fatal("asked again about approved sample")
	}
}

func TestSpamSampleFirstOwnerWins(t *testing.T) {
	ctx := t.Context()
	db := openTest(t)
	id := sampleBan(t, db, 7, "one")
	var wg sync.WaitGroup
	winners := make(chan bool, 2)
	for _, owner := range []int64{9, 10} {
		ok, err := db.SaveSpamSampleCard(ctx, id, 42, SpamSampleCard{owner, 55}, time.Time{})
		if err != nil || !ok {
			t.Fatal("missing card")
		}
	}
	for _, owner := range []int64{9, 10} {
		wg.Go(func() {
			approve := owner == 9
			cards, err := db.DecideSpamSample(ctx, id, -1, 42, SpamSampleCard{owner, 55}, approve)
			if err != nil {
				t.Error(err)
			}
			if len(cards) > 0 {
				if len(cards) != 2 {
					t.Error("one card left open")
				}
				winners <- approve
			}
		})
	}
	wg.Wait()
	if len(winners) != 1 {
		t.Fatalf("decisions: %d", len(winners))
	}
	if known, err := db.TrackSpamMessage(ctx, -2, 99, 1, "one"); err != nil || known != <-winners {
		t.Fatal("wrong decision persisted")
	}
}

func TestSpamSamplePardonAndTimeout(t *testing.T) {
	ctx := t.Context()
	db := openTest(t)
	id := sampleBan(t, db, 7, "one")
	card := SpamSampleCard{9, 55}
	if ok, err := db.SaveSpamSampleCard(ctx, id, 42, card, time.Time{}); err != nil || !ok {
		t.Fatal("missing card")
	}
	if err := db.PardonSpamInChat(ctx, -1, 7); err != nil {
		t.Fatal(err)
	}
	if cards, err := db.DecideSpamSample(ctx, id, -1, 42, card, true); err != nil || len(cards) != 0 {
		t.Fatal("stale click approved pardoned sample")
	}
	if err := db.PruneSpamSamples(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if chat, err := db.SpamSampleChat(ctx, id); err != nil || chat != 0 {
		t.Fatal("pardoned sample still pending")
	}
	id = sampleBan(t, db, 8, "two")
	if err := db.PruneSpamSamples(ctx, time.Now().Add(spamSampleTTL+time.Minute)); err != nil {
		t.Fatal(err)
	}
	if chat, err := db.SpamSampleChat(ctx, id); err != nil || chat != 0 {
		t.Fatal("expired sample still pending")
	}
	if known, err := db.TrackSpamMessage(ctx, -2, 99, 1, "two"); err != nil || known {
		t.Fatal("timeout enabled autoban")
	}
}

func TestOwnerConfirmationReplacesPendingOnlyAfterBan(t *testing.T) {
	ctx := t.Context()
	db := openTest(t)
	pending := sampleBan(t, db, 7, "same")
	v := SpamVote{ChatID: -2, AuthorID: 8, Fingerprint: "same", SamplePreview: "owner sample", CreatedAt: time.Now()}
	id, err := db.BeginDirectSpamDecision(ctx, v, "owner", "test", true)
	if err != nil {
		t.Fatal(err)
	}
	if known, err := db.TrackSpamMessage(ctx, -3, 77, 1, "same"); err != nil || known {
		t.Fatalf("activated before local ban: %t %v", known, err)
	}
	verdict, found, err := db.SpamVerdict(ctx, id)
	if err != nil || !found {
		t.Fatalf("reload decision: %t %v", found, err)
	}
	if saved, err := db.RecordSpamOutcome(ctx, verdict, SpamBanApplied, time.Now(), "test"); err != nil || !saved {
		t.Fatalf("save outcome: %t %v", saved, err)
	}
	if chat, err := db.SpamSampleChat(ctx, pending); err != nil || chat != 0 {
		t.Fatalf("stale prompt: %d %v", chat, err)
	}
	var message string
	if err := db.sql.QueryRowContext(ctx, "SELECT message_json FROM confirmed_spam WHERE fingerprint = 'same'").Scan(&message); err != nil || message != v.SamplePreview {
		t.Fatalf("wrong approved sample: %q %v", message, err)
	}
}
