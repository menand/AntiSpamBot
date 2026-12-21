package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"
	tu "github.com/mymmrac/telego/telegoutil"
)

// retryAfterDelay достаёт flood-control-подсказку Telegram из ошибки API.
// Возвращает (задержку, true), когда ошибка — 429 с параметром retry_after.
func retryAfterDelay(err error) (time.Duration, bool) {
	var apiErr *telegoapi.Error
	if errors.As(err, &apiErr) && apiErr.ErrorCode == 429 && apiErr.Parameters != nil && apiErr.Parameters.RetryAfter > 0 {
		return time.Duration(apiErr.Parameters.RetryAfter) * time.Second, true
	}
	return 0, false
}

// sleepCtx ждёт d или отмены ctx — что случится раньше.
func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// tgBackoffs — общая лестница ретраев критичных Telegram-вызовов: первая
// попытка сразу, затем три ожидания. На 429 (flood control при масс-джойне)
// retryWith растягивает ожидание до телеграмного retry_after — иначе каждый
// ретрай бился бы в то же flood-окно. retry_after выжидается полностью:
// горутина, припаркованная на пару минут, дешевле человека, замьюченного
// навсегда, а отмена ctx (shutdown) прерывает сон.
var tgBackoffs = []time.Duration{0, 1 * time.Second, 2 * time.Second, 4 * time.Second}

// kickUnbanBackoffs — короткая лестница для обеих половин kick: весь путь
// провала капчи живёт в 10-секундном cleanup-контексте стадии капчи, и
// tgBackoffs (7 c чистого сна) заморили бы поздние попытки, как только
// добавится латентность вызовов. Четыре попытки при ~1.8 c сна.
var kickUnbanBackoffs = []time.Duration{0, 300 * time.Millisecond, 600 * time.Millisecond, 900 * time.Millisecond}

// retryTG вызывает метод Telegram API по общей лестнице бэкоффов и
// возвращает последнюю ошибку, если все попытки провалились.
func retryTG(ctx context.Context, call func() error) error {
	return retryWith(ctx, tgBackoffs, call)
}

func retryWith(ctx context.Context, backoffs []time.Duration, call func() error) error {
	return retryWithStop(ctx, backoffs, call, nil)
}

func retryWithStop(ctx context.Context, backoffs []time.Duration, call func() error, stop func(error) bool) error {
	var lastErr error
	for _, wait := range backoffs {
		if ra, ok := retryAfterDelay(lastErr); ok && ra > wait {
			wait = ra
		}
		if wait > 0 {
			if err := sleepCtx(ctx, wait); err != nil {
				// Сохраняем API-ошибку, из-за которой ретраили: голый
				// «context deadline exceeded» в логе не диагностируется.
				return fmt.Errorf("%w (last attempt error: %v)", err, lastErr) //nolint:errorlint // intentionally wrapping err, lastErr is context only
			}
		}
		if lastErr = call(); lastErr == nil {
			return nil
		}
		if stop != nil && stop(lastErr) {
			break
		}
	}
	return lastErr
}

// isNotModified матчит телеграмную ошибку «message is not modified»: кто-то
// повторно нажал кнопку, дающую байт-в-байт то же сообщение. Ожидаемо,
// warning в логе не заслуживает.
func isNotModified(err error) bool {
	var apiErr *telegoapi.Error
	return errors.As(err, &apiErr) &&
		strings.Contains(apiErr.Description, "message is not modified")
}

// isUserNotParticipant матчит «USER_NOT_PARTICIPANT»: адресат уже покинул чат
// (типично — ушёл в окне между restrict и доставкой эфемерной капчи, а в
// масс-джойн эфемерка с EphemeralMessageParameters требует участника). Ретраить такой
// 400 бессмысленно — это не транзиентная ошибка, юзер физически вне чата;
// и это не провал капчи (kick событие не пишем), а честный EventLeft.
func isUserNotParticipant(err error) bool {
	var apiErr *telegoapi.Error
	return errors.As(err, &apiErr) &&
		strings.Contains(apiErr.Description, "USER_NOT_PARTICIPANT")
}

// restrictCaptcha повторяет запрос с тем же сроком, который уже в SQLite.
// Слишком близкий срок Telegram превратил бы в бессрочное ограничение.
func (b *Bot) restrictCaptcha(ctx context.Context, chatID, userID, until int64) error {
	ctx, cancel := context.WithDeadline(ctx, time.Unix(until, 0).Add(-time.Minute))
	defer cancel()
	return retryTG(ctx, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return b.restrictUntil(ctx, chatID, userID, until)
	})
}

// mute — рид-онли на срок d. Telegram снимает ограничение по until_date сам,
// серверно: рестарт бота на размьют не влияет, хранить нечего. Ограничения
// API: until < 30 сек или > 366 дней от текущего момента означает «навсегда»
// — верхнюю границу валидирует вызывающий (parseMuteDuration), нижнюю
// защищает пересчёт until на каждой попытке в restrictFor.
func (b *Bot) mute(ctx context.Context, chatID, userID int64, d time.Duration) error {
	if err := b.restrictFor(ctx, chatID, userID, d); err != nil {
		return fmt.Errorf("mute after retries: %w", err)
	}
	return nil
}

// textOnlyPermissions — «карантин»: новичок может только писать текст.
// Гранулярные флаги задаём ЯВНО все: опущенный наследуется от дефолтных прав
// чата (а те почти всегда разрешают медиа), а не «ложится рядом». deprecated
// can_send_media_messages не трогаем — при нём гранулярные права игнорируются.
// CanSendOtherMessages=false душит стикеры/игры/инлайн-ботов,
// CanAddWebPagePreviews=false — превью ссылок, CanInviteUsers=false — инвайт-спам.
func textOnlyPermissions() telego.ChatPermissions {
	yes, no := true, false
	return telego.ChatPermissions{
		CanSendMessages:       &yes,
		CanSendAudios:         &no,
		CanSendDocuments:      &no,
		CanSendPhotos:         &no,
		CanSendVideos:         &no,
		CanSendVideoNotes:     &no,
		CanSendVoiceNotes:     &no,
		CanSendPolls:          &no,
		CanSendOtherMessages:  &no,
		CanAddWebPagePreviews: &no,
		CanInviteUsers:        &no,
	}
}

// quarantineUntil сохраняет один срок между попытками и рестартами.
func (b *Bot) quarantineUntil(ctx context.Context, chatID, userID, until int64) error {
	ctx, cancel := context.WithDeadline(ctx, time.Unix(until, 0).Add(-time.Minute))
	defer cancel()
	return retryTG(ctx, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return b.api.RestrictChatMember(ctx, &telego.RestrictChatMemberParams{
			ChatID: tu.ID(chatID), UserID: userID, Permissions: textOnlyPermissions(), UntilDate: until,
		})
	})
}

// restrictFor пересчитывает until_date ручного мута на каждой попытке:
// ожидание retry_after не должно делать минутный мут бессрочным.
func (b *Bot) restrictFor(ctx context.Context, chatID, userID int64, d time.Duration) error {
	return retryTG(ctx, func() error {
		return b.restrictUntil(ctx, chatID, userID, time.Now().Add(d).Unix())
	})
}

func (b *Bot) restrictUntil(ctx context.Context, chatID, userID, until int64) error {
	return b.api.RestrictChatMember(ctx, &telego.RestrictChatMemberParams{
		ChatID:      tu.ID(chatID),
		UserID:      userID,
		Permissions: telego.ChatPermissions{},
		UntilDate:   until,
	})
}

// release снимает капча-ограничение. Применяет собственные дефолтные права
// чата (getChat), чтобы прошедший капчу получил ровно те же права, что у
// всех, — не больше. Если чат по умолчанию запрещает, скажем, опросы или
// медиа, огульные all-true права молча выдали бы их. Ретраится: при волне
// масс-джойна многие проходят капчу одновременно, и уроненный здесь 429
// оставил бы проверенного человека замьюченным — а капчи, через которую
// можно было бы повторить, уже нет.
func (b *Bot) release(ctx context.Context, chatID, userID int64) error {
	return b.releaseWithPermissions(ctx, chatID, userID, b.chatDefaultPermissions(ctx, chatID))
}

func (b *Bot) releaseWithPermissions(ctx context.Context, chatID, userID int64, perms telego.ChatPermissions) error {
	err := retryTG(ctx, func() error {
		return b.api.RestrictChatMember(ctx, &telego.RestrictChatMemberParams{
			ChatID:      tu.ID(chatID),
			UserID:      userID,
			Permissions: perms,
		})
	})
	if err != nil {
		return fmt.Errorf("release after retries: %w", err)
	}
	return nil
}

// chatDefaultPermissions запрашивает дефолтные права участников чата.
// Ретраится: в ту же волну масс-джойна с 429, сквозь которую ретраится
// release, одиночный getChat стабильно падал бы и молча выдавал бы
// сверх-щедрый all-true-фолбэк. Откат к разрешительному all-true — только
// когда ретраи исчерпаны: невозможность узнать дефолты не должна оставить
// проверенного человека замьюченным навсегда.
func (b *Bot) chatDefaultPermissions(ctx context.Context, chatID int64) telego.ChatPermissions {
	perms, err := b.fetchChatDefaultPermissions(ctx, chatID)
	if err == nil {
		return perms
	}
	b.log.Warn("get chat permissions, falling back to all-true", "err", err, "chat", chatID)
	yes := true
	return telego.ChatPermissions{
		CanSendMessages:       &yes,
		CanSendAudios:         &yes,
		CanSendDocuments:      &yes,
		CanSendPhotos:         &yes,
		CanSendVideos:         &yes,
		CanSendVideoNotes:     &yes,
		CanSendVoiceNotes:     &yes,
		CanSendPolls:          &yes,
		CanSendOtherMessages:  &yes,
		CanAddWebPagePreviews: &yes,
		CanInviteUsers:        &yes,
	}
}

func (b *Bot) fetchChatDefaultPermissions(ctx context.Context, chatID int64) (telego.ChatPermissions, error) {
	var perms *telego.ChatPermissions
	err := retryTG(ctx, func() error {
		chat, e := b.api.GetChat(ctx, &telego.GetChatParams{ChatID: tu.ID(chatID)})
		if e == nil && chat != nil {
			perms = chat.Permissions
		}
		return e
	})
	if err != nil {
		return telego.ChatPermissions{}, err
	}
	if perms == nil {
		return telego.ChatPermissions{}, fmt.Errorf("get chat returned no default permissions")
	}
	return *perms, nil
}

// releaseOnAbort снимает капча-мут на обрывочных путях. На живом ctx
// работает прямо на нём: полный бюджет ретраев release, включая honor
// retry_after 429-шторма (ровно тот сценарий, где отправка капчи и падает).
// На мёртвом (shutdown) — свежий detached-бюджет: release на отменённом ctx
// был бы гарантированный no-op. 15 секунд покрывают обе retryTG-лестницы
// release (getChat + restrict, ~14 c сна в худшем случае).
func (b *Bot) releaseOnAbort(ctx context.Context, chatID, userID int64) {
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
	}
	if err := b.release(ctx, chatID, userID); err != nil {
		b.log.Warn("release on captcha abort", "err", err, "chat", chatID, "user", userID)
	}
}

// modMutBudget — бюджет detached-мутационных хвостов модерации (O1):
// от решения админа до записи события и ответа проходит не больше пары
// retryTG-проходов; 15 c покрывают banRevoke/kickRevoke с ретраями и
// отправку с запасом (тот же порядок, что у releaseOnAbort на мёртвом ctx).
const modMutBudget = 15 * time.Second

// detachedMutCtx — свежий detached-бюджет для мутационного хвоста: SIGTERM
// посреди /kick|/ban|/mute или вердикта не должен оставлять кик без unban,
// бан без события, разбан без снятия глобального флага — runCtx к этому
// моменту уже отменён дренажом хендлеров.
func detachedMutCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), modMutBudget)
}

// liveCtx — контекст мутационного хвоста либо короткой очистки, который
// переживает SIGTERM: живой runCtx, пока он жив (лестницы retryTG под 429
// честно выжидают retry_after — минуты), а после отмены дренажом хендлеров —
// свежий detached-бюджет. Без этого сигнал посреди хвоста оставил бы кик без
// unban, бан без события, а невыполненное удаление персистентной строки
// (капча/reply-wait/карантин) воскресило бы серию после рестарта.
func (b *Bot) liveCtx() (context.Context, context.CancelFunc) {
	if b.runCtx != nil && b.runCtx.Err() == nil {
		return b.runCtx, func() {}
	}
	return detachedMutCtx()
}

// releaseDetached — release на свежем detached-бюджете: для вызовов из уже
// ограниченных по времени хвостов — карательный хвост капчи живёт в 10 c
// cleanup-ctx, куда две лестницы release (getChat + restrict, ~14 c чистого
// сна) не помещаются, а повторять его после провала некому (pending уже
// забран наказанием). Для админа release безвреден в любом случае.
func (b *Bot) releaseDetached(chatID, userID int64) {
	ctx, cancel := context.WithTimeout(context.Background(), modMutBudget)
	defer cancel()
	if err := b.release(ctx, chatID, userID); err != nil {
		b.log.Warn("release on detached budget", "err", err, "chat", chatID, "user", userID)
	}
}

// unban снимает бан (вторая половина кика), ретраясь на короткой лестнице,
// чтобы транзиентная ошибка API не превратила кик в перманентный бан
// (почему короткая — см. kickUnbanBackoffs). OnlyIfBanned делает вызов
// идемпотентным.
func (b *Bot) unban(ctx context.Context, chatID, userID int64) error {
	err := retryWith(ctx, kickUnbanBackoffs, func() error {
		return b.api.UnbanChatMember(ctx, &telego.UnbanChatMemberParams{
			ChatID:       tu.ID(chatID),
			UserID:       userID,
			OnlyIfBanned: true,
		})
	})
	if err != nil {
		return fmt.Errorf("unban after retries: %w", err)
	}
	return nil
}

// banShort — перманентный бан на короткой лестнице: путь провала капчи и
// реплай-чека живёт в 10-секундном cleanup-контексте, полный tgBackoffs
// (7 c чистого сна плюс растяжки retry_after) там не помещается — обрыв
// посреди лестницы означал бы вечный мьют без шанса на восстановление.
// На 429 retryWith по-прежнему растягивает ожидание до retry_after.
func (b *Bot) banShort(ctx context.Context, chatID, userID int64) error {
	err := retryWith(ctx, kickUnbanBackoffs, func() error {
		return b.api.BanChatMember(ctx, &telego.BanChatMemberParams{
			ChatID: tu.ID(chatID),
			UserID: userID,
		})
	})
	if err != nil {
		return fmt.Errorf("ban (short ladder) after retries: %w", err)
	}
	return nil
}

var errBanUnconfirmed = errors.New("permanent ban awaits confirmation")

// banRevoke — постоянный бан со стиранием сообщений. Вызывающий держит очередь прав участника.
func (b *Bot) banRevoke(ctx context.Context, chatID, userID int64) error {
	return b.banRevokeWith(ctx, chatID, userID, tgBackoffs, nil)
}

func (b *Bot) banRevokeWith(ctx context.Context, chatID, userID int64, backoffs []time.Duration, stop func(error) bool) error {
	row, found, err := b.db.GetPendingAdmission(ctx, chatID, userID)
	if err != nil {
		return err
	}
	uncertain := row.BanPending
	if found && !uncertain {
		// Ответ Telegram может потеряться уже после успешного бана.
		row.BanPending = true
		if err := b.db.UpdateAdmissionRights(ctx, row); err != nil {
			return err
		}
	}
	err = retryWithStop(ctx, backoffs, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := b.api.BanChatMember(ctx, &telego.BanChatMemberParams{
			ChatID:         tu.ID(chatID),
			UserID:         userID,
			RevokeMessages: true,
		})
		if err == nil {
			return nil
		}
		var apiErr *telegoapi.Error
		if !errors.As(err, &apiErr) || apiErr.ErrorCode < 400 || apiErr.ErrorCode >= 500 || apiErr.ErrorCode == 408 {
			uncertain = true
		}
		return err
	}, stop)
	if err == nil {
		if found {
			if err := b.retireBannedAdmission(ctx, row); err != nil {
				b.log.Warn("retire admission after confirmed ban", "err", err, "chat", chatID, "user", userID)
			}
		}
		return nil
	}
	if found && !uncertain {
		row.BanPending = false
		err = errors.Join(err, b.db.UpdateAdmissionRights(ctx, row))
	}
	if uncertain {
		return fmt.Errorf("%w: %w", errBanUnconfirmed, err)
	}
	return fmt.Errorf("ban with revoke after retries: %w", err)
}

func isMissingDeleteTarget(err error) bool {
	var apiErr *telegoapi.Error
	return errors.As(err, &apiErr) && apiErr.ErrorCode == 400 &&
		strings.EqualFold(strings.TrimPrefix(apiErr.Description, "Bad Request: "), "message to delete not found")
}

// Не пишем сетевые ошибки целиком: URL запроса может содержать токен бота.
func telegramErrorLog(log *slog.Logger, err error) *slog.Logger {
	var apiErr *telegoapi.Error
	var timeout interface{ Timeout() bool }
	switch {
	case err == nil:
		return log
	case errors.As(err, &apiErr):
		log = log.With("code", apiErr.ErrorCode, "description", apiErr.Description)
		if delay, ok := retryAfterDelay(err); ok {
			log = log.With("retry_after", int(delay.Seconds()))
		}
		return log
	case errors.Is(err, context.DeadlineExceeded):
		return log.With("err", context.DeadlineExceeded)
	case errors.Is(err, context.Canceled):
		return log.With("err", context.Canceled)
	case errors.As(err, &timeout) && timeout.Timeout():
		return log.With("err", "timeout")
	default:
		// telego возвращает HTTP 5xx без telegoapi.Error.
		if _, status, ok := strings.Cut(err.Error(), "internal server error: "); ok && len(status) == 3 {
			return log.With("http_status", status)
		}
		return log.With("err", "Telegram request failed without API response")
	}
}

func (b *Bot) cleanupMessage(ctx context.Context, chatID int64, msgID int, operation string) {
	if err := b.deleteMessage(ctx, chatID, msgID); err != nil && !isMissingDeleteTarget(err) {
		telegramErrorLog(b.log, err).Warn(operation, "chat", chatID, "message_id", msgID)
	}
}

// Повторяем до отправки следующей карточки: Telegram может переиспользовать
// эфемерный ID. Оставляем время на санкцию в общем 10-секундном бюджете.
func (b *Bot) deleteCheckMessage(ctx context.Context, chatID, userID int64, msgID, ephID int, operation string, attrs ...any) {
	if msgID == 0 && ephID == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var lastErr error
	attempts := 0
	err := retryWithStop(ctx, kickUnbanBackoffs, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		attempts++
		callCtx, stop := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer stop()
		err := b.deleteBotMessage(callCtx, chatID, msgID, ephID, userID)
		if isMissingDeleteTarget(err) {
			return nil
		}
		if err != nil {
			lastErr = err
		}
		return err
	}, definitiveTelegramRejection)
	if lastErr == nil {
		lastErr = err
	}
	if lastErr == nil {
		return
	}
	log := telegramErrorLog(b.log, lastErr)
	log.With("chat", chatID, "user", userID, "message_id", msgID, "ephemeral_message_id", ephID,
		"attempts", attempts, "resolved", err == nil).Warn(operation, attrs...)
}

func (b *Bot) deleteMessage(ctx context.Context, chatID int64, messageID int) error {
	err := b.api.DeleteMessage(ctx, &telego.DeleteMessageParams{
		ChatID:    tu.ID(chatID),
		MessageID: messageID,
	})
	if err != nil {
		return fmt.Errorf("delete message: %w", err)
	}
	return nil
}

// deleteBotMessage удаляет своё сообщение, обычное или эфемерное: ephID ≠ 0 —
// эфемерное (нужен receiver — юзер, которому оно было видно), иначе обычный
// deleteMessage по msgID.
func (b *Bot) deleteBotMessage(ctx context.Context, chatID int64, msgID, ephID int, receiverID int64) error {
	if ephID == 0 {
		return b.deleteMessage(ctx, chatID, msgID)
	}
	err := b.api.DeleteEphemeralMessage(ctx, &telego.DeleteEphemeralMessageParams{
		ChatID:             tu.ID(chatID),
		EphemeralMessageID: ephID,
		ReceiverUserID:     receiverID,
	})
	if err != nil {
		return fmt.Errorf("delete ephemeral message: %w", err)
	}
	return nil
}
