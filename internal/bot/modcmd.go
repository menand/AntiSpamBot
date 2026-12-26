package bot

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/storage"
)

const modTargetHint = " Ответь командой на сообщение участника или на моё приветствие для него. " +
	"Можно также указать @username, если я уже видел участника в чате."

// handleKickCommand / handleBanCommand — админские команды модерации в чате.
// /ban банит навсегда, /kick кикает (с возможностью перезайти); обе стирают
// все сообщения цели. Доступ — админ чата (в т.ч. анонимный) или владелец
// бота; самозванцам — punishNonAdmin. В SetMyCommands НЕ регистрируются —
// «/»-меню в группах остаётся пустым, новые кнопки в поле ввода не появляются.
func (b *Bot) handleKickCommand(ctx *th.Context, message telego.Message) error {
	return b.handleModCommand(ctx, message, false)
}

func (b *Bot) handleBanCommand(ctx *th.Context, message telego.Message) error {
	return b.handleModCommand(ctx, message, true)
}

func (b *Bot) handleModCommand(ctx *th.Context, message telego.Message, permanent bool) error {
	chatID, ok := b.modPrologue(ctx, message)
	if !ok {
		return nil
	}
	action, question := "кик", "Не понял, кого кикнуть."
	if permanent {
		action, question = "бан", "Не понял, кого забанить."
	}

	targetID, targetMsgID, ok := b.resolveModTarget(message)
	if !ok {
		b.refuseAndDelete(ctx, message, question+modTargetHint)
		return nil
	}
	if !b.guardModTarget(ctx, message, targetID) {
		return nil
	}

	// Само сообщение-команду убираем для чистоты чата (best effort).
	b.cleanupMessage(b.runCtx, chatID, message.MessageID, "delete mod command")

	// Мутационный хвост — на liveCtx (O1): живой runCtx, пока жив (лестницы
	// retryTG под 429 выжидают retry_after целиком), а после SIGTERM-дренажа
	// хендлеров — свежий detached-бюджет. Без этого сигнал между баном и
	// unban кика оставил бы юзера в перманентном бане без события, а админа —
	// без ответа. Незавершённый кик возобновляется из SQLite.
	mctx, cancelMut := b.liveCtx()
	defer cancelMut()
	unlock, err := b.rights.lock(mctx, chatID, targetID, false)
	if err != nil {
		return err
	}
	defer unlock()
	if err := b.checkManualMute(mctx, chatID, targetID); err != nil {
		b.sendPlainCtx(mctx, chatID, threadOf(message), b.modReceiver(chatID, message), "Я ещё проверяю, действует ли предыдущий мьют. Повтори команду чуть позже.")
		return nil
	}
	reason := storage.ReasonModPrefix + fmt.Sprintf("%d", message.From.ID)
	kind := storage.EventKick
	if permanent {
		kind = storage.EventBan
		if err := b.banRevoke(mctx, chatID, targetID); err != nil {
			b.log.Warn("manual ban failed", "err", err, "chat", chatID, "target", targetID)
			text := "Не получилось — проверь мои права на блокировку."
			if errors.Is(err, errBanUnconfirmed) {
				text = "Telegram не подтвердил результат бана."
			}
			b.sendPlainCtx(mctx, chatID, threadOf(message), b.modReceiver(chatID, message), text)
			return nil
		}
		b.supersedePunishment(mctx, chatID, targetID)
		b.markReplyWatchesDeletedByUser(chatID, targetID, replyWatchDeletedByBan)
		if err := b.db.RecordEvent(mctx, chatID, targetID, kind, time.Now(), reason); err != nil {
			b.log.Warn("record mod event", "err", err, "chat", chatID, "target", targetID)
		}
	} else {
		decision, outcome, err := b.beginPunishment(mctx, chatID, targetID, reason, "", 0)
		if err != nil || outcome != storage.EventKick {
			b.log.Warn("manual kick incomplete", "err", err, "chat", chatID, "target", targetID)
			text := "Кик не выполнен."
			current, pending, readErr := b.db.GetPunishment(mctx, chatID, targetID)
			if readErr != nil {
				text = "Кик не подтверждён. Не удалось проверить, сохранена ли заявка."
			} else if pending && current.Generation == decision.Generation && current.Reason == reason {
				text = "Кик не подтверждён. Бот сверит заявку перед повтором."
			}
			b.sendPlainCtx(mctx, chatID, threadOf(message), b.modReceiver(chatID, message), text)
			return nil
		}
	}
	b.cleanupTargetTraces(chatID, targetID)
	// revoke обычно уже стирает исходное сообщение цели; ручное удаление —
	// страховка на случай, если конкретно оно осталось (тот же приём, что и
	// удаление TargetMsgID в deleteSpamTarget), поэтому ошибку глушим тихо.
	if targetMsgID != 0 {
		b.cleanupMessage(b.runCtx, chatID, targetMsgID, "delete mod target message")
	}

	mention := b.mentionFor(targetID)
	recv := b.modReceiver(chatID, message)
	if permanent {
		b.sendHTMLCtx(mctx, chatID, threadOf(message), recv, "🚫 "+mention+" забанен.")
	} else {
		b.sendHTMLCtx(mctx, chatID, threadOf(message), recv, "👢 "+mention+" кикнут.")
	}
	b.log.Info("mod command", "action", action, "chat", chatID,
		"target", targetID, "by", message.From.ID)
	b.notifyModAction(chatID, targetID, kind, reason)
	return nil
}

// handleMuteCommand — /mute <N[m|h|d]>: рид-онли на срок, цель — реплаем или
// @username (тот же резолв, что у /kick|/ban). Размьючивает сам Telegram по
// until_date — рестарты бота на это не влияют.
func (b *Bot) handleMuteCommand(ctx *th.Context, message telego.Message) error {
	chatID, ok := b.modPrologue(ctx, message)
	if !ok {
		return nil
	}
	// RestrictChatMember работает только в супергруппах — честный отказ
	// вместо «проверь права» после бесполезной лестницы ретраев.
	if message.Chat.Type != "supergroup" {
		b.refuseAndDelete(ctx, message, "Мьют работает только в супергруппах.")
		return nil
	}
	d, ok := parseMuteDuration(message.Text)
	if !ok {
		b.refuseAndDelete(ctx, message,
			"Укажи срок в минутах, часах или днях. Например, /mute 45, /mute 45m, /mute 3h или /mute 5d."+modTargetHint)
		return nil
	}
	targetID, _, ok := b.resolveModTarget(message)
	if !ok {
		b.refuseAndDelete(ctx, message,
			"Не понял, кому запретить писать."+modTargetHint)
		return nil
	}
	if !b.guardModTarget(ctx, message, targetID) {
		return nil
	}

	until := time.Now().Add(d)
	// Мутационный хвост — на liveCtx (O1, как у /kick|/ban): живой runCtx,
	// пока жив, а после SIGTERM-дренажа хендлеров — свежий detached-бюджет;
	// рестрикт, события и ответ админу не должны оборваться на SIGTERM.
	mctx, cancelMut := b.liveCtx()
	defer cancelMut()
	unlock, err := b.rights.lock(mctx, chatID, targetID, true)
	if err != nil {
		return err
	}
	err = func() error {
		defer unlock()
		return b.applyManualMute(mctx, chatID, targetID, message.From.ID, until)
	}()
	b.cleanupMessage(b.runCtx, chatID, message.MessageID, "delete mute command")
	if errors.Is(err, errMuteUnconfirmed) {
		b.log.Warn("mute confirmation pending", "err", err, "chat", chatID, "target", targetID)
		b.sendPlainCtx(mctx, chatID, threadOf(message), b.modReceiver(chatID, message),
			"Срок мьюта сохранён. Я проверю в Telegram, применилось ли ограничение.")
		return nil
	}
	if err != nil {
		b.log.Warn("mute failed", "err", err, "chat", chatID, "target", targetID)
		b.sendPlainCtx(mctx, chatID, threadOf(message), b.modReceiver(chatID, message), "Не получилось — проверь мои права на ограничение участников.")
		// Пока /mute стоял в очереди, допуск мог оставить решение для
		// администратора. После отказа мута оно по-прежнему действует.
		b.goSafe("retryAdmissionAfterMuteFailure", func() {
			if err := b.retryAdmission(b.runCtx, chatID, targetID); err != nil {
				b.log.Warn("retry admission after mute failure", "err", err, "chat", chatID, "target", targetID)
			}
		})
		return nil
	}
	b.sendHTMLCtx(mctx, chatID, threadOf(message), b.modReceiver(chatID, message), "🔇 "+b.mentionFor(targetID)+" не сможет писать в чат "+muteLabel(d)+".")
	b.log.Info("mute command", "chat", chatID, "target", targetID,
		"minutes", int(d.Minutes()), "by", message.From.ID)
	return nil
}

// modPrologue — общие ворота всех админских команд в группе: тип чата,
// chatServiceable, отсев чужих адресатов (/cmd@ДругойБот), доступ. Возвращает
// ok=false, если команду надо проигнорировать или отказ уже отправлен.
func (b *Bot) modPrologue(ctx *th.Context, message telego.Message) (int64, bool) {
	return b.checkModAccess(ctx, message, false)
}

func (b *Bot) checkModAccess(ctx *th.Context, message telego.Message, deleteOnly bool) (int64, bool) {
	if message.Chat.Type != "group" && message.Chat.Type != "supergroup" {
		return 0, false
	}
	chatID := message.Chat.ID
	if !b.chatServiceable(chatID) || message.From == nil {
		return 0, false
	}
	if !b.commandForUs(message.Text) {
		return 0, false
	}
	// От имени самой группы может писать анонимный админ. У канала
	// и других служебных отправителей права выполнять команды нет.
	anonymous := message.SenderChat != nil && message.SenderChat.ID == chatID
	if !anonymous && (message.SenderChat != nil || message.From.IsBot ||
		message.From.ID == telegramServiceUserID || message.IsAutomaticForward) {
		return 0, false
	}
	canRestrict, canDelete, err := b.botModRights(ctx, message.Chat)
	if err != nil {
		if deleteOnly {
			b.deleteFailure(message, "bot_rights", "Не удалось проверить мои права на удаление. Попробуй позже.", err)
		} else {
			telegramErrorLog(b.log, err).Warn("bot moderation rights", "chat", chatID)
		}
		return 0, false
	}
	if !deleteOnly && !canRestrict {
		b.refuseAndDelete(ctx, message, "⚠️ Для модерации мне нужно право «Блокировка пользователей». Включи его в настройках администратора.")
		return 0, false
	}
	if !anonymous {
		admin, verified := b.chatManager(ctx, message.From.ID, chatID)
		if !verified {
			if deleteOnly {
				b.deleteFailure(message, "caller_rights", "Не удалось проверить твои права администратора. Попробуй позже.", nil)
			}
			return 0, false
		}
		if !admin {
			if canRestrict {
				b.punishNonAdmin(ctx, message)
			}
			return 0, false
		}
	}
	if deleteOnly && !canDelete {
		b.deleteFailure(message, "bot_rights", "Мне нужно право «Удаление сообщений». Включи его в настройках администратора.", nil)
		return 0, false
	}
	return chatID, true
}

// commandForUs — false, если команда явно адресована другому боту
// (/mute@ДругойБот): telego CommandEqual сравнивает только имя команды,
// а наказывать юзера за чужую команду нельзя.
func (b *Bot) commandForUs(text string) bool {
	f := strings.Fields(text)
	if len(f) == 0 || b.me == nil {
		return true
	}
	if i := strings.IndexByte(f[0], '@'); i >= 0 {
		return strings.EqualFold(f[0][i+1:], b.me.Username)
	}
	return true
}

// refuseAndDelete — отказ по неразрешённой мод-команде: ответ якорится на
// команду, ПОТОМ команда удаляется (порядок punishNonAdmin) — служебной
// команде нечего висеть в чате, как и на успешных ветках.
func (b *Bot) refuseAndDelete(ctx *th.Context, message telego.Message, text string) {
	b.replyTo(ctx, message, text)
	b.cleanupMessage(b.runCtx, message.Chat.ID, message.MessageID, "delete refused mod command")
}

// Автоматическая мера не должна менять уже действующие ограничения.
func (b *Bot) muteNonAdmin(chatID, userID int64) (bool, error) {
	unlock, err := b.rights.lock(b.runCtx, chatID, userID, false)
	if err != nil {
		return false, err
	}
	defer unlock()
	if err := b.checkManualMute(b.runCtx, chatID, userID); err != nil {
		return false, err
	}
	member, err := b.api.GetChatMember(b.runCtx, &telego.GetChatMemberParams{ChatID: tu.ID(chatID), UserID: userID})
	if err != nil || member.MemberStatus() != telego.MemberStatusMember || b.isOwner(userID) {
		return false, err
	}
	err = b.mute(b.runCtx, chatID, userID, time.Minute)
	return err == nil, err
}

// punishNonAdmin — не-админ дёрнул админскую команду: минутный мьют + ответ +
// удаление самой команды (как на успешных админских ветках — служебной команде
// нечего висеть в чате). Мьют и удаление best-effort: в обычной group рестрикт
// недоступен, без прав не пройдёт — тогда честно отвечаем без обещания мьюта,
// которого не было.
func (b *Bot) punishNonAdmin(ctx *th.Context, message telego.Message) {
	muted, merr := b.muteNonAdmin(message.Chat.ID, message.From.ID)
	if merr != nil {
		telegramErrorLog(b.log, merr).Warn("punish mute failed", "chat", message.Chat.ID)
	}
	// Сначала ответ (пока якорь-сообщение живо), потом удаление команды.
	text := "🙅 Это админская команда, не балуйся."
	if muted {
		text += " Мьют на 1 минуту."
	}
	b.replyTo(ctx, message, text)
	b.cleanupMessage(b.runCtx, message.Chat.ID, message.MessageID, "delete punished command")
	b.log.Info("non-admin punished for mod command", "chat", message.Chat.ID,
		"user", message.From.ID, "muted", muted)
}

// handleGroupHelpCommand — /help в группе: справка о командах, ВСЕГДА
// эфемерно (независимо от ephemeral_enabled — ответ адресован одному юзеру,
// чат не засоряется), сама команда удаляется. Анонимному отправителю
// (From = GroupAnonymousBot) эфемерку не доставить — ему публично, как в
// modReceiver. /help@ДругойБот отсеивает commandForUs. Вызывается из
// handlePrivateStart (общая регистрация /start|/help без chat-предиката).
func (b *Bot) handleGroupHelpCommand(_ *th.Context, message telego.Message) error {
	if message.Chat.Type != "group" && message.Chat.Type != "supergroup" {
		return nil
	}
	chatID := message.Chat.ID
	if !b.chatServiceable(chatID) || message.From == nil || !b.commandForUs(message.Text) {
		return nil
	}
	var recv int64
	if !message.From.IsBot {
		recv = message.From.ID
	}
	b.sendHTML(chatID, threadOf(message), recv, b.groupHelpText())
	b.cleanupMessage(b.runCtx, chatID, message.MessageID, "delete /help command")
	b.log.Info("group help", "chat", chatID, "user", message.From.ID)
	return nil
}

// groupCommandsList — перечень групповых команд; ЕДИНЫЙ источник для
// групповой справки (/help в чате) и полной ЛС-справки (helpText в menu.go) —
// при добавлении команды списки не разъезжаются. Для /spam действует порог
// доверия, а для /info нужны права админа, как и для команд модерации.
const groupCommandsList = "/help — справка по командам\n" +
	"/whatsnew — что нового в боте\n" +
	"/spam — пожаловаться на спам в ответ на сообщение или приветствие. Участники с историей сообщений могут открыть голосование. По жалобе админа или владельца бота я сразу баню спамера.\n" +
	"\nКоманды админов\n" +
	"Ответь командой на сообщение участника или на моё приветствие для него. Можно также указать @username.\n" +
	"/info — посмотреть дату входа, активность и нарушения. Для бота покажу, кто и когда его добавил, если это известно.\n" +
	"/kick — исключить участника и удалить его сообщения. Участник сможет вернуться.\n" +
	"/ban — забанить навсегда и удалить сообщения\n" +
	"/mute 30 | 2h | 3d — запретить писать на 30 минут, 2 часа или 3 дня\n" +
	"/trust — досрочно снять карантин\n" +
	"/del — удалить сообщение, на которое ты отвечаешь\n" +
	"\nВыбери участника из списка или укажи @username.\n" +
	"/unban — снять бан в этом чате\n" +
	"/unmute — снять мьют\n" +
	"/whitelist — разрешить вход без капчи\n" +
	"\nКоманды владельца бота\n" +
	"/fullunban — снять баны во всех чатах бота и удалить участника из базы спамеров\n" +
	"/replywithbot &lt;текст&gt; или /rwb &lt;текст&gt; — ответить на сообщение от имени бота"

func (b *Bot) groupHelpText() string {
	t := "🛡 <b>Команды бота</b>\n\n" + groupCommandsList
	if b.me != nil && b.me.Username != "" {
		t += "\n\nСтатистика и настройки — в ЛС: @" + b.me.Username
	}
	return t
}

// mentionFor — HTML-упоминание юзера по кэшу user_info (или голый ID).
func (b *Bot) mentionFor(targetID int64) string {
	infos, _ := b.db.GetUserInfos(b.runCtx, []int64{targetID})
	return mentionOrID(infos, targetID)
}

// threadOf — топик команды для ответных сообщений (0 — не форум): без него
// подтверждение улетело бы в General вместо топика команды.
func threadOf(message telego.Message) int {
	if message.IsTopicMessage {
		return message.MessageThreadID
	}
	return 0
}

// guardModTarget — общие защиты модкоманд: не сам бот, не вызывающий, не
// другой админ/владелец. false = цель трогать нельзя, отказ уже отправлен.
func (b *Bot) guardModTarget(ctx *th.Context, message telego.Message, targetID int64) bool {
	if b.me != nil && targetID == b.me.ID {
		b.replyTo(ctx, message, "Себя трогать не дам 🙂")
		return false
	}
	if targetID == message.From.ID {
		b.replyTo(ctx, message, "Себя-то за что? 🙂")
		return false
	}
	if !isParticipantID(targetID) {
		b.replyTo(ctx, message, "Это не участник чата — наказать не получится.")
		return false
	}
	admin, verified := b.chatManager(ctx, targetID, message.Chat.ID)
	if !verified {
		b.replyTo(ctx, message, "Не удалось проверить роль участника. Попробуй позже.")
		return false
	}
	if admin {
		b.replyTo(ctx, message, "Это админ — не трону.")
		return false
	}
	return true
}

// parseMuteDuration ищет в тексте команды первый токен вида N, Nm, Nh или Nd
// (голое число — минуты). Кап 365 дней: у Telegram until_date дальше 366 дней
// означает «навсегда», а минимум у нас минута — больше его нижней границы
// в 30 секунд.
func parseMuteDuration(text string) (time.Duration, bool) {
	fields := strings.Fields(text)
	if len(fields) < 2 {
		return 0, false
	}
	for _, f := range fields[1:] { // fields[0] — сама команда
		num, unit := f, "m"
		if last := f[len(f)-1]; last == 'm' || last == 'h' || last == 'd' {
			num, unit = f[:len(f)-1], string(last)
		}
		v, err := strconv.Atoi(num)
		if err != nil || v <= 0 {
			continue
		}
		const capMinutes = 365 * 24 * 60
		if v > capMinutes { // до умножения — защита от overflow
			v = capMinutes
		}
		mins := v
		switch unit {
		case "h":
			mins = v * 60
		case "d":
			mins = v * 60 * 24
		}
		if mins > capMinutes {
			mins = capMinutes
		}
		return time.Duration(mins) * time.Minute, true
	}
	return 0, false
}

// muteLabel — срок для подтверждения «не сможет писать в чат …», винительный падеж
// через pluralRU (как остальные пользовательские строки бота).
func muteLabel(d time.Duration) string {
	day := 24 * time.Hour
	switch {
	case d%day == 0:
		n := int(d / day)
		return fmt.Sprintf("%d %s", n, pluralRU(n, "день", "дня", "дней"))
	case d%time.Hour == 0:
		n := int(d / time.Hour)
		return fmt.Sprintf("%d %s", n, pluralRU(n, "час", "часа", "часов"))
	default:
		n := int(d / time.Minute)
		return fmt.Sprintf("%d %s", n, pluralRU(n, "минуту", "минуты", "минут"))
	}
}

func isParticipantID(id int64) bool {
	return id > 0 && id != telegramServiceUserID && id != groupAnonymousBotID && id != channelBotID
}

// В ручной модерации сторонний бот — такой же участник, как человек.
func (b *Bot) resolveModTarget(message telego.Message) (targetID int64, targetMsgID int, ok bool) {
	return b.resolveTarget(message, true)
}

// resolveTarget вычисляет цель команды по приоритету: text_mention (админ
// выбрал юзера автокомплитом) → @username в аргументе (по нашему кэшу) →
// reply на сообщение цели → reply на приветствие бота о цели.
// targetMsgID — id реплай-сообщения САМОЙ цели (кейс «reply на сообщение
// цели»), нужен как страховка на удаление, если revoke его не стёр. Для
// остальных путей резолва конкретного сообщения нет — 0 (не путать с
// приветствием бота, его чистит cleanupTargetTraces по таблице greetings).
func (b *Bot) resolveTarget(message telego.Message, allowBots bool) (targetID int64, targetMsgID int, ok bool) {
	user, msgID, ok := b.resolveTargetUser(message, allowBots)
	return user.ID, msgID, ok
}

// Карточке /info нужен и тип аккаунта, даже когда getChatMember недоступен.
func (b *Bot) resolveTargetUser(message telego.Message, allowBots bool) (telego.User, int, bool) {
	accept := func(user telego.User) bool {
		if !user.IsBot {
			return isParticipantID(user.ID)
		}
		return allowBots && b.rememberChatBot(user)
	}
	// 1. Явная цель не должна подменяться автором сообщения из реплая.
	for _, e := range message.Entities {
		if e.Type == telego.EntityTypeTextMention {
			if e.User == nil || !accept(*e.User) {
				return telego.User{}, 0, false
			}
			return *e.User, 0, true
		}
	}
	// 2. @username из аргумента команды.
	if uname := firstUsernameArg(message.Text); uname != "" {
		id, ok, err := b.db.UserIDByUsername(b.runCtx, uname)
		if err != nil {
			b.log.Warn("resolve target by username", "err", err, "username", uname)
		}
		if !ok || err != nil {
			return telego.User{}, 0, false
		}
		member, err := b.api.GetChatMember(b.runCtx, &telego.GetChatMemberParams{
			ChatID: tu.ID(message.Chat.ID), UserID: id,
		})
		if err != nil || member == nil {
			return telego.User{}, 0, false
		}
		user := member.MemberUser()
		if user.ID != id || !strings.EqualFold(user.Username, uname) || !accept(user) {
			return telego.User{}, 0, false
		}
		return user, 0, true
	}
	// 3/4. reply: на сообщение цели или на приветствие бота о цели.
	// ForumTopicCreated: в форумах сообщение без явного реплая несёт неявный
	// reply_to_message на корень топика — иначе голая команда в топике молча
	// нацелилась бы на создателя топика.
	if r := message.ReplyToMessage; r != nil && r.ForumTopicCreated == nil {
		if r.IsAutomaticForward || r.LeftChatMember != nil {
			return telego.User{}, 0, false
		}
		if r.SenderChat != nil && (len(r.NewChatMembers) == 0 || r.SenderChat.ID != message.Chat.ID) {
			return telego.User{}, 0, false
		}
		// В сообщении о добавлении бота From — пригласивший, а не цель.
		if added := r.NewChatMembers; len(added) > 0 {
			if len(added) != 1 {
				return telego.User{}, 0, false
			}
			if !added[0].IsBot && (r.From == nil || r.From.ID != added[0].ID) {
				return telego.User{}, 0, false
			}
			if !accept(added[0]) {
				return telego.User{}, 0, false
			}
			return added[0], 0, true
		}
		if b.me != nil && r.From != nil && r.From.ID == b.me.ID {
			// Реплай на наше приветствие — цель по таблице greetings.
			id, ok, err := b.db.GreetingUserByMsg(b.runCtx, message.Chat.ID, r.MessageID)
			if err != nil {
				b.log.Warn("resolve target by greeting", "err", err,
					"chat", message.Chat.ID, "msg", r.MessageID)
			}
			if ok {
				return telego.User{ID: id}, 0, true
			}
			return telego.User{}, 0, false
		}
		if r.From != nil && accept(*r.From) {
			return *r.From, r.MessageID, true
		}
	}
	return telego.User{}, 0, false
}

// firstUsernameArg вытаскивает первый @username из текста команды (без «@»).
func firstUsernameArg(text string) string {
	for _, f := range strings.Fields(text) {
		if strings.HasPrefix(f, "@") && len(f) > 1 {
			return strings.TrimPrefix(f, "@")
		}
	}
	return ""
}

// cleanupTargetTraces сносит наши сообщения о цели и гасит её активные
// проверки: приветствие, плашку голосования, капчу, reply-wait и карантин.
// Капча нужна: /kick по цели с активной капчей иначе дал бы таймауту право
// записать СВОЙ kick/ban поверх только что записанного события команды
// (двойной счёт в воронке). Reply-wait — по той же причине: таймаут серии
// кикнул бы за «молчание» того, кого уже кикнули. Без событий — их пишет
// команда. Чужие сообщения с упоминанием цели удалить нельзя — Bot API не
// ищет по истории, а тексты мы не храним.
func (b *Bot) cleanupTargetTraces(chatID, targetID int64) {
	// Очистка — на liveCtx: при SIGTERM (дренаж уже отменил runCtx) удаление
	// персистентных строк не должно молча пропасть — иначе рестарт воскресит
	// погашенную серию или карантинное зеркало.
	ctx, cancel := b.liveCtx()
	defer cancel()
	b.cancelCaptchaSilent(chatID, targetID)
	b.cancelReplyWait(chatID, targetID)
	// Карантин — та же дисциплина, что у /mute (dropQuarantineState и там):
	// зеркало цензора и строка chat_quarantine не должны переживать
	// наказание — вернувшийся до новой капчи юзер иначе чистится цензором,
	// а накопленные «нарушения» могли бы дать эскалационный мьют поверх
	// уже отработанной команды. Серверный release не нужен: кик снимает
	// рестрикт вместе с членством, забаненному он не мешает.
	b.dropQuarantineState(chatID, targetID)
	if msgID, ok, err := b.db.TakeGreetingMsg(ctx, chatID, targetID); err != nil {
		b.log.Warn("take greeting of moderated user", "err", err, "chat", chatID, "user", targetID)
	} else if ok {
		b.cleanupMessage(ctx, chatID, msgID, "delete greeting of moderated user")
	}
	// botMsgID <= 0 — синтетическая lock-строка репорта (bot_msg_id =
	// -authorID): инвариант проекта — deleteMessage с не-боевым id не вызывать.
	if botMsgID, ok, err := b.db.TakeSpamVoteByAuthor(ctx, chatID, targetID); err != nil {
		b.log.Warn("take vote of moderated user", "err", err, "chat", chatID, "user", targetID)
	} else if ok && botMsgID > 0 {
		b.cleanupMessage(ctx, chatID, botMsgID, "delete vote plashka of moderated user")
	}
}

// modReceiver — получатель эфемерного ответа на команду: id вызвавшего, когда
// в чате включён эфемерный режим; 0 = отвечать публично. Анонимный админ пишет
// от имени GroupAnonymousBot — боту эфемерное не доставить, ему публично.
func (b *Bot) modReceiver(chatID int64, message telego.Message) int64 {
	if message.From == nil || message.From.IsBot {
		return 0
	}
	// liveCtx: настройку читаем из БД/кэша и в модерационных хвостах, которые
	// переживают SIGTERM — на отменённом runCtx чтение молча вернуло бы 0,
	// и админ получил бы публичный ответ вместо эфемерного (читателю чата —
	// лишний шум; гейт эфемерности не про безопасность, но поведение должно
	// быть детерминированным).
	ctx, cancel := b.liveCtx()
	defer cancel()
	if !b.chatSettings(ctx, chatID).EphemeralEnabled {
		return 0
	}
	return message.From.ID
}

// replyTo отвечает реплаем на сообщение-команду (для отказов). При включённом
// эфемерном режиме ответ видит только вызвавший.
func (b *Bot) replyTo(ctx *th.Context, message telego.Message, text string) {
	params := tu.Message(tu.ID(message.Chat.ID), text).
		WithReplyParameters(&telego.ReplyParameters{MessageID: message.MessageID})
	if message.IsTopicMessage {
		params = params.WithMessageThreadID(message.MessageThreadID)
	}
	if recv := b.modReceiver(message.Chat.ID, message); recv != 0 {
		params = params.WithEphemeralMessageParameters(&telego.EphemeralMessageParameters{ReceiverUserID: int(recv)})
	}
	if _, err := b.api.SendMessage(ctx, params); err != nil {
		telegramErrorLog(b.log, err).Warn("reply send", "chat", message.Chat.ID)
	}
}

// sendPlain/sendHTML: receiverID ≠ 0 — эфемерно этому юзеру, 0 — публично.
// Ctx-варианты — для мутационных хвостов на detached-бюджете (O1): ответ
// админу не должен теряться на SIGTERM; обычные версии шлют на b.runCtx.
func (b *Bot) sendPlain(chatID int64, threadID int, receiverID int64, text string) {
	b.sendPlainCtx(b.runCtx, chatID, threadID, receiverID, text)
}

func (b *Bot) sendPlainCtx(ctx context.Context, chatID int64, threadID int, receiverID int64, text string) {
	params := tu.Message(tu.ID(chatID), text)
	if threadID != 0 {
		params = params.WithMessageThreadID(threadID)
	}
	if receiverID != 0 {
		params = params.WithEphemeralMessageParameters(&telego.EphemeralMessageParameters{ReceiverUserID: int(receiverID)})
	}
	if _, err := b.api.SendMessage(ctx, params); err != nil {
		telegramErrorLog(b.log, err).Warn("plain send", "chat", chatID)
	}
}

func (b *Bot) sendHTML(chatID int64, threadID int, receiverID int64, text string) {
	b.sendHTMLCtx(b.runCtx, chatID, threadID, receiverID, text)
}

func (b *Bot) sendHTMLCtx(ctx context.Context, chatID int64, threadID int, receiverID int64, text string) {
	params := tu.Message(tu.ID(chatID), text).WithParseMode(telego.ModeHTML)
	if threadID != 0 {
		params = params.WithMessageThreadID(threadID)
	}
	if receiverID != 0 {
		params = params.WithEphemeralMessageParameters(&telego.EphemeralMessageParameters{ReceiverUserID: int(receiverID)})
	}
	if _, err := b.api.SendMessage(ctx, params); err != nil {
		telegramErrorLog(b.log, err).Warn("html send", "chat", chatID)
	}
}

// notifyModAction определён в notify.go (часть mod-уведомлений).
