package bot

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/captcha"
)

func (b *Bot) handleCallback(ctx *th.Context, query telego.CallbackQuery) error {
	targetUserID, optIdx, ok := parseCallback(query.Data)
	if !ok {
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
		return nil
	}
	if query.From.ID != targetUserID {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Эта капча не для тебя.").
				WithShowAlert())
		return nil
	}
	if query.Message == nil {
		return nil
	}

	chatID := query.Message.GetChat().ID

	// Чат необслуживаемый (pending/rejected, вне ALLOWED_CHATS): капча в нём
	// не живёт, а в стартовом окне после рестарта могла и остаться — не даём
	// ни решать её, ни наказывать.
	if !b.chatServiceable(chatID) {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Эта капча больше не действует.").
				WithShowAlert())
		return nil
	}

	unlock, err := b.rights.lock(b.runCtx, chatID, targetUserID, false)
	if err != nil {
		return err
	}
	defer unlock()

	capMsg := query.Message.Message()
	// Stale-guard и Take — атомарно (TakeMatch): клик по устаревшей
	// клавиатуре (старая капча, чей delete не прошёл) не должен разрешать
	// живую капчу — иначе optIdx с мёртвой клавиатуры сравнивается с
	// CorrectIdx живой и решает её исход. Проверка под тем же мьютом, что и
	// изъятие: между раздельными Get и Take могла улечься новая капча того
	// же юзера. Недоступное сообщение (capMsg == nil) проверить нечем — а
	// живая капча живёт минуты, так что клик почти наверняка с чужой/мёртвой
	// клавиатуры: считаем его устаревшим, а не пропускаем наудачу.
	p, err := b.takeCaptchaAnswer(b.runCtx, chatID, query.From.ID, capMsg, func(live *captcha.Pending) bool {
		return optIdx == live.CorrectIdx
	})
	if err != nil {
		b.reportCaptchaSaveError(ctx, query, err)
		return nil
	}
	if p == nil {
		// Живого pending нет: чаще всего даблклик верного ответа спустя
		// мгновение после прохождения — «Время вышло» здесь фактическая ложь,
		// таймаут-то не наступал. Нейтральная формулировка честна во всех
		// случаях (капчу могли решить/снять и без нас).
		text := "Эта капча больше не действует."
		stale := false
		if live, still := b.store.Get(chatID, query.From.ID); still &&
			(capMsg == nil || staleCaptchaClick(live, capMsg)) {
			text, stale = "Эти кнопки устарели. Используй последнюю капчу.", true
		}
		answer := tu.CallbackQuery(query.ID).WithText(text)
		if stale {
			answer = answer.WithShowAlert()
		}
		_ = b.api.AnswerCallbackQuery(ctx, answer)
		return nil
	}
	if optIdx == p.CorrectIdx {
		b.answerAdmissionCallback(ctx, query, b.onSuccess(b.runCtx, p, "выбрал "+buttonLabel(capMsg, optIdx)),
			"Правильно! Добро пожаловать!")
	} else {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).WithText("Неверно.").WithShowAlert())
		reason := "неверный ответ" + pickedVsCorrect(capMsg, optIdx, p.CorrectIdx)
		if err := b.onFail(b.runCtx, p, reason); err != nil {
			// Pending-строка оставлена: рестарт поднимет капчу и повторит
			// наказание (см. captchaStageLoop) — mute не останется навсегда.
			b.log.Error("on fail", "err", err, "chat", chatID, "user", query.From.ID)
			return nil
		}
		if err := b.db.DeletePendingIfMsg(b.runCtx, chatID, query.From.ID, p.MessageID, p.EphemeralID); err != nil {
			b.log.Warn("delete pending on captcha fail", "err", err,
				"chat", chatID, "user", query.From.ID)
		}
	}
	return nil
}

// handleApproveCallback обрабатывает кнопку «✅ Впустить» на клавиатуре капчи
// (callback data "capok:<userID>"). Админ чата или владелец бота может
// впустить застрявшего человека вручную — эффект тот же, что у правильного
// ответа.
func (b *Bot) handleApproveCallback(ctx *th.Context, query telego.CallbackQuery) error {
	if query.Message == nil {
		return nil
	}
	targetUserID, err := strconv.ParseInt(strings.TrimPrefix(query.Data, "capok:"), 10, 64)
	if err != nil {
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
		return nil //nolint:nilerr // intentional fail-open: invalid callback data
	}
	chatID := query.Message.GetChat().ID

	// Тот же гейт необслуживаемых чатов, что в handleCallback: до живой
	// проверки админства — чтобы не тратить API-запросы на мёртвый чат.
	if !b.chatServiceable(chatID) {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Эта капча больше не действует.").
				WithShowAlert())
		return nil
	}

	if !b.canManageChat(ctx, query.From.ID, chatID) {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Эта кнопка только для админов чата.").
				WithShowAlert())
		return nil
	}
	unlock, err := b.rights.lock(b.runCtx, chatID, targetUserID, false)
	if err != nil {
		return err
	}
	defer unlock()

	// Тот же атомарный stale-guard, что в handleCallback: «Впустить» с
	// мёртвой клавиатуры не должно апрувить живую капчу того же юзера.
	// Недоступное сообщение проверке не поддаётся и считается устаревшим
	// (см. комментарий там же).
	p, err := b.takeCaptchaAnswer(b.runCtx, chatID, targetUserID, query.Message.Message(),
		func(*captcha.Pending) bool { return true })
	if err != nil {
		b.reportCaptchaSaveError(ctx, query, err)
		return nil
	}
	if p == nil {
		msg := query.Message.Message()
		text := "Эта капча больше не действует."
		stale := false
		if live, still := b.store.Get(chatID, targetUserID); still &&
			(msg == nil || staleCaptchaClick(live, msg)) {
			text, stale = "Эти кнопки устарели. Используй последнюю капчу.", true
		}
		answer := tu.CallbackQuery(query.ID).WithText(text)
		if stale {
			answer = answer.WithShowAlert()
		}
		_ = b.api.AnswerCallbackQuery(ctx, answer)
		return nil
	}
	b.log.Info("captcha approved by admin", "chat", chatID, "user", targetUserID, "admin", query.From.ID)
	b.answerAdmissionCallback(ctx, query, b.onSuccess(b.runCtx, p, ""), "Пользователь впущен.")
	return nil
}

// buttonLabel — «N-й (эмодзи)» для кнопки idx клавиатуры капчи (row 0 —
// эмодзи-варианты). Если сообщение недоступно (inaccessible callback) или
// индекс не влезает в ряд — деградирует до номера кнопки (1-based).
func buttonLabel(msg *telego.Message, idx int) string {
	label := fmt.Sprintf("%d-й", idx+1)
	if msg == nil || msg.ReplyMarkup == nil || len(msg.ReplyMarkup.InlineKeyboard) == 0 {
		return label
	}
	row := msg.ReplyMarkup.InlineKeyboard[0]
	if idx < 0 || idx >= len(row) {
		return label
	}
	return label + " (" + row[idx].Text + ")"
}

// pickedVsCorrect строит суффикс причины «: выбрал N-й (X), верный M-й (Y)».
func pickedVsCorrect(msg *telego.Message, picked, correct int) string {
	return ": выбрал " + buttonLabel(msg, picked) + ", верный " + buttonLabel(msg, correct)
}

// staleCaptchaClick — клик по устаревшей клавиатуре: сообщение клика не
// совпадает с живой капчей (у эфемерной свой id, обычные message_id там
// нулевые). nil-сообщение (недоступное) — чистый компаратор не может его
// идентифицировать; вызывающие (handleCallback/handleApproveCallback)
// трактуют такой клик как stale сами, до вызова.
func staleCaptchaClick(live *captcha.Pending, capMsg *telego.Message) bool {
	if live == nil || capMsg == nil {
		return false
	}
	if live.EphemeralID != 0 {
		return capMsg.EphemeralMessageID != live.EphemeralID
	}
	return capMsg.MessageID != live.MessageID
}

func parseCallback(data string) (userID int64, optIdx int, ok bool) {
	parts := strings.Split(data, ":")
	if len(parts) != 3 || parts[0] != "cap" {
		return 0, 0, false
	}
	uid, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, 0, false
	}
	idx, err := strconv.Atoi(parts[2])
	if err != nil || idx < 0 {
		return 0, 0, false
	}
	return uid, idx, true
}
