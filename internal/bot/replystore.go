package bot

import (
	"sync"
	"time"
)

// replyPending — одно активное ожидание «ответь на приветствие».
// Тот же паттерн гонок, что у captcha.Pending: единственный победитель
// забирает его через Take, Cancel идемпотентен через sync.Once.
type replyPending struct {
	ChatID        int64
	UserID        int64
	ExpiresAt     time.Time
	ThreadID      int // топик форума для повторных отправок якоря; 0 = без топика
	Stage         int // стадия серии напоминаний (1..captchaStages)
	GreetingMsgID int // message_id текущего якоря-приветствия (для stale-guard кнопки «Впустить»)

	// postponed — серия уже получила разовые «+5 минут» за мусорный ответ;
	// hintedStage — стадия, на которой автору уже показана подсказка о мусоре.
	// Оба поля — под мьютексом стора (Postpone/ClaimJunkHint), переживают
	// переходы стадий через Replace; при рестарте теряются (лишний раз щедро —
	// не несправедливо: после рестарта юзер максимум ещё раз получит +5).
	postponed   bool
	hintedStage int

	cancelOnce sync.Once
	cancelCh   chan struct{}
}

func (p *replyPending) Cancel()               { p.cancelOnce.Do(func() { close(p.cancelCh) }) }
func (p *replyPending) Done() <-chan struct{} { return p.cancelCh }

// replyStore — in-memory карта активных ожиданий (persist — pending_replies).
type replyStore struct {
	mu    sync.Mutex
	items map[chatUser]*replyPending
}

func newReplyStore() *replyStore {
	return &replyStore{items: make(map[chatUser]*replyPending)}
}

// Put взводит ожидание; уже висящее для той же пары отменяется (перезаход).
func (s *replyStore) Put(chatID, userID int64, expiresAt time.Time, threadID, stage, greetingMsgID int) *replyPending {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := chatUser{chatID, userID}
	if old, ok := s.items[k]; ok {
		old.Cancel()
	}
	if stage < 1 {
		stage = 1
	}
	p := &replyPending{ChatID: chatID, UserID: userID, ExpiresAt: expiresAt,
		ThreadID: threadID, Stage: stage, GreetingMsgID: greetingMsgID,
		cancelCh: make(chan struct{})}
	s.items[k] = p
	return p
}

// Get подсматривает активное ожидание, не изымая его — identity-проверка
// дедлайна цикла без передачи права разбираться с ним (забрать может только
// Take: ответ юзера, его выход, финальная кара).
func (s *replyStore) Get(chatID, userID int64) (*replyPending, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.items[chatUser{chatID, userID}]
	return p, ok
}

// Deadline — текущий дедлайн ожидания под мьютексом стора: Postpone может
// отодвинуть его в любой момент, читать поле напрямую нельзя (гонка с
// таймером цикла серии).
func (s *replyStore) Deadline(p *replyPending) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return p.ExpiresAt
}

// Postpone отодвигает дедлайн ожидания до at (если тот позже текущего) — «+5
// минут» за мусорный ответ — и только ОДИН РАЗ за серию: повторный вызов —
// no-op, иначе мусорными сообщениями можно было бы продлевать проверку
// бесконечно. Ожидание НЕ изымается: гонок с ответом/выходом/карой нет, кто
// первым решил, тот и разобрался с ним (identity-гвард под мьютексом).
// Возвращает (новый дедлайн, выдано ли продление этим вызовом); false также
// когда двигать некуда (at не позже текущего срока — продление не тратится).
func (s *replyStore) Postpone(chatID, userID int64, p *replyPending, at time.Time) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.items[chatUser{chatID, userID}]; !ok || cur != p {
		return time.Time{}, false
	}
	if p.postponed || !at.After(p.ExpiresAt) {
		return p.ExpiresAt, false
	}
	p.postponed = true
	p.ExpiresAt = at
	return p.ExpiresAt, true
}

// ClaimJunkHint — атомарный claim разовой (на стадию) подсказки автору
// мусорного ответа: параллельные мусорные сообщения не должны поднять шторм
// эфемерных отправок (прецедент ClaimWarned у карантина). На новой стадии
// серии подсказка снова разрешена: старое приветствие к тому времени удалено,
// прежнее объяснение в чате не висит.
func (s *replyStore) ClaimJunkHint(chatID, userID int64, p *replyPending) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.items[chatUser{chatID, userID}]; !ok || cur != p {
		return false
	}
	if p.hintedStage >= p.Stage {
		return false
	}
	p.hintedStage = p.Stage
	return true
}

// ReleaseJunkHint — откат claim'а, если подсказку не удалось доставить:
// следующее мусорное сообщение объяснит заново (тот же трейд-офф, что у
// ClearWarned карантина: лучше повторное объяснение, чем подсказка, которую
// никто не увидел).
func (s *replyStore) ReleaseJunkHint(chatID, userID int64, p *replyPending) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.items[chatUser{chatID, userID}]; ok && cur == p && p.hintedStage == p.Stage {
		p.hintedStage = p.Stage - 1
	}
}

// Take атомарно забирает ожидание: победитель (сообщение юзера, его выход,
// таймаут) разбирается с ним, проигравшие гонку получают ok=false.
func (s *replyStore) Take(chatID, userID int64) (*replyPending, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := chatUser{chatID, userID}
	p, ok := s.items[k]
	if ok {
		delete(s.items, k)
	}
	return p, ok
}

// TakeExpired — Take с проверкой срока под ОДНИМ мьютексом: финальная кара не
// должна изъять ожидание, которому только что выдали «+5 минут» (Postpone мог
// приземлиться между отдельной проверкой дедлайна в цикле и Take — иначе кара
// убила бы юзера, которому подсказка уже пообещала время). Проигравший
// возвращает false НЕ трогая store: либо ожидание уже разрешил кто-то другой
// (identity не сошлась), либо срок ещё не истёк (продлён — цикл перезаведёт сон).
func (s *replyStore) TakeExpired(chatID, userID int64, p *replyPending, now time.Time) (*replyPending, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := chatUser{chatID, userID}
	cur, ok := s.items[k]
	if !ok || cur != p || cur.ExpiresAt.After(now) {
		return nil, false
	}
	delete(s.items, k)
	return cur, true
}

// SetGreetingMsgID меняет привязку под тем же мьютексом, что и Put/Take.
// Запись SQLite выполняется до публикации ID, пока поколение ещё актуально.
func (s *replyStore) SetGreetingMsgID(expected *replyPending, msgID int, persist func(previousID int) bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.items[chatUser{expected.ChatID, expected.UserID}]; p == expected && persist(p.GreetingMsgID) {
		p.GreetingMsgID = msgID
		return true
	}
	return false
}

func (p *replyPending) matchesGreeting(msgID int) bool {
	return msgID > 0 && p.GreetingMsgID == msgID
}

func (s *replyStore) MatchGreeting(chatID, userID int64, msgID int) *replyPending {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.items[chatUser{chatID, userID}]
	if p != nil && p.matchesGreeting(msgID) {
		return p
	}
	return nil
}

// Replace — compare-and-swap перехода стадии: под тем же мьютексом меняет
// старый pending на следующий ТОЛЬКО если текущий всё ещё old. Закрывает окно
// между раздельными Take и Put: ответ юзера, проскочивший между ними, раньше
// промахивался бы мимо store и не записывал свой pass — серия продолжала бы
// наказывать молчанием написавшего. false = ожидание уже разрешил другой
// (изъятие состоялось), перевзводить нечего.
func (s *replyStore) Replace(chatID, userID int64, old *replyPending,
	expiresAt time.Time, threadID, stage, greetingMsgID int) (*replyPending, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := chatUser{chatID, userID}
	if cur, ok := s.items[k]; !ok || cur != old {
		return nil, false
	}
	if stage < 1 {
		stage = 1
	}
	// «+5 минут» могло приземлиться в окно перехода (Postpone правит
	// old.ExpiresAt под этим же мьютексом): срок следующей стадии — max
	// предложенного и текущего, иначе обещание подсказки потерялось бы, а
	// одноразовое продление сгорело. Обратный порядок (Postpone после Replace)
	// гвардится identity-проверкой Postpone и сюда не доходит.
	installed := expiresAt
	if old.ExpiresAt.After(installed) {
		installed = old.ExpiresAt
	}
	next := &replyPending{ChatID: chatID, UserID: userID, ExpiresAt: installed,
		ThreadID: threadID, Stage: stage, GreetingMsgID: greetingMsgID,
		// «+5 минут» — свойство СЕРИИ, а не стадии: переход не должен его
		// терять, иначе вторая порция мусора снова продлевала бы проверку.
		// hintedStage сбрасывается: подсказка на новой стадии снова уместна.
		postponed: old.postponed,
		cancelCh:  make(chan struct{})}
	s.items[k] = next
	return next, true
}

// TakeMatch изымает ожидание только при подтверждённой match идентичности
// (клик по той же клавиатуре) — проверка под тем же мьютексом, что и
// изъятие. Не совпало (или пусто) — store не трогается, ok=false.
func (s *replyStore) TakeMatch(chatID, userID int64, match func(p *replyPending) bool) (*replyPending, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := chatUser{chatID, userID}
	p, ok := s.items[k]
	if !ok || !match(p) {
		return nil, false
	}
	delete(s.items, k)
	return p, true
}

func (s *replyStore) putBack(p *replyPending) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := chatUser{p.ChatID, p.UserID}
	if s.items[k] == nil {
		s.items[k] = p
	} else {
		p.Cancel()
	}
}

// TakeChat забирает все ожидания чата (бот покинул чат).
func (s *replyStore) TakeChat(chatID int64) []*replyPending {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*replyPending
	for k, p := range s.items {
		if k.chatID == chatID {
			delete(s.items, k)
			out = append(out, p)
		}
	}
	return out
}
