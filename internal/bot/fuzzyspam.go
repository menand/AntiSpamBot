package bot

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/mymmrac/telego"
)

var (
	latinSpamLetters = []rune("авсдефгнийклмноркрстуввхуз")
	mixedWord        = regexp.MustCompile(`[а-яё][a-z]|[a-z][а-яё]`)
	digitInWord      = regexp.MustCompile(`\pL[0-9]+\pL`)
	spaceBeforeMark  = regexp.MustCompile(` +[,.;:!?]`)
	missingSpace     = regexp.MustCompile(`[а-яё][,.!?;:][а-яё]`)
	privateCall      = regexp.MustCompile(`(?:^|[^\pL\pN_])лс(?:$|[^\pL\pN_])|личк|личн(?:ые|ых|ое|ую|ом|ым)\s+(?:сообщ|чат)|личные|директ`)
	moneyAmount      = regexp.MustCompile(`[0-9][0-9 \x{a0}.,]*\s*(?:₽|\$|€|руб|тыс|[кр](?:$|[^\pL\pN_])|долл|млн)|[$€₽]\s*[0-9]`)
	chatMove         = regexp.MustCompile(`перенос|перенес|переез|переход|переед`)
	moveCall         = regexp.MustCompile(`кноп|перейт|ссыл|нажм`)
	jobOffer         = regexp.MustCompile(`подработ|заработ|работ[ауыеой]|ваканси|халтур|ворк|набор в команд|ищу людей|нужны люди|доход|зарплат|набираем`)
	spamWarning      = regexp.MustCompile(`осторож|это\s+(?:спам|развод|обман)|мошенни|(?:^|[^\pL])не\s+(?:переход|нажим|пишите)|пример\s+спама|внимание.{0,6}спам`)
)

func spamCyrillic(r rune) rune {
	if r >= 'a' && r <= 'z' {
		return latinSpamLetters[r-'a']
	}
	return r
}

func spamLetters(text string) []rune {
	letters := make([]rune, 0, len(text)/2)
	for _, r := range text {
		if unicode.IsLetter(r) {
			letters = append(letters, spamCyrillic(unicode.ToLower(r)))
		}
	}
	return letters
}

type spamSignals struct {
	points    int
	move, job bool
}

func scoreSpam(lower string) spamSignals {
	c := strings.Map(spamCyrillic, lower)
	move := chatMove.MatchString(c) && moveCall.MatchString(c)
	work, money, dm := jobOffer.MatchString(c), moneyAmount.MatchString(c), privateCall.MatchString(c)
	points := 0
	for _, r := range lower {
		if unicode.Is(unicode.Cf, r) || (unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t') || r == '\u034f' || r == '\u2800' || r == '\u3164' {
			points += 30
			break
		}
	}
	if mixedWord.MatchString(lower) {
		points += 25
	}
	if move {
		points += 30
	}
	if work {
		points += 15
	}
	if money {
		points += 10
	}
	if dm {
		points += 10
	}
	if len(spaceBeforeMark.FindAllStringIndex(c, 2)) == 2 {
		points += 10
	}
	if digitInWord.MatchString(c) {
		points += 10
	}
	if strings.Contains(lower, "  ") {
		points += 3
	}
	if missingSpace.MatchString(c) {
		points += 3
	}
	return spamSignals{points: points, move: move, job: work && money && dm}
}

// Выбираем минимальное сходство по более короткой строке. 0 запрещает совпадение.
func (s spamSignals) minSimilarity(length int, sameTemplate bool) int {
	switch {
	case length < 20:
		return 0
	case length < 50:
		switch {
		case s.points >= 50:
			return 85
		case s.points >= 30:
			return 95
		case s.points >= 10:
			return 100
		default:
			return 0
		}
	case s.points >= 55 && sameTemplate:
		return 65
	case s.points >= 40:
		return 85
	case s.points >= 20:
		return 95
	default:
		return 100
	}
}

// Расстояние Левенштейна в полосе допустимых правок. За порогом точное число не нужно.
func spamDistance(a, b []rune, limit int) int {
	if len(a) > len(b) {
		a, b = b, a
	}
	if len(b)-len(a) > limit {
		return limit + 1
	}
	for len(a) > 0 && a[0] == b[0] {
		a, b = a[1:], b[1:]
	}
	for len(a) > 0 && a[len(a)-1] == b[len(b)-1] {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	if len(a) == 0 {
		return len(b)
	}
	if limit == 0 {
		return 1
	}
	row := make([]int, len(a)+1)
	for j := range row {
		row[j] = j
	}
	for i := 1; i <= len(b); i++ {
		lo, hi := max(1, i-limit), min(len(a), i+limit)
		diagonal := row[lo-1]
		row[lo-1] = i
		if lo > 1 {
			row[lo-1] = limit + 1
		}
		best := limit + 1
		for j := lo; j <= hi; j++ {
			cost := diagonal
			if a[j-1] != b[i-1] {
				cost++
			}
			diagonal = row[j]
			row[j] = min(cost, row[j]+1, row[j-1]+1)
			best = min(best, row[j])
		}
		if best > limit {
			return limit + 1
		}
		if hi < len(a) {
			row[hi+1] = limit + 1
		}
	}
	return row[len(a)]
}

type fuzzySample struct {
	fingerprint, original string
	letters               []rune
	signals               spamSignals
}

func (b *Bot) fuzzySpamSamples(chatID int64) ([]fuzzySample, error) {
	b.fuzzyMu.Lock()
	defer b.fuzzyMu.Unlock()
	enabled, version, err := b.db.FuzzySpamState(b.runCtx, chatID)
	if err != nil || !enabled {
		return nil, err
	}
	if b.fuzzySamples != nil && b.fuzzyVersion == version {
		return b.fuzzySamples, nil
	}
	originals, err := b.db.FuzzySpamSamples(b.runCtx)
	if err != nil {
		return nil, err
	}
	// Сравнения идут вне блокировки, поэтому старый срез не перезаписываем.
	samples := make([]fuzzySample, 0, len(originals))
	for fingerprint, original := range originals {
		letters := spamLetters(original)
		if len(letters) >= 20 {
			samples = append(samples, fuzzySample{fingerprint, original, letters, scoreSpam(strings.ToLower(original))})
		}
	}
	b.fuzzySamples, b.fuzzyVersion = samples, version
	return samples, nil
}

func (b *Bot) similarSpam(m *telego.Message) string {
	text := m.Text
	if text == "" {
		text = m.Caption
	}
	letters := spamLetters(text)
	if len(letters) < 20 {
		return ""
	}
	lower := strings.ToLower(text)
	if spamWarning.MatchString(strings.Map(spamCyrillic, lower)) {
		return ""
	}
	samples, err := b.fuzzySpamSamples(m.Chat.ID)
	if err != nil {
		b.log.Warn("load fuzzy spam samples", "err", err, "chat", m.Chat.ID)
		return ""
	}
	if len(samples) == 0 {
		return ""
	}
	signals := scoreSpam(lower)
	best := 0.0
	for _, sample := range samples {
		other := sample.letters
		shorter, longer := min(len(letters), len(other)), max(len(letters), len(other))
		if shorter < 20 || shorter*100 < longer*65 {
			continue
		}
		sameTemplate := false
		if shorter >= 50 && signals.points >= 55 && (signals.job || signals.move) {
			ref := sample.signals
			sameTemplate = signals.move && ref.move || signals.job && ref.job
		}
		threshold := signals.minSimilarity(shorter, sameTemplate)
		if threshold == 0 {
			continue
		}
		limit := longer * (100 - threshold) / 100
		edits := spamDistance(letters, other, limit)
		if edits > limit {
			continue
		}
		// Подставляем только исходный текст. Файл и скрытые ссылки должны совпасть с образцом.
		candidate := *m
		if m.Text != "" {
			candidate.Text = sample.original
		} else {
			candidate.Caption = sample.original
		}
		if spamFingerprint(&candidate) != sample.fingerprint {
			continue
		}
		best = max(best, 100*float64(longer-edits)/float64(longer))
		if best == 100 {
			break
		}
	}
	if best == 0 {
		return ""
	}
	return fmt.Sprintf("похожий спам (сходство %.2f%%, баллы: %d)", best, signals.points)
}
