package bot

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/mymmrac/telego"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/captcha"
	"github.com/menand/AntiSpamBot/internal/storage"
)

// startCaptcha отвечает, выиграл ли этот вызов kickoff и реально ли запустил
// капчу; false — капча для юзера уже активна или уже запускается (дубль
// доставки входа), и вызов был no-op.
func (b *Bot) startCaptcha(chatID int64, user telego.User, threadID int) bool {
	b.leaveMu.Lock()
	if b.leaveInflight[chatID] {
		b.leaveMu.Unlock()
		return false
	}
	// Страховка от гонки: chat_member и message.new_chat_members могут
	// прийти на один и тот же вход. Без kickoff-замка они наперегонки
	// пробегают фазу до Put (restrict + отправка) и дают два сообщения капчи.
	started := b.store.BeginKickoff(chatID, user.ID)
	b.leaveMu.Unlock()
	if !started {
		b.log.Debug("captcha already in progress, skipping duplicate kickoff",
			"chat", chatID, "user", user.ID)
		return false
	}
	// Подтверждаем апдейт о входе после постановки первой стадии. Таймер
	// следующих стадий работает отдельно.
	b.runCaptcha(chatID, user, threadID)
	return true
}

func (b *Bot) runCaptcha(chatID int64, user telego.User, threadID int) {
	kickoff := b.store.KickoffContext(chatID, user.ID)
	defer b.store.FinishKickoff(chatID, user.ID, kickoff)
	ctx, cancel := context.WithCancel(b.runCtx)
	defer cancel()
	stop := context.AfterFunc(kickoff, cancel)
	defer stop()
	unlock, err := b.rights.lock(ctx, chatID, user.ID, false)
	if err != nil {
		return
	}
	defer unlock()

	if kickoff.Err() != nil || b.checkManualMute(ctx, chatID, user.ID) != nil {
		return
	}

	if _, pending, err := b.db.GetPunishment(ctx, chatID, user.ID); err != nil || pending {
		return
	}
	// Кэшируем display-имя сейчас — оно понадобится приветствию после
	// успешного прохождения (к тому моменту юзер ещё ничего не писал, и
	// путь обработки сообщений user_info не заполнил бы).
	b.rememberUser(ctx, storage.UserInfo{
		UserID:    user.ID,
		FirstName: user.FirstName,
		LastName:  user.LastName,
		Username:  user.Username,
	})

	settings := b.chatSettings(ctx, chatID)
	preparation, err := b.newCaptchaPreparation(ctx, chatID, user.ID, threadID, settings)
	if err != nil {
		if kickoff.Err() == nil && !errors.Is(err, storage.ErrAdmissionPending) {
			b.log.Error("persist captcha preparation", "err", err, "chat", chatID, "user", user.ID)
			b.recordAbortDetached(chatID, user.ID, "prepare persist failed")
		}
		return
	}
	published := false
	defer func() {
		if !published && kickoff.Err() != nil {
			cleanup, cancel := b.liveCtx()
			defer cancel()
			if err := b.db.CancelCaptchaGeneration(cleanup, preparation); err != nil {
				b.log.Warn("cancel captcha preparation", "err", err, "chat", chatID, "user", user.ID)
			}
		}
	}()

	if err := b.restrictCaptcha(ctx, chatID, user.ID, preparation.RestrictUntil); err != nil {
		if kickoff.Err() == nil {
			b.log.Error("restrict captcha", "err", err, "chat", chatID, "user", user.ID)
			// Запрос мог примениться, хотя клиент получил ошибку.
			base, cancel := b.liveCtx()
			defer cancel()
			check, stop := context.WithCancel(base)
			defer stop()
			unlink := context.AfterFunc(kickoff, stop)
			defer unlink()
			if err := b.restoreCaptchaPreparation(check, preparation); err != nil {
				b.log.Warn("reconcile uncertain captcha restrict", "err", err, "chat", chatID, "user", user.ID)
			}
		}
		return
	}

	// При аномально долгой задержке или ретраях подготовка не переживает
	// серверный страховочный срок.
	ctx, stopAtDeadline := context.WithDeadline(ctx, time.Unix(preparation.RestrictUntil, 0))
	defer stopAtDeadline()

	// Теперь даём клиенту юзера время полностью открыть чат. Без этого
	// сообщение капчи иногда не подклеивается в уже отрисованную ленту, и
	// юзер видит его только после повторного открытия чата. Задержка нужна
	// только перед ПЕРВОЙ отправкой: напоминания уходят минуты спустя.
	if b.cfg.CaptchaDelay > 0 {
		select {
		case <-ctx.Done():
			b.abortCaptchaPreparation(preparation, storage.EventAbort, kickoff)
			return
		case <-time.After(b.cfg.CaptchaDelay):
		}
	}

	if ctx.Err() != nil {
		b.abortCaptchaPreparation(preparation, storage.EventAbort, kickoff)
		return
	}

	p := b.sendCaptchaStage(ctx, settings, preparation)
	if p == nil {
		// Серия оборвалась при отправке первой стадии (юзер ушёл / сбой
		// инфраструктуры): воронка и мьют уже закрыты внутри.
		return
	}
	published = true
	// Вся серия живёт в своей горутине (как прежний waitTimeout): runCaptcha
	// возвращается сразу после взведения первой стадии.
	b.goSafe("captchaStageLoop", func() { b.captchaStageLoop(chatID, user.ID, p) })
}

// captchaStages — сколько сообщений капчи получает молчащий юзер за одну
// сессию: обычное, напоминание, последнее предупреждение. Вся серия — ОДНА
// попытка: промежуточные таймауты не пишут событий и не двигают attempts,
// punishAttempt вызывается один раз после исчерпания серии.
const captchaStages = 3

// Каждая стадия остаётся подготовкой до подтверждения доставки и записи ID.
func (b *Bot) sendCaptchaStage(ctx context.Context, settings storage.ChatSettings, preparation storage.PendingRow) *captcha.Pending {
	chatID, userID, threadID, stage := preparation.ChatID, preparation.UserID, preparation.ThreadID, preparation.Stage
	kickoff := b.store.KickoffContext(chatID, userID)
	if kickoff.Err() != nil {
		return nil
	}
	finish := func(kind storage.EventKind) {
		b.abortCaptchaPreparation(preparation, kind, kickoff)
	}

	interval := b.effectiveStageInterval(settings)
	mode := effectiveCaptchaMode(settings)
	ch := captcha.New(mode)
	correct := ch.Correct()

	// Режим картинки: фото рендерим заранее. Любая ошибка рендера — фолбэк
	// на текстовый промпт: капча обязана уйти всегда.
	var photo []byte
	if mode == captcha.ModeImage {
		var rerr error
		photo, rerr = captcha.RenderImage(correct)
		if rerr != nil {
			b.log.Warn("render image captcha, falling back to text",
				"err", rerr, "emoji", correct.Emoji)
		}
	}

	publicRetry := false
	if stage == 1 && settings.EphemeralEnabled {
		var err error
		publicRetry, err = b.db.NeedsPublicCaptcha(ctx, chatID, userID)
		if err != nil {
			b.log.Warn("check ephemeral captcha failures", "err", err, "chat", chatID, "user", userID)
		}
	}
	ephemeral := settings.EphemeralEnabled && !publicRetry

	// Контракт раскладки: ряд 0 — варианты в порядке индексов, ряд 1 — кнопка
	// админа. buttonLabel читает row 0 по этому контракту — при перестановке
	// рядов обнови и его.
	buttons := make([]telego.InlineKeyboardButton, 0, len(ch.Options))
	for i, c := range ch.Options {
		buttons = append(buttons,
			tu.InlineKeyboardButton(c.Emoji).
				WithCallbackData(fmt.Sprintf("cap:%d:%d", userID, i)))
	}
	rows := [][]telego.InlineKeyboardButton{tu.InlineKeyboardRow(buttons...)}
	if !ephemeral {
		rows = append(rows, tu.InlineKeyboardRow(
			tu.InlineKeyboardButton("✅ Впустить (для админов)").
				WithCallbackData(fmt.Sprintf("capok:%d", userID))))
	}
	kb := tu.InlineKeyboard(rows...)

	// Имя берём из кэша user_info (runCaptcha заполнил его при старте,
	// рестарты читают ту же таблицу) — единообразно для всех стадий.
	infos, ierr := b.db.GetUserInfos(ctx, []int64{userID})
	if ierr != nil {
		b.log.Warn("fetch user info for captcha", "err", ierr, "chat", chatID, "user", userID)
	}
	mention := mentionOrID(infos, userID)
	if publicRetry && infos[userID].Username != "" {
		mention = mentionFromInfo(storage.UserInfo{UserID: userID, Username: infos[userID].Username})
	}
	minutes := int(interval.Minutes())

	// Отправка ретраится: 429 прилетает ровно во время масс-джойна, а
	// single-shot фейл здесь release'ил юзера БЕЗ капчи — щит отключался
	// как раз под флудом.
	var msg *telego.Message
	var err error
	if photo != nil {
		caption := captchaPhotoCaption(stage, mention, minutes, publicRetry)
		err = retryTG(ctx, func() error {
			// Params пересоздаются на каждую попытку: bytes.Reader одноразовый,
			// повторная отправка того же объекта ушла бы с пустым телом.
			p := tu.Photo(tu.ID(chatID),
				tu.File(tu.NameReader(bytes.NewReader(photo), "captcha.png"))).
				WithCaption(caption).
				WithParseMode(telego.ModeHTML).
				WithReplyMarkup(kb)
			if threadID != 0 {
				p = p.WithMessageThreadID(threadID)
			}
			if ephemeral {
				p = p.WithEphemeralMessageParameters(&telego.EphemeralMessageParameters{ReceiverUserID: int(userID)})
			}
			var e error
			msg, e = b.api.SendPhoto(ctx, p)
			return e
		})
	} else {
		text := captchaStageText(stage, mention, correct.Prompt, minutes, publicRetry)
		params := tu.Message(tu.ID(chatID), text).
			WithParseMode(telego.ModeHTML).
			WithReplyMarkup(kb)
		if threadID != 0 {
			params = params.WithMessageThreadID(threadID)
		}
		if ephemeral {
			params = params.WithEphemeralMessageParameters(&telego.EphemeralMessageParameters{ReceiverUserID: int(userID)})
		}
		err = retryTG(ctx, func() error {
			var e error
			msg, e = b.api.SendMessage(ctx, params)
			return e
		})
	}
	if err != nil || msg == nil || (msg.MessageID <= 0 && msg.EphemeralMessageID <= 0) {
		if isUserNotParticipant(err) {
			finish(storage.EventLeft)
		} else {
			b.log.Error("send captcha", "err", err, "chat", chatID, "user", userID, "stage", stage)
			finish(storage.EventAbort)
		}
		return nil
	}

	if kickoff.Err() != nil {
		live, cancel := b.liveCtx()
		defer cancel()
		b.deleteCheckMessage(live, chatID, userID, msg.MessageID, msg.EphemeralMessageID, "delete cancelled captcha")
		return nil
	}

	// Юзер мог выйти, пока капча готовилась и уходила: окно задержки плюс
	// лестница ретраев отправки тянуться десятки секунд под 429. То же верно
	// для напоминаний: между стадиями проходят минуты. Публичная отправка
	// отсутствующему проходит успешно (USER_NOT_PARTICIPANT ловит только
	// эфемерка), и без этой проверки цикл выдал бы фантомные напоминания и
	// кик/бан тому, кто давно вышел. Проверяем последним действием перед Put,
	// чтобы гонка «ушёл после проверки» была микросекундной. Ошибка чтения —
	// не повод не выдавать капчу (старое поведение, fail-open).
	if m, merr := b.api.GetChatMember(ctx, &telego.GetChatMemberParams{
		ChatID: tu.ID(chatID),
		UserID: userID,
	}); merr == nil {
		if s := m.MemberStatus(); !m.MemberIsMember() {
			b.deleteCheckMessage(ctx, chatID, userID, msg.MessageID, msg.EphemeralMessageID, "delete captcha of departed user")
			finish(storage.EventLeft)
			return nil
		} else if s == "administrator" || s == "creator" {
			// Промоушен в окне kickoff: рестрикт уже лёг, но в store/строке
			// серии ещё нет — ветка administrator в handleChatMember её не
			// видит. Гасим здесь по её канону (пасс + release): иначе свежий
			// админ до конца серии оставался бы под IsCaptchaActive — его
			// сообщения и правки стирались бы (рестрикт админам Telegram не
			// применяет, а вот удаление сообщений — работает). Пасс — на
			// liveCtx, как у самой ветки промоушена: воронку надо закрыть
			// даже при дренаже.
			pctx, pcancel := b.liveCtx()
			b.deleteCheckMessage(pctx, chatID, userID, msg.MessageID, msg.EphemeralMessageID, "delete captcha of promoted admin")
			finish(storage.EventPass)
			pcancel()
			return nil
		}
	} else {
		telegramErrorLog(b.log, merr).Warn("captcha liveness check", "chat", chatID, "user", userID)
	}

	expires := time.Now().Add(interval)
	ready := preparation
	ready.MessageID, ready.EphemeralID = msg.MessageID, msg.EphemeralMessageID
	ready.CorrectIdx, ready.ExpiresAt = ch.CorrectIdx, expires
	activated, err := b.db.ActivatePreparedCaptcha(ctx, ready)
	if !activated {
		live, cancel := b.liveCtx()
		defer cancel()
		b.deleteCheckMessage(live, chatID, userID, msg.MessageID, msg.EphemeralMessageID, "delete unactivated captcha")
		if err != nil {
			b.log.Warn("activate prepared captcha", "err", err, "chat", chatID, "user", userID)
			finish(storage.EventAbort)
		}
		return nil
	}

	p := b.store.Put(chatID, userID, msg.MessageID, ch.CorrectIdx, expires, threadID, msg.EphemeralMessageID, stage)
	if p == nil {
		dctx, cancel := b.liveCtx()
		defer cancel()
		b.deleteCheckMessage(dctx, chatID, userID, msg.MessageID, msg.EphemeralMessageID, "delete unpublished captcha")
		return nil
	}

	return p
}

// sendNextCaptchaStage владеет поколением kickoff от атомарной смены стадии
// до завершения отправки. Отмена модерацией останавливает ретраи и публикацию.
func (b *Bot) sendNextCaptchaStage(parent context.Context, chatID, userID int64,
	p *captcha.Pending, kickoff context.Context,
) *captcha.Pending {
	defer b.store.FinishKickoff(chatID, userID, kickoff)
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(kickoff, cancel)
	defer stop()
	if kickoff.Err() != nil {
		return nil
	}
	settings := b.chatSettings(ctx, chatID)
	// Видимость выбираем один раз на вход, в том числе при рестарте между стадиями.
	settings.EphemeralEnabled = p.EphemeralID != 0
	next := storage.PendingRow{ChatID: chatID, UserID: userID, ThreadID: p.ThreadID, Stage: p.Stage + 1, Generation: rand.Text()}
	prepared, err := b.db.PrepareNextCaptcha(ctx, next, p.MessageID, p.EphemeralID)
	if err != nil {
		b.log.Warn("prepare next captcha stage", "err", err, "chat", chatID, "user", userID)
		if ctx.Err() != nil {
			return nil
		}
		// Карточка ещё доступна. Оставляем кнопки рабочими до повтора записи.
		return b.store.Put(chatID, userID, p.MessageID, p.CorrectIdx, time.Now().Add(pollRetry), p.ThreadID, p.EphemeralID, p.Stage)
	}
	if !prepared {
		return nil
	}
	defer func() {
		if kickoff.Err() != nil {
			cleanup, stop := b.liveCtx()
			defer stop()
			if err := b.db.CancelCaptchaGeneration(cleanup, next); err != nil {
				b.log.Warn("cancel next captcha stage", "err", err, "chat", chatID, "user", userID)
			}
		}
	}()
	b.deleteCheckMessage(ctx, chatID, userID, p.MessageID, p.EphemeralID, "delete expired captcha stage", "stage", p.Stage)
	return b.sendCaptchaStage(ctx, settings, next)
}

// captchaStageLoop ведёт серию капчи: ждёт дедлайн текущей стадии, а по его
// истечении либо показывает следующую стадию (удалив предыдущее сообщение),
// либо — после последнего предупреждения — исполняет штатную лестницу
// наказаний. Решившие капчу раньше срока (ответ юзера, админ-апрув, выход,
// тихая отмена) изымают pending через store.Take*/TakeMatch и гасят Cancel'ом:
// цикл выходит по Done без единого события. Промежуточные таймауты событий НЕ
// пишут — вся серия попадёт в статистику одним kick/ban. Настройки
// перечитываются на каждой смене стадии: редкое событие (минуты, не горячий
// путь), зато правки интервала из меню подхватывают следующие стадии.
func (b *Bot) captchaStageLoop(chatID, userID int64, p *captcha.Pending) {
	ctx := b.runCtx
	for {
		timer := time.NewTimer(time.Until(p.ExpiresAt))
		select {
		case <-p.Done():
			timer.Stop()
			return
		case <-ctx.Done():
			// Shutdown: строка pending_captchas уже персистентна (с текущей
			// стадией и дедлайном) — рестарт продолжит серию с этого места.
			timer.Stop()
			return
		case <-timer.C:
		}

		p = b.advanceCaptchaStage(ctx, chatID, userID, p)
		if p == nil {
			return
		}
	}
}

func (b *Bot) advanceCaptchaStage(ctx context.Context, chatID, userID int64, p *captcha.Pending) *captcha.Pending {
	unlock, acquired := b.lockCheckRights(ctx, chatID, userID, p.Done())
	if !acquired {
		return nil
	}
	defer unlock()

	// Единственный победитель дедлайна: identity-проверка отсекает гонку
	// «колбэк успел изъять и решить капчу между таймером и Take».
	var ok bool
	var kickoff context.Context
	if p.Stage < captchaStages {
		_, kickoff, ok = b.store.TakeForKickoff(chatID, userID, p)
	} else {
		_, ok = b.store.TakeMatch(chatID, userID, func(live *captcha.Pending) bool { return live == p })
	}
	if !ok {
		return nil
	}

	// Последняя стадия истекла: вся серия — одна попытка, наказание как
	// у прежнего одиночного таймаута. Cleanup на detached 10-секундном
	// контексте, чтобы shutdown не оборвал кик/бан на полпути;
	// pending-строка держится до успешного наказания — она и есть
	// механизм повтора при рестарте.
	if p.Stage >= captchaStages {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := b.onFail(cleanupCtx, p, storage.CaptchaTimeoutDetail); err != nil {
			b.log.Error("on fail timeout", "err", err, "chat", chatID, "user", userID)
			return nil
		}
		if err := b.db.DeletePendingIfMsg(cleanupCtx, chatID, userID, p.MessageID, p.EphemeralID); err != nil {
			b.log.Warn("delete pending row after timeout punish",
				"err", err, "chat", chatID, "user", userID)
		}
		return nil
	}

	next := b.sendNextCaptchaStage(ctx, chatID, userID, p, kickoff)
	if next == nil {
		return nil
	}
	// Капча могла быть решена колбэком, пока уходила следующая стадия
	// (секунды ретраев под 429): тогда Get промахнётся, а только что
	// отправленное сообщение останется висеть с живой клавиатурой.
	// Проверка через Get, НЕ Take: изымать живую стадию здесь нельзя.
	if cur, ok := b.store.Get(chatID, userID); !ok || cur != next {
		b.deleteCheckMessage(ctx, chatID, userID, next.MessageID, next.EphemeralID, "delete captcha of already-resolved stage", "stage", next.Stage)
		return nil
	}
	return next
}

// cancelCaptchaSilent тихо гасит активную капчу юзера после успешного
// наказания инициатором (/kick, /ban, спам-вердикт): таймаут серии иначе
// записал бы СВОЙ kick/ban поверх уже учтённого события инициатора, задваивая
// воронку статистики. Без событий — их пишет инициатор. Возвращает, была ли
// капча активна: вызывающим, которые НЕ пишут своё закрывающее событие
// (execUnmod, /mute), это нужно, чтобы снять капча-мьют и закрыть воронку
// пассом. Сама функция мьют не снимает (иначе /mute потерял бы свежий
// рестрикт) и событий не пишет.
func (b *Bot) cancelCaptchaSilent(chatID, userID int64) bool {
	cancelled := b.store.CancelKickoff(chatID, userID)
	p, ok := b.store.Take(chatID, userID)
	if !ok {
		return cancelled
	}
	p.Cancel()
	// Строка и сообщение — на liveCtx: при SIGTERM удаление строки не должно
	// молча пропасть — рестарт иначе перевзведёт серию на юзера, которого
	// команда уже разобрала (замьюченного кикнул бы таймаут, а верный ответ
	// стёр бы свежий мьют через onSuccess).
	ctx, cancel := b.liveCtx()
	defer cancel()
	if err := b.db.DeletePending(ctx, chatID, userID); err != nil {
		b.log.Warn("delete pending of punished user", "err", err, "chat", chatID, "user", userID)
	}
	b.deleteCheckMessage(ctx, chatID, userID, p.MessageID, p.EphemeralID, "delete captcha of punished user")
	return true
}

// recordLeftEvent — терминальное «вышли сами»: юзер действительно ушёл до
// доставки капчи (USER_NOT_PARTICIPANT, liveness-проверка). Join уже записан,
// и без закрывающего события юзер навсегда остался бы в «В процессе».
func (b *Bot) recordLeftEvent(ctx context.Context, chatID, userID int64, why string) {
	if err := b.db.RecordEvent(ctx, chatID, userID, storage.EventLeft, time.Now(), ""); err != nil {
		b.log.Warn("record left event", "err", err)
		return
	}
	b.log.Info("captcha funnel closed with left event", "chat", chatID, "user", userID, "why", why)
}

// recordAbortEvent — терминальный abort для сорванной по нашей вине капчи
// (restrict/send упали после ретраев): юзер остался в чате, и «вышли сами»
// было бы ложью в статистике. Воронка закрывается тем же счётом.
func (b *Bot) recordAbortEvent(ctx context.Context, chatID, userID int64, why string) {
	if err := b.db.RecordEvent(ctx, chatID, userID, storage.EventAbort, time.Now(), ""); err != nil {
		b.log.Warn("record abort event", "err", err)
		return
	}
	b.log.Info("captcha funnel closed with abort event", "chat", chatID, "user", userID, "why", why)
}

// recordAbortDetached — abort на detached-бюджете: для ветвей, где ctx мог
// умереть вместе с процессом (shutdown в окне задержки, фейл персистенса из-за
// отмены ctx). RecordEvent на мёртвом ctx был бы гарантированный no-op, и
// воронка осталась бы открытой («В процессе» навсегда).
func (b *Bot) recordAbortDetached(chatID, userID int64, why string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b.recordAbortEvent(ctx, chatID, userID, why)
}

// punishAttempt — общий карательный хвост капчи и reply-wait. Состояние
// попытки и санкции фиксируется до запроса Telegram. Запись
// события с причиной. notify вызывается только ПОСЛЕ успешного действия —
// бан, которого не было, не должен попадать в статистику. dbReason уходит в
// events (константа Reason*), logReason — в логи и уведомления.
func (b *Bot) punishAttempt(ctx context.Context, chatID, userID int64,
	dbReason, logReason string, notify func(event storage.EventKind, count int),
) error {
	p, kind, err := b.decideAutomaticPunishment(ctx, chatID, userID, dbReason, logReason)
	if err != nil {
		return err
	}
	if kind == storage.EventBan || kind == storage.EventKick {
		notify(kind, p.Attempt)
	}
	return nil
}

func (b *Bot) onFail(ctx context.Context, p *captcha.Pending, reason string) error {
	b.deleteCheckMessage(ctx, p.ChatID, p.UserID, p.MessageID, p.EphemeralID, "delete captcha on fail/timeout", "stage", p.Stage, "reason", reason)

	// Событие и уведомление — ПОСЛЕ успешного действия: упавший бан не должен
	// оставлять в статистике бан, которого не было. Провал действия при уже
	// удалённом pending невосстановим, поэтому вызывающие удаляют pending-строку
	// только после успеха — тогда рестарт поднимает капчу и повторяет наказание.
	return b.punishAttempt(ctx, p.ChatID, p.UserID, storage.ReasonCaptcha, reason,
		func(event storage.EventKind, count int) {
			b.notifyCaptchaFail(p.ChatID, p.UserID, event, reason, count)
		})
}

func captchaGreeting(mention string, publicRetry bool) string {
	greeting := "Привет, " + mention + "!\n"
	if publicRetry {
		greeting += "В прошлый раз ты не ответил на капчу. Может, ты её не увидел? " +
			"Возможно, у тебя старая версия Telegram. Попробуй ещё раз в общем чате.\n\n"
	}
	return greeting
}

// captchaStageText — текст сообщения капчи для стадии серии: 1 — обычный
// промпт, 2 — напоминание, 3 — последнее предупреждение. minutes — интервал
// стадии; упоминание и верный эмодзи подставляются вызывающим.
func captchaStageText(stage int, mention, prompt string, minutes int, publicRetry bool) string {
	switch stage {
	case 2:
		return fmt.Sprintf("⏳ %s, напоминаю: капча ещё не пройдена.\n"+
			"Выбери <b>%s</b>.\n⏱ У тебя ещё %s.",
			mention, prompt, minutesNom(minutes))
	case 3:
		return fmt.Sprintf("⚠️ ПОСЛЕДНЕЕ ПРЕДУПРЕЖДЕНИЕ, %s!\n"+
			"Выбери <b>%s</b>, иначе через %s тебя исключат из чата.",
			mention, prompt, minutesAcc(minutes))
	default:
		return captchaGreeting(mention, publicRetry) + fmt.Sprintf("Для защиты от спама выбери <b>%s</b>.\n⏱ У тебя %s.",
			prompt, minutesNom(minutes))
	}
}

// captchaPhotoCaption — подпись к картинке капчи по стадиям серии.
func captchaPhotoCaption(stage int, mention string, minutes int, publicRetry bool) string {
	switch stage {
	case 2:
		return fmt.Sprintf("⏳ %s, напоминаю: капча ещё не пройдена.\n"+
			"В течение %s выбери эмодзи, который больше всего похож на картинку.",
			mention, minutesGen(minutes))
	case 3:
		return fmt.Sprintf("⚠️ ПОСЛЕДНЕЕ ПРЕДУПРЕЖДЕНИЕ, %s!\n"+
			"Выбери эмодзи, который больше всего похож на картинку. Иначе через %s тебя исключат из чата.",
			mention, minutesAcc(minutes))
	default:
		return captchaGreeting(mention, publicRetry) + fmt.Sprintf("В течение %s выбери эмодзи, который больше всего похож на картинку.",
			minutesGen(minutes))
	}
}
