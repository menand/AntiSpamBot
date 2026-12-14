package bot

func (b *Bot) migrateChatState(oldID, newID int64) error {
	if oldID == newID {
		return nil
	}
	b.log.Info("chat migrating to supergroup", "old", oldID, "new", newID)
	b.cancelMigratedChecks(oldID)
	_, known, err := b.db.GetChat(b.runCtx, oldID)
	if err != nil {
		return err
	}
	if err := b.db.MigrateChat(b.runCtx, oldID, newID); err != nil {
		return err
	}
	b.store.CancelChatKickoffs(oldID)
	b.delApprovalCache(oldID)
	b.quar.Rekey(oldID, newID)
	if known {
		b.approvalMu.Lock()
		delete(b.approvalCache, newID)
		b.approvalMu.Unlock()
		b.promptMigratedApproval(b.runCtx, newID)
	}
	rows, err := b.db.LoadCaptchaRestorations(b.runCtx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.ChatID == newID && row.Suspended && row.Stage == 0 {
			if err := b.restoreCaptchaCheckpoint(b.runCtx, row); err != nil {
				b.log.Warn("restore migrated captcha", "err", err, "chat", newID, "user", row.UserID)
			}
		}
	}
	return nil
}

// Старые таймеры теряют chat_id даже при сбое SQLite. Сохранённые строки
// обработает транзакция миграции при следующей попытке.
func (b *Bot) cancelMigratedChecks(oldID int64) {
	for _, p := range b.store.TakeChat(oldID) {
		p.Cancel()
	}
	for _, p := range b.replies.TakeChat(oldID) {
		p.Cancel()
	}
}
