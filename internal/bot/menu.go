package bot

import (
	"context"
	"fmt"
	"strings"

	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/storage"
)

// Форматы callback data (все с префиксом "menu:"):
//
//	menu:main               — назад в главное меню
//	menu:help               — справка
//	menu:add                — инструкция «как добавить меня в группу»
//	menu:chats              — список чатов
//	menu:stats:<chat>:<p>   — статистика чата за период p ∈ {day,yesterday,daybefore,week,month,all}
//	menu:welcome:<chat>     — подэкран «После капчи» (режимы + правка текста)
//	menu:wset:<chat>:<mode> — выбор режима после капчи, mode ∈ {none,greet,reply}
//	menu:wtxt:<chat>        — ввод своего текста «после капчи» (род — по режиму)
//	menu:leave:<chat>       — владелец: экран подтверждения выхода из чата
//	menu:leavec:<chat>      — владелец: выход подтверждён, вывести бота из чата
const (
	cbMain  = "menu:main"
	cbHelp  = "menu:help"
	cbAdd   = "menu:add"
	cbChats = "menu:chats"
)

func isOwnPrivateChat(chat telego.Chat, userID int64) bool {
	return userID > 0 && chat.Type == telego.ChatTypePrivate && chat.ID == userID
}

func (b *Bot) mainMenuText(userID int64) string {
	text := "🤖 <b>Меню</b>\n\n" +
		"Я защищаю группы в Telegram от спама. Новичкам показываю капчу. В настройках чата можно выбрать цветные кружки, эмодзи или картинку.\n\n" +
		"Выбери раздел:"
	if b.isOwner(userID) {
		text += "\n\n<i>Ты — владелец бота.</i>"
	}
	return text
}

func (b *Bot) mainMenuKeyboard(userID int64) *telego.InlineKeyboardMarkup {
	rows := [][]telego.InlineKeyboardButton{
		{
			tu.InlineKeyboardButton("📖 Справка").WithCallbackData(cbHelp),
			tu.InlineKeyboardButton("➕ В группу").WithCallbackData(cbAdd),
		},
		{
			tu.InlineKeyboardButton("📊 Мои чаты").WithCallbackData(cbChats),
		},
	}
	if b.isOwner(userID) {
		rows = append(rows, []telego.InlineKeyboardButton{
			tu.InlineKeyboardButton("📄 Прислать лог").WithCallbackData("menu:logs"),
			tu.InlineKeyboardButton("🔌 Проверить ИИ").WithCallbackData("menu:aicheck"),
		})
		notifyOn, err := b.db.SpamNotifyEnabled(b.runCtx, userID)
		if err != nil {
			notifyOn = false // ошибка чтения — показываем «выключено», тумблер починит
		}
		modOn, err := b.db.ModNotifyEnabled(b.runCtx, userID)
		if err != nil {
			modOn = false
		}
		capOn, err := b.db.CaptchaNotifyEnabled(b.runCtx, userID)
		if err != nil {
			capOn = false
		}
		rows = append(rows, []telego.InlineKeyboardButton{ //nolint:gocritic // appendCombine: separate rows, readability priority
			tu.InlineKeyboardButton(toggleLabel("🔔 Уведомления о спаме в ЛС", notifyOn)).
				WithCallbackData("menu:spamnotify"),
		})
		rows = append(rows, []telego.InlineKeyboardButton{
			tu.InlineKeyboardButton(toggleLabel("🛡 Кики, баны и ответы в ЛС", modOn)).
				WithCallbackData("menu:modnotify"),
		})
		rows = append(rows, []telego.InlineKeyboardButton{
			tu.InlineKeyboardButton(toggleLabel("🧩 Капча не пройдена — в ЛС", capOn)).
				WithCallbackData("menu:capnotify"),
		})
	}
	// 📬 Итог дня и 🆕 оповещения о версиях — владельцу и любому админу хотя
	// бы одного известного чата.
	if b.canGetDailyReport(userID) {
		reportOn, err := b.db.DailyReportEnabled(b.runCtx, userID)
		if err != nil {
			reportOn = false
		}
		rows = append(rows, []telego.InlineKeyboardButton{
			tu.InlineKeyboardButton(toggleLabel("📬 Итог дня в ЛС", reportOn)).
				WithCallbackData("menu:dreport"),
		})
		verOn, err := b.db.VersionNotifyEnabled(b.runCtx, userID)
		if err != nil {
			verOn = true // ошибка чтения — показываем дефолт (вкл), тумблер починит
		}
		rows = append(rows, []telego.InlineKeyboardButton{
			tu.InlineKeyboardButton(toggleLabel("🆕 Оповещения о версиях", verOn)).
				WithCallbackData("menu:vernotify"),
		})
	}
	return &telego.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// Для доступа к сводке нужна свежая проверка роли хотя бы в одном чате.
func (b *Bot) canGetDailyReport(userID int64) bool {
	if b.isOwner(userID) {
		return true
	}
	chats, err := b.userChats(b.runCtx, userID)
	return err == nil && len(chats) > 0
}

const helpText = `📖 <b>Справка</b>

<b>Как работает капча</b>
Когда в чат входит новый участник, я временно запрещаю ему писать и показываю капчу. В новых чатах по умолчанию нужно выбрать эмодзи, который больше всего похож на картинку. Если ответ верный, я удаляю капчу и снимаю это ограничение.

Если новичок ошибётся или не ответит после последнего предупреждения, я исключу его из чата. Когда число неудачных попыток достигнет заданного порога, я забаню участника навсегда.

Админ может впустить новичка кнопкой «✅ Впустить» под капчей. Если капчу видит только новичок, кнопка недоступна.

<b>Статистика и настройки</b>
Открой «📊 Мои чаты» и выбери чат. Там можно посмотреть статистику, включить ежедневную сводку и настроить капчу, напоминания и приветствие. Вместо {name} я подставлю имя новичка.

В настройках каждого чата можно отключить «Автобан за похожий спам». По умолчанию он включён. Точные повторы подтверждённого спама блокируются всегда.

<b>Команды в личке</b>
/start — главное меню
/help — эта справка
/whatsnew — что нового в боте
/chats — список твоих чатов
/info — версия и время работы бота (для владельцев)
/logs — получить файл журнала (для владельцев)

<b>Как владельцу ответить в чат из лички</b>
Ответь на сообщение, которое я переслал из чата. Я отправлю твой текст в тот же чат от своего имени. Чтобы процитировать фрагмент, выдели его в пересланном сообщении и нажми «Цитировать».

<b>Команды в группе</b>
` + groupCommandsList + `

<b>Возвращение молчунов</b>
Если включить эту настройку, я буду шутливо приветствовать тех, кто написал после долгого молчания.`

func (b *Bot) addInstructionsText() string {
	username := b.Username()
	if username == "" {
		// GetMe ещё не отвечал (нормально только в тестах): нейтральная
		// русская заглушка вместо английского your_bot.
		username = "имя_бота"
	}
	return fmt.Sprintf(`➕ <b>Как добавить меня в группу</b>

1. Открой группу и выбери «Управление группой» → «Администраторы» → «Добавить администратора».
2. Найди @%s и добавь меня в администраторы.
3. Дай мне права блокировать пользователей и удалять сообщения.

Если ты владелец бота, отключи режим конфиденциальности в @BotFather.
<code>/mybots → @%s → Bot Settings → Group Privacy → Turn off</code>

Я начну работать, когда владелец бота одобрит чат в личке.`, username, username)
}

func backKeyboard() *telego.InlineKeyboardMarkup {
	return &telego.InlineKeyboardMarkup{
		InlineKeyboard: [][]telego.InlineKeyboardButton{
			{tu.InlineKeyboardButton("⬅️ Назад").WithCallbackData(cbMain)},
		},
	}
}

// chatsListView собирает текст «Твои чаты» + клавиатуру выбора чата, общие
// для команды /chats и кнопки меню. p — период, с которым откроется
// статистика (последний выбранный юзером). withBack добавляет ряд «Назад».
func chatsListView(chats []storage.ChatInfo, p statsPeriod, withBack bool) (string, *telego.InlineKeyboardMarkup) {
	var sb strings.Builder
	sb.WriteString("📊 <b>Твои чаты</b>\n\n")
	if len(chats) == 0 {
		sb.WriteString("<i>У тебя нет чатов, которыми я управляю. Добавь меня в группу как администратора — и ты сможешь настраивать её отсюда.</i>")
	} else {
		fmt.Fprintf(&sb, "Найдено чатов: %d\nВыбери чат для настроек и статистики.", len(chats))
	}

	rows := make([][]telego.InlineKeyboardButton, 0, len(chats)+1)
	for _, c := range chats {
		label := c.Title
		if label == "" {
			label = chatTitleFallback(c.ChatID)
		}
		cb := fmt.Sprintf("menu:stats:%d:%s", c.ChatID, p)
		// Каждый чат — отдельный ряд из ОДНОЙ кнопки, поэтому бюджет
		// labelBudget(1). Если раскладку поменяют на несколько чатов в ряд,
		// здесь обязано стать labelBudget(кнопок в ряду) — иначе обрезка
		// уедет за клиентский лимит.
		rows = append(rows, []telego.InlineKeyboardButton{
			tu.InlineKeyboardButton(truncateLabelWidth(label, labelBudget(1))).WithCallbackData(cb),
		})
	}
	if withBack {
		rows = append(rows, []telego.InlineKeyboardButton{
			tu.InlineKeyboardButton("⬅️ Назад").WithCallbackData(cbMain),
		})
	}
	return sb.String(), &telego.InlineKeyboardMarkup{InlineKeyboard: rows}
}

func (b *Bot) renderChatsMenu(ctx *th.Context, query telego.CallbackQuery) error {
	chats, err := b.userChats(ctx, query.From.ID)
	if err != nil {
		b.log.Warn("user chats", "err", err)
		return nil
	}
	text, kb := chatsListView(chats, b.lastStatsPeriod(ctx, query.From.ID), true)
	return b.editWithMenu(ctx, query, text, kb)
}

// chatTitleFallback — «Чат <id>» для чата без названия (не в реестре / тайтл
// не успели прочитать). Русский фолбэк во всех поверхностях.
func chatTitleFallback(chatID int64) string {
	return fmt.Sprintf("Чат %d", chatID)
}

// ctx — context.Context, а не *th.Context: хелпером пользуются и уведомления
// антиспама на runCtx.
func (b *Bot) chatTitle(ctx context.Context, chatID int64) string {
	c, ok, err := b.db.GetChat(ctx, chatID)
	if err == nil && ok {
		return titleOrID(c)
	}
	return chatTitleFallback(chatID)
}

// lastStatsPeriod — период статистики, который юзер выбирал последним; нет
// записи или ошибка чтения → неделя (parsePeriod откатывает "" сам).
func (b *Bot) lastStatsPeriod(ctx context.Context, userID int64) statsPeriod {
	p, err := b.db.LastStatsPeriod(ctx, userID)
	if err != nil {
		b.log.Warn("last stats period", "err", err)
	}
	return parsePeriod(p)
}

// chatLink — chatTitle в виде HTML-ссылки на чат (chatLinkHTML); чата нет в
// реестре — плоский «Чат <id>».
func (b *Bot) chatLink(ctx context.Context, chatID int64) string {
	c, ok, err := b.db.GetChat(ctx, chatID)
	if err == nil && ok {
		return chatLinkHTML(c)
	}
	return "«" + chatTitleFallback(chatID) + "»"
}

// titleOrID — «Название» или «Чат <id>», когда названия в реестре нет.
func titleOrID(c storage.ChatInfo) string {
	if c.Title != "" {
		return c.Title
	}
	return chatTitleFallback(c.ChatID)
}

func (b *Bot) editWithMenu(ctx *th.Context, query telego.CallbackQuery, text string, kb *telego.InlineKeyboardMarkup) error {
	_, err := b.api.EditMessageText(ctx, &telego.EditMessageTextParams{
		ChatID:      tu.ID(query.Message.GetChat().ID),
		MessageID:   query.Message.GetMessageID(),
		Text:        text,
		ParseMode:   telego.ModeHTML,
		ReplyMarkup: kb,
		// Заголовки-ссылки на чат не должны разворачиваться в превью: строка
		// статистики начинается с имени чата, t.me-превью съедало бы пол-экрана.
		LinkPreviewOptions: &telego.LinkPreviewOptions{IsDisabled: true},
	})
	if err != nil && !isNotModified(err) {
		b.log.Warn("edit menu", "err", err)
	}
	return nil
}

func (b *Bot) handleChatsCommand(ctx *th.Context, message telego.Message) error {
	if message.Chat.Type != "private" {
		return nil
	}
	if message.From == nil {
		return nil
	}
	chats, err := b.userChats(ctx, message.From.ID)
	if err != nil {
		b.log.Warn("user chats", "err", err)
		return nil
	}
	// withBack=true: экран заменяет прошлую панель (sendScreen), поэтому без
	// кнопки «Назад» команда оставляла бы юзера без навигации — вернуться
	// можно было бы только новой командой.
	text, kb := chatsListView(chats, b.lastStatsPeriod(ctx, message.From.ID), true)
	if _, err := b.sendScreen(ctx, message.Chat.ID, screenPanel, text, true, kb); err != nil {
		b.log.Warn("chats list send", "err", err, "user", message.From.ID)
	}
	return nil
}
