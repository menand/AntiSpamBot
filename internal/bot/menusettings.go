package bot

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/captcha"
	"github.com/menand/AntiSpamBot/internal/storage"
)

func (b *Bot) renderChatSettings(ctx *th.Context, query telego.CallbackQuery, chatID int64) error {
	s, err := b.db.GetChatSettings(ctx, chatID)
	if err != nil {
		b.log.Warn("get chat settings", "err", err)
		return nil
	}

	maxAttempts := b.effectiveMaxAttempts(s)
	intervalMin := int(b.effectiveStageInterval(s).Minutes())
	digestHourUTC := b.effectiveDailyHour(s)
	captchaMode := effectiveCaptchaMode(s)
	qrHours := int(b.effectiveQuarantineDuration(s).Hours())
	mode := effectiveWelcomeMode(s)

	// «Текст: свой/стандартный» — по паре, которую читает текущий режим.
	modeTextState := welcomeTextState(s, mode)

	spamWhitelist := effectiveSpamWhitelist(s)
	spamMargin := effectiveSpamVoteMargin(s)
	spamLabel := onOffLabel(s.SpamCheckEnabled)
	if !b.spamAIEnabled() {
		spamLabel = "нет ключа 🔑"
	}

	text := fmt.Sprintf(
		"⚙️ <b>Настройки: %s</b>\n\n"+
			"🧩 Капча: <b>%s</b>\n"+
			"🔄 Попыток до бана: <b>%d</b>\n"+
			"⏱ Интервал напоминаний: <b>%d мин</b> (3 сообщения: капча → напоминание → последнее предупреждение)\n"+
			"✉️ После капчи: <b>%s</b>%s\n"+
			"📊 Ежедневная сводка в чат: <b>%s</b> в <b>%s МСК</b>\n"+
			"😴 Возвращение молчунов: <b>%s</b>\n"+
			"Автобан за похожий спам: <b>%s</b> (точные повторы блокируются всегда)\n"+
			"🤖 ИИ-антиспам: <b>%s</b> (порог доверия — %d %s, перевес — %d %s)\n"+
			"👻 Эфемерные сообщения (капчу и ответы на команды модерации видит только адресат): <b>%s</b>\n"+
			"Если новичок пропустит всю серию, при следующих входах в течение 30 дней капчу увидит весь чат. Неверный ответ оставит капчу приватной.\n"+
			"🧫 Карантин новичков (только текст, без ссылок и пересылок): <b>%s</b> (длительность: <b>%s</b>)",
		b.chatLink(ctx, chatID),
		captchaModeLabel(captchaMode),
		maxAttempts, intervalMin,
		welcomeModeLabel(mode), modeTextState,
		onOffLabel(s.DailyStatsEnabled),
		mskHourLabel(digestHourUTC),
		onOffLabel(s.SilentAnnounceEnabled),
		onOffLabel(s.FuzzySpamEnabled),
		spamLabel, spamWhitelist, pluralRU(spamWhitelist, "сообщение", "сообщения", "сообщений"),
		spamMargin, pluralRU(spamMargin, "голос", "голоса", "голосов"),
		onOffLabel(s.EphemeralEnabled),
		onOffLabel(s.QuarantineEnabled),
		quarantineDurationLabel(qrHours),
	)

	rows := [][]telego.InlineKeyboardButton{
		captchaModeRow(chatID, captchaMode),
		intPresetRow(chatID, "max", maxAttempts, []int{2, 3, 5, 10}, "×"),
		intPresetRow(chatID, "tmo", intervalMin, []int{1, 2, 3}, " мин"),
		// Вход в подэкран «После капчи»: три режима и правка текста не влезают
		// в бюджет ряда, поэтому живут отдельным экраном. Подпись одиночной
		// кнопки: «✉️ После капчи: с ответом» = 25 при бюджете 33.
		{
			tu.InlineKeyboardButton(welcomeEntryLabel(mode)).
				WithCallbackData(fmt.Sprintf("menu:welcome:%d", chatID)),
		},
		{
			tu.InlineKeyboardButton(toggleLabel("📊 Сводка", s.DailyStatsEnabled)).
				WithCallbackData(fmt.Sprintf("menu:daily:%d", chatID)),
		},
	}
	// Часы сводки — только при включённой сводке: выключенную сводку
	// настраивать нечего, экран и так плотный. Сценарий ровно тот же, что
	// у пресетов ИИ-антиспама и карантина ниже.
	//
	// UTC-часы подобраны так, чтобы после сдвига МСК = UTC+3 (его делает
	// mskHourLabel) показываться как 00/04/08/12/16/20 МСК.
	if s.DailyStatsEnabled {
		rows = append(rows, hourPresetRow(chatID, digestHourUTC, []int{21, 1, 5, 9, 13, 17}))
	}
	rows = append(rows,
		[]telego.InlineKeyboardButton{
			// Кнопка теперь одна в ряду (бюджет 33), поэтому полное имя
			// «Возвращение молчунов» влезает с запасом — коротить не надо.
			tu.InlineKeyboardButton(toggleLabel("😴 Возвращение молчунов", s.SilentAnnounceEnabled)).
				WithCallbackData(fmt.Sprintf("menu:sil:%d", chatID)),
		},
	)
	rows = append(rows, []telego.InlineKeyboardButton{
		tu.InlineKeyboardButton(toggleLabel("Автобан за похожий спам", s.FuzzySpamEnabled)).
			WithCallbackData(fmt.Sprintf("menu:fuzzy:%d", chatID)),
	})
	// ИИ-антиспам — отдельной кнопкой (одна в ряду), а его пресеты — СРАЗУ
	// под ней и только при включённой фиче: выключенную фичу настраивать
	// нечего, экран и так плотный.
	rows = append(rows, []telego.InlineKeyboardButton{
		tu.InlineKeyboardButton(toggleLabel("🤖 ИИ-антиспам", s.SpamCheckEnabled)).
			WithCallbackData(fmt.Sprintf("menu:spam:%d", chatID)),
	})
	if s.SpamCheckEnabled {
		rows = append(rows,
			intPresetRow(chatID, "swl", spamWhitelist, []int{5, 10, 20}, " сообщ."),
			intPresetRow(chatID, "svm", spamMargin, []int{2, 3, 5}, " гол."))
	}
	rows = append(rows,
		[]telego.InlineKeyboardButton{
			tu.InlineKeyboardButton(toggleLabel("👻 Эфемерно", s.EphemeralEnabled)).
				WithCallbackData(fmt.Sprintf("menu:eph:%d", chatID)),
		},
		// Карантин — тоже одна в ряду, пресеты длительности идут сразу под
		// ней и только при включённой фиче (сценарий тот же, что у
		// пресетов антиспама).
		[]telego.InlineKeyboardButton{
			tu.InlineKeyboardButton(toggleLabel("🧫 Карантин новичков", s.QuarantineEnabled)).
				WithCallbackData(fmt.Sprintf("menu:qr:%d", chatID)),
		})
	if s.QuarantineEnabled {
		rows = append(rows, quarantineHoursRow(chatID, qrHours))
	}
	// Пресеты секунд ожидания убраны вместе с reply_check_seconds: серия
	// напоминаний живёт на общем с капчей интервале («tmo» выше).
	// «Выйти из чата» — только владелец бота: админам кнопку не показываем
	// (вывести бота из чата может лишь владелец, с подтверждением).
	if b.isOwner(query.From.ID) {
		rows = append(rows, []telego.InlineKeyboardButton{
			tu.InlineKeyboardButton("🚪 Выйти из чата").
				WithCallbackData(fmt.Sprintf("menu:leave:%d", chatID)),
		})
	}
	rows = append(rows, []telego.InlineKeyboardButton{
		tu.InlineKeyboardButton("⬅️ К статистике").
			WithCallbackData(fmt.Sprintf("menu:stats:%d:%s", chatID, b.lastStatsPeriod(ctx, query.From.ID))),
	})
	return b.editWithMenu(ctx, query, text, &telego.InlineKeyboardMarkup{InlineKeyboard: rows})
}

// renderWelcomeMenu — подэкран «После капчи»: выбор режима, контекстная
// правка текста и живой предпросмотр того, что увидит новичок. Читает
// настройки напрямую (не через кэш), ошибка чтения — лучше ничего не
// перерисовывать, чем показать дефолты вместо реального состояния.
func (b *Bot) renderWelcomeMenu(ctx *th.Context, query telego.CallbackQuery, chatID int64) error {
	s, err := b.db.GetChatSettings(ctx, chatID)
	if err != nil {
		b.log.Warn("get chat settings", "err", err, "chat", chatID)
		return nil
	}
	mode := effectiveWelcomeMode(s)
	intervalMin := int(b.effectiveStageInterval(s).Minutes())

	textState := welcomeTextState(s, mode)

	var sb strings.Builder
	sb.WriteString("✉️ <b>После капчи</b>\n\n")
	sb.WriteString("🚫 <b>Ничего</b> — капча пройдена, и всё.\n")
	sb.WriteString("🎉 <b>Приветствие</b> — бот тепло здоровается с новичком.\n")
	fmt.Fprintf(&sb, "⏳ <b>Приветствие с ответом</b> — бот ждёт ответа новичка. Если через %s ответа не будет, бот пришлёт напоминание, а затем последнее предупреждение. Если новичок так и не ответит, бот исключит его из чата.\n\n", minutesAcc(intervalMin))
	fmt.Fprintf(&sb, "Сейчас: <b>%s</b>%s", welcomeModeLabel(mode), textState)
	if mode != welcomeNone {
		// Предпросмотр ровно того, что увидит чат на стадии 1: с строкой-
		// требованием (reply), карантинной сноской и подстановкой {name} —
		// именем самого админа.
		sb.WriteString("\n\nВот что увидит новичок:\n")
		sb.WriteString(welcomeAnchorText(s, mode, 1, intervalMin, b.previewMention(&query.From)))
	}

	rows := welcomeModeButtons(chatID, mode)
	if mode != welcomeNone {
		textBtn := "✏️ Свой текст приветствия"
		if mode == welcomeReply {
			textBtn = "✏️ Свой текст проверки"
		}
		// Кнопка одна в ряду (бюджет 33): «✏️ Свой текст приветствия» = 24.
		rows = append(rows, []telego.InlineKeyboardButton{
			tu.InlineKeyboardButton(textBtn).
				WithCallbackData(fmt.Sprintf("menu:wtxt:%d", chatID)),
		})
	}
	rows = append(rows, []telego.InlineKeyboardButton{
		tu.InlineKeyboardButton("⬅️ Назад к настройкам").
			WithCallbackData(fmt.Sprintf("menu:settings:%d", chatID)),
	})
	return b.editWithMenu(ctx, query, sb.String(), &telego.InlineKeyboardMarkup{InlineKeyboard: rows})
}

// startWelcomeTextInput взводит флоу «пришли мне новый текст» и шлёт промпт.
// Род текста (приветствие или проверка) берётся из ТЕКУЩЕГО режима чата.
func (b *Bot) startWelcomeTextInput(ctx *th.Context, query telego.CallbackQuery, chatID int64) error {
	// Экран настроек: читаем напрямую и прерываемся на ошибке, иначе
	// покажем «стандартный» вместо реально сохранённого текста.
	s, err := b.db.GetChatSettings(ctx, chatID)
	if err != nil {
		b.log.Warn("get chat settings", "err", err, "chat", chatID)
		return nil
	}
	kind := effectiveWelcomeMode(s)
	if kind == welcomeNone {
		// Режим «ничего»: текста нет — свежая клавиатура такой кнопки не
		// рисует; старые/подделанные колбэки просто возвращают в подэкран.
		return b.renderWelcomeMenu(ctx, query, chatID)
	}

	text := b.welcomeInputPromptText(ctx, chatID, s, kind, "")
	sent, serr := b.sendScreen(ctx, query.Message.GetChat().ID, screenPrompt, text, true, nil)
	if serr != nil {
		b.log.Warn("send welcome input prompt", "err", serr, "chat", chatID)
		// На query уже ответили в начале хендлера — второй Answer
		// Telegram отбросил бы молча, поэтому объясняем сообщением (тот же
		// экран флоу: отбивка заменит прошлый промпт, стопки не будет).
		_, _ = b.sendScreen(ctx, query.Message.GetChat().ID, screenPrompt,
			"⚠️ Не получилось отправить запрос — попробуй ещё раз.", false, nil)
		return nil
	}
	// Арм — только после удачных чтения И отправки промпта: упавшая отправка
	// оставила бы взведённый ввод без промпта, и следующее обычное ЛС админа
	// молча стало бы шаблоном. id промпта запоминаем: ответ реплаем на него —
	// штатный текст флоу, а не «устаревшая связка» в мосте DM→чат.
	promptID := 0
	if sent != nil {
		promptID = sent.MessageID
	}
	b.setGreetingInputPending(query.From.ID, chatID, kind, promptID)
	return nil
}

func captchaModeRow(chatID int64, current captcha.Mode) []telego.InlineKeyboardButton {
	opts := []struct {
		mode  captcha.Mode
		label string
	}{
		// Подписи БЕЗ пробела после эмодзи: ряд из 3 кнопок даёт бюджет 10,
		// а «🟢 Кружки» с пробелом = 9 (со «• » = 11) уходило за лимит.
		// Без пробела: 🟢Кружки/🦋Эмодзи = 8 (со «• » = 10 — ровно в лимит),
		// 🖼Фото = 5 (со «• » = 7, запас 3).
		//
		// ВНИМАНИЕ: caption в captchaModeLabel ниже и help-тексты всё ещё
		// говорят «Картинка»/«Кружки» — это осознанное расхождение подписи
		// на кнопке и описания режима в прозе.
		{captcha.ModeCircles, "🟢Кружки"},
		{captcha.ModeEmoji, "🦋Эмодзи"},
		{captcha.ModeImage, "🖼Фото"},
	}
	row := make([]telego.InlineKeyboardButton, 0, len(opts))
	for _, o := range opts {
		label := o.label
		if o.mode == current {
			label = "• " + label
		}
		row = append(row,
			tu.InlineKeyboardButton(label).
				WithCallbackData(fmt.Sprintf("menu:cmode:%d:%s", chatID, o.mode)))
	}
	return row
}

func captchaModeLabel(m captcha.Mode) string {
	switch m {
	case captcha.ModeEmoji:
		return "Эмодзи"
	case captcha.ModeImage:
		return "Картинка"
	case captcha.ModeCircles:
		return "Кружки"
	default:
		return "Кружки"
	}
}

// hourPresetRow рендерит ряд UTC-часов кнопками с подписями в МСК (UTC+3),
// только цифры часа (например «04»). Компактно, чтобы ряд влезал на узких
// клиентах и Telegram не схлопывал кнопки.
func hourPresetRow(chatID int64, currentUTC int, presetsUTC []int) []telego.InlineKeyboardButton {
	row := make([]telego.InlineKeyboardButton, 0, len(presetsUTC))
	for _, utcHour := range presetsUTC {
		msk := (utcHour + storage.MSKOffsetHours) % 24
		label := fmt.Sprintf("%02d", msk)
		if utcHour == currentUTC {
			label = "• " + label
		}
		row = append(row,
			tu.InlineKeyboardButton(label).
				WithCallbackData(fmt.Sprintf("menu:hour:%d:%d", chatID, utcHour)))
	}
	return row
}

// mskHourLabel форматирует UTC-час как «HH:00» по Москве. Используется в
// тексте настроек, где «:00» делает час суток очевидным.
func mskHourLabel(utcHour int) string {
	msk := (utcHour + storage.MSKOffsetHours) % 24
	return fmt.Sprintf("%02d:00", msk)
}

func intPresetRow(chatID int64, key string, current int, presets []int, suffix string) []telego.InlineKeyboardButton {
	row := make([]telego.InlineKeyboardButton, 0, len(presets))
	for _, v := range presets {
		label := strconv.Itoa(v) + suffix
		if v == current {
			// Для «•10 сообщ.» убираем только пробел после маркера.
			if labelWidth("• "+label) > labelBudget(len(presets)) {
				label = "•" + label
			} else {
				label = "• " + label
			}
		}
		row = append(row,
			tu.InlineKeyboardButton(label).
				WithCallbackData(fmt.Sprintf("menu:%s:%d:%d", key, chatID, v)))
	}
	return row
}

func onOffLabel(on bool) string {
	if on {
		return "✅"
	}
	return "❌"
}

// quarantineDurationLabel — человекочитаемая длительность карантина в настройках.
func quarantineDurationLabel(hours int) string {
	switch hours {
	case 1:
		return "1 час"
	case 24:
		return "1 день"
	case 168:
		return "1 неделя"
	default:
		return fmt.Sprintf("%d ч", hours)
	}
}

// quarantineHoursRow — ряд пресетов длительности карантина: час/день/неделя.
func quarantineHoursRow(chatID int64, current int) []telego.InlineKeyboardButton {
	opts := []struct {
		hours int
		label string
	}{
		{1, "1 час"},
		{24, "1 день"},
		{168, "1 неделя"},
	}
	row := make([]telego.InlineKeyboardButton, 0, len(opts))
	for _, o := range opts {
		label := o.label
		if o.hours == current {
			label = "• " + label
		}
		row = append(row,
			tu.InlineKeyboardButton(label).
				WithCallbackData(fmt.Sprintf("menu:qper:%d:%d", chatID, o.hours)))
	}
	return row
}

// toggleLabel — статус ✅/❌ ПЕРВЫМ: на узких экранах Telegram обрезает конец
// подписи, и галка в хвосте терялась бы первой.
func toggleLabel(prefix string, on bool) string {
	return onOffLabel(on) + " " + prefix
}
