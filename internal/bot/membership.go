package bot

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"
	th "github.com/mymmrac/telego/telegohandler"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/captcha"
	"github.com/menand/AntiSpamBot/internal/storage"
)

// telegramServiceUserID — псевдо-юзер «Telegram» (не помечен как бот),
// авторствующий автофорварды привязанного канала и прочие сервисные посты.
const telegramServiceUserID = 777000

// groupAnonymousBotID — Telegram-бот, от имени которого пишут анонимные
// админы; его From в chat_member означает руку человека, не автоматику.
const groupAnonymousBotID int64 = 1087968824

// channelBotID — подставной отправитель сообщений от имени канала (Channel_Bot).
const channelBotID int64 = 136817688

// Сохраняем действие добавившего, а не того, кто позже выдал боту права.
func (b *Bot) recordBotAddition(chatID int64, bot telego.User, date int64, actor *telego.User) error {
	if !b.rememberChatBot(bot) || date <= 0 {
		return nil
	}
	var by int64
	if actor != nil && actor.ID != bot.ID && isParticipantID(actor.ID) {
		by = actor.ID
		b.rememberUser(b.runCtx, storage.UserInfo{
			UserID: by, FirstName: actor.FirstName, LastName: actor.LastName, Username: actor.Username,
		})
	}
	return b.db.RecordBotAddition(b.runCtx, chatID, bot.ID, date, by)
}

func (b *Bot) recordBotJoinMessage(chatID int64, m *telego.Message, bot telego.User) error {
	if m.Chat.ID != 0 && m.Chat.ID != chatID {
		return nil
	}
	actor := m.From
	if m.SenderChat != nil {
		actor = nil
	}
	return b.recordBotAddition(chatID, bot, m.Date, actor)
}

func (b *Bot) handleChatMember(ctx *th.Context, update telego.Update) error {
	upd := update.ChatMember
	if upd == nil {
		return nil
	}

	oldStatus := upd.OldChatMember.MemberStatus()
	newStatus := upd.NewChatMember.MemberStatus()
	user := upd.NewChatMember.MemberUser()

	b.log.Info("chat_member event",
		"chat", upd.Chat.ID,
		"chat_type", upd.Chat.Type,
		"user", user.ID,
		"old", oldStatus,
		"new", newStatus)

	// Любая смена статуса могла дать или отнять админку — кэш для белого
	// списка антиспама и золотого голоса не должен пережить это событие.
	b.invalidateAdminCache(upd.Chat.ID, user.ID)

	if upd.Chat.Type != "group" && upd.Chat.Type != "supergroup" {
		return nil
	}
	// Только подтверждённые владельцем чаты: в pending/rejected никаких капч,
	// прощений и отмен — чат полностью инертен до решения.
	if !b.chatServiceable(upd.Chat.ID) {
		return nil
	}
	if newStatus == "kicked" && (b.me == nil || upd.From.ID != b.me.ID) {
		unlock, err := b.rights.lock(b.runCtx, upd.Chat.ID, user.ID, false)
		if err != nil {
			return err
		}
		err = b.db.RememberNativeBan(b.runCtx, upd.Chat.ID, user.ID, upd.Date)
		unlock()
		if err != nil {
			return err
		}
	}
	if user.IsBot {
		if !upd.OldChatMember.MemberIsMember() && upd.NewChatMember.MemberIsMember() {
			actor := &upd.From
			if upd.InviteLink != nil || upd.ViaJoinRequest || upd.ViaChatFolderInviteLink {
				actor = nil
			}
			return b.recordBotAddition(upd.Chat.ID, user, upd.Date, actor)
		}
		b.rememberChatBot(user)
		return nil
	}
	if b.me != nil && user.ID == b.me.ID {
		return nil
	}

	// Ручной разбан админом (kicked → любой другой статус чужой рукой, но не
	// нашей собственной — кик бота делает ban+unban) прощает спам в этом
	// чате. ДО joined-ветки: kicked→member — это тоже join, и без прощения
	// бот тут же забанил бы участника повторно.
	// Прочие БОТЫ прощения не дарят: их автоматические циклы ban→unban
	// молча снимали бы спам-бан. Исключение — GroupAnonymousBot:
	// его From означает руку человека-анонимного админа.
	if oldStatus == "kicked" && newStatus != "kicked" &&
		upd.From.ID != user.ID && (b.me == nil || upd.From.ID != b.me.ID) &&
		(!upd.From.IsBot || upd.From.ID == groupAnonymousBotID) {
		unlock, err := b.rights.lock(b.runCtx, upd.Chat.ID, user.ID, false)
		if err != nil {
			return err
		}
		err = b.db.PardonSpamInChat(b.runCtx, upd.Chat.ID, user.ID)
		unlock()
		if err != nil {
			return err
		}
		b.log.Info("spam ban forgiven in chat — admin unbanned manually",
			"chat", upd.Chat.ID, "user", user.ID, "by", upd.From.ID)
	}

	// Промоушен снимает карантин: серверный текст-рестрикт для админов
	// Telegram поднимает сам, а оставлять продвигаемого в зеркале цензора и
	// БД нельзя — цензор продолжил бы чистить его сообщения. release() здесь
	// не навредит: вернуть дефолтные права чата свежеиспечённому админу так же
	// безопасно, как их не трогать. Стоит ПОСЛЕ хука прощения: промоушен
	// разбаненного спамера (kicked → administrator) должен успеть и простить
	// глобальный флаг, и снять карантин.
	if newStatus == "administrator" {
		// Промоушен — терминал и для активных проверок: серия капчи или
		// reply-wait не должна досчитать до наказания свежего админа
		// (бэкстоп punishAttempt перепроверяет статус, но только в самом
		// конце серии — эта ветка гасит её сразу), а персистентные строки —
		// воскрешать кик на каждом рестарте. Наказания не было — ни провал,
		// ни kick/ban не пишем; воронку закрываем пассом, иначе юзер навсегда
		// завис бы в «В процессе» (канон /mute и unmod).
		ctx, cancel := b.liveCtx()
		defer cancel()
		unlock, err := b.rights.lock(ctx, upd.Chat.ID, user.ID, false)
		if err != nil {
			return err
		}
		defer unlock()
		if err := b.checkManualMute(ctx, upd.Chat.ID, user.ID); err != nil {
			return nil
		}
		_, _ = b.releaseQuarantineLocked(ctx, upd.Chat.ID, user.ID)
		if p, ok := b.store.Take(upd.Chat.ID, user.ID); ok {
			p.Cancel()
			// Серверный release ДО удаления строки: обрыв в этом окне
			// оставит строку — рестарт перевзведёт серию, а бэкстоп хвоста
			// повторит release; обратный порядок нёс бы мьют без единой
			// ссылки — закрыть его после рестарта было бы нечем. Рестрикт
			// без until_date иначе пережил бы промоушен и всплыл бы после
			// разжалования. Для админа release безвреден (прецедент
			// карантина строкой выше).
			b.releaseOnAbort(ctx, upd.Chat.ID, user.ID)
			if err := b.db.DeletePendingIfMsg(ctx, upd.Chat.ID, user.ID,
				p.MessageID, p.EphemeralID); err != nil {
				b.log.Warn("delete pending of promoted admin", "err", err,
					"chat", upd.Chat.ID, "user", user.ID)
			}
			b.deleteCheckMessage(ctx, upd.Chat.ID, p.UserID, p.MessageID, p.EphemeralID, "delete captcha of promoted admin")
			if err := b.db.RecordEvent(ctx, upd.Chat.ID, user.ID,
				storage.EventPass, time.Now(), ""); err != nil {
				b.log.Warn("record pass event (promoted mid-captcha)", "err", err,
					"chat", upd.Chat.ID, "user", user.ID)
			}
		}
		if b.cancelReplyWait(upd.Chat.ID, user.ID) {
			if err := b.db.RecordEvent(ctx, upd.Chat.ID, user.ID,
				storage.EventPass, time.Now(), ""); err != nil {
				b.log.Warn("record pass event (promoted mid-reply-wait)", "err", err,
					"chat", upd.Chat.ID, "user", user.ID)
			}
		}
		return nil
	}

	joined := !upd.OldChatMember.MemberIsMember() && upd.NewChatMember.MemberIsMember() &&
		(newStatus == "member" || newStatus == "restricted")
	if joined {
		// chat_member-апдейты не несут информации о топике; капча уйдёт в General (0).
		b.onUserJoined(upd.Chat, user, 0)
		return nil
	}

	// Юзер вышел (или его убрал админ), пока капча была активна: тихо
	// отменяем её. Проверку он не провалил — событие kick здесь исказило бы
	// статистику провалов, а наш собственный кик после провала не задет
	// (вызывающие onFail всегда забирают pending через Take ДО кика, так что
	// для них этот lookup промахнётся).
	if !upd.NewChatMember.MemberIsMember() {
		// Свои события (fail-кик капчи, вердикт антиспама, captchaStageLoop,
		// кросс-бан banEverywhere в ДРУГОМ чате) уже записали своё — лево-ветка
		// не пишет поверх них НИЧЕГО. Но чистку состояния (pending/reply/таймер)
		// она выполняет и для своих: инициатор мог погасить капчу только в
		// своём чате (cancelCaptchaSilent), а сиротский таймаут в чужом чате
		// поднял бы кросс-бан через unban-половину kick'а.
		botOrigin := b.me != nil && upd.From.ID == b.me.ID
		if !botOrigin {
			b.retireDeferredOnDeparture(upd.Chat.ID, user.ID)
		}
		// Новый вход может прийти в той же пачке. До последнего удаления
		// не даём runCaptcha выдать карточку с тем же эфемерным ID.
		p, _ := b.store.Get(upd.Chat.ID, user.ID)
		if p != nil {
			unlock, err := b.rights.lock(b.runCtx, upd.Chat.ID, user.ID, false)
			if err != nil {
				return err
			}
			defer unlock()
			p, _ = b.store.TakeMatch(upd.Chat.ID, user.ID, func(live *captcha.Pending) bool { return live == p })
		}
		if p != nil {
			p.Cancel()
			if err := b.db.DeletePending(b.runCtx, upd.Chat.ID, user.ID); err != nil {
				b.log.Warn("delete pending of departed user", "err", err,
					"chat", upd.Chat.ID, "user", user.ID)
			}
			b.deleteCheckMessage(b.runCtx, upd.Chat.ID, p.UserID, p.MessageID, p.EphemeralID, "delete captcha after user left")
			// Не пасс и не провал — отдельный счётчик, чтобы воронка в
			// статистике сходилась (иначе такие юзеры навсегда в «В процессе»).
			if !botOrigin {
				if err := b.db.RecordEvent(b.runCtx, upd.Chat.ID, user.ID, storage.EventLeft, time.Now(), ""); err != nil {
					b.log.Warn("record left event", "err", err)
				}
			}
			b.log.Info("captcha cancelled — user left mid-captcha",
				"chat", upd.Chat.ID, "user", user.ID, "bot_origin", botOrigin)
		}
		// Ожидание «ответь на приветствие» тоже снимается тихо: ушедшему
		// (или забаненному вердиктом/командой) кик за молчание не грозит.
		// Любой ЧУЖОЙ уход (left или kicked) закрывает воронку событием:
		// при reply-check «прошёл» ещё не записан, и без left юзер навсегда
		// висел бы в «В процессе» — ручной кик админа из клиента не пишет
		// ничего сам. Свои события не дублируем: бот-инициаторы (бот-кик,
		// replyWaitLoop, /kick, /ban, вердикт антиспама) уже записали
		// своё (botOrigin), а их Take снимает ожидание до нашей ветки.
		if wait := b.cancelReplyWaitIf(upd.Chat.ID, user.ID, nil); wait != nil {
			ctx, cancel := b.liveCtx()
			defer cancel()
			if !botOrigin {
				b.recordLeftEvent(ctx, upd.Chat.ID, user.ID, "left during reply wait")
			}
			b.deleteReplyAnchor(ctx, upd.Chat.ID, user.ID, wait.GreetingMsgID)
		}
	}
	return nil
}

// handleMyChatMember отслеживает собственное членство бота в чатах. При
// уходе (добровольном или кике) чат выбрасывается из реестра, а его активные
// капчи отменяются — иначе их таймауты стреляли бы kick/ban-вызовами в чате,
// где бота уже нет. Историческая статистика остаётся как архив. При
// добавлении/повышении — регистрирует чат и говорит админам, каких прав не
// хватает, вместо молчаливых отказов потом. НОВЫЙ чат (нет строки в реестре),
// добавленный НЕ владельцем, помечается pending и ждёт решения владельца:
// до него бот в чате инертен (см. approval.go).
func (b *Bot) handleMyChatMember(ctx *th.Context, update telego.Update) error {
	upd := update.MyChatMember
	if upd == nil {
		return nil
	}
	oldStatus := upd.OldChatMember.MemberStatus()
	newStatus := upd.NewChatMember.MemberStatus()
	b.log.Info("my_chat_member event",
		"chat", upd.Chat.ID,
		"chat_type", upd.Chat.Type,
		"old", oldStatus, "new", newStatus)

	// Любая смена нашего статуса инвалидирует кэш «бот сам админ»: понижение
	// administrator→member проходит мимо веток ниже, а от этого флага зависит
	// cache-fallback золотого голоса (isGoldenVoice) — устаревший позитив
	// дарил бы золотой голос по чужому кэшу до 6 часов.
	if b.me != nil {
		b.invalidateAdminCache(upd.Chat.ID, b.me.ID)
	}

	if newStatus == "left" || newStatus == "kicked" {
		return b.dropChat(b.runCtx, upd.Chat.ID, "bot left/kicked")
	}

	if upd.Chat.Type != "group" && upd.Chat.Type != "supergroup" {
		return nil
	}
	if !b.chatAllowed(upd.Chat.ID) {
		b.log.Info("chat not in ALLOWED_CHATS, ignoring",
			"chat", upd.Chat.ID, "title", upd.Chat.Title)
		return nil
	}
	info := storage.ChatInfo{
		ChatID:   upd.Chat.ID,
		Title:    upd.Chat.Title,
		Type:     upd.Chat.Type,
		Username: upd.Chat.Username,
	}
	status, exists, err := b.db.GetChatApproval(b.runCtx, upd.Chat.ID)
	if err != nil {
		// Fail-closed: чат, чей статус не смогли прочитать, не обслуживаем и
		// не спрашиваем повторно — строка останется прежней, следующий
		// my_chat_member попробует снова.
		b.log.Warn("get chat approval", "err", err, "chat", upd.Chat.ID)
		return nil
	}
	switch {
	case !exists:
		// Новый чат. Добавил сам владелец — его действие и есть согласие:
		// апрувим без переспроса. Иначе — спрашиваем владельцев ЛС.
		if b.isOwner(upd.From.ID) {
			b.approveChatByOwner(upd, info, "новый чат")
			return nil
		}
		b.askOwnerApproval(upd)
		return nil
	case status == storage.ChatApproved:
		// Существующий/повторно подтверждённый чат: как раньше.
		b.setApprovalCache(upd.Chat.ID, true)
		b.rememberChat(b.runCtx, info)
		b.markBotAddedAt(upd.Chat.ID)
		b.checkAdminRights(upd)
		return nil
	case status == storage.ChatPending:
		// Уже спросили — ждём решения владельца. Без повторного ЛС и без
		// подсказки по правам (любая активность в pending запрещена).
		b.setApprovalCache(upd.Chat.ID, false)
		b.rememberChat(b.runCtx, info)
		b.markBotAddedAt(upd.Chat.ID)
		return nil
	default:
		// rejected при живом боте в чате: «Нет» владельца прозвучало, а leave
		// не прошёл — либо бота выгнали и ДОБАВИЛИ ЗАНОВО (строка реестра
		// переживает удаление). Раньше ветка молча кешировала false: чат навсегда
		// оставался инертным без единого объяснения, а восстановить его можно
		// было только неуничтоженной кнопкой в ЛС владельца. Даём второй раунд:
		// владелец сам добавил — его действие и есть согласие; иначе
		// переспрашиваем как новый чат (askOwnerApproval переведёт rejected →
		// pending, разошлёт вопрос и честно скажет в чате, чего мы ждём).
		if b.isOwner(upd.From.ID) {
			b.approveChatByOwner(upd, info, "чат вернулся после rejected")
			return nil
		}
		b.log.Info("rejected chat re-added — re-asking owners", "chat", upd.Chat.ID, "added_by", upd.From.ID)
		b.askOwnerApproval(upd)
		return nil
	}
}

// approveChatByOwner — автоапрув чата, добавленного самим владельцем (его
// действие = согласие). Общая для нового чата и для пере-добавленного после
// rejected; why — причина для лога.
func (b *Bot) approveChatByOwner(upd *telego.ChatMemberUpdated, info storage.ChatInfo, why string) {
	b.log.Info("chat added by owner, auto-approved", "chat", upd.Chat.ID, "why", why)
	if err := b.db.SetChatApproval(b.runCtx, upd.Chat.ID, storage.ChatApproved); err != nil {
		// Статус не записан — чат останется инертным до следующего события,
		// которое повторит попытку (fail-closed по умолчанию).
		b.log.Warn("approve chat added by owner", "err", err, "chat", upd.Chat.ID)
		return
	}
	b.setApprovalCache(upd.Chat.ID, true)
	b.rememberChat(b.runCtx, info)
	b.markBotAddedAt(upd.Chat.ID)
	b.checkAdminRights(upd)
}

// joinedRecently — дедуп-маркер «капча решена только что»: UpsertMember
// пишет joined_at=now при каждом прохождении (onSuccess, trusted-admit).
// Ошибка чтения трактуется как «не недавно» — обычный путь капчи (fail-safe).
func (b *Bot) joinedRecently(ctx context.Context, chatID, userID int64) bool {
	joinedAt, ok, err := b.db.MemberJoinedAt(ctx, chatID, userID)
	return err == nil && ok && time.Since(joinedAt) < time.Minute
}

// markBotAddedAt штампует дату первого появления бота в чате (для /info).
// Вызывается строго ПОСЛЕ rememberChat: строка реестра уже должна существовать,
// иначе write-once UPDATE промахнётся мимо несуществующей строки. Write-once:
// повторные события (повышение, рестарт) дату не сдвигают; для чатов, живших
// до введения колонки, остаётся NULL и /info показывает фолбэк по самому
// раннему событию чата.
func (b *Bot) markBotAddedAt(chatID int64) {
	if err := b.db.SetChatBotAddedAtIfEmpty(b.runCtx, chatID, time.Now()); err != nil {
		b.log.Warn("mark bot added at", "err", err, "chat", chatID)
	}
}

// dropChat убирает чат из реестра DM-меню и отменяет его активные капчи.
// Историческая статистика остаётся как архив. Выселить чат из
// write-through-кэша обязательно: иначе позднейший rememberChat с
// неизменившимся названием пропустит запись в БД и чат никогда не вернётся
// в реестр.
func (b *Bot) dropChat(ctx context.Context, chatID int64, why string) error {
	b.log.Info("dropping chat from registry", "chat", chatID, "reason", why)
	b.setApprovalCache(chatID, false)
	b.store.CancelChatKickoffs(chatID)
	for _, p := range b.store.TakeChat(chatID) {
		p.Cancel()
	}
	for _, p := range b.replies.TakeChat(chatID) {
		p.Cancel()
	}
	b.quar.RemoveChat(chatID)
	// Реестр удаляем последним. До успешной очистки повтор безопасен, доступ закрыт.
	for _, remove := range []func(context.Context, int64) error{
		b.db.DeletePendingChat, b.db.DeleteChatManualMutes, b.db.DeleteChatPunishments,
		b.db.DeleteChatAdmissions, b.db.DeletePendingRepliesChat, b.db.DeleteReplyWatchesChat,
		b.db.DeleteChatSpamVotes, b.db.DeleteChatQuarantine, b.db.DeleteChat,
	} {
		if err := remove(ctx, chatID); err != nil {
			return err
		}
	}
	b.cacheMu.Lock()
	delete(b.chatCache, chatID)
	b.cacheMu.Unlock()
	b.delApprovalCache(chatID)
	return nil
}

// reconcileChats один раз на старте прочёсывает реестр чатов и выбрасывает
// строки чатов, где бота на самом деле нет. Строки переживают членство,
// когда BOT_TOKEN переключили на другого бота (чаты старого остаются в общей
// БД) или когда бота кикнули, пока он лежал — my_chat_member в обоих случаях
// не приходит, и DM-меню вечно показывало бы мёртвые чаты.
func (b *Bot) reconcileChats(ctx context.Context) {
	chats, err := b.db.ListChats(ctx)
	if err != nil {
		b.log.Warn("reconcile chats: list", "err", err)
		return
	}
	for _, c := range chats {
		if !b.chatAllowed(c.ChatID) {
			continue
		}
		m, err := b.api.GetChatMember(ctx, &telego.GetChatMemberParams{
			ChatID: tu.ID(c.ChatID),
			UserID: b.me.ID,
		})
		var apiErr *telegoapi.Error
		if errors.As(err, &apiErr) && apiErr.Parameters != nil && apiErr.Parameters.MigrateToChatID != 0 {
			if err := b.migrateChatState(c.ChatID, apiErr.Parameters.MigrateToChatID); err != nil {
				b.log.Warn("reconcile migrated chat", "err", err, "chat", c.ChatID)
			}
			continue
		}
		if reason, stale := staleChatReason(m, err); stale {
			if err := b.dropChat(ctx, c.ChatID, reason); err != nil {
				b.log.Warn("remove stale chat", "err", err, "chat", c.ChatID)
			}
		} else if err != nil {
			// Транзиентное (сеть, 429, 5xx): строку оставляем, следующий
			// рестарт попробует снова.
			b.log.Warn("reconcile chats: check membership", "err", err, "chat", c.ChatID)
		}
	}
}

// staleChatReason решает, доказывает ли результат getChatMember(self), что
// бота в чате нет. Telegram отвечает 400 «chat not found» на чаты, которых
// этот бот никогда не видел, и 403 «bot was kicked»/«not a member» на
// потерянное членство — оба ответа окончательны. Всё остальное строку
// выбрасывать НЕ должно.
func staleChatReason(m telego.ChatMember, err error) (string, bool) {
	if err != nil {
		var apiErr *telegoapi.Error
		if errors.As(err, &apiErr) {
			desc := strings.ToLower(apiErr.Description)
			if (apiErr.ErrorCode == 400 && desc == "bad request: chat not found") ||
				(apiErr.ErrorCode == 403 && (strings.HasPrefix(desc, "forbidden: bot was kicked") ||
					strings.HasPrefix(desc, "forbidden: bot is not a member"))) {
				return apiErr.Description, true
			}
		}
		return "", false
	}
	if s := m.MemberStatus(); s == "left" || s == "kicked" {
		return "status " + s, true
	}
	return "", false
}

// checkAdminRights постит в чат подсказку по настройке, когда бота добавили
// без нужных прав (restrict + delete), и подтверждение, когда недостающие
// права выдали. Молчит, если с самого начала всё в порядке.
func (b *Bot) checkAdminRights(upd *telego.ChatMemberUpdated) {
	missing := missingRights(upd.NewChatMember)
	if len(missing) > 0 {
		text := "⚠️ Мне не хватает прав, капча работать не будет.\nВыдай мне: " +
			strings.Join(missing, ", ") + "."
		if _, err := b.api.SendMessage(b.runCtx,
			tu.Message(tu.ID(upd.Chat.ID), text)); err != nil {
			b.log.Warn("send missing-rights hint", "err", err, "chat", upd.Chat.ID)
		}
		return
	}
	// Подтверждаем только переход ИЗ сломанного состояния — не на каждое
	// постороннее повышение/изменение прав.
	if len(missingRights(upd.OldChatMember)) > 0 {
		if _, err := b.api.SendMessage(b.runCtx,
			tu.Message(tu.ID(upd.Chat.ID), "✅ Все нужные права на месте — я работаю.")); err != nil {
			b.log.Warn("send rights-ok confirmation", "err", err, "chat", upd.Chat.ID)
		}
	}
}

// missingRights перечисляет человекочитаемые админ-права, которых боту не
// хватает для капчи. Обычному участнику не хватает всего; администратору
// могут не выдать отдельные тумблеры.
func missingRights(m telego.ChatMember) []string {
	switch v := m.(type) {
	case *telego.ChatMemberAdministrator:
		var missing []string
		if !v.CanRestrictMembers {
			missing = append(missing, "«Блокировка пользователей»")
		}
		if !v.CanDeleteMessages {
			missing = append(missing, "«Удаление сообщений»")
		}
		return missing
	case *telego.ChatMemberOwner:
		return nil
	case *telego.ChatMemberMember:
		return []string{"права администратора («Блокировка пользователей», «Удаление сообщений»)"}
	default:
		// Состояния restricted/left/banned обрабатываются в других местах.
		return nil
	}
}

// onUserJoined — общий kickoff для chat_member-событий и сервис-сообщений
// message.new_chat_members. Безопасен при повторных вызовах для одного
// юзера: startCaptcha дедупит через in-memory store, а событие join пишет
// только тот вызов, который реально запустил капчу, — вход, доставленный
// обоими типами апдейтов, попадает в статистику один раз. threadID — топик
// форума, где замечен вход (0 = нет/General).
func (b *Bot) onUserJoined(chat telego.Chat, user telego.User, threadID int) {
	chatID := chat.ID
	b.rememberChat(b.runCtx, storage.ChatInfo{
		ChatID:   chatID,
		Title:    chat.Title,
		Type:     chat.Type,
		Username: chat.Username,
	})
	if err := b.checkManualMute(b.runCtx, chatID, user.ID); err != nil {
		return
	}
	if _, pending, err := b.db.GetPunishment(b.runCtx, chatID, user.ID); err != nil || pending {
		return
	}
	if _, pending, err := b.db.GetPendingAdmission(b.runCtx, chatID, user.ID); err != nil || pending {
		if err != nil {
			b.log.Warn("read pending admission on join", "err", err, "chat", chatID, "user", user.ID)
		}
		return
	}

	// Доверенный (/whitelist): вход без капчи, reply-ожидания и профиль-чека.
	// Проверка ДО глобальной базы спамеров — пер-чатовое доверие админа
	// перекрывает её в этом чате. Ошибка чтения — обычная капча (fail-safe).
	if trusted, err := b.db.IsTrusted(b.runCtx, chatID, user.ID); err == nil && trusted {
		// Дедуп дубль-доставки (chat_member + new_chat_members) — по свежему
		// joined_at от первой доставки. Минутный kickoff-замок, как у
		// banKnownSpammer, здесь нельзя: IsCaptchaActive всё это время удалял
		// бы сообщения только что впущенного. Побочный эффект: повторный вход
		// в течение минуты обходится без второго приветствия и событий — ок.
		if b.joinedRecently(b.runCtx, chatID, user.ID) {
			return
		}
		if !b.store.BeginKickoff(chatID, user.ID) {
			return
		}
		func() {
			// Замок снимается сразу после записи joined_at (дедуп-маркер выше
			// уже перехватывает дубли) и ДО отправки приветствия — окно, где
			// IsCaptchaActive удаляет сообщения юзера, сжимается до пары
			// DB-записей. Defer — страховка от паники до штатного снятия.
			released := false
			defer func() {
				if !released {
					b.store.FinishKickoff(chatID, user.ID)
				}
			}()
			// Ре-чек дедупа УЖЕ под замком: дубль-доставка могла прочитать
			// joined_at ДО нашей записи (свежести ещё не было), а дойти до
			// BeginKickoff — уже после освобождения замка. Без повторной
			// проверки она задвоила бы join+pass и отправила второе
			// приветствие.
			if b.joinedRecently(b.runCtx, chatID, user.ID) {
				b.store.FinishKickoff(chatID, user.ID)
				released = true
				return
			}
			// Имя в кэш до приветствия — путь сообщений его ещё не заполнял.
			b.rememberUser(b.runCtx, storage.UserInfo{
				UserID:    user.ID,
				FirstName: user.FirstName,
				LastName:  user.LastName,
				Username:  user.Username,
			})
			if err := b.db.RecordEvent(b.runCtx, chatID, user.ID, storage.EventJoin, time.Now(), ""); err != nil {
				b.log.Warn("record join event (trusted)", "err", err)
			}
			if err := b.db.RecordEvent(b.runCtx, chatID, user.ID, storage.EventPass, time.Now(), ""); err != nil {
				b.log.Warn("record pass event (trusted)", "err", err)
			}
			if err := b.db.UpsertMember(b.runCtx, chatID, user.ID, time.Now()); err != nil {
				b.log.Warn("upsert trusted member", "err", err)
			}
			b.store.FinishKickoff(chatID, user.ID)
			released = true
			b.log.Info("trusted user admitted without captcha", "chat", chatID, "user", user.ID)
			st := b.chatSettings(b.runCtx, chatID)
			b.maybeSendGreeting(b.runCtx, st, effectiveWelcomeMode(st), chatID, user.ID, threadID)
		}()
		return
	}
	// Известный спамер (вердикт «спам» в любом чате бота): мгновенный бан
	// вместо капчи. BeginKickoff гасит дубль-доставку chat_member +
	// new_chat_members. Обработчик завершается после бана или постановки капчи.
	if banned, err := b.db.IsSpamBannedInChat(b.runCtx, chatID, user.ID); err == nil && banned {
		if !b.store.BeginKickoff(chatID, user.ID) {
			return
		}
		kickoff := b.store.KickoffContext(chatID, user.ID)
		startCaptcha := func() bool {
			// Замок снимается двумя штатными путями ниже (fail — сразу,
			// success — через минуту в AfterFunc). Паника между ними раньше
			// роняла процесс и рестарт чистил in-memory карту; с recover в
			// goSafe не снятый замок жил бы вечно — BeginKickoff навсегда
			// false, и этот спамер в этом чате не получал бы ни бана, ни
			// капчи. Defer-страховка снимает его, если владение не передано.
			handedOff := false
			defer func() {
				if !handedOff {
					b.store.FinishKickoff(chatID, user.ID, kickoff)
				}
			}()
			unlock, err := b.rights.lock(b.runCtx, chatID, user.ID, false)
			if err != nil {
				return false
			}
			defer unlock()
			if kickoff.Err() != nil {
				return false
			}
			if banned, err := b.db.IsSpamBannedInChat(b.runCtx, chatID, user.ID); err != nil || !banned {
				return true
			}
			if err := b.banRevoke(b.runCtx, chatID, user.ID); err != nil {
				// Бан не прошёл (обычно нет прав) — не оставляем спамера
				// без присмотра: обычная капча, как до этой фичи.
				b.log.Warn("ban known spammer on join", "err", err, "chat", chatID, "user", user.ID)
				return true
			}
			b.log.Info("banned known spammer on join", "chat", chatID, "user", user.ID)
			// У спамера мог остаться наблюдаемый ответ с прошлой жизни в
			// чате — revoke его стёр, отчёт должен сказать «бот».
			b.markReplyWatchesDeletedByUser(chatID, user.ID, replyWatchDeletedBySpam)
			if err := b.db.RecordEvent(b.runCtx, chatID, user.ID, storage.EventSpamBan, time.Now(), storage.ReasonGlobal); err != nil {
				b.log.Warn("record spamban event (join)", "err", err)
			}
			b.notifyModAction(chatID, user.ID, storage.EventSpamBan, storage.ReasonGlobal)
			// Замок держим ещё минуту: у капчи роль «маркера после kickoff»
			// играет Pending в store, у бана ничего не остаётся — а дубль
			// new_chat_members может прийти следующим poll'ом и задвоить
			// событие spamban в статистике.
			handedOff = true
			// Голый AfterFunc сознательно вне runCtx: замок должен сняться
			// и после шатдауна/рестарта. Тело завёрнуто в goSafe — паника
			// не должна убивать процесс (recover не пересекает горутины).
			time.AfterFunc(time.Minute, func() {
				b.goSafe("finishKickoffLinger", func() {
					b.store.FinishKickoff(chatID, user.ID, kickoff)
				})
			})
			return false
		}()
		if startCaptcha {
			b.startCaptcha(chatID, user, threadID)
		}
		return
	}
	// Дедуп ПОЗДНЕЙ дубль-доставки: Telegram переигрывает неподтверждённые
	// апдейты после деплоя/разрыва, и повтор мог догнать нас УЖЕ после того,
	// как капча разрешилась и onSuccess записал свежий joined_at. BeginKickoff
	// ниже ловит только живую капчу/inflight — решённую он не видит, и без
	// этой проверки юзера заново замьючило бы серией, а в статистику упал бы
	// второй join и фантомный кик. Тот же bail-out по свежему joined_at, что
	// у trusted-ветки выше; побочный эффект тоже совпадает с ней и принят
	// сознательно: ре-вход в течение минуты после прохождения обходит капчу.
	// Исключение — режим «с ответом»: там молчаливый пропуск оставил бы юзера
	// без перевзведённого ожидания и якоря-приветствия, т.е. допущенным, не
	// выполнив второй шаг проверки, — поэтому в нём едем через обычную капчу
	// (она после успеха переармит reply-wait).
	if b.joinedRecently(b.runCtx, chatID, user.ID) {
		if s := b.chatSettings(b.runCtx, chatID); effectiveWelcomeMode(s) != welcomeReply {
			return
		}
		b.log.Info("recently passed user rejoined with reply-check on — re-running captcha",
			"chat", chatID, "user", user.ID)
	}
	b.startCaptcha(chatID, user, threadID)
}
