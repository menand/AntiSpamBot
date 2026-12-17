package bot

import (
	"context"
	"errors"
	"time"

	"github.com/mymmrac/telego"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/captcha"
	"github.com/menand/AntiSpamBot/internal/storage"
)

// userChats возвращает подмножество известных чатов, которыми юзер может
// управлять: для OWNER_IDS — все, для остальных — только чаты со свежим
// подтверждением статуса администратора. Чаты, не одобренные владельцем,
// не показываем: решения по ним принимаются ЛС-вопросом, а меню/статистика
// их засветили бы пустыми данными.
func (b *Bot) userChats(ctx context.Context, userID int64) ([]storage.ChatInfo, error) {
	all, err := b.db.ListChats(ctx)
	if err != nil {
		return nil, err
	}
	serviceable := make([]storage.ChatInfo, 0, len(all))
	for _, c := range all {
		// Тот же гейт, что у кнопок меню: чат вне ALLOWED_CHATS не должен
		// висеть в списке с мёртвыми кнопками и попадать в отчёты.
		if b.chatServiceable(c.ChatID) {
			serviceable = append(serviceable, c)
		}
	}
	if b.isOwner(userID) {
		return serviceable, nil
	}
	out := make([]storage.ChatInfo, 0, len(serviceable))
	for _, c := range serviceable {
		if b.canManageChat(ctx, userID, c.ChatID) {
			out = append(out, c)
		}
	}
	return out, nil
}

// dailyReportChats verifies roles at delivery time and reports incomplete
// checks so a temporary Telegram or SQLite error can be retried.
func (b *Bot) dailyReportChats(ctx context.Context, userID int64) ([]storage.ChatInfo, bool, error) {
	chats, err := b.db.ListChats(ctx)
	if err != nil {
		return nil, false, err
	}
	var allowed []storage.ChatInfo
	incomplete := false
	owner := b.isOwner(userID)
	for _, chat := range chats {
		serviceable, err := b.chatServiceableChecked(ctx, chat.ChatID)
		if err != nil {
			b.log.Warn("dm report: check chat", "err", err, "chat", chat.ChatID)
			incomplete = true
			continue
		}
		if !serviceable {
			continue
		}
		if owner {
			allowed = append(allowed, chat)
			continue
		}
		admin, sure := b.isChatAdminFresh(ctx, chat.ChatID, userID)
		if !sure {
			incomplete = true
		} else if admin {
			allowed = append(allowed, chat)
		}
	}
	return allowed, incomplete, nil
}

// canManageChat отвечает, может ли юзер смотреть статистику и крутить
// настройки конкретного чата: либо владелец бота, либо админ/создатель чата.
func (b *Bot) canManageChat(ctx context.Context, userID, chatID int64) bool {
	admin, verified := b.chatManager(ctx, userID, chatID)
	return admin && verified
}

// chatManager distinguishes a confirmed non-admin from an unavailable role
// lookup. Moderation targets require a confirmed non-admin.
func (b *Bot) chatManager(ctx context.Context, userID, chatID int64) (admin, verified bool) {
	if b.isOwner(userID) {
		return true, true
	}
	return b.isChatAdminFresh(ctx, chatID, userID)
}

// chatSettings возвращает дефолты при ошибке чтения для путей, которым
// допустимо продолжить с ними. Гейты доверия и пороги голосований, тогглы
// и экраны настроек читают GetChatSettings с проверкой ошибки.
func (b *Bot) chatSettings(ctx context.Context, chatID int64) storage.ChatSettings {
	s, err := b.db.GetChatSettings(ctx, chatID)
	if err != nil {
		b.log.Warn("get chat settings", "err", err, "chat", chatID)
	}
	return s
}

// В обычной группе удалять сообщения может любой администратор.
// В супергруппе это отдельное право, независимое от блокировки участников.
func (b *Bot) botModRights(ctx context.Context, chat telego.Chat) (restrict, deleteMessages bool, err error) {
	if b.me == nil {
		return false, false, errors.New("bot identity unavailable")
	}
	m, err := b.api.GetChatMember(ctx, &telego.GetChatMemberParams{
		ChatID: tu.ID(chat.ID),
		UserID: b.me.ID,
	})
	if err != nil {
		return false, false, err
	}
	switch member := m.(type) {
	case *telego.ChatMemberAdministrator:
		return member.CanRestrictMembers, chat.Type == telego.ChatTypeGroup || member.CanDeleteMessages, nil
	case *telego.ChatMemberOwner:
		return true, true, nil
	default:
		return false, false, nil
	}
}

// effectiveMaxAttempts резолвит число попыток: пер-чатовый override, если
// задан, иначе глобальный дефолт из конфига.
func (b *Bot) effectiveMaxAttempts(s storage.ChatSettings) int {
	if s.MaxAttempts.Valid {
		return int(s.MaxAttempts.Int64)
	}
	return b.cfg.MaxAttempts
}

// effectiveStageInterval резолвит интервал между сообщениями серии капчи
// (и серии напоминаний «ответь на приветствие»): пер-чатовый override, если
// задан, иначе глобальный дефолт.
func (b *Bot) effectiveStageInterval(s storage.ChatSettings) time.Duration {
	if s.CaptchaIntervalMinutes.Valid && s.CaptchaIntervalMinutes.Int64 > 0 {
		return time.Duration(s.CaptchaIntervalMinutes.Int64) * time.Minute
	}
	return b.cfg.CaptchaStageInterval
}

// effectiveDailyHour резолвит UTC-час ежедневной сводки: пер-чатовый
// override, если задан, иначе глобальный дефолт. (Сам цикл сводок резолвит
// это в SQL через COALESCE — этот хелпер для отображения на стороне Go.)
func (b *Bot) effectiveDailyHour(s storage.ChatSettings) int {
	if s.DailyStatsUTCHour.Valid {
		return int(s.DailyStatsUTCHour.Int64)
	}
	return b.cfg.DailyStatsUTCHour
}

// effectiveQuarantineDuration резолвит длительность карантина: пер-чатовый
// override (часы), иначе дефолт 1 час.
func (b *Bot) effectiveQuarantineDuration(s storage.ChatSettings) time.Duration {
	h := int64(1)
	if s.QuarantineHours.Valid && s.QuarantineHours.Int64 > 0 {
		h = s.QuarantineHours.Int64
	}
	return time.Duration(h) * time.Hour
}

// effectiveCaptchaMode резолвит вид капчи. Неизвестные значения из БД
// (будущие / битые) откатываются к ModeCircles.
func effectiveCaptchaMode(s storage.ChatSettings) captcha.Mode {
	if !s.CaptchaMode.Valid {
		return captcha.ModeCircles
	}
	switch captcha.Mode(s.CaptchaMode.String) {
	case captcha.ModeEmoji:
		return captcha.ModeEmoji
	case captcha.ModeImage:
		return captcha.ModeImage
	case captcha.ModeCircles:
		return captcha.ModeCircles
	default:
		return captcha.ModeCircles
	}
}

func (b *Bot) chatAllowed(chatID int64) bool {
	if b.cfg.AllowedChats == nil {
		return true
	}
	_, ok := b.cfg.AllowedChats[chatID]
	return ok
}

const (
	// adminCacheTTL — кэш «юзер — админ». Позитивные ответы живут долго:
	// разжалование бот увидит по chat_member и инвалидирует. Негативные —
	// коротко: в чате, где бот сам не админ, Telegram не шлёт chat_member
	// вообще, и свежеповышенный админ иначе ждал бы до 6 часов.
	adminCacheTTL    = 6 * time.Hour
	adminCacheNegTTL = 10 * time.Minute
)

func (b *Bot) isChatAdmin(ctx context.Context, chatID, userID int64) (bool, error) {
	m, err := b.api.GetChatMember(ctx, &telego.GetChatMemberParams{
		ChatID: tu.ID(chatID),
		UserID: userID,
	})
	if err != nil {
		return false, err
	}
	status := m.MemberStatus()
	return status == "creator" || status == "administrator", nil
}

type adminCacheEntry struct {
	isAdmin bool
	until   time.Time
}

// isChatAdminCached — isChatAdmin с кэшем (TTL 6 ч + инвалидация из
// handleChatMember при смене статуса). Используется в частых проверках
// сообщений, чтобы пропускать администраторов.
func (b *Bot) isChatAdminCached(ctx context.Context, chatID, userID int64) bool {
	isAdmin, _ := b.isChatAdminVerified(ctx, chatID, userID)
	return isAdmin
}

// isChatAdminVerified — как isChatAdminCached, но отличает подтверждённый
// ответ (sure=true — из кэша или удачного getChatMember) от неизвестности
// из-за ошибки API (false, false). Наказание за админскую команду допустимо
// только по подтверждённому «не админ» — иначе один 429 на getChatMember
// превращал бы настоящего админа в «нарушителя».
func (b *Bot) isChatAdminVerified(ctx context.Context, chatID, userID int64) (isAdmin, sure bool) {
	k := chatUser{chatID, userID}
	b.adminMu.Lock()
	e, ok := b.adminCache[k]
	b.adminMu.Unlock()
	if ok && time.Now().Before(e.until) {
		return e.isAdmin, true
	}
	return b.isChatAdminFresh(ctx, chatID, userID)
}

func (b *Bot) invalidateAdminCache(chatID, userID int64) {
	b.adminMu.Lock()
	delete(b.adminCache, chatUser{chatID, userID})
	b.adminMu.Unlock()
}

// isChatAdminFresh — живая проверка админства мимо кэша, с обновлением кэша
// её результатом. Действия администратора и наказание за их попытку
// требуют свежей проверки. При ошибке API роль остаётся неизвестной.
func (b *Bot) isChatAdminFresh(ctx context.Context, chatID, userID int64) (isAdmin, sure bool) {
	isAdmin, err := b.isChatAdmin(ctx, chatID, userID)
	if err != nil {
		return false, false
	}
	b.cacheAdmin(chatID, userID, isAdmin)
	return isAdmin, true
}

// cacheAdmin пишет результат проверки в админ-кэш: позитив на полный TTL,
// негатив — на короткий (adminCacheNegTTL).
func (b *Bot) cacheAdmin(chatID, userID int64, isAdmin bool) {
	ttl := adminCacheTTL
	if !isAdmin {
		ttl = adminCacheNegTTL
	}
	b.adminMu.Lock()
	b.adminCache[chatUser{chatID, userID}] = adminCacheEntry{isAdmin: isAdmin, until: time.Now().Add(ttl)}
	b.adminMu.Unlock()
}

// isGoldenVoice — «золотой голос»: владелец бота или админ этого чата. Его
// кнопка решает спам-плашку единолично, а его /spam исполняется мгновенно.
func (b *Bot) isGoldenVoice(chatID, userID int64) bool {
	return b.canManageChat(b.runCtx, userID, chatID)
}
