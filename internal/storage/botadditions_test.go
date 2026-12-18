package storage

import (
	"path/filepath"
	"testing"
)

func TestBotAdditionUpgradeAndMigration(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "bot.db")
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	// Эмулируем БД прежней версии и повторное открытие.
	if _, err := db.sql.ExecContext(ctx, "DROP TABLE bot_additions"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const oldID, newID = -77, -10077
	for _, row := range [][4]int64{
		{oldID, 1, 200, 0}, {oldID, 1, 200, 9}, {oldID, 1, 200, 0}, {oldID, 1, 100, 8},
		{newID, 1, 150, 7}, {oldID, 2, 100, 8}, {newID, 2, 300, 10},
		{oldID, 3, 100, 9}, {oldID, 3, 400, 0},
	} {
		if err := db.RecordBotAddition(ctx, row[0], row[1], row[2], row[3]); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := db.MigrateChat(ctx, oldID, newID); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range [][3]int64{{1, 200, 9}, {2, 300, 10}, {3, 400, 0}} {
		at, by, err := db.BotAddition(ctx, newID, tc[0])
		if err != nil || at.Unix() != tc[1] || by != tc[2] {
			t.Fatalf("bot %d: at=%s by=%d err=%v", tc[0], at, by, err)
		}
		if old, _, err := db.BotAddition(ctx, oldID, tc[0]); err != nil || !old.IsZero() {
			t.Fatalf("old=%s err=%v", old, err)
		}
	}
}
