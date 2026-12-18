package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/config"
	"github.com/menand/AntiSpamBot/internal/groq"
	"github.com/menand/AntiSpamBot/internal/storage"
)

const (
	// defaultSpamVoteMargin — перевес голосов, решающий вердикт (настройка чата).
	defaultSpamVoteMargin = 3
	// spamVoteTTL — сколько живёт плашка без кворума. Держим сильно меньше
	// 48 ч: дольше Telegram вообще не даст боту удалить своё сообщение.
	spamVoteTTL = 24 * time.Hour

	defaultSpamWhitelist = 5

	// spamFactsTextLimit — сколько рун текста уходит в ИИ. Спам-простыни
	// длиннее не делают вердикт лучше, а токены жгут.
	spamFactsTextLimit = 1500

	// spamFactsQuoteLimit — сколько рун текста цитаты (reply-to) уходит в LLM.
	// Цитата — контекст, а не основной сигнал, поэтому лимит меньше
	// основного spamFactsTextLimit.
	spamFactsQuoteLimit = 1000

	// editCheckCooldown — минимальный интервал между спам-проверками ПРАВОК
	// одного (chat, user): правки не растят счётчик сообщений, без кулдауна
	// новичок жёг бы LLM-квоту бесконечными правками одного сообщения.
	editCheckCooldown = 2 * time.Minute
)

// effectiveSpamWhitelist/effectiveSpamVoteMargin — чистые резолверы поверх
// уже загруженных настроек (в отличие от effective*-хелперов access.go,
// которые ходят в БД сами): спам-чек и меню и так держат ChatSettings в руках.
func effectiveSpamWhitelist(s storage.ChatSettings) int {
	if s.SpamWhitelistMsgs.Valid && s.SpamWhitelistMsgs.Int64 > 0 {
		return int(s.SpamWhitelistMsgs.Int64)
	}
	return defaultSpamWhitelist
}

func effectiveSpamVoteMargin(s storage.ChatSettings) int {
	if s.SpamVoteMargin.Valid {
		if v := int(s.SpamVoteMargin.Int64); v >= 1 && v <= 10 {
			return v
		}
	}
	return defaultSpamVoteMargin
}

// userLabel — человекочитаемая подпись юзера для логов: «Имя Фамилия (@ник, id123)».
func userLabel(u telego.User) string {
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if name == "" {
		name = "(без имени)"
	}
	if u.Username != "" {
		return fmt.Sprintf("%s (@%s, id%d)", name, u.Username, u.ID)
	}
	return fmt.Sprintf("%s (id%d)", name, u.ID)
}

// spamAIEnabled — доступен ли хоть один LLM-провайдер для спам-анализа.
func (b *Bot) spamAIEnabled() bool {
	for _, p := range b.aiProviders() {
		if p.c != nil && p.c.Enabled() {
			return true
		}
	}
	return false
}

// spamGatesPass — общие гейты «стоит ли гнать этого юзера в LLM», от дешёвого
// к дорогому: пер-чатовый белый список → кросс-чатовое доверие → owner/admin →
// нет висящей плашки на автора. Общие для спам-чека сообщений и профиль-чека
// (иначе две копии модели доверия разъехались бы). skip=true — пропустить;
// total — пер-чатовое число сообщений юзера (спам-чек кладёт его в факты LLM).
// s.SpamCheckEnabled вызывающий проверяет сам (у путей разный ранний выход).
func (b *Bot) spamGatesPass(chatID, userID int64, s storage.ChatSettings, total int) (int, bool) {
	wl := effectiveSpamWhitelist(s)
	// Для новых сообщений берём номер из транзакции RecordMessage: параллельные
	// апдейты одной пачки могут уже успеть довести счётчик до белого списка.
	if total == 0 { // Проверка профиля или правки.
		var err error
		total, err = b.db.UserMessageTotal(b.runCtx, chatID, userID)
		if err != nil {
			b.log.Warn("spam gates: message total", "err", err, "chat", chatID, "user", userID)
			return 0, true
		}
	}
	if total > wl {
		return total, true
	}
	// Доверие кросс-чатовое: наговорил на белый список в ЛЮБОМ одном
	// разрешённом и подтверждённом чате бота — доверяем и здесь. Запрос только
	// для новичков — старожилы уже отсеялись пер-чатовым гейтом выше. Фильтр
	// chatAllowed не даёт нафармить доверие в постороннем чате (работает при
	// ALLOWED_CHATS); chatApproved — в чате, который ждёт решения владельца
	// (pending) и сообщений не накопил.
	totals, err := b.db.UserMessageTotalsByChat(b.runCtx, userID)
	if err != nil {
		b.log.Warn("spam gates: totals by chat", "err", err, "user", userID)
		return 0, true
	}
	for cid, n := range totals {
		if cid != chatID && n > wl && b.chatServiceable(cid) {
			return total, true
		}
	}
	if b.isOwner(userID) || b.isChatAdminCached(b.runCtx, chatID, userID) {
		return total, true
	}
	pending, err := b.db.HasPendingVoteForAuthor(b.runCtx, chatID, userID)
	if err != nil {
		b.log.Warn("spam gates: pending vote", "err", err, "chat", chatID, "user", userID)
		return total, true
	}
	return total, pending
}

type queuedSpamMessage struct {
	ctx     context.Context
	message telego.Message
	total   int // Снимок при поступлении: шестое сообщение не отменяет проверку первых пяти.
}

// updateQueuedSpamMessage вызывается под spamMu. При параллельной доставке
// оригинал может прийти уже после правки. Сохраняем место и счётчик сообщения.
func (b *Bot) updateQueuedSpamMessage(k chatUser, message telego.Message) bool {
	for _, queued := range b.spamInflight[k] {
		if queued.message.MessageID != message.MessageID || queued.ctx.Err() != nil {
			continue
		}
		if message.EditDate >= queued.message.EditDate {
			queued.message = message
		}
		return true
	}
	return false
}

// maybeSpamCheck — хук в конце handleGroupMessage. Решает, надо ли гнать
// сообщение в LLM, и если да — делает это асинхронно (запрос в хендлере
// заблокировал бы обработку апдейтов).
func (b *Bot) maybeSpamCheck(message telego.Message, total int) {
	if !b.spamAIEnabled() || message.From == nil {
		return
	}
	chatID := message.Chat.ID
	user := *message.From

	// Дешёвый кэш-гейт ДО чтения полных настроек: большинство чатов флаг не
	// включало, и читать chat_settings на каждом сообщении ради «нет» незачем.
	gate := b.cachedSpamGate(chatID, b.db.GetChatSettings)
	if !gate.enabled {
		return
	}
	s, err := b.db.GetChatSettings(b.runCtx, chatID)
	if err != nil {
		b.log.Warn("spam check settings", "err", err, "chat", chatID)
		return
	}
	if !s.SpamCheckEnabled || gate.ctx.Err() != nil {
		return
	}
	total, skip := b.spamGatesPass(chatID, user.ID, s, total)
	if skip {
		return
	}
	k := chatUser{chatID, user.ID}
	b.spamMu.Lock()
	if queue, busy := b.spamInflight[k]; busy {
		if gate.ctx.Err() == nil && !b.updateQueuedSpamMessage(k, message) {
			b.spamInflight[k] = append(queue, &queuedSpamMessage{gate.ctx, message, total})
		}
		b.spamMu.Unlock()
		return
	}
	b.spamInflight[k] = nil
	b.spamMu.Unlock()

	b.goSafe("runSpamCheck", func() {
		defer b.nextSpamCheck(k)
		b.runSpamCheck(gate.ctx, message, s, total)
	})
}

// nextSpamCheck передаёт очередь следующей проверке даже при панике в предыдущей.
// Выбор следующего сообщения и освобождение ключа атомарны относительно приёма.
func (b *Bot) nextSpamCheck(k chatUser) {
	b.spamMu.Lock()
	queue := b.spamInflight[k]
	for len(queue) > 0 && queue[0].ctx.Err() != nil {
		queue[0] = nil
		queue = queue[1:]
	}
	if len(queue) == 0 {
		delete(b.spamInflight, k)
		b.spamMu.Unlock()
		return
	}
	next := queue[0]
	queue[0] = nil
	b.spamInflight[k] = queue[1:]
	b.spamMu.Unlock()

	b.goSafe("queuedSpamCheck", func() {
		defer b.nextSpamCheck(k)
		if next.ctx.Err() != nil || !b.chatServiceable(k.chatID) {
			return
		}
		s, err := b.db.GetChatSettings(next.ctx, k.chatID)
		if err != nil {
			b.log.Warn("queued spam check settings", "err", err, "chat", k.chatID)
			return
		}
		if !s.SpamCheckEnabled {
			return
		}
		// Пока ждали, могла появиться плашка или измениться роль автора.
		total, skip := b.spamGatesPass(k.chatID, k.userID, s, next.total)
		if !skip {
			b.runSpamCheck(next.ctx, next.message, s, total)
		}
	})
}

func (b *Bot) runSpamCheck(gateCtx context.Context, message telego.Message, s storage.ChatSettings, msgTotal int) {
	if gateCtx.Err() != nil {
		return
	}
	chatID := message.Chat.ID
	user := *message.From

	// Давность упоминаем только в первые сутки после входа: счётчики ведутся
	// с момента установки бота, и «неизвестно» неотличимо от «старожил» —
	// поэтому всё, что старше суток или без записи, для LLM просто не фактор.
	memberFor := ""
	if joinedAt, ok, err := b.db.MemberJoinedAt(b.runCtx, chatID, user.ID); err == nil && ok {
		if since := time.Since(joinedAt); since < 24*time.Hour {
			memberFor = humanDurationRU(since)
		}
	}
	facts := buildSpamFacts(message, memberFor, msgTotal)

	// Бюджет на всю цепочку провайдеров (два круга: 3 с + 15 с на провайдер,
	// медленный круг ограничен оставшимся временем).
	ctx, cancel := context.WithTimeout(gateCtx, 60*time.Second)
	defer cancel()
	spam, provider, err := b.classifySpam(ctx, chatID, user.ID, facts)
	// Считаем и неудавшиеся запросы, но не отменённые до первого вызова.
	if provider != "" && message.MessageID > 0 {
		if saveErr := b.db.RecordAIMessage(b.runCtx, chatID, message.MessageID, time.Unix(message.Date, 0)); saveErr != nil {
			b.log.Warn("record AI message", "err", saveErr, "chat", chatID)
		}
	}
	if gateCtx.Err() != nil {
		return
	}
	if err != nil {
		// Fail-open: сбой всех провайдеров не трогает сообщение.
		b.log.Warn("spam check failed (fail-open)", "err", err,
			"provider", provider, "chat", chatID, "user", user.ID)
		return
	}
	// facts — ровно то, что ушло в LLM (автор, вложения, текст): владельцы
	// бота видят по логу, за что сообщению выставили вердикт.
	b.log.Info("spam check verdict", "chat", chatID, "user", user.ID,
		"spam", spam, "provider", provider,
		"msg_total", msgTotal, "facts", facts)
	if !spam {
		return
	}

	botMsgID, out := b.createSpamPlashka("AI spam",
		tu.Message(tu.ID(chatID), spamVoteText(0, 0, effectiveSpamVoteMargin(s))).
			WithParseMode(telego.ModeHTML).
			WithMessageThreadID(threadOf(message)).
			WithReplyParameters(&telego.ReplyParameters{MessageID: message.MessageID}).
			WithReplyMarkup(spamVoteKeyboard(0)),
		storage.SpamVote{
			ChatID:        chatID,
			TargetMsgID:   message.MessageID,
			Fingerprint:   spamFingerprint(&message),
			SamplePreview: b.spamSamplePreview(&message),
			AuthorID:      user.ID,
			Prob:          100, // легаси-колонка NOT NULL, вердикт теперь бинарный — нигде не отображается
			CreatedAt:     time.Now(),
		})
	if out != plashkaSent {
		return
	}
	// История подозрений для /info: только при живой плашке.
	if err := b.db.RecordEvent(b.runCtx, chatID, user.ID, storage.EventSuspect, time.Now(), ""); err != nil {
		b.log.Warn("record suspect event (AI)", "err", err, "chat", chatID, "user", user.ID)
	}
	// Уже в своей горутине (maybeSpamCheck) — уведомляем синхронно.
	b.notifySpamSuspicion(message, "🤖 ИИ-антиспам", botMsgID)
}

// classifySpam — classifyVerdict с базовым спам-промптом сообщений.
func (b *Bot) classifySpam(ctx context.Context, chatID, userID int64, facts string) (spam bool, provider string, err error) {
	return b.classifyVerdict(ctx, groq.SystemPrompt, facts, chatID, userID)
}

// aiProvider — одна позиция цепочки ИИ-провайдеров.
type aiProvider struct {
	name string
	c    llmClassifier
}

// aiProviders собирает цепочку в порядке cfg.AIProviderOrder (пустой список —
// защита от тестов, конструкрующих Bot с ручным config: тогда дефолт).
func (b *Bot) aiProviders() []aiProvider {
	order := b.cfg.AIProviderOrder
	if len(order) == 0 {
		order = config.DefaultAIProviders
	}
	return b.providersInOrder(order)
}

func (b *Bot) providersInOrder(order []string) []aiProvider {
	out := make([]aiProvider, 0, len(order))
	for _, name := range order {
		switch name {
		case "cloudflare":
			out = append(out, aiProvider{name: name, c: b.cloudflare})
		case "zai":
			out = append(out, aiProvider{name: name, c: b.zai})
		case "vercel":
			out = append(out, aiProvider{name: name, c: b.vercel})
		case "openrouter":
			out = append(out, aiProvider{name: name, c: b.openrouter})
		case "groq":
			out = append(out, aiProvider{name: "groq", c: b.groqc})
		case "gemini":
			out = append(out, aiProvider{name: "gemini", c: b.gemic})
		case "gigachat":
			out = append(out, aiProvider{name: "gigachat", c: b.gigac})
		default:
			// Недостижимо при валидации AI_PROVIDER_ORDER в config.Load;
			// страховка от ручного Config/будущих провайдеров без кейса.
			b.log.Warn("aiProviders: unknown provider in order, skipped", "provider", name)
		}
	}
	return out
}

// classifyVerdict гоняет факты по цепочке провайдеров в порядке
// cfg.AIProviderOrder с заданным
// системным промптом (спам-чек сообщений и профиль-чек различаются только
// им). Двухкруговая стратегия:
//  1. Быстрый круг: каждый провайдер получает 3 с — ловит мгновенные ответы
//     ( Groq ~0.8 с, Gemini ~1-2 с) и rate-limit ошибки.
//  2. Медленный круг: каждый провайдер получает 15 с — подхватывает зависимости
//     от внешних сервисов (GigaChat OAuth, Gemini under load).
//
// Ошибка возвращается только когда упали все включённые провайдеры на обоих
// кругах. provider — последний вызванный провайдер, пусто до первой попытки.
func (b *Bot) classifyVerdict(ctx context.Context, system, facts string, chatID, userID int64) (spam bool, provider string, err error) {
	providers := b.aiProviders()
	var enabled []aiProvider
	for _, p := range providers {
		if p.c != nil && p.c.Enabled() {
			enabled = append(enabled, p)
		}
	}
	if len(enabled) == 0 {
		// Недостижимо при гейте spamAIEnabled у вызывающих; страховка от
		// будущих прямых вызовов.
		return false, "", errors.New("no spam providers enabled")
	}

	const fastTimeout = 3 * time.Second  // быстрый круг
	const slowTimeout = 15 * time.Second // медленный круг

	// Два круга: сначала быстрый (3 с на провайдер), потом медленный (15 с).
	for _, timeout := range []time.Duration{fastTimeout, slowTimeout} {
		for _, p := range enabled {
			// Coordinate request admission with the settings write and
			// cancellation. The provider receives the same canceled context
			// if the toggle wins after admission, before its HTTP call.
			b.spamGateMu.Lock()
			gateErr := ctx.Err()
			b.spamGateMu.Unlock()
			if gateErr != nil {
				return false, provider, gateErr
			}
			// Попытка — в замыкании: cancel скоупится на одну итерацию, а не до
			// выхода из classifyVerdict (defer-in-loop).
			provider = p.name
			spam, err = func() (bool, error) {
				pctx, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()
				return p.c.Classify(pctx, system, facts)
			}()
			if err == nil {
				return spam, p.name, nil
			}
			b.log.Warn(p.name+" check failed",
				"err", err, "timeout", timeout,
				"chat", chatID, "user", userID)
		}
	}
	return false, provider, err
}
