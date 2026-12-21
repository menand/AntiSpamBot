package bot

import (
	"context"
	"errors"
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/groq"
)

// llmClassifier — общий срез API всех LLM-клиентов:
// единое объявление для цепочки фолбеков classifyVerdict и диагностики
// aiCheck. Все клиенты удовлетворяют ему как есть (IsSpam — делегат Classify).
type llmClassifier interface {
	Enabled() bool
	Model() string
	Classify(ctx context.Context, system, facts string) (bool, error)
}

// aiCheckFacts — безобидный фиксированный вход: реальный вызов проверяет всю
// связку разом (ключ, сеть/TLS, модель, парсер ответа).
const aiCheckFacts = "Автор: Проверка связи, всего сообщений: 100.\n" +
	"Текст сообщения:\nПривет! Это тестовое сообщение для проверки подключения."

const aiCheckTimeout = 15 * time.Second

// Результаты записываются по индексу в AI_PROVIDER_ORDER независимо от задержек API.
func (b *Bot) checkAIProviders(ctx context.Context, source string) (lines, failed []string) {
	providers := b.aiProviders()
	lines = make([]string, len(providers))
	unavailable := make([]bool, len(providers))
	done := make(chan struct{}, len(providers))
	for i, p := range providers {
		b.goSafe("aiCheck:"+p.name, func() {
			defer func() { done <- struct{}{} }()
			if p.c == nil || !p.c.Enabled() {
				lines[i] = fmt.Sprintf("➖ %s — ключ не задан", p.name)
				return
			}
			unavailable[i] = true
			lines[i] = "❌ " + p.name + " — проверка прервана"
			probe, cancel := context.WithTimeout(ctx, aiCheckTimeout)
			defer cancel()
			start := time.Now()
			spam, err := p.c.Classify(probe, groq.SystemPrompt, aiCheckFacts)
			elapsed := time.Since(start)
			model := p.c.Model()
			if err != nil && (ctx.Err() == nil || !errors.Is(err, context.Canceled)) {
				b.log.Warn("AI provider check failed", "source", source, "provider", p.name,
					"model", model, "elapsed_ms", elapsed.Milliseconds(), "reason", providerCheckReason(err))
			}
			lines[i] = formatProviderCheck(p.name, html.EscapeString(model), spam, elapsed, err)
			unavailable[i] = err != nil
		})
	}
	for range providers {
		<-done
	}
	for i, p := range providers {
		if unavailable[i] {
			failed = append(failed, p.name)
		}
	}
	return lines, failed
}

func (b *Bot) aiHealthLoop(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.checkAIHealth(ctx, time.Now)
		}
	}
}

func (b *Bot) checkAIHealth(ctx context.Context, now func() time.Time) {
	if ctx.Err() != nil {
		return
	}
	_, failed := b.checkAIProviders(ctx, "scheduled")
	if len(failed) < 2 || ctx.Err() != nil {
		return
	}
	text := "⚠️ <b>Недоступны ИИ-провайдеры</b>\n" + strings.Join(failed, ", ") + "\nПовторная проверка через 3 часа."
	for _, owner := range b.sortedOwnerIDs() {
		claimed, err := b.db.ClaimAIAlert(ctx, owner, now())
		if err != nil {
			b.log.Warn("reserve AI alert", "err", err)
			continue
		}
		if claimed {
			b.sendNotificationOne(ctx, owner, text, "AI health alert", nil)
		}
	}
}

// runAICheck опрашивает каждого провайдера ОТДЕЛЬНО (не через classifySpam —
// его фолбек замаскировал бы умершего первичного) и редактирует нажатое
// сообщение меню (в нём же нарисовано «⏳…») итогом с кнопкой «Назад».
// Запускается горутиной из меню.
func (b *Bot) runAICheck(dmChatID int64, msgID int) {
	lines, _ := b.checkAIProviders(b.runCtx, "manual")
	text := "🔌 <b>Проверка ИИ-провайдеров</b>\n\n" + strings.Join(lines, "\n")
	// Кнопка «Назад» возвращает сообщение в главное меню — результат больше не
	// тупиковое сообщение, а такой же экран панели, как справка/статистика.
	if _, err := b.api.EditMessageText(b.runCtx, &telego.EditMessageTextParams{
		ChatID:      tu.ID(dmChatID),
		MessageID:   msgID,
		Text:        text,
		ParseMode:   telego.ModeHTML,
		ReplyMarkup: backKeyboard(),
	}); err != nil {
		b.log.Warn("edit ai check result", "err", err, "chat", dmChatID)
	}
}

// formatProviderCheck рендерит одну строку итога. Текст ошибки экранируется и
// режется: тела ответов API бывают длинными и содержат разметку.
func formatProviderCheck(name, model string, spam bool, elapsed time.Duration, err error) string {
	if err != nil {
		tail := html.EscapeString(truncateLabel(err.Error(), 200))
		if ru := friendlyProviderErr(err); ru != "" {
			return fmt.Sprintf("❌ %s (%s) — ошибка через %.1f с: %s — <code>%s</code>",
				name, model, elapsed.Seconds(), ru, tail)
		}
		return fmt.Sprintf("❌ %s (%s) — ошибка через %.1f с: <code>%s</code>",
			name, model, elapsed.Seconds(), tail)
	}
	verdict := "не спам"
	if spam {
		verdict = "спам"
	}
	return fmt.Sprintf("✅ %s (%s) — ответ за %.1f с, вердикт: %s",
		name, model, elapsed.Seconds(), verdict)
}

var providerHTTPStatus = regexp.MustCompile(`\b(?:status |HTTP )([1-5][0-9]{2})\b`)

// Ошибка клиента может содержать URL с ключом или тело ответа провайдера.
func providerCheckReason(err error) string {
	s := err.Error()
	if status := providerHTTPStatus.FindStringSubmatch(s); status != nil {
		if strings.Contains(s, "User location is not supported") {
			return "HTTP " + status[1] + " (unsupported region)"
		}
		return "HTTP " + status[1]
	}
	if reason := friendlyProviderErr(err); reason != "" {
		return reason
	}
	for _, cause := range []string{
		"context canceled", "connection reset by peer", "unexpected EOF", "certificate verification failed",
		"unauthorized", "empty access_token", "empty choices", "no unambiguous SPAM/OK verdict",
	} {
		if strings.Contains(s, cause) {
			return cause
		}
	}
	switch {
	case strings.Contains(s, "tls:"), strings.Contains(s, "x509:"):
		return "TLS failed"
	case strings.Contains(s, "parse "):
		return "invalid response"
	case strings.Contains(s, "oauth"):
		return "OAuth failed"
	default:
		return "provider request failed"
	}
}

// friendlyProviderErr — короткая русская категория типовой сетевой/HTTP-ошибки
// для карточки menu:aicheck (пользовательский текст должен быть на русском);
// непонятное возвращаем пустым — теххвост <code>…</code> остаётся как есть.
func friendlyProviderErr(err error) string {
	s := err.Error()
	if status := providerHTTPStatus.FindStringSubmatch(s); status != nil {
		switch status[1] {
		case "401", "403":
			return "ключ отклонён"
		case "429":
			return "лимит запросов"
		default:
			return ""
		}
	}
	switch {
	case strings.Contains(s, "deadline exceeded"), strings.Contains(s, "timeout"):
		return "таймаут"
	case strings.Contains(s, "connection refused"), strings.Contains(s, "no such host"),
		strings.Contains(s, "dial tcp"):
		return "нет соединения"
	default:
		return ""
	}
}
