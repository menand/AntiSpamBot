package bot

import (
	"context"
	"fmt"
	"html"
	"strconv"
	"strings"

	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/captcha"
	"github.com/menand/AntiSpamBot/internal/storage"
)

func (b *Bot) handleMenuCallback(ctx *th.Context, query telego.CallbackQuery) error {
	if query.Message == nil || !isOwnPrivateChat(query.Message.GetChat(), query.From.ID) {
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
		return nil
	}
	// Ветка eph отвечает на callback САМА (единственный answer с текстом
	// предупреждения при первом включении): повторный answer по тому же ID
	// Telegram отклоняет с QUERY_ID_INVALID, алерт бы молча терялся.
	if !strings.HasPrefix(query.Data, "menu:eph:") {
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
	}

	parts := strings.Split(query.Data, ":")
	if len(parts) < 2 {
		return nil
	}

	// Extended stats: estats:<chatID>:<list>:<page>
	if parts[0] == "estats" && len(parts) == 4 {
		return b.handleExtendedStatsCallback(ctx, query, parts)
	}

	switch parts[1] {
	case "main":
		return b.editWithMenu(ctx, query, b.mainMenuText(query.From.ID), b.mainMenuKeyboard(query.From.ID))
	case "help":
		return b.editWithMenu(ctx, query, helpText, backKeyboard())
	case "add":
		return b.editWithMenu(ctx, query, b.addInstructionsText(), backKeyboard())
	case "chats":
		return b.renderChatsMenu(ctx, query)
	case "aicheck":
		// Диагностика LLM-провайдеров: реальный тестовый запрос каждому.
		// Ключи глобальные (env сервера), поэтому кнопка только владельцам.
		if !b.isOwner(query.From.ID) {
			return nil
		}
		// «⏳…» рисуем прямо в нажатом сообщении, а не отдельным: результаты
		// проверок больше не копятся стопкой, runAICheck отредактирует это же
		// сообщение итогом с кнопкой «Назад». Не вышло отредактировать
		// (сообщения уже нет?) — как раньше, шлём новое.
		aiChatID := query.Message.GetChat().ID
		aiMsgID := query.Message.GetMessageID()
		if _, err := b.api.EditMessageText(ctx, &telego.EditMessageTextParams{
			ChatID:      tu.ID(aiChatID),
			MessageID:   aiMsgID,
			Text:        "⏳ Проверяю ИИ-провайдеров…",
			ReplyMarkup: backKeyboard(),
		}); err != nil {
			if isNotModified(err) {
				// Гонка двойного тапа: плейсхолдер уже нарисован другим
				// вызовом этого же колбэка — его проверка уже в полёте,
				// второй раз не запускаем (и стопка не растёт).
				return nil
			}
			// Сообщение старше 48ч или удалено — редактировать нельзя.
			// Новый плейсхолдер шлём экраном panel: он сразу несёт «Назад»
			// и его заменит следующая панель, а не повиснет вечной стопкой
			// (повторные тапы в старом меню заменяют его же).
			sent, serr := b.sendScreen(ctx, aiChatID, screenPanel,
				"⏳ Проверяю ИИ-провайдеров…", false, backKeyboard())
			if serr != nil {
				b.log.Warn("send ai check placeholder", "err", serr)
				return nil
			}
			aiMsgID = sent.MessageID
		}
		b.goSafe("runAICheck", func() { b.runAICheck(aiChatID, aiMsgID) })
		return nil
	case "spamnotify":
		// Глобальный (не пер-чатовый) тумблер владельца: слать ли ему в ЛС
		// подозрения на спам и вердикты голосований.
		if !b.isOwner(query.From.ID) {
			return nil
		}
		return b.toggleOwnerSetting(ctx, query, b.db.SpamNotifyEnabled, b.db.SetSpamNotify, "spam_notify")
	case "modnotify":
		// Глобальный тумблер владельца: слать ли ему в ЛС кики/баны
		// (капча, молчание, /kick, /ban, глобальная база) и события 2-го
		// уровня (форвард ответа на приветствие, кик за молчание). Пассов
		// капчи здесь нет — их убрали как шум.
		if !b.isOwner(query.From.ID) {
			return nil
		}
		return b.toggleOwnerSetting(ctx, query, b.db.ModNotifyEnabled, b.db.SetModNotify, "mod_notify")
	case "capnotify":
		// Глобальный тумблер владельца: слать ли ему в ЛС ВСЕ провалы капчи
		// (под общим modnotify провалы приходят только со второй попытки).
		if !b.isOwner(query.From.ID) {
			return nil
		}
		return b.toggleOwnerSetting(ctx, query, b.db.CaptchaNotifyEnabled, b.db.SetCaptchaNotify, "captcha_notify")
	case "dreport":
		// Глобальный тумблер утренней ЛС-сводки за вчера. Единственный
		// не-owner-only пункт главного меню: доступен и админам чатов.
		if !b.canGetDailyReport(query.From.ID) {
			return nil
		}
		return b.toggleOwnerSetting(ctx, query, b.db.DailyReportEnabled, b.db.SetDailyReport, "daily_report")
	case "vernotify":
		// Индивидуальный OPT-OUT ЛС «бот обновлён» (дефолт ВКЛ) — доступен,
		// как и dreport, владельцу и админам чатов.
		if !b.canGetDailyReport(query.From.ID) {
			return nil
		}
		return b.toggleOwnerSetting(ctx, query, b.db.VersionNotifyEnabled, b.db.SetVersionNotify, "version_notify")
	case "logs":
		if !b.isOwner(query.From.ID) {
			return nil
		}
		// Переиспользуем командный хендлер — он принимает Message; синтезируем
		// его из необходимого (from/chat). Проще, чем дублировать логику здесь.
		synthetic := telego.Message{
			From: &query.From,
			Chat: query.Message.GetChat(),
		}
		return b.handleLogsCommand(ctx, synthetic)
	}
	return b.handleChatMenuCallback(ctx, query, parts)
}

func (b *Bot) handleChatMenuCallback(ctx *th.Context, query telego.CallbackQuery, parts []string) error {
	switch parts[1] {
	case "stats":
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 4)
		if !ok {
			return nil
		}
		p := parsePeriod(parts[3])
		// Запоминаем выбор: список чатов и «⬅️ К статистике» откроются с ним же.
		if err := b.db.SetLastStatsPeriod(b.runCtx, query.From.ID, string(p)); err != nil {
			b.log.Warn("set last stats period", "err", err)
		}
		return b.renderChatStats(ctx, query, chatID, p)
	case "settings":
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 3)
		if !ok {
			return nil
		}
		return b.renderChatSettings(ctx, query, chatID)
	case "gr", "rpl":
		// Легаси-тумблеры «Приветствие» / «Ждать ответ» со старых клавиатур:
		// в новой модели режим один и живёт в подэкране «После капчи», поэтому
		// кнопка ничего не переключает, а просто перерисовывает настройки —
		// админ видит актуальный режим и вход в подэкран.
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 3)
		if !ok {
			return nil
		}
		return b.renderChatSettings(ctx, query, chatID)
	case "welcome":
		// Подэкран «После капчи»: выбор режима + правка текста.
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 3)
		if !ok {
			return nil
		}
		return b.renderWelcomeMenu(ctx, query, chatID)
	case "wset":
		// Выбор режима «после капчи»: none | greet | reply.
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 4)
		if !ok {
			return nil
		}
		mode := welcomeMode(parts[3])
		// Подделанный callback не должен записать произвольную строку: пишем
		// только константы, остальное тихо игнорируем (как битые пресеты).
		if mode != welcomeNone && mode != welcomeGreet && mode != welcomeReply {
			return nil
		}
		if err := b.db.SetWelcomeMode(b.runCtx, chatID, string(mode)); err != nil {
			b.log.Warn("set welcome_mode", "err", err, "chat", chatID)
			// Режим не записался — живое требование не снимаем (оно всё ещё
			// обещано) и показываем старое состояние.
			return b.renderWelcomeMenu(ctx, query, chatID)
		}
		// Уход из «с ответом» снимает живые серии: требование больше не
		// обещано, и молчание не должно докарать киком — та же дисциплина,
		// что у /mute (см. disarmReplyWaits). Страховка на крэш в этом окне
		// — проверка режима в restorePendingReplies.
		if mode != welcomeReply {
			b.disarmReplyWaits(chatID)
		}
		return b.renderWelcomeMenu(ctx, query, chatID)
	case "grtxt", "wtxt":
		// Флоу «пришли мне новый текст»: род (приветствие или проверка)
		// берётся из ТЕКУЩЕГО режима чата. grtxt — легаси-кнопка со старых
		// клавиатур, обрабатывается тем же путём (контекстно по режиму).
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 3)
		if !ok {
			return nil
		}
		return b.startWelcomeTextInput(ctx, query, chatID)
	case "max":
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 4)
		if !ok {
			return nil
		}
		v, err := strconv.Atoi(parts[3])
		// Границы диапазонов здесь и ниже — защита от бессмысленных значений
		// из подделанного callback data; штатные пресеты всегда внутри.
		if err != nil || v < 1 || v > 100 {
			return nil //nolint:nilerr // intentional: invalid preset value
		}
		if err := b.db.SetMaxAttempts(b.runCtx, chatID, &v); err != nil {
			b.log.Warn("set max_attempts", "err", err)
		}
		return b.renderChatSettings(ctx, query, chatID)
	case "tmo":
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 4)
		if !ok {
			return nil
		}
		v, err := strconv.Atoi(parts[3])
		// < 1 мин человек не успеет физически, > 10 мин — капча теряет смысл.
		if err != nil || v < 1 || v > 10 {
			return nil //nolint:nilerr // intentional: invalid preset value
		}
		if err := b.db.SetCaptchaIntervalMin(b.runCtx, chatID, &v); err != nil {
			b.log.Warn("set captcha_interval_minutes", "err", err)
		}
		return b.renderChatSettings(ctx, query, chatID)
	case "daily":
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 3)
		if !ok {
			return nil
		}
		return b.toggleChatSetting(ctx, query, chatID,
			func(s storage.ChatSettings) bool { return s.DailyStatsEnabled },
			b.db.SetDailyStatsEnabled, "daily_stats_enabled")
	case "eph":
		// Тоггл эфемерных служебных сообщений (капча и ответы мод-команд).
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 3)
		if !ok {
			// Entry-answer для этого префикса пропущен (см. шапку хендлера) —
			// без явного ack'а у не-админа/битой кнопки останется спиннер.
			_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
			return nil
		}
		// Предыдущее состояние снимается ПОД мьютексом тоггла (после
		// успешной записи): чтение снаружи гонялось бы с параллельным
		// переключением и на сбое БД показывало бы «первое включение» ложно.
		var wasOn bool
		err := b.toggleChatSetting(ctx, query, chatID,
			func(s storage.ChatSettings) bool { return s.EphemeralEnabled },
			b.db.SetEphemeralEnabled, "ephemeral_enabled",
			func(prev bool) { wasOn = prev })
		if err == nil {
			alert := ""
			if !wasOn {
				// Первое включение: настройки описывают механику, но не
				// принятые trade-offs — доводим их до включающего.
				alert = "Если участник не в сети, он может пропустить капчу и напоминания. Админы не увидят кнопку «Впустить»."
			}
			_ = b.api.AnswerCallbackQuery(ctx,
				tu.CallbackQuery(query.ID).WithText(alert))
		}
		return err
	case "qr":
		// Тоггл карантина новичков («только текст, без ссылок и пересылок»).
		// Выключение отпускает всех активных карантинных юзеров: Telegram
		// держит рестрикт до старого until_date, и иначе лимит пережил бы
		// выключение до конца срока.
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 3)
		if !ok {
			return nil
		}
		return b.toggleChatSetting(ctx, query, chatID,
			func(s storage.ChatSettings) bool { return s.QuarantineEnabled },
			b.db.SetQuarantineEnabled, "quarantine_enabled",
			func(prev bool) {
				if prev {
					b.goSafe("quarantineReleaseChat", func() { b.quarantineReleaseChat(chatID) })
				}
			})
	case "qper":
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 4)
		if !ok {
			return nil
		}
		v, err := strconv.Atoi(parts[3])
		// Допустимы только штатные пресеты длительности карантина
		// (час/день/неделя) — подделанный callback не должен записать
		// произвольное число часов.
		if err != nil || (v != 1 && v != 24 && v != 168) {
			return nil //nolint:nilerr // intentional: invalid preset value
		}
		if err := b.db.SetQuarantineHours(b.runCtx, chatID, &v); err != nil {
			b.log.Warn("set quarantine_hours", "err", err)
		}
		return b.renderChatSettings(ctx, query, chatID)
	case "sil":
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 3)
		if !ok {
			return nil
		}
		return b.toggleChatSetting(ctx, query, chatID,
			func(s storage.ChatSettings) bool { return s.SilentAnnounceEnabled },
			b.db.SetSilentAnnounceEnabled, "silent_announce_enabled")
	case "fuzzy":
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 3)
		if !ok || len(parts) != 3 {
			return nil
		}
		return b.toggleChatSetting(ctx, query, chatID,
			func(s storage.ChatSettings) bool { return s.FuzzySpamEnabled },
			b.db.SetFuzzySpamEnabled, "fuzzy_spam_enabled")
	case "spam":
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 3)
		if !ok {
			return nil
		}
		// Тоггл read-modify-write, как toggleChatSetting (тот же мьютекс),
		// но с гейтом по наличию LLM-ключа между чтением и записью.
		b.toggleMu.Lock()
		s, err := b.db.GetChatSettings(ctx, chatID)
		if err != nil {
			b.toggleMu.Unlock()
			b.log.Warn("get chat settings", "err", err, "chat", chatID)
			return nil
		}
		if !s.SpamCheckEnabled && !b.spamAIEnabled() {
			b.toggleMu.Unlock()
			// На query уже ответили в начале хендлера — второй Answer (алерт)
			// Telegram отбросил бы молча, поэтому объясняем отбивкой
			// screenNotice: повторное нажатие заменит прошлую отбивку, а
			// сама панель настроек под ней останется на месте.
			_, _ = b.sendScreen(ctx, query.Message.GetChat().ID, screenNotice,
				"⚠️ Чтобы включить ИИ-антиспам, настрой хотя бы одного провайдера из AI_PROVIDER_ORDER на сервере.", false, nil)
			return nil
		}
		if err := b.setSpamCheckEnabled(chatID, !s.SpamCheckEnabled); err != nil {
			b.log.Warn("set spam_check_enabled", "err", err)
		}
		b.toggleMu.Unlock()
		return b.renderChatSettings(ctx, query, chatID)
	case "swl":
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 4)
		if !ok {
			return nil
		}
		v, err := strconv.Atoi(parts[3])
		// > 1000 сообщений до доверия — это уже не «новичок», а вечная слежка.
		if err != nil || v < 1 || v > 1000 {
			return nil //nolint:nilerr // intentional: invalid preset value
		}
		if err := b.db.SetSpamWhitelistMsgs(b.runCtx, chatID, &v); err != nil {
			b.log.Warn("set spam_whitelist_msgs", "err", err)
		}
		return b.renderChatSettings(ctx, query, chatID)
	case "svm":
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 4)
		if !ok {
			return nil
		}
		v, err := strconv.Atoi(parts[3])
		// Перевес > 10 голосов в живом чате не собрать — вердикт бы не выносился.
		if err != nil || v < 1 || v > 10 {
			return nil //nolint:nilerr // intentional: invalid preset value
		}
		if err := b.db.SetSpamVoteMargin(b.runCtx, chatID, &v); err != nil {
			b.log.Warn("set spam_vote_margin", "err", err)
		}
		return b.renderChatSettings(ctx, query, chatID)
	case "hour":
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 4)
		if !ok {
			return nil
		}
		v, err := strconv.Atoi(parts[3])
		if err != nil || v < 0 || v > 23 {
			return nil //nolint:nilerr // intentional: invalid preset value
		}
		if err := b.db.SetDailyStatsHour(b.runCtx, chatID, &v); err != nil {
			b.log.Warn("set daily hour", "err", err)
		}
		return b.renderChatSettings(ctx, query, chatID)
	case "cmode":
		chatID, ok := b.chatCallbackTarget(ctx, query, parts, 4)
		if !ok {
			return nil
		}
		mode := parts[3]
		if mode != string(captcha.ModeCircles) && mode != string(captcha.ModeEmoji) &&
			mode != string(captcha.ModeImage) {
			return nil
		}
		if err := b.db.SetCaptchaMode(b.runCtx, chatID, &mode); err != nil {
			b.log.Warn("set captcha mode", "err", err)
		}
		return b.renderChatSettings(ctx, query, chatID)
	case "leave":
		// «Выйти из чата» из настроек чата: только владелец, только после
		// явного подтверждения (выход необратим без повторного добавления).
		if !b.isOwner(query.From.ID) {
			return nil
		}
		chatID, ok := menuChatID(parts)
		if !ok {
			return nil
		}
		text := fmt.Sprintf(
			"🚪 Выйти из чата «%s»?\n\n"+
				"Я перестану проверять новичков и сообщения, собирать статистику и присылать ежедневные сводки.\n"+
				"Статистика за прошлые периоды останется в архиве.",
			html.EscapeString(b.chatTitle(ctx, chatID)))
		kb := &telego.InlineKeyboardMarkup{InlineKeyboard: [][]telego.InlineKeyboardButton{{
			tu.InlineKeyboardButton("✅ Да, выйти").
				WithCallbackData(fmt.Sprintf("menu:leavec:%d", chatID)),
			tu.InlineKeyboardButton("⬅️ Отмена").
				WithCallbackData(fmt.Sprintf("menu:settings:%d", chatID)),
		}}}
		return b.editWithMenu(ctx, query, text, kb)
	case "leavec":
		if !b.isOwner(query.From.ID) {
			return nil
		}
		chatID, ok := menuChatID(parts)
		if !ok {
			return nil
		}
		return b.leaveChatByOwner(ctx, query, chatID)
	}
	return nil
}

// chatCallbackTarget разбирает callback вида "menu:<key>:<chatID>[:<val>]":
// проверяет длину, парсит chatID и гейтит доступ (canManageChat). ok=false —
// ветка должна молча выйти. Длина проверяется как len(parts) < wantLen, не
// точно: лишние сегменты безвредны (доступ гейтит canManageChat, значения
// валидируются в ветках), а легаси-формат menu:gr:chat:period со старых
// клавиатур продолжает работать.
func (b *Bot) chatCallbackTarget(ctx *th.Context, query telego.CallbackQuery, parts []string, wantLen int) (int64, bool) {
	if len(parts) < wantLen {
		return 0, false
	}
	chatID, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return 0, false
	}
	if !b.canManageChat(ctx, query.From.ID, chatID) {
		return 0, false
	}
	// Не обслуживаемый чат (вне ALLOWED_CHATS / pending / rejected) кнопками
	// не управляется: старые кнопки в ЛС переживают reject и кик бота, а
	// настройки мёртвого чата активировались бы при его возврате.
	if !b.chatServiceable(chatID) {
		return 0, false
	}
	return chatID, true
}

// menuChatID достаёт chatID из "menu:<key>:<chatID>". Доступа НЕ проверяет —
// вызывающая ветка решает сама: leave-ветки требуют isOwner (chatCallbackTarget
// с его canManageChat пропустил бы и админа чата).
func menuChatID(parts []string) (int64, bool) {
	if len(parts) < 3 {
		return 0, false
	}
	chatID, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return 0, false
	}
	return chatID, true
}

// leaveChatByOwner — подтверждённый владельцем выход из чата (menu:leavec).
// Сразу убирает кнопки с экрана подтверждения («Выхожу из чата…») — двойной
// клик по «Да, выйти» защищён leaveInflight. Сам выход — в фоне через
// leaveChatAndCleanup; результат приходит в то же ЛС-сообщение: успех —
// «бот вышел», ошибка — текст с кнопкой «🔁 Повторить».
func (b *Bot) leaveChatByOwner(ctx *th.Context, query telego.CallbackQuery, chatID int64) error {
	b.leaveMu.Lock()
	if b.leaveInflight[chatID] {
		b.leaveMu.Unlock()
		return nil
	}
	b.leaveInflight[chatID] = true
	b.leaveMu.Unlock()
	// Флаг обязан сняться при любом исходе: паника между взводом и запуском
	// фоновой горутины иначе защёлкнула бы его до рестарта процесса, и
	// кнопка выхода молча перестала бы работать.
	launched := false
	defer func() {
		if !launched {
			b.leaveMu.Lock()
			delete(b.leaveInflight, chatID)
			b.leaveMu.Unlock()
		}
	}()

	title := html.EscapeString(b.chatTitle(ctx, chatID))
	dmChat := query.Message.GetChat()
	msgID := query.Message.GetMessageID()

	if _, err := b.api.EditMessageText(ctx, &telego.EditMessageTextParams{
		ChatID:      tu.ID(dmChat.ID),
		MessageID:   msgID,
		Text:        "🚪 Выхожу из чата…",
		ReplyMarkup: emptyKeyboard(),
	}); err != nil && !isNotModified(err) {
		b.log.Warn("edit leave pending", "err", err, "chat", chatID)
	}

	b.leaveChatAndCleanup(chatID, "owner requested leave", func(leaveErr error) {
		text := fmt.Sprintf("🚪 Бот вышел из чата «%s»", title)
		kb := &telego.InlineKeyboardMarkup{InlineKeyboard: [][]telego.InlineKeyboardButton{{
			tu.InlineKeyboardButton("⬅️ Меню").WithCallbackData(cbMain),
		}}}
		if leaveErr != nil {
			text = fmt.Sprintf("⚠️ Не получилось выйти из чата «%s»:\n<code>%s</code>",
				title, html.EscapeString(leaveErr.Error()))
			kb = &telego.InlineKeyboardMarkup{InlineKeyboard: [][]telego.InlineKeyboardButton{
				{
					tu.InlineKeyboardButton("🔁 Повторить").
						WithCallbackData(fmt.Sprintf("menu:leavec:%d", chatID)),
					tu.InlineKeyboardButton("⬅️ Меню").WithCallbackData(cbMain),
				},
			}}
		}
		if _, err := b.api.EditMessageText(b.runCtx, &telego.EditMessageTextParams{
			ChatID:      tu.ID(dmChat.ID),
			MessageID:   msgID,
			Text:        text,
			ParseMode:   telego.ModeHTML,
			ReplyMarkup: kb,
		}); err != nil && !isNotModified(err) {
			b.log.Warn("edit leave result", "err", err, "chat", chatID)
		}
	})
	launched = true
	return nil
}

// toggleChatSetting — общее тело пер-чатовых тогглов настроек: read-modify-write.
// На ошибке ЧТЕНИЯ прерываемся, иначе записали бы инверсию ДЕФОЛТА вместо
// инверсии реального значения. Запись — на runCtx, чтобы она не зависела
// от времени жизни контекста обработчика callback.
func (b *Bot) toggleChatSetting(ctx *th.Context, query telego.CallbackQuery, chatID int64,
	get func(storage.ChatSettings) bool, set func(context.Context, int64, bool) error, what string,
	afterSet ...func(prev bool)) error {
	// Чтение+запись под общим мьютексом: параллельный даблклик иначе дважды
	// прочёл бы одно значение и записал одну инверсию вместо двух. Замок
	// держим ТОЛЬКО на паре DB-вызовов — рендер экрана (сетевой round-trip)
	// после разблокировки, иначе все тогглы всех админов выстроились бы в
	// очередь за чужой отрисовкой.
	b.toggleMu.Lock()
	s, err := b.db.GetChatSettings(ctx, chatID)
	if err != nil {
		b.toggleMu.Unlock()
		b.log.Warn("get chat settings", "err", err, "chat", chatID)
		return nil
	}
	prev := get(s)
	if err := set(b.runCtx, chatID, !prev); err != nil {
		b.log.Warn("set "+what, "err", err, "chat", chatID)
		b.toggleMu.Unlock()
		return b.renderChatSettings(ctx, query, chatID)
	}
	b.toggleMu.Unlock()
	// Колбэкам отдаём значение ДО инверсии — уже после успешной записи и
	// снятия замка (например, «это было первое включение?» для алертов).
	// ТОЛЬКО на успехе: afterSet может дорого стоить (release всех карантинов
	// при выключении) и не должен срабатывать по несосоявшейся записи.
	for _, cb := range afterSet {
		cb(prev)
	}
	return b.renderChatSettings(ctx, query, chatID)
}

// toggleOwnerSetting — общее тело глобальных ЛС-тогглов главного меню
// (spamnotify/modnotify/capnotify/dreport). Гейт доступа остаётся в ветке —
// он у них разный (isOwner / canGetDailyReport). Запись — на runCtx, как у
// toggleChatSetting.
func (b *Bot) toggleOwnerSetting(ctx *th.Context, query telego.CallbackQuery,
	enabled func(context.Context, int64) (bool, error), set func(context.Context, int64, bool) error, what string) error {
	// Тот же мьютекс, что у toggleChatSetting: параллельные клики по
	// глобальным тогглам главного меню. Критическая секция — только пара
	// DB-вызовов; edit меню после разблокировки.
	b.toggleMu.Lock()
	on, err := enabled(ctx, query.From.ID)
	if err != nil {
		b.toggleMu.Unlock()
		b.log.Warn("get "+what, "err", err, "user", query.From.ID)
		return nil
	}
	if err := set(b.runCtx, query.From.ID, !on); err != nil {
		b.toggleMu.Unlock()
		b.log.Warn("set "+what, "err", err, "user", query.From.ID)
		return nil
	}
	b.toggleMu.Unlock()
	return b.editWithMenu(ctx, query, b.mainMenuText(query.From.ID), b.mainMenuKeyboard(query.From.ID))
}
