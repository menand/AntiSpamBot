package bot

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestFormatProviderCheck(t *testing.T) {
	ok := formatProviderCheck("groq", "llama-3.1-8b-instant", false, 700*time.Millisecond, nil)
	for _, want := range []string{"✅ groq", "llama-3.1-8b-instant", "0.7 с", "вердикт: не спам", "коннект есть"} {
		if !strings.Contains(ok, want) {
			t.Errorf("success line missing %q: %s", want, ok)
		}
	}
	if spam := formatProviderCheck("groq", "m", true, time.Second, nil); !strings.Contains(spam, "вердикт: спам") {
		t.Errorf("spam verdict line missing: %s", spam)
	}

	fail := formatProviderCheck("gigachat", "GigaChat", false, 2*time.Second,
		errors.New(`gigachat status 401: {"message":"<b>Unauthorized</b>"}`))
	if !strings.Contains(fail, "❌ gigachat") {
		t.Errorf("failure line must start with cross: %s", fail)
	}
	// HTML из тела ошибки обязан быть экранирован — сообщение шлётся ModeHTML.
	if strings.Contains(fail, "<b>") || !strings.Contains(fail, "&lt;b&gt;") {
		t.Errorf("error text must be HTML-escaped: %s", fail)
	}

	// Длиннющая ошибка режется, чтобы влезть в сообщение.
	long := formatProviderCheck("groq", "m", false, time.Second, errors.New(strings.Repeat("х", 500)))
	if got := len([]rune(long)); got > 300 {
		t.Errorf("long error must be truncated, line is %d runes", got)
	}
	if !strings.Contains(long, "…") {
		t.Errorf("truncated error must end with ellipsis: %s", long)
	}
}

func TestAICheckMenuOrderAndHealthAlerts(t *testing.T) {
	b, _, fc := newFlowBot(t)
	b.cfg.OwnerIDs = map[int64]struct{}{123: {}}
	b.cfg.AIProviderOrder = []string{"openrouter", "gigachat", "cloudflare"}
	down := &fakeLLM{enabled: true, err: errors.New("timeout")}
	b.openrouter = down
	b.groqc = down // вне цепочки
	b.cloudflare = &fakeLLM{enabled: true}
	b.runAICheck(123, 1)
	body := fc.callBodies("editMessageText")[0]
	if strings.Contains(body, "groq") || strings.Index(body, "openrouter") < 0 || strings.Index(body, "openrouter") >= strings.Index(body, "gigachat") || strings.Index(body, "gigachat") >= strings.Index(body, "cloudflare") {
		t.Fatal("menu order mismatch")
	}
	now := time.Now()
	check := func(want int) {
		t.Helper()
		b.checkAIHealth(t.Context(), func() time.Time { return now })
		if got := fc.callCount("sendMessage"); got != want {
			t.Fatalf("alerts=%d want %d", got, want)
		}
	}
	check(0)
	b.cloudflare = down
	b.runAICheck(123, 1)
	check(1)
	if !strings.Contains(fc.callBodies("sendMessage")[0], "openrouter, cloudflare") {
		t.Fatal("wrong failed providers")
	}
	now = now.Add(24*time.Hour - time.Millisecond)
	check(1)
	now = now.Add(time.Millisecond)
	check(2)
}
