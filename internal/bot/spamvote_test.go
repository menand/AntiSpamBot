package bot

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"

	"github.com/menand/AntiSpamBot/internal/storage"
)

// TestSpamVoteSweepAndReconcile — стартовый reconcile и свип исполняют
// кворум только живого чата; мёртвый чат голосование теряет без бана.
func TestSpamVoteSweepAndReconcile(t *testing.T) {
	tests := []struct {
		name          string
		registered    bool // чат в реестре (serviceable) или нет
		expired       bool // голосование старше spamVoteTTL
		yesBallots    int
		wantBan       bool
		wantVoteTaken bool
	}{
		{"кворум до рестарта — исполняем", true, false, 3, true, true},
		{"мёртвый чат — снимаем без бана", false, false, 3, false, true},
		{"кворума нет — строка живёт", true, false, 1, false, false},
		{"истёкшее с кворумом живого чата — свип исполняет", true, true, 3, true, true},
		{"истёкшее мёртвого чата — свип снимает", false, true, 3, false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b, db, _ := newFlowBot(t)
			if tc.registered {
				serviceableChat(t, b, db, testChatID)
			}
			createdAt := time.Now()
			if tc.expired {
				createdAt = createdAt.Add(-spamVoteTTL - time.Hour)
			}
			if err := db.PutSpamVote(ctx, storage.SpamVote{
				ChatID: testChatID, BotMsgID: 7, AuthorID: testUserID,
				Prob: 100, CreatedAt: createdAt,
			}); err != nil {
				t.Fatal(err)
			}
			for i := range tc.yesBallots {
				if _, err := db.UpsertBallot(ctx, testChatID, 7, int64(100+i), true, 2*spamVoteTTL); err != nil {
					t.Fatal(err)
				}
			}

			b.reconcileSpamVotes(ctx)
			b.sweepExpiredVotes(ctx)

			if _, found, err := db.GetSpamVote(ctx, testChatID, 7); err != nil {
				t.Fatal(err)
			} else if found == tc.wantVoteTaken {
				t.Fatalf("vote found=%v, want taken=%v", found, tc.wantVoteTaken)
			}
			banned, err := db.IsSpamBanned(ctx, testUserID)
			if err != nil {
				t.Fatal(err)
			}
			if banned != tc.wantBan {
				t.Fatalf("IsSpamBanned = %v, want %v", banned, tc.wantBan)
			}
			kinds := statsKinds(t, db, testChatID, testUserID)
			if want := boolInt(tc.wantBan); kinds[storage.EventSpamBan] != want {
				t.Fatalf("spamban events = %d, want %d (%v)",
					kinds[storage.EventSpamBan], want, kinds)
			}
		})
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TestSpamVoteCallbackStrictParser — чужой/битый payload не голосует.
func TestSpamVoteCallbackStrictParser(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	if err := db.PutSpamVote(context.Background(), storage.SpamVote{
		ChatID: testChatID, BotMsgID: 7, AuthorID: 42, Prob: 100, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	// isGoldenVoice для voter=100 вызывает isChatAdminFresh -> getChatMember для user_id=100
	// Нужно вернуть "member", чтобы не сработал золотой голос
	fc.respSeq["getChatMember"] = []string{
		`{"status":"member","user":{"id":100,"is_bot":false,"first_name":"Голосующий"}}`,
	}
	for _, data := range []string{"sv:2", "sv:", "sv:0x", "sv:01", "SV:1"} {
		query := telego.CallbackQuery{
			ID:   "q",
			From: telego.User{ID: 100, FirstName: "Голосующий"},
			Data: data,
			Message: &telego.Message{
				MessageID: 7,
				Chat:      telego.Chat{ID: testChatID, Type: "supergroup"},
			},
		}
		if err := b.handleSpamVoteCallback(nil, query); err != nil {
			t.Fatalf("data %q: %v", data, err)
		}
		yes, no, err := db.CountBallots(context.Background(), testChatID, 7)
		if err != nil {
			t.Fatal(err)
		}
		if yes+no != 0 {
			t.Fatalf("data %q produced ballots (%d:%d), want none", data, yes, no)
		}
	}
	// Валидные payload-ы по-прежнему голосуют. Голосу даём пер-чатовый
	// тотал выше порога доверия (default 5) — гейт бюллетеня.
	for range 10 {
		if _, err := db.RecordMessage(context.Background(), testChatID, 100,
			time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// Повторное нажатие тем же голосующим ПЕРЕКЛЮЧает бюллетень, не плодит.
	for _, tc := range []struct {
		data    string
		yes, no int
	}{
		{"sv:1", 1, 0},
		{"sv:0", 0, 1},
	} {
		query := telego.CallbackQuery{
			ID:   "q",
			From: telego.User{ID: 100, FirstName: "Голосующий"},
			Data: tc.data,
			Message: &telego.Message{
				MessageID: 7,
				Chat:      telego.Chat{ID: testChatID, Type: "supergroup"},
			},
		}
		if err := b.handleSpamVoteCallback(nil, query); err != nil {
			t.Fatalf("data %q: %v", tc.data, err)
		}
		yes, no, err := db.CountBallots(context.Background(), testChatID, 7)
		if err != nil {
			t.Fatal(err)
		}
		if yes != tc.yes || no != tc.no {
			t.Fatalf("data %q: ballots %d:%d, want %d:%d", tc.data, yes, no, tc.yes, tc.no)
		}
	}
}

// TestBanEverywhereCrossChat — кросс-бан пропускает исходный чат, не-группы,
// необслуживаемые и доверенные чаты; остальные банит одним выстрелом c
// revoke и гасит их активные проверки.
func TestBanEverywhereCrossChat(t *testing.T) {
	ctx := context.Background()
	b, db, fc := newFlowBot(t)

	origin := int64(-100100)
	target := int64(-100200)
	trusted := int64(-100300)
	pendingChat := int64(-100500)
	serviceableChat(t, b, db, origin)  // исходный — мимо
	serviceableChat(t, b, db, target)  // должен получить бан
	serviceableChat(t, b, db, trusted) // доверенный — мимо
	if err := db.AddTrusted(ctx, trusted, testUserID, time.Now()); err != nil {
		t.Fatal(err)
	}
	b.rememberChat(ctx, storage.ChatInfo{ChatID: pendingChat, Title: "Pending", Type: "supergroup"})
	if err := db.SetChatApproval(ctx, pendingChat, storage.ChatPending); err != nil {
		t.Fatal(err)
	}
	// У целевого чата активная капча: кросс-бан обязан её погасить.
	putCaptcha(b, db, target, testUserID, 60)

	var mu sync.Mutex
	var banned []struct {
		ChatID         int64 `json:"chat_id"`
		RevokeMessages bool  `json:"revoke_messages"`
	}
	fc.errWhen = func(method string, data *telegoapi.RequestData) bool {
		if method == "banChatMember" && data != nil {
			var p struct {
				ChatID         int64 `json:"chat_id"`
				RevokeMessages bool  `json:"revoke_messages"`
			}
			if json.Unmarshal(data.BodyRaw, &p) == nil {
				mu.Lock()
				banned = append(banned, p)
				mu.Unlock()
			}
		}
		return false
	}

	verdict := seedConfirmedCrossBan(t, b, origin, target, trusted, pendingChat)
	links, err := b.banEverywhere(ctx, verdict)
	if err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(banned) != 1 || banned[0].ChatID != target || !banned[0].RevokeMessages {
		t.Fatalf("banned = %+v, want ровно [%d] c revoke", banned, target)
	}
	if len(links) != 1 {
		t.Fatalf("links = %v, want one entry", links)
	}
	// Сиротская капча целевого чата погашена.
	if _, ok := b.store.Get(target, testUserID); ok {
		t.Fatal("cross-ban must cancel the target chat's captcha")
	}
}

// TestGoldenVoteInstantResolve — админский клик sv: исполняет вердикт без
// кворума (живая проверка админства мимо кэша); автор за себя не голосует
// даже будучи админом.
func TestGoldenVoteInstantResolve(t *testing.T) {
	original := &telego.Message{MessageID: 555, Text: "group-sample"}
	adminJSON := `{"status":"administrator","user":{"id":9,"is_bot":false,"first_name":"A"}}`
	voteQuery := func(voter int64, data string) telego.CallbackQuery {
		return telego.CallbackQuery{
			ID: "q", From: telego.User{ID: voter, FirstName: "Голосующий"}, Data: data,
			Message: &telego.Message{MessageID: 7, ReplyToMessage: original,
				Chat: telego.Chat{ID: testChatID, Type: "supergroup"}},
		}
	}
	seedVote := func(t *testing.T, db *storage.DB) {
		t.Helper()
		if err := db.PutSpamVote(context.Background(), storage.SpamVote{
			ChatID: testChatID, BotMsgID: 7, TargetMsgID: 555,
			Fingerprint: spamFingerprint(original), SamplePreview: "preview",
			AuthorID: 43, Prob: 100, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name        string
		data        string
		wantBans    int
		wantSpamBan bool
		owner       bool
	}{
		{"админ: спам — banRevoke", "sv:1", 1, true, false},
		{"владелец: спам", "sv:1", 1, true, true},
		{"админ: не спам — только плашка", "sv:0", 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b, db, fc := newFlowBot(t)
			serviceableChat(t, b, db, testChatID)
			if tc.owner {
				b.cfg.OwnerIDs = map[int64]struct{}{9: {}}
			} else {
				fc.respSeq["getChatMember"] = []string{adminJSON, ""}
			}
			seedVote(t, db)

			if err := b.handleSpamVoteCallback(nil, voteQuery(9, tc.data)); err != nil {
				t.Fatal(err)
			}
			if got := fc.callCount("banChatMember"); got != tc.wantBans {
				t.Fatalf("banChatMember calls = %d, want %d", got, tc.wantBans)
			}
			if banned, err := db.IsSpamBanned(ctx, 43); err != nil || banned != tc.wantSpamBan {
				t.Fatalf("IsSpamBanned = %v (err %v), want %v", banned, err, tc.wantSpamBan)
			}
			if known, err := db.TrackSpamMessage(ctx, -2, 77, 1, spamFingerprint(original)); err != nil || known != tc.owner {
				t.Fatalf("group vote approval: known=%v err=%v", known, err)
			}
			if samples, err := db.DueSpamSamples(ctx, testBotID, 10, time.Now()); err != nil || len(samples) != boolInt(tc.wantSpamBan && !tc.owner) {
				t.Fatalf("pending samples: %v %v", samples, err)
			}
			kinds := statsKinds(t, db, testChatID, 43)
			if kinds[storage.EventSpamBan] != boolInt(tc.wantSpamBan) {
				t.Fatalf("spamban events = %d (%v)", kinds[storage.EventSpamBan], kinds)
			}
			if _, found, err := db.GetSpamVote(ctx, testChatID, 7); err != nil || found {
				t.Fatalf("vote found=%v err=%v, want taken", found, err)
			}
		})
	}

	t.Run("автор не голосует за себя", func(t *testing.T) {
		ctx := context.Background()
		b, db, fc := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		fc.resp["getChatMember"] = adminJSON // даже админ-автор бессилен
		seedVote(t, db)

		if err := b.handleSpamVoteCallback(nil, voteQuery(43, "sv:1")); err != nil {
			t.Fatal(err)
		}
		if fc.callCount("banChatMember") != 0 {
			t.Fatal("self-vote must never resolve")
		}
		if _, found, _ := db.GetSpamVote(ctx, testChatID, 7); !found {
			t.Fatal("vote must survive a self-vote")
		}
	})
}

// TestSpamVoteMarginResolutionHandlerLevel — кворум добывается прямо в
// хендлере тремя доверенными голосующими: до порога голосование живёт,
// третий «за» исполняет бан.
func TestSpamVoteMarginResolutionHandlerLevel(t *testing.T) {
	ctx := context.Background()
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	if err := db.PutSpamVote(ctx, storage.SpamVote{
		ChatID: testChatID, BotMsgID: 7, TargetMsgID: 555,
		AuthorID: 43, Prob: 100, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	for voter := int64(101); voter <= 103; voter++ { // доверие: тотал > дефолтных 5
		for range 10 {
			if _, err := db.RecordMessage(ctx, testChatID, voter, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}
	// isGoldenVoice для каждого голосующего вызывает getChatMember -> вернуть member
	fc.respSeq["getChatMember"] = []string{
		`{"status":"member","user":{"id":101,"is_bot":false,"first_name":"Голосующий"}}`,
		`{"status":"member","user":{"id":102,"is_bot":false,"first_name":"Голосующий"}}`,
		`{"status":"member","user":{"id":103,"is_bot":false,"first_name":"Голосующий"}}`,
	}
	press := func(voter int64) { pressSpamVote(t, b, 7, voter) }

	press(101)
	press(102)
	if _, found, err := db.GetSpamVote(ctx, testChatID, 7); err != nil || !found {
		t.Fatalf("vote must survive below margin (found=%v err=%v)", found, err)
	}
	if fc.callCount("banChatMember") != 0 {
		t.Fatal("must not punish below margin")
	}

	press(103)
	if fc.callCount("banChatMember") != 1 {
		t.Fatal("margin reached → ровно один banRevoke")
	}
	if banned, err := db.IsSpamBanned(ctx, 43); err != nil || !banned {
		t.Fatalf("IsSpamBanned = %v (err %v), want true", banned, err)
	}
	if kinds := statsKinds(t, db, testChatID, 43); kinds[storage.EventSpamBan] != 1 {
		t.Fatalf("spamban events = %d (%v)", kinds[storage.EventSpamBan], kinds)
	}
}

// TestSpamReportTrustGateFailClosed — ошибка чтения БД на пути до плашки НЕ
// пропускает репорт: fail-closed (после реордеринга гейтов закрытая БД валится
// раньше — на pending-проверке или trust-гейте, но инвариант тот же:
// непроверенное состояние = отказ, а не плашка).
func TestSpamReportTrustGateFailClosed(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	cmd := reportCommand(9, &telego.User{ID: 42, FirstName: "Цель"})

	// Прогреваем кэш апрува: иначе команда упрётся в самый первый гейт
	// (chatServiceable), и тест проверял бы его, а не fail-closed пути репорта.
	b.setApprovalCache(testChatID, true)
	_ = db.Close() // sql.ErrConnDone на любом обращении к БД
	if err := b.handleSpamCommand(nil, cmd); err != nil {
		t.Fatal(err)
	}
	// Отказ-сообщение отправить можно, плашку и бан — нет: инвариант
	// fail-closed именно в отсутствии исполнения.
	if n := fc.callCount("banChatMember"); n != 0 {
		t.Fatalf("DB failure must not ban (banChatMember=%d)", n)
	}
	for _, body := range fc.callBodies("sendMessage") {
		if strings.Contains(body, "Жалоба:") || strings.Contains(body, "sv:1") {
			t.Fatalf("DB failure must fail CLOSED — плашка не создаётся:\n%s", body)
		}
	}
}

// TestSpamReportBelowTrustRefused — новичок без истории репортить не может.
func TestSpamReportBelowTrustRefused(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	// handleSpamCommand: isGoldenVoice для репортера (9) -> getChatMember для 9
	// guardModTarget: canManageChat -> isChatAdminFresh для цели (777)
	fc.respSeq["getChatMember"] = []string{
		`{"status":"member","user":{"id":9,"is_bot":false,"first_name":"Репортёр"}}`,
		`{"status":"member","user":{"id":777,"is_bot":false,"first_name":"Цель"}}`,
	}
	if err := b.handleSpamCommand(nil, reportCommand(9, &telego.User{ID: 777})); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(fc.callBodies("sendMessage"), "\n")
	if !strings.Contains(got, "историей сообщений") {
		t.Fatalf("want trust refusal, got:\n%s", got)
	}
}

// TestSpamVoteInitiatorExcludedBeforeGolden — инициатор не голосует в своём
// репорте даже золотым голосом админа.
func TestSpamVoteInitiatorExcludedBeforeGolden(t *testing.T) {
	ctx := context.Background()
	voteQuery := func(voter int64) telego.CallbackQuery {
		return telego.CallbackQuery{
			ID:   "q",
			From: telego.User{ID: voter, FirstName: "Инициатор"},
			Data: "sv:1",
			Message: &telego.Message{MessageID: 7,
				Chat: telego.Chat{ID: testChatID, Type: "supergroup"}},
		}
	}

	for _, tc := range []struct {
		name       string
		adminVoter bool
	}{
		{"простой инициатор", false},
		{"админ-инициатор без золотого голоса", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, db, fc := newFlowBot(t)
			serviceableChat(t, b, db, testChatID)
			if tc.adminVoter {
				fc.resp["getChatMember"] =
					`{"status":"administrator","user":{"id":7,"is_bot":false,"first_name":"И"}}`
			}
			if err := db.PutSpamVote(ctx, storage.SpamVote{
				ChatID: testChatID, BotMsgID: 7, TargetMsgID: 555,
				AuthorID: 42, InitiatorID: 7, Prob: 100, CreatedAt: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			if err := b.handleSpamVoteCallback(nil, voteQuery(7)); err != nil {
				t.Fatal(err)
			}
			if n := fc.callCount("banChatMember"); n != 0 {
				t.Fatalf("инициатор не должен резолвить вердикт (banChatMember=%d)", n)
			}
			if _, found, _ := db.GetSpamVote(ctx, testChatID, 7); !found {
				t.Fatal("голосование должно пережить клик инициатора")
			}
		})
	}
}

// TestResolveReportTarget — только реплай: приветствие/сообщение ок,
// сообщения сторонних ботов допустимы, наши служебные сообщения — нет.
func TestResolveReportTarget(t *testing.T) {
	ctx := context.Background()
	b, db, _ := newFlowBot(t)

	cases := []struct {
		name   string
		r      *telego.Message
		putGrt bool
		wantID int64
		wantOK bool
	}{
		{"реплай на обычное сообщение", &telego.Message{MessageID: 1, From: &telego.User{ID: 8}}, false, 8, true},
		{"реплай на приветствие бота", &telego.Message{MessageID: 77, From: &telego.User{ID: 42, IsBot: true}}, true, 8, true},
		{"реплай на чужую плашку бота", &telego.Message{MessageID: 78, From: &telego.User{ID: 42, IsBot: true}}, false, 0, false},
		{"сторонний бот", &telego.Message{MessageID: 2, From: &telego.User{ID: 99, IsBot: true}}, false, 99, true},
		{"сервисный Telegram отклонён", &telego.Message{MessageID: 3, From: &telego.User{ID: 777000}}, false, 0, false},
		{"канал-цель (отрицательный id) отклонён", &telego.Message{MessageID: 4, From: &telego.User{ID: -100500}}, false, 0, false},
		{"без From", &telego.Message{MessageID: 6}, false, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.putGrt {
				if err := db.PutGreeting(ctx, testChatID, 8, 77, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			gotID, ok := b.resolveReportTarget(testChatID, tc.r)
			if ok != tc.wantOK || gotID != tc.wantID {
				t.Fatalf("got (%d,%v), want (%d,%v)", gotID, ok, tc.wantID, tc.wantOK)
			}
		})
	}
}

func TestSpamSampleEditedWhileSendingVote(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	fp := spamFingerprint(&telego.Message{Text: "original"})
	v := storage.SpamVote{ChatID: testChatID, AuthorID: testUserID, TargetMsgID: 110, Fingerprint: fp, SamplePreview: "snapshot", CreatedAt: time.Now()}
	fc.resp["sendMessage"] = `{"message_id":120,"chat":{"id":-100100,"type":"supergroup"},"reply_to_message":{"message_id":110,"text":"original"}}`
	marked := false
	fc.errWhen = func(method string, _ *telegoapi.RequestData) bool {
		if method == "sendMessage" && !marked {
			marked = true
			if err := db.MarkSpamEdit(b.runCtx, testChatID, 110, spamFingerprint(&telego.Message{Text: "changed"})); err != nil {
				t.Error(err)
			}
		}
		return false
	}
	id, out := b.createSpamPlashka("test", &telego.SendMessageParams{ChatID: telego.ChatID{ID: testChatID}, Text: "vote"}, v)
	if !marked || out != plashkaSent {
		t.Fatal("setup failed")
	}
	b.cfg.OwnerIDs = map[int64]struct{}{200: {}}
	err := b.handleSpamVoteCallback(nil, telego.CallbackQuery{ID: "test", From: telego.User{ID: 200}, Message: &telego.Message{MessageID: id, Chat: telego.Chat{ID: testChatID, Type: "supergroup"}, ReplyToMessage: &telego.Message{MessageID: 110, Text: "original"}}, Data: "sv:1"})
	if err != nil {
		t.Fatal(err)
	}
	if fc.callCount("banChatMember") != 1 {
		t.Fatal("failed local ban")
	}
	known, err := db.TrackSpamMessage(b.runCtx, testChatID, 999, 930, fp)
	if err != nil {
		t.Fatal(err)
	}
	if known {
		t.Error("original automatically accepted despite edit before vote")
	}
}

func TestExpiredSpamVoteRejectsNewBallots(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	if err := db.PutSpamVote(b.runCtx, storage.SpamVote{ChatID: testChatID, BotMsgID: 101, AuthorID: testUserID, Prob: 100, CreatedAt: time.Now().Add(-spamVoteTTL - time.Minute)}); err != nil {
		t.Fatal(err)
	}
	b.cfg.OwnerIDs = map[int64]struct{}{200: {}}
	err := b.handleSpamVoteCallback(nil, telego.CallbackQuery{ID: "x", From: telego.User{ID: 200}, Data: "sv:1", Message: &telego.Message{MessageID: 101, Chat: telego.Chat{ID: testChatID, Type: "supergroup"}}})
	if err != nil {
		t.Fatal(err)
	}
	if fc.callCount("banChatMember") != 0 {
		t.Error("expired card caused ban")
	}
	if ok, err := db.UpsertBallot(b.runCtx, testChatID, 101, 201, true, spamVoteTTL); err != nil || ok {
		t.Fatalf("late ballot: %t %v", ok, err)
	}
	if _, found, err := db.GetSpamVote(b.runCtx, testChatID, 101); err != nil || !found {
		t.Fatal("expired vote removed before quorum recovery", err)
	}
}

func TestCrossBanChecksAdminBeforeFirstAttempt(t *testing.T) {
	b, db, fc := newFlowBot(t)
	for _, chat := range []int64{testChatID, migratedNewID} {
		serviceableChat(t, b, db, chat)
	}
	v := seedConfirmedCrossBan(t, b, testChatID, migratedNewID)
	fc.resp["getChatMember"] = `{"status":"administrator","user":{"id":7,"first_name":"admin"}}`
	if _, err := b.banEverywhere(b.runCtx, v); err != nil {
		t.Fatal(err)
	}
	if fc.callCount("banChatMember") > 0 {
		t.Error("role not checked on first cross-ban")
	}
}
