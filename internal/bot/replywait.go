package bot

import (
	"context"
	"fmt"
	"time"

	"github.com/mymmrac/telego"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/storage"
)

func (b *Bot) bindReplyGreeting(ctx context.Context, p *replyPending, msgID int, interval time.Duration) bool {
	return b.replies.SetGreetingMsgID(p, msgID, func(int) bool {
		// Время повторов отправки не вычитаем из обещанного интервала.
		expires := time.Now().Add(interval)
		if p.ExpiresAt.After(expires) {
			expires = p.ExpiresAt
		}
		bound, err := b.db.BindPendingReplyGreeting(ctx, p.ChatID, p.UserID, p.Stage, msgID, expires)
		if bound {
			p.ExpiresAt = expires
		}
		if err != nil {
			b.log.Warn("bind reply greeting", "err", err, "chat", p.ChatID, "user", p.UserID, "msg", msgID)
		}
		return bound
	})
}

func (b *Bot) sendReplyGreeting(ctx context.Context, s storage.ChatSettings, p *replyPending) bool {
	msgID, sent := b.sendWelcomeAnchor(ctx, s, welcomeReply, p.ChatID, p.UserID, p.ThreadID, p.Stage)
	if !sent {
		return false
	}
	if !b.bindReplyGreeting(ctx, p, msgID, b.effectiveStageInterval(s)) {
		b.deleteReplyAnchor(ctx, p.ChatID, p.UserID, msgID)
		return false
	}
	return true
}

// replyWaitSatisfied снимает ожидание, когда юзер написал сообщение.
// Вызывается из middleware (bot.go) на каждое групповое сообщение с контентом,
// ДО маршрутизации (быстрый in-memory промах для всех, у кого ожидания нет),
// и из handleEditedGroupMessage: дописанный правкой ответ тоже засчитывается.
// Возвращает изъятое ожидание (nil, если его не было / не наш — обычный юзер
// без reply-check): middleware использует не-nil как признак «прошёл 2-й
// уровень» и шлёт владельцам форвард ответа (notifyReplyAnswered).
func (b *Bot) replyWaitSatisfied(chatID, userID int64) (*replyPending, error) {
	ctx, cancel := b.liveCtx()
	defer cancel()
	var saveErr error
	p, ok := b.replies.TakeMatch(chatID, userID, func(p *replyPending) bool {
		saveErr = b.db.FinishReplyAnswer(ctx, chatID, userID, p.Stage, p.GreetingMsgID)
		return saveErr == nil
	})
	if !ok {
		return nil, saveErr
	}
	p.Cancel()
	// Любой ответ на приветствие/проверку (стадии 1, 2 и 3): сообщение бота
	// остаётся в чате, чтобы у ответа новичка был контекст. Кнопки «Впустить»
	// / «Спам» больше неактуальны — снимаем клавиатуру. Строку greetings НЕ
	// удаляем: она нужна cleanupTargetTraces для удаления приветствия при
	// спам-бане, и само сообщение не мусорит.
	if msgID := p.GreetingMsgID; msgID > 0 {
		if _, err := b.api.EditMessageReplyMarkup(ctx, &telego.EditMessageReplyMarkupParams{
			ChatID:    tu.ID(chatID),
			MessageID: msgID,
		}); err != nil && !isNotModified(err) {
			telegramErrorLog(b.log, err).Warn("remove reply-approve button", "chat", chatID, "message_id", msgID)
		}
	}
	b.log.Info("reply check passed", "chat", chatID, "user", userID, "stage", p.Stage)
	return p, nil
}

// handleJunkReply — мусорный ответ на приветствие-проверку: сообщение
// удаляется (в чате чисто; апдейт уже заглотан middleware — в счётчики,
// архив и ИИ-чек удалённый мусор не идёт), автору уходит разовая (на стадию)
// эфемерная подсказка, а серия один раз за серию получает +5 минут. Человеку,
// машинально написавшему «+», даётся шанс ответить нормально, но формальная
// заглушка проверку НЕ проходит — молчание в конце серии карается как раньше.
// Вызывается из goSafe: сетевые вызовы не должны тормозить цепочку хендлеров,
// а мутации — умереть с ctx апдейта (liveCtx).
func (b *Bot) handleJunkReply(m *telego.Message, p *replyPending) {
	ctx, cancel := b.liveCtx()
	defer cancel()
	chatID, userID := m.Chat.ID, m.From.ID

	// +5 минут — один раз за серию; персистим новый дедлайн CAS'ом по стадии:
	// рестарт не должен воскресить старый, более ранний срок (переход стадии
	// персистится ДО исполнения, так что чужую строку N+1 гвард не тронет).
	deadline, granted := b.replies.Postpone(chatID, userID, p, time.Now().Add(junkReplyExtend))
	if granted {
		if err := b.db.ExtendPendingReplyIf(ctx, chatID, userID, p.Stage, deadline); err != nil {
			b.log.Warn("junk reply: persist extended deadline", "err", err,
				"chat", chatID, "user", userID)
		}
	}

	// Удаляем через короткую лестницу (прецедент цензора карантина): мусор
	// не должен пережить один сетевой чих/429. Флаг честности — подсказка не
	// должна врать «Сообщение удалено», если удалить не удалось.
	// Флаг заводим от «удаление вообще возможно»: при нулевом id (теоретический
	// случай) попытки не было, и «Сообщение удалено.» стало бы ложью — гейт
	// честности не должен пропускать этот случай.
	deleted := m.MessageID != 0
	if deleted {
		if err := retryWith(ctx, kickUnbanBackoffs, func() error {
			return b.deleteMessage(ctx, chatID, m.MessageID)
		}); err != nil {
			deleted = false
			b.log.Warn("junk reply: delete message", "err", err, "chat", chatID, "user", userID)
		}
	}

	// Подсказка — один раз на стадию (claim под мьютом стора): флуд мусором не
	// поднимает шторм эфемерных отправок. Второй мусор стадии — тихое удаление.
	if !b.replies.ClaimJunkHint(chatID, userID, p) {
		b.log.Info("reply check: junk answer", "chat", chatID, "user", userID,
			"stage", p.Stage, "extended", granted, "deleted", deleted)
		return
	}
	if err := b.sendJunkReplyHint(ctx, m, granted, deleted); err != nil {
		// Подсказка не доставлена — откатываем claim: следующее мусорное
		// сообщение объяснит заново (прецедент ClearWarned у карантина).
		b.replies.ReleaseJunkHint(chatID, userID, p)
		b.log.Warn("junk reply: send hint", "err", err, "chat", chatID, "user", userID)
		return
	}
	b.log.Info("reply check: junk answer", "chat", chatID, "user", userID,
		"stage", p.Stage, "extended", granted, "deleted", deleted)
}

// junkReplyHintText — текст эфемерной подсказки автору мусорного ответа.
// extended говорит, что серия РЕАЛЬНО получила +5 минут: обещать время,
// которого не будет (продление уже тратилось или двигать было некуда), нельзя.
// deleted — что сообщение действительно удалили (сбой удаления честнее не
// упоминать вовсе). Тексты просят «пару слов», фильтр принимает и одно
// содержательное слово — запас в щедрую сторону: пропустить слабый ответ
// дешевле, чем удалить настоящий. Пример в тексте — чтобы правило было
// исполнимым: человек, машинально написавший «+», должен увидеть, как
// выглядит валидный ответ.
func junkReplyHintText(extended, deleted bool) string {
	text := "🙈 Это не считается ответом. Напиши пару слов по делу. Например, «Планирую бегать» или «Ещё не бегала». «+», смайлики, стикеры и медиа без подписи не засчитываются."
	if deleted {
		text += " Сообщение удалено."
	}
	if extended {
		text += fmt.Sprintf(" ⏱ Даю ещё %s.", minutesAcc(int(junkReplyExtend/time.Minute)))
	}
	return text
}

// sendJunkReplyHint шлёт подсказку эфемерно (видит только адресат; прецедент
// цензора карантина — без привязки к эфемерному режиму чата) и в тот же
// форум-топик, где было сообщение. Best effort: публичного фолбэка нет —
// удалённый мусор не повод шуметь на весь чат.
func (b *Bot) sendJunkReplyHint(ctx context.Context, m *telego.Message, extended, deleted bool) error {
	notice := tu.Message(tu.ID(m.Chat.ID), junkReplyHintText(extended, deleted)).
		WithEphemeralMessageParameters(&telego.EphemeralMessageParameters{ReceiverUserID: int(m.From.ID)})
	if m.MessageThreadID != 0 {
		notice = notice.WithMessageThreadID(m.MessageThreadID)
	}
	_, err := b.api.SendMessage(ctx, notice)
	return err
}

// replyWaitMiddleware — обработка входящего группового сообщения с контентом в
// middleware (ДО маршрутизации): настоящий ответ снимает ожидание, мусор
// удаляется. Возвращает true, если апдейт надо заглотить (мусор: удалён и в
// счётчики/архив/ИИ-чек не идёт); false — сообщение уходит дальше по цепочке.
// Вынесено из замыкания middleware ради тестируемости (сам middleware лишь
// вызывает метод — см. bot.go).
func (b *Bot) replyWaitMiddleware(m *telego.Message) (bool, error) {
	p, ok := b.replies.Get(m.Chat.ID, m.From.ID)
	if !ok {
		return false, nil
	}
	if replyCountsAsAnswer(m) {
		// не-nil — юзер реально прошёл 2-й уровень (ответил на приветствие):
		// подписчикам mod_notify уходит форвард его сообщения + карточка
		// (goSafe — не тормозим хендлер).
		taken, err := b.replyWaitSatisfied(m.Chat.ID, m.From.ID)
		if err != nil {
			return false, err
		}
		if taken != nil {
			// Наблюдение за удалением/правкой — до асинхронного уведомления:
			// синхронная запись гарантирует, что следующий /del не опередит
			// строку и отчёт не соврёт «не бот».
			b.startReplyWatch(m)
			b.goSafe("notifyReplyAnswered", func() { b.notifyReplyAnswered(m, taken) })
		}
		return false, nil
	}
	// Команда — не ответ и не мусор: «/ban», «/del», «/start» короче порога
	// фильтра, но удалять и глотать их нельзя — они уходят в свои хендлеры
	// (ожидание при этом остаётся взведённым: replyCountsAsAnswer команды не
	// засчитывает, напоминание/кара по сроку идут как шли). Гейт сервисности —
	// defense-in-depth: арм уже требует обслуживаемого чата, но удалять
	// сообщение в брошенном чате бот не должен.
	if isCommandText(m) || !b.chatServiceable(m.Chat.ID) {
		return false, nil
	}
	// Мусорный ответ: удаление + подсказка + разовые +5 минут — в фоне
	// (сетевые лестницы ретраев не должны тормозить цепочку хендлеров).
	b.goSafe("junkReply", func() { b.handleJunkReply(m, p) })
	return true, nil
}

// cancelReplyWait тихо снимает ожидание (юзер вышел/кикнут/забанен/замьючен) —
// кик за молчание ему уже не грозит. Возвращает true, если ожидание было
// активным: вызывающему надо закрыть воронку статистики событием (left/pass),
// иначе юзер навсегда зависнет в «В процессе» — пасс при reply-check пишется
// только в replyWaitSatisfied, то есть после снятия его уже никто не запишет.
func (b *Bot) cancelReplyWait(chatID, userID int64) bool {
	return b.cancelReplyWaitIf(chatID, userID, nil) != nil
}

// Возвращаем именно изъятое ожидание: при повторном входе в greetings
// уже может быть записано другое сообщение.
func (b *Bot) cancelReplyWaitIf(chatID, userID int64, expected *replyPending) *replyPending {
	if p, ok := b.replies.TakeMatch(chatID, userID, func(live *replyPending) bool {
		return expected == nil || live == expected
	}); ok {
		p.Cancel()
		// liveCtx: при SIGTERM строка не должна пережить отмену — рестарт
		// воскресил бы серию на юзера, которого команда уже разобрала.
		ctx, cancel := b.liveCtx()
		defer cancel()
		if err := b.db.DeletePendingReplyIf(ctx, chatID, userID, p.Stage); err != nil {
			b.log.Warn("delete pending reply on cancel", "err", err, "chat", chatID, "user", userID)
		}
		return p
	}
	return nil
}

// disarmReplyWaits снимает ВСЕ живые ожидания ответа чата разом (смена режима
// «после капчи» уводит чат из reply): таймеры отменяются, строки удаляются,
// воронка каждого юзера закрывается компенсирующим пассом — требование
// исчезло не по его вине (прецеденты: /mute, провал отправки якоря, промоушен
// в админы). Без пасса эти юзеры навсегда зависли бы в «В процессе»: в режиме
// reply пасс пишет только replyWaitSatisfied. Крэш между записью режима и этим
// снятием подхватывает backstop в restorePendingReplies (режим != reply →
// строка не восстанавливается, пасс пишется там).
func (b *Bot) disarmReplyWaits(chatID int64) {
	waits := b.replies.TakeChat(chatID)
	if len(waits) == 0 {
		return
	}
	// Свежий дедлайн: операция идёт из хендлера колбэка, чей ctx сейчас умрёт,
	// а событие и удаление строк обязаны доехать до БД.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, p := range waits {
		p.Cancel()
		if err := b.db.RecordEvent(ctx, chatID, p.UserID, storage.EventPass, time.Now(), ""); err != nil {
			b.log.Warn("record pass on reply disarm", "err", err,
				"chat", chatID, "user", p.UserID)
		}
	}
	if err := b.db.DeletePendingRepliesChat(ctx, chatID); err != nil {
		b.log.Warn("delete pending replies on disarm", "err", err, "chat", chatID)
	}
	b.log.Info("reply waits disarmed by mode switch", "chat", chatID, "count", len(waits))
}

// disarmReplyWait снимает ОДНО ожидание, если оно всё ещё наше (Take-гвард):
// компенсирующий пасс пишется только победителем — проигравший гонку делает
// no-op (терминальный исход уже записал другой: ответ, выход, /mute). Вызывается
// страховкой режима в replyWaitLoop для серии, пережившей смену режима.
// Строка гасится по СВОЕЙ стадии: предзаписанную N+1 добивает сам цикл после
// перехода, а сюда попадаем только на исходе стадии.
func (b *Bot) disarmReplyWait(ctx context.Context, chatID, userID int64, p *replyPending) {
	taken, ok := b.replies.TakeMatch(chatID, userID, func(live *replyPending) bool { return live == p })
	if !ok {
		return
	}
	taken.Cancel()
	if err := b.db.RecordEvent(ctx, chatID, userID, storage.EventPass, time.Now(), ""); err != nil {
		b.log.Warn("record pass on reply disarm", "err", err, "chat", chatID, "user", userID)
	}
	if err := b.db.DeletePendingReplyIf(ctx, chatID, userID, p.Stage); err != nil {
		// Выжившая строка воскресила бы серию при рестарте — но backstop
		// режима в restorePendingReplies снимет её (режим != reply), ценой
		// возможного двойного пасса; это шум против кика, принимаем.
		b.log.Warn("delete pending reply on disarm", "err", err, "chat", chatID, "user", userID)
	}
	b.log.Info("reply wait disarmed — mode left reply",
		"chat", chatID, "user", userID, "stage", p.Stage)
}

// replyWaitLoop ведёт серию напоминаний «ответь на приветствие» — ту же схему
// из трёх сообщений, что у капчи (captchaStages), на том же интервале:
// якорь стадии истёк → удаляем его, шлём следующий (напоминание, затем
// последнее предупреждение); исчерпана вся серия → штатная лестница наказаний
// за молчание (одна попытка на серию, как у капчи). Решившие раньше срока
// (сообщение юзера, выход, /mute) изымают pending через Take и гасят Cancel'ом.
func (b *Bot) replyWaitLoop(chatID, userID int64, p *replyPending) {
	ctx := b.runCtx
	for {
		// Дедлайн читается методом стора (под мьютексом): мусорный ответ
		// мог отодвинуть его (+5 минут) в любой момент — прямое чтение поля
		// гонялось бы с Postpone.
		timer := time.NewTimer(time.Until(b.replies.Deadline(p)))
		select {
		case <-p.Done():
			timer.Stop()
			return
		case <-ctx.Done():
			// Shutdown: строка pending_replies персистентна (со стадией и
			// дедлайном) — рестарт продолжит серию с этого места.
			timer.Stop()
			return
		case <-timer.C:
		}

		p = b.advanceReplyWait(ctx, chatID, userID, p)
		if p == nil {
			return
		}
	}
}

func (b *Bot) advanceReplyWait(ctx context.Context, chatID, userID int64, p *replyPending) *replyPending {
	unlock, acquired := b.lockCheckRights(ctx, chatID, userID, p.Done())
	if !acquired {
		return nil
	}
	defer unlock()

	// Identity-проверка БЕЗ изъятия: забрать ожидание вправе только
	// настоящий победитель (ответ юзера, его выход, финальная кара ниже).
	if cur, ok := b.replies.Get(chatID, userID); !ok || cur != p {
		return nil
	}

	// Дедлайн мог отодвинуться (+5 минут за мусорный ответ) ровно в
	// момент срабатывания старого таймера: стадия та же — не напоминаем и
	// не караем, просто перезаводим сон на новый срок. Гонки с Postpone
	// нет: срок читается под тем же мьютексом стора.
	if b.replies.Deadline(p).After(time.Now()) {
		return p
	}

	// Страховка от устаревшего арма и гонок со сменой режима: серия могла
	// взвестись по снапшоту настроек, пока чат уже уводили из «с ответом»
	// (disarmReplyWaits снял только прежние ожидания, а допуск по капче
	// добавил новую пару уже после его TakeChat). Чат больше не обещает
	// требование — не напоминаем и НЕ караем: снимаем ожидание
	// компенсирующим пассом (прецедент /mute). Стоит ДО финальной кары,
	// поэтому и «фантомная» серия никого не кикнет. Настройки читаются
	// один раз на стадию — переход ниже переиспользует тот же снапшот;
	// ошибка чтения — не повод решать за чат (та же дисциплина, что при
	// восстановлении ожиданий): серия продолжается как раньше.
	s, serr := b.db.GetChatSettings(ctx, chatID)
	if serr == nil && effectiveWelcomeMode(s) != welcomeReply {
		b.disarmReplyWait(ctx, chatID, userID, p)
		return nil
	}

	// Серия исчерпана: та же лестница наказаний, что у капчи (общий
	// punishAttempt): счётчик attempts с гвардией «ошибка счётчика
	// запрещает бан», порог effectiveMaxAttempts, дальше бан. Cleanup на
	// detached-контексте, чтобы shutdown не оборвал кик на полпути;
	// pending_replies удаляем только после успеха — рестарт повторит
	// наказание иначе.
	if p.Stage >= captchaStages {
		// TakeExpired — изъятие и проверка срока под ОДНИМ мьютексом:
		// мусорный ответ мог продлить серию (обещание «+5 минут» в
		// подсказке) в микроокне между проверкой дедлайна выше и Take —
		// кара не должна убить того, кому подсказка только что пообещала
		// время.
		if _, ok := b.replies.TakeExpired(chatID, userID, p, time.Now()); !ok {
			// Либо ожидание уже разрешил кто-то другой (выход, ответ,
			// /mute — он и записал исход), либо его продлили («+5») —
			// тогда просто перезаводим сон на новый срок.
			if _, mine := b.replies.Get(chatID, userID); mine {
				return p
			}
			return nil
		}
		b.deleteReplyAnchor(ctx, chatID, userID, p.GreetingMsgID)
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := b.punishAttempt(cleanupCtx, chatID, userID, storage.ReasonNoReply, "молчание",
			func(event storage.EventKind, _ int) {
				b.notifyModAction(chatID, userID, event, storage.ReasonNoReply)
			}); err != nil {
			b.log.Error("punish silent user", "err", err, "chat", chatID, "user", userID)
			return nil
		}
		if err := b.db.DeletePendingReplyIf(cleanupCtx, chatID, userID, p.Stage); err != nil {
			// Строка — механизм повтора наказания при рестарте; потерять её
			// молча = повторный кик/бан уже наказанного.
			b.log.Warn("delete pending reply after punish", "err", err, "chat", chatID, "user", userID)
		}
		return nil
	}

	// Промежуточная стадия. Порядок принципиален:
	// 1) переход персистится ДО исполнения — иначе крэш в окне пересылки
	//    оставил бы в БД истёкшую стадию, и рестарт клампил бы серию к
	//    финалу с грейс-киком юзера, у которого оставались стадии;
	// 2) ожидание изымается ПОСЛЕ отправки напоминания: ответ юзера,
	//    прилетевший в секунды ретраев отправки, обязан застать pending
	//    в store (replyWaitSatisfied), иначе серия дожала бы написавшего.
	nextExpires := time.Now().Add(b.effectiveStageInterval(s))
	// «+5 минут» могло приземлиться между проверкой дедлайна выше и этой
	// строкой: переносим его в следующую стадию — обещание подсказки не
	// должно потеряться на переходе.
	if d := b.replies.Deadline(p); d.After(nextExpires) {
		nextExpires = d
	}
	var persistErr error
	var oldGreetingID int
	prepared := b.replies.SetGreetingMsgID(p, 0, func(previousID int) bool {
		oldGreetingID = previousID
		persistErr = b.db.PutPendingReply(ctx, storage.PendingReply{
			ChatID: chatID, UserID: userID, ExpiresAt: nextExpires,
			Stage: p.Stage + 1, ThreadID: p.ThreadID,
		})
		return persistErr == nil
	})
	if !prepared {
		if persistErr != nil {
			b.log.Warn("persist reply stage transition", "err", persistErr,
				"chat", chatID, "user", userID, "stage", p.Stage+1)
			b.disarmReplyWait(ctx, chatID, userID, p)
		}
		return nil
	}

	// Якорь текущей стадии сносим: «напиши пару слов по делу» без
	// сообщения, к которому оно прикреплено, — мусор в ленте.
	b.deleteReplyAnchor(ctx, chatID, userID, oldGreetingID)

	msgID, sent := b.sendWelcomeAnchor(ctx, s, welcomeReply, chatID, userID, p.ThreadID, p.Stage+1)
	if !sent {
		// Напоминание не ушло даже после ретраев (429-шторм, сеть), а
		// предыдущий якорь мы только что удалили: требование «напиши
		// что-нибудь» юзер выполнить не может — он его не видит. Снимаем
		// ожидание: невозможность ответить — не вина юзера (прецедент
		// onSuccess / замьюченного /mute).
		taken, took := b.replies.TakeMatch(chatID, userID, func(live *replyPending) bool { return live == p })
		// Строку стадии N+1 гасим всегда: у satisfier'а и cancelReplyWait
		// гвард идёт по ИХ стадии (p.Stage), предзаписанную следующую
		// она не достаёт — без этой очистки рестарт воскресил бы фантомную
		// стадию с киком за «молчание».
		if err := b.db.DeletePendingReplyIf(ctx, chatID, userID, p.Stage+1); err != nil {
			b.log.Warn("delete pending reply on disarmed wait", "err", err, "chat", chatID, "user", userID)
		}
		if !took {
			// Пока напоминание уходило в ретраях, ожидание уже разрешил
			// другой (ответ юзера, выход, /mute) — терминальное событие
			// записал он. Проигравший гонку — no-op по событиям: второй
			// пасс поверх чужого исхода ломал бы воронку.
			b.log.Info("reply wait resolved by winner — reminder send failed",
				"chat", chatID, "user", userID, "stage", p.Stage+1)
			return nil
		}
		taken.Cancel()
		// Компенсирующий пасс — только когда серия была ещё у нас и
		// другого исхода у неё не появилось.
		if err := b.db.RecordEvent(ctx, chatID, userID, storage.EventPass, time.Now(), ""); err != nil {
			b.log.Warn("record pass event (disarmed reply wait)", "err", err)
		}
		b.log.Warn("reply wait disarmed — reminder send failed",
			"chat", chatID, "user", userID, "stage", p.Stage+1)
		return nil
	}

	next, advanced := b.replies.Replace(chatID, userID, p, nextExpires, p.ThreadID, p.Stage+1, 0)
	if !advanced {
		// Юзер ответил (или ожидание снято), пока напоминание уходило:
		// пасс уже записан satisfier'ом, а только что отправленное
		// напоминание — лишнее, сносим. CAS не перевзводил стадию, так
		// что предзаписанную строку N+1 чистим здесь — satisfier
		// гасил СВОЮ (старую) стадию.
		if msgID != 0 {
			b.deleteCheckMessage(ctx, chatID, userID, msgID, 0, "delete reminder of already-satisfied wait")
		}
		if err := b.db.DeletePendingReplyIf(ctx, chatID, userID, p.Stage+1); err != nil {
			// Выжившая строка N+1 воскресила бы фантомное ожидание при
			// рестарте — с грейс-киком ответившего юзера. Не глушим.
			b.log.Warn("delete transitioned row of satisfied wait",
				"err", err, "chat", chatID, "user", userID)
		}
		return nil
	}
	if !b.bindReplyGreeting(ctx, next, msgID, b.effectiveStageInterval(s)) {
		b.deleteReplyAnchor(ctx, chatID, userID, msgID)
		b.disarmReplyWait(ctx, chatID, userID, next)
		return nil
	}
	return next
}

// deleteReplyAnchor удаляет только карточку завершившейся стадии.
func (b *Bot) deleteReplyAnchor(ctx context.Context, chatID, userID int64, msgID int) {
	if msgID <= 0 {
		return
	}
	if err := b.db.DeleteGreetingIfMsg(ctx, chatID, userID, msgID); err != nil {
		b.log.Warn("forget reply anchor", "err", err, "chat", chatID, "user", userID, "msg", msgID)
	}
	b.deleteCheckMessage(ctx, chatID, userID, msgID, 0, "delete reply anchor")
}
