package bot

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	th "github.com/mymmrac/telego/telegohandler"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/menand/AntiSpamBot/internal/storage"
)

func spamVoteText(yes, no, margin int) string {
	return fmt.Sprintf(
		"🤖 Мне кажется, это спам.\n\n%s\n\n%s",
		voteRuleLine(margin), voteTallyLine(yes, no))
}

// botMsgID задаётся для ЛС-карточки, где нужен ID групповой плашки.
func spamVoteKeyboard(botMsgID int) *telego.InlineKeyboardMarkup {
	suffix := ""
	if botMsgID > 0 {
		suffix = ":" + strconv.Itoa(botMsgID)
	}
	return tu.InlineKeyboard(tu.InlineKeyboardRow(
		tu.InlineKeyboardButton("🚫 Да, спам").WithCallbackData("sv:1"+suffix),
		tu.InlineKeyboardButton("✅ Нет, не спам").WithCallbackData("sv:0"+suffix),
	))
}

// plashkaOutcome — исход создания спам-плашки (ИИ-чек, профиль-чек, ручной
// /spam): три сайта раньше держали копии одной последовательности «отправить →
// PutSpamVoteOnce → при провале снести своё сообщение», и дрейф между ними
// молча ломал бы инвариант «одна плашка на автора» (сайт без сноса при
// проигранной гонке оставил бы мёртвую клавиатуру на сутки до свипа).
type plashkaOutcome int

const (
	plashkaSent          plashkaOutcome = iota // плашка жива, строка захвачена нами
	plashkaLostRace                            // у автора уже есть плашка — нашу снесли
	plashkaSendFailed                          // сообщение не ушло даже после ретраев
	plashkaPersistFailed                       // строка не записана, кнопки были бы мертвы
)

func voteSampleMatches(v storage.SpamVote, card *telego.Message) bool {
	if v.Fingerprint == "" {
		return true
	}
	return card != nil && card.ReplyToMessage != nil && card.ReplyToMessage.MessageID == v.TargetMsgID &&
		spamFingerprint(card.ReplyToMessage) == v.Fingerprint
}

// createSpamPlashka — общая фабрика: отправляет сообщение голосования и
// атомарно захватывает строку «одна плашка на автора»; при провале persist
// или проигранной гонке сносит СВОЁ свежее сообщение (две живых голосовалки
// на одного автора дали бы два независимых вердикта и дубли уведомлений).
// what — префикс логов ("AI spam" / "profile" / "spam report").
func (b *Bot) createSpamPlashka(what string, params *telego.SendMessageParams, vote storage.SpamVote) (msgID int, out plashkaOutcome) {
	if vote.Fingerprint != "" {
		defer b.db.WatchSpamEdits(&vote)()
	}
	sent, err := b.api.SendMessage(b.runCtx, params)
	if err != nil {
		b.log.Warn("send "+what+" vote message", "err", err, "chat", vote.ChatID)
		return 0, plashkaSendFailed
	}
	// Автор мог изменить текст ещё во время проверки ИИ, до записи голосования.
	vote.SampleUnverified = !voteSampleMatches(vote, sent)
	vote.BotMsgID = sent.MessageID
	inserted, err := b.db.PutSpamVoteOnce(b.runCtx, vote)
	if err != nil {
		// Без строки в БД кнопки мертвы, а свипер плашку не увидит (он читает
		// только БД) — снимаем сразу.
		b.log.Error("persist "+what+" vote", "err", err, "chat", vote.ChatID)
		b.cleanupMessage(b.runCtx, vote.ChatID, sent.MessageID, "delete untracked spam vote")
		return sent.MessageID, plashkaPersistFailed
	}
	if !inserted {
		b.log.Info(what+" plashka lost race — vote already pending",
			"chat", vote.ChatID, "user", vote.AuthorID)
		b.cleanupMessage(b.runCtx, vote.ChatID, sent.MessageID, "delete untracked spam vote")
		return sent.MessageID, plashkaLostRace
	}
	return sent.MessageID, plashkaSent
}

// handleSpamVoteCallback — нажатия «Да, спам» / «Нет, не спам».
func (b *Bot) handleSpamVoteCallback(ctx *th.Context, query telego.CallbackQuery) error {
	if query.Message == nil {
		return nil
	}
	chat := query.Message.GetChat()
	voter := query.From.ID
	dm := chat.Type == telego.ChatTypePrivate
	payload, prefixOK := strings.CutPrefix(query.Data, "sv:")
	choice, voteID, hasVoteID := strings.Cut(payload, ":")
	if !prefixOK || (choice != "1" && choice != "0") || dm != hasVoteID {
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
		return nil
	}
	isSpamVote := choice == "1"
	chatID := chat.ID
	botMsgID := query.Message.GetMessageID()
	var sourceMsgID int
	if dm {
		if !isOwnPrivateChat(chat, voter) || !b.isOwner(voter) || b.me == nil {
			_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
			return nil
		}
		id, _ := strconv.Atoi(voteID)
		if id <= 0 || strconv.Itoa(id) != voteID {
			_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID))
			return nil
		}
		// ID плашки из кнопки должен указывать на то же сообщение,
		// которое бот привязал к этой ЛС-карточке.
		link, found, err := b.db.OwnerDMLink(b.runCtx, b.me.ID, voter, query.Message.GetMessageID())
		if err != nil || !found || link.IsForward || link.SourceMsgID <= 0 {
			if err != nil {
				b.log.Warn("get spam vote DM link", "err", err, "owner", voter)
			}
			_ = b.api.AnswerCallbackQuery(ctx,
				tu.CallbackQuery(query.ID).WithText("Не удалось найти голосование для этой карточки."))
			return nil
		}
		chatID, botMsgID, sourceMsgID = link.ChatID, id, link.SourceMsgID
	}
	closeDMVote := func() {
		if !dm {
			return
		}
		if _, err := b.api.EditMessageReplyMarkup(ctx, &telego.EditMessageReplyMarkupParams{
			ChatID:      tu.ID(chat.ID),
			MessageID:   query.Message.GetMessageID(),
			ReplyMarkup: emptyKeyboard(),
		}); err != nil && !isNotModified(err) {
			telegramErrorLog(b.log, err).Warn("remove spam vote DM buttons", "owner", voter, "message_id", query.Message.GetMessageID())
		}
	}

	// Мёртвый чат (отклонён владельцем, бот кикнут, чат вне ALLOWED_CHATS)
	// вердиктов не выносит: оставшаяся плашка живёт до суточного свипа, а
	// золотой голос привёл бы к глобальному бану через banEverywhere.
	if !b.chatServiceable(chatID) {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).WithText("Голосование уже закрыто."))
		closeDMVote()
		return nil
	}

	v, found, err := b.db.GetSpamVote(b.runCtx, chatID, botMsgID)
	if err != nil {
		b.log.Warn("get spam vote", "err", err, "chat", chatID)
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).WithText("Не получилось — попробуй ещё раз."))
		return nil
	}
	closed := !found || time.Since(v.CreatedAt) >= spamVoteTTL
	if closed || (dm && v.TargetMsgID != sourceMsgID) {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).WithText("Голосование уже закрыто."))
		if closed {
			closeDMVote()
		}
		return nil
	}
	if voter == v.AuthorID {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).WithText("Нельзя голосовать за своё сообщение.").WithShowAlert())
		return nil
	}
	// Инициатор народного репорта (initiator_id ≠ 0) тоже лишён голоса в
	// своём же голосовании — как и его цель. Проверка ДО золотого голоса:
	// даже админ-инициатор закрывает репорт чужими руками.
	if v.InitiatorID != 0 && voter == v.InitiatorID {
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Автор жалобы не может участвовать в голосовании.").
				WithShowAlert())
		return nil
	}
	// В кэш имён: уведомление владельцу о вердикте рендерит голосовавших по id.
	b.rememberUser(b.runCtx, storage.UserInfo{
		UserID:    query.From.ID,
		FirstName: query.From.FirstName,
		LastName:  query.From.LastName,
		Username:  query.From.Username,
	})

	voteWord := "не спам"
	if isSpamVote {
		voteWord = "спам"
	}

	// Золотой голос: админ или владелец бота решает единолично (isGoldenVoice).
	if b.isGoldenVoice(chatID, voter) {
		b.log.Info("spam vote ballot", "chat", chatID, "bot_msg", botMsgID,
			"voter", userLabel(query.From), "vote", voteWord, "golden", true)
		// Тост после сохранения вердикта: проигравшему параллельному
		// админу честное «уже закрыто», а не ложное «решено».
		role := "админ "
		toast := "Решено голосом админа."
		owner := b.isOwner(voter)
		if owner {
			role = "владелец "
			toast = "Решение владельца принято."
		}
		// В ЛС исходник находится в отдельном сообщении. Для группы сверяем и сам клик.
		confirmSample := owner && (dm || voteSampleMatches(v, query.Message.Message()))
		taken, err := b.acceptSpamVerdict(v, confirmSample, func(int, int) (bool, string, bool) {
			return isSpamVote, role + userLabel(query.From), time.Since(v.CreatedAt) < spamVoteTTL
		})
		if err != nil {
			toast = "Не удалось сохранить решение — попробуй ещё раз."
		} else if !taken {
			toast = "Голосование уже закрыто."
		}
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).WithText(toast))
		if err == nil {
			closeDMVote()
		}
		return nil
	}

	// Гейт доверия: голос учитывается только от участников с историей в ЭТОМ
	// чате — тот же порог, что у белого списка спам-чека. Иначе пара свежих
	// подставных аккаунтов снимала бы плашку («не спам») или, наоборот,
	// подтверждала ложный вердикт LLM — а он эскалирует в banEverywhere и
	// глобальную базу спамеров. Сознательно пер-чатово, без кросс-чатового
	// доверия maybeSpamCheck: голос — про репутацию в этом чате. Ошибка БД —
	// fail-closed: неучтённый голос дешевле накрученного вердикта.
	s, err := b.db.GetChatSettings(b.runCtx, chatID)
	if err != nil {
		b.log.Warn("spam vote settings", "err", err, "chat", chatID, "voter", voter)
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).WithText("Не удалось прочитать настройки голосования. Попробуй позже."))
		return nil
	}
	total, err := b.db.UserMessageTotal(b.runCtx, chatID, voter)
	if err != nil || total <= effectiveSpamWhitelist(s) {
		if err != nil {
			b.log.Warn("spam vote trust gate", "err", err, "chat", chatID, "voter", voter)
		} else {
			b.log.Info("spam vote ballot rejected — voter below trust threshold",
				"chat", chatID, "bot_msg", botMsgID,
				"voter", userLabel(query.From), "vote", voteWord, "msg_total", total)
		}
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).
				WithText("Голосовать могут участники с историей сообщений в этом чате.").
				WithShowAlert())
		return nil
	}

	ok, err := b.db.UpsertBallot(b.runCtx, chatID, botMsgID, voter, isSpamVote, spamVoteTTL)
	if err != nil {
		b.log.Warn("upsert ballot", "err", err, "chat", chatID)
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).WithText("Не получилось — попробуй ещё раз."))
		return nil
	}
	if !ok {
		// Голосование закрылось в окне между чтением плашки и записью:
		// сироту-бюллетень не создаём, юзеру честное «закрыто».
		_ = b.api.AnswerCallbackQuery(ctx,
			tu.CallbackQuery(query.ID).WithText("Голосование уже закрыто."))
		return nil
	}
	yes, no, err := b.db.CountBallots(b.runCtx, chatID, botMsgID)
	if err != nil {
		// Бюллетень уже записан (UpsertBallot выше) — голос УЧТЁН, просто
		// не перерисовалась плашка; честный ack вместо спиннера.
		b.log.Warn("count ballots", "err", err, "chat", chatID)
		_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID).WithText("Голос учтён."))
		return nil
	}
	_ = b.api.AnswerCallbackQuery(ctx, tu.CallbackQuery(query.ID).WithText("Голос учтён."))
	b.log.Info("spam vote ballot", "chat", chatID, "bot_msg", botMsgID,
		"voter", userLabel(query.From), "vote", voteWord,
		"tally", fmt.Sprintf("%d:%d", yes, no))

	margin := effectiveSpamVoteMargin(s)
	switch _, decided := voteVerdict(yes, no, margin); {
	case decided:
		b.acceptTalliedSpamVerdict(v, margin)
	default:
		// Обновляем счёт на плашке; клавиатура остаётся той же.
		// Повторный тап того же голоса даёт байт-в-байт тот же текст —
		// «message is not modified» здесь ожидаем, не предупреждение.
		text, kb := b.voteView(v, yes, no, margin)
		if _, err := b.api.EditMessageText(b.runCtx, &telego.EditMessageTextParams{
			ChatID:      tu.ID(chatID),
			MessageID:   botMsgID,
			Text:        text,
			ParseMode:   telego.ModeHTML,
			ReplyMarkup: kb,
		}); err != nil && !isNotModified(err) {
			b.log.Warn("edit spam vote tally", "err", err, "chat", chatID)
		}
	}
	return nil
}

// voteView — текст и клавиатура плашки по её типу: TargetMsgID == 0 —
// профильная («забанить по профилю?»), InitiatorID != 0 — народный репорт
// /spam (заголовок с инициатором), иначе — обычная ИИ-плашка.
func (b *Bot) voteView(v storage.SpamVote, yes, no, margin int) (string, *telego.InlineKeyboardMarkup) {
	if v.TargetMsgID == 0 {
		infos, err := b.db.GetUserInfos(b.runCtx, []int64{v.AuthorID})
		if err != nil {
			infos = map[int64]storage.UserInfo{}
		}
		return profileVoteText(mentionOrID(infos, v.AuthorID), yes, no, margin),
			profileVoteKeyboard()
	}
	if v.InitiatorID != 0 {
		ids := []int64{v.InitiatorID, v.AuthorID}
		infos, err := b.db.GetUserInfos(b.runCtx, ids)
		if err != nil {
			infos = map[int64]storage.UserInfo{}
		}
		return manualVoteText(mentionOrID(infos, v.InitiatorID),
			mentionOrID(infos, v.AuthorID), yes, no, margin), spamVoteKeyboard(0)
	}
	return spamVoteText(yes, no, margin), spamVoteKeyboard(0)
}

// voteReason собирает причину события «vote:<id,id,...>» из голосов «за».
// Золотой голос админа приходит без бюллетеня в БД — тогда причина просто
// "vote:" (кто решил, видно в why-логе и уведомлении владельцу).
func voteReason(ballots []storage.Ballot) string {
	var sb strings.Builder
	sb.WriteString(storage.ReasonVotePrefix)
	first := true
	for _, bl := range ballots {
		if !bl.IsSpam {
			continue
		}
		if !first {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, "%d", bl.VoterID)
		first = false
	}
	return sb.String()
}

// voteVerdict — чистая логика кворума: |за − против| ≥ margin решает.
func voteVerdict(yes, no, margin int) (isSpam, decided bool) {
	switch {
	case yes-no >= margin:
		return true, true
	case no-yes >= margin:
		return false, true
	}
	return false, false
}

// reconcileSpamVotes — одноразово на старте: пересчитываем бюллетени живых
// голосований. Кворум, набранный прямо перед крахом (бюллетень записан,
// пересчёт не успел), иначе дожил бы до суточного свипа и был бы смыт как
// «истёк без кворума» — при том, что сообщество решение приняло. Только на
// старте: на каждом тике он гонял бы пересчёт наперегонки с живым голосованием.
func (b *Bot) reconcileSpamVotes(ctx context.Context) {
	// Синтетические lock-строки сюда сознательно НЕ заглядывают: их снимает
	// DeleteSpamLocks синхронно в Run до приёма апдейтов (реконсиляция идёт
	// параллельно приёму — DELETE отсюда мог бы снести замок живого репорта).
	// Пересчёт замок не тронет: бюллетеней у него нет — ни кворума, ни Take.
	b.resumeSpamVerdicts(ctx)
	active, err := b.db.YoungSpamVotes(ctx, time.Now().Add(-spamVoteTTL))
	if err != nil {
		b.log.Warn("reconcile spam votes", "err", err)
		return
	}
	for _, v := range active {
		// Мёртвый чат вердиктов не исполняет — тот же гейт, что у sv:-колбэков:
		// иначе реконсиляция на старте отменила бы фикс 986b872, исполняя
		// banRevoke + banEverywhere из чата, отклонённого/покинутого офлайн.
		// Строку не оставляем — свипер снял бы её только через сутки.
		serviceable, err := b.chatServiceableChecked(ctx, v.ChatID)
		if err != nil {
			b.log.Warn("reconcile spam votes: check chat", "err", err, "chat", v.ChatID)
			continue
		}
		if !serviceable {
			if _, err := b.db.TakeSpamVote(ctx, v.ChatID, v.BotMsgID); err != nil {
				b.log.Warn("reconcile: drop vote of unserviceable chat", "err", err, "chat", v.ChatID)
			}
			continue
		}
		yes, no, err := b.db.CountBallots(ctx, v.ChatID, v.BotMsgID)
		if err != nil {
			b.log.Warn("reconcile spam votes: count", "err", err, "chat", v.ChatID)
			continue
		}
		settings, err := b.db.GetChatSettings(ctx, v.ChatID)
		if err != nil {
			b.log.Warn("reconcile spam votes: settings", "err", err, "chat", v.ChatID)
			continue
		}
		margin := effectiveSpamVoteMargin(settings)
		if _, decided := voteVerdict(yes, no, margin); decided {
			b.log.Info("quorum reached before restart — executing verdict",
				"chat", v.ChatID, "bot_msg", v.BotMsgID, "tally", fmt.Sprintf("%d:%d", yes, no))
			b.acceptTalliedSpamVerdict(v, margin)
		}
	}
}

// spamVoteSweepLoop закрывает голосования без кворума: раз в час снимает
// плашки старше spamVoteTTL. Немедленного свипа на старте нет сознательно:
// он выигрывал бы гонку у reconcileChats (два локальных чтения SQLite против
// сетевого GetChatMember на каждый чат), читал бы ещё не сверенную строку
// реестра как approved и исполнял вердикт мёртвого чата глобально — стартовый
// свип делает reconcile-горутина ПОСЛЕ reconcileChats/reconcileSpamVotes
// (см. Run).
func (b *Bot) spamVoteSweepLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.sweepExpiredVotes(ctx)
		}
	}
}

// sweepExpiredVotes — один проход свипа: чистка устаревших приветствий и
// закрытие голосований без кворума старше spamVoteTTL.
func (b *Bot) sweepExpiredVotes(ctx context.Context) {
	// Заодно чистим устаревшие записи приветствий: сообщения старше 48 ч
	// Telegram боту удалять не даёт, их id бесполезны.
	if err := b.db.PruneGreetings(ctx, time.Now().Add(-48*time.Hour)); err != nil {
		b.log.Warn("prune greetings", "err", err)
	}
	expired, err := b.db.ExpiredSpamVotes(ctx, time.Now().Add(-spamVoteTTL))
	if err != nil {
		b.log.Warn("expired spam votes", "err", err)
		return
	}
	for _, v := range expired {
		// Последний шанс кворума: резолв мог не состояться и БЕЗ
		// рестарта — упавший CountBallots или паника хендлера между
		// бюллетенем и пересчётом оставляли набранный кворум в таблице,
		// и свип сметал его как «истёкший». Мёртвый чат вердиктов не
		// исполняет — его голосования просто снимаются ниже.
		serviceable, err := b.chatServiceableChecked(ctx, v.ChatID)
		if err != nil {
			b.log.Warn("spam vote sweep: check chat", "err", err, "chat", v.ChatID)
			continue
		}
		if serviceable {
			settings, err := b.db.GetChatSettings(ctx, v.ChatID)
			if err != nil {
				b.log.Warn("spam vote sweep: settings", "err", err, "chat", v.ChatID)
				continue
			}
			yes, no, err := b.db.CountBallots(ctx, v.ChatID, v.BotMsgID)
			if err != nil {
				b.log.Warn("spam vote sweep: count ballots", "err", err, "chat", v.ChatID)
				continue
			}
			margin := effectiveSpamVoteMargin(settings)
			if _, decided := voteVerdict(yes, no, margin); decided {
				b.log.Info("expired vote has a reached quorum — executing",
					"chat", v.ChatID, "bot_msg", v.BotMsgID,
					"tally", fmt.Sprintf("%d:%d", yes, no))
				b.acceptTalliedSpamVerdict(v, margin)
				continue
			}
		}
		taken, err := b.db.TakeSpamVote(ctx, v.ChatID, v.BotMsgID)
		if err != nil || !taken {
			continue
		}
		// BotMsgID <= 0 — синтетическая строка-замок golden/reply-spam-репорта
		// (bot_msg_id = -authorID): сообщения нет, удалять нечего (инвариант
		// проекта — deleteMessage только с реальным id > 0). Обычно такие
		// строки снимает стартовый DeleteSpamLocks — сюда доходят лишь
		// пережившие нештатный release в долгоживущем процессе.
		if v.BotMsgID > 0 {
			if err := b.deleteMessage(ctx, v.ChatID, v.BotMsgID); err != nil {
				b.log.Warn("delete expired spam vote message", "err", err, "chat", v.ChatID)
			}
		}
		b.log.Info("spam vote expired without quorum",
			"chat", v.ChatID, "user", v.AuthorID)
	}
}
