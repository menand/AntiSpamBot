package bot

import (
	"fmt"
	"strings"
	"time"

	"github.com/mymmrac/telego"
)

// externalContext — извлечённые внешние поля одного сообщения
// (forward_origin, external_reply, quote). Один парсер — два потребителя:
// buildSpamFacts (промпт LLM) и spamTargetContext (лог /spam), чтобы
// оба вида логов показывали одинаковый контекст.
type externalContext struct {
	ForwardLabel  string // «канал «X»» / «чат «Y»» / «Имя (@nick)» / имя скрытого юзера
	ExternalSrc   string // источник external_reply (канал/чат/юзер), без ID
	ExternalQuote string // текст quote (m.Quote), только без ReplyToMessage — до spamFactsQuoteLimit
	ExternalMedia string // тип вложения оригинала external_reply
}

// originLabel — человекочитаемый label origin-пользователя без ID.
func originLabel(u telego.User) string {
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if name == "" {
		name = "(без имени)"
	}
	if u.Username != "" {
		name += " (@" + u.Username + ")"
	}
	return name
}

// extractExternalContext собирает forward_origin + external_reply + quote.
// Не выводит ID чатов и entities (bold/italic) — LLM они не помогают.
func extractExternalContext(m telego.Message) externalContext {
	var c externalContext

	if m.ForwardOrigin != nil {
		switch fo := m.ForwardOrigin.(type) {
		case *telego.MessageOriginChannel:
			c.ForwardLabel = fmt.Sprintf("канал «%s»", fo.Chat.Title)
		case *telego.MessageOriginChat:
			c.ForwardLabel = fmt.Sprintf("чат «%s»", fo.SenderChat.Title)
		case *telego.MessageOriginHiddenUser:
			c.ForwardLabel = fo.SenderUserName
		case *telego.MessageOriginUser:
			c.ForwardLabel = originLabel(fo.SenderUser)
		default:
			c.ForwardLabel = "другой источник"
		}
	}

	if m.ExternalReply != nil {
		er := m.ExternalReply
		if er.Origin != nil {
			switch o := er.Origin.(type) {
			case *telego.MessageOriginChannel:
				if o.Chat.Username != "" {
					c.ExternalSrc = fmt.Sprintf("канал «%s» (@%s)", o.Chat.Title, o.Chat.Username)
				} else {
					c.ExternalSrc = fmt.Sprintf("канал «%s»", o.Chat.Title)
				}
			case *telego.MessageOriginChat:
				c.ExternalSrc = fmt.Sprintf("чат «%s»", o.SenderChat.Title)
			case *telego.MessageOriginHiddenUser:
				c.ExternalSrc = o.SenderUserName
			case *telego.MessageOriginUser:
				c.ExternalSrc = originLabel(o.SenderUser)
			}
		}
		// Фолбэк: origin отсутствует, но chat заполнен.
		if c.ExternalSrc == "" && er.Chat != nil && er.Chat.Title != "" {
			if er.Chat.Username != "" {
				c.ExternalSrc = fmt.Sprintf("«%s» (@%s)", er.Chat.Title, er.Chat.Username)
			} else {
				c.ExternalSrc = fmt.Sprintf("«%s»", er.Chat.Title)
			}
		}
		c.ExternalMedia = externalReplyKindRU(er)
	}

	// m.Quote приходит и у обычного in-chat quote-reply: с ReplyToMessage
	// он лишь дублирует «Цитата от …» — печатаем только без него.
	if m.Quote != nil && m.Quote.Text != "" && m.ReplyToMessage == nil {
		c.ExternalQuote = truncateLabel(m.Quote.Text, spamFactsQuoteLimit)
	}

	return c
}

// externalReplyKindRU — тип вложения оригинала внешнего реплая; "" = нет.
// Маппинг полей в attachmentKindRU: метки/порядок живут в одном месте.
func externalReplyKindRU(e *telego.ExternalReplyInfo) string {
	return attachmentKindRU(telego.Message{
		Animation: e.Animation,
		Photo:     e.Photo,
		Video:     e.Video,
		VideoNote: e.VideoNote,
		Voice:     e.Voice,
		Sticker:   e.Sticker,
		Audio:     e.Audio,
		Document:  e.Document,
		Poll:      e.Poll,
		Contact:   e.Contact,
		Location:  e.Location,
		Venue:     e.Venue,
		Dice:      e.Dice,
		Story:     e.Story,
	})
}

// buildSpamFacts собирает то, что уходит в LLM: контекст автора, факт
// вложения (сам файл — никогда), пометка о форварде, external_reply и текст.
func buildSpamFacts(m telego.Message, memberFor string, msgTotal int) string {
	var sb strings.Builder
	if m.From != nil {
		name := originLabel(*m.From)
		fmt.Fprintf(&sb, "Автор: %s", name)
		if memberFor != "" {
			fmt.Fprintf(&sb, ", в чате %s", memberFor)
		}
		fmt.Fprintf(&sb, ", всего сообщений: %d.\n", msgTotal)
	}

	ec := extractExternalContext(m)
	if ec.ForwardLabel != "" {
		fmt.Fprintf(&sb, "Переслано: %s.\n", ec.ForwardLabel)
	}
	if ec.ExternalSrc != "" {
		fmt.Fprintf(&sb, "Реплай на сообщение из: %s.\n", ec.ExternalSrc)
	}
	if ec.ExternalQuote != "" {
		fmt.Fprintf(&sb, "Цитата:\n%s\n", ec.ExternalQuote)
	}
	if ec.ExternalMedia != "" {
		fmt.Fprintf(&sb, "Вложение оригинала: %s.\n", ec.ExternalMedia)
	}

	if m.ReplyToMessage != nil {
		r := m.ReplyToMessage
		quoteText := r.Text
		if quoteText == "" {
			quoteText = r.Caption
		}
		if r.From != nil {
			fmt.Fprintf(&sb, "Цитата от %s", originLabel(*r.From))
		} else {
			sb.WriteString("Цитата")
		}
		if rf := extractExternalContext(*r).ForwardLabel; rf != "" {
			fmt.Fprintf(&sb, ", переслано: %s", rf)
		}
		if quoteText != "" {
			fmt.Fprintf(&sb, ":\n%s\n", truncateLabel(quoteText, spamFactsQuoteLimit))
		} else {
			sb.WriteString(".\n")
		}
	}

	text := m.Text
	if text == "" {
		text = m.Caption
	}
	if kind := attachmentKindRU(m); kind != "" {
		if text == "" {
			fmt.Fprintf(&sb, "Вложение: %s, без текста.\n", kind)
		} else {
			fmt.Fprintf(&sb, "Вложение: %s с подписью.\n", kind)
		}
	}
	if text != "" {
		fmt.Fprintf(&sb, "Текст сообщения:\n%s", truncateLabel(text, spamFactsTextLimit))
	}
	return sb.String()
}

// spamTargetContext собирает краткий контекст сообщения-цели для логов:
// автор, текст, цитата, тип вложения. Используется в handleSpamCommand и
// execGoldenSpamReport, чтобы потом можно было переотправить сообщение в LLM
// для ретеста промта.
func spamTargetContext(m telego.Message) string {
	var sb strings.Builder
	if m.From != nil {
		fmt.Fprintf(&sb, "author:%s", originLabel(*m.From))
		fmt.Fprintf(&sb, "(id%d)", m.From.ID)
	}
	ec := extractExternalContext(m)
	if ec.ForwardLabel != "" {
		fmt.Fprintf(&sb, " fwd:%s", ec.ForwardLabel)
	}
	if ec.ExternalSrc != "" {
		fmt.Fprintf(&sb, " ext_src:%s", ec.ExternalSrc)
	}
	if ec.ExternalMedia != "" {
		fmt.Fprintf(&sb, " ext_media:%s", ec.ExternalMedia)
	}
	if ec.ExternalQuote != "" {
		fmt.Fprintf(&sb, " ext_quote:%q", ec.ExternalQuote)
	}
	text := m.Text
	if text == "" {
		text = m.Caption
	}
	if kind := attachmentKindRU(m); kind != "" {
		fmt.Fprintf(&sb, " media:%s", kind)
	}
	if text != "" {
		fmt.Fprintf(&sb, " text:%q", truncateLabel(text, spamFactsTextLimit))
	}
	if m.ReplyToMessage != nil {
		r := m.ReplyToMessage
		quoteText := r.Text
		if quoteText == "" {
			quoteText = r.Caption
		}
		if r.From != nil {
			name := strings.TrimSpace(r.From.FirstName + " " + r.From.LastName)
			fmt.Fprintf(&sb, " quote_from:%s", name)
		}
		if quoteText != "" {
			fmt.Fprintf(&sb, " quote:%q", truncateLabel(quoteText, spamFactsQuoteLimit))
		}
	}
	return sb.String()
}

// attachmentKindRU — человекочитаемый тип вложения для промпта; "" = нет.
func attachmentKindRU(m telego.Message) string {
	switch {
	case m.Animation != nil: // проверять до Document: гифка выставляет оба
		return "гифка"
	case len(m.Photo) > 0:
		return "фото"
	case m.Video != nil:
		return "видео"
	case m.VideoNote != nil:
		return "видеосообщение (кружок)"
	case m.Voice != nil:
		return "голосовое сообщение"
	case m.Sticker != nil:
		return "стикер"
	case m.Audio != nil:
		return "аудио"
	case m.Document != nil:
		return "файл"
	case m.Poll != nil:
		return "опрос"
	case m.Contact != nil:
		return "контакт"
	case m.Location != nil, m.Venue != nil:
		return "геолокация"
	case m.Dice != nil:
		return "дайс"
	case m.Story != nil:
		return "история"
	}
	return ""
}

func humanDurationRU(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "меньше минуты"
	case d < time.Hour:
		n := int(d.Minutes())
		return fmt.Sprintf("%d %s", n, pluralRU(n, "минуту", "минуты", "минут"))
	case d < 48*time.Hour:
		n := int(d.Hours())
		return fmt.Sprintf("%d %s", n, pluralRU(n, "час", "часа", "часов"))
	default:
		n := int(d.Hours() / 24)
		return fmt.Sprintf("%d %s", n, pluralRU(n, "день", "дня", "дней"))
	}
}
