package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestAIProviderCheckWarnings(t *testing.T) {
	b, _, fc := newFlowBot(t)
	b.cfg.OwnerIDs = map[int64]struct{}{123: {}}
	b.cfg.AIProviderOrder = []string{"groq", "cloudflare", "gigachat"}
	b.groqc = &fakeLLM{enabled: true, err: context.DeadlineExceeded}
	b.cloudflare = &fakeLLM{enabled: true}
	b.gigac = &fakeLLM{enabled: false}
	var logs bytes.Buffer
	b.log = slog.New(slog.NewJSONHandler(&logs, nil))

	for _, source := range []string{"manual", "scheduled"} {
		logs.Reset()
		if source == "manual" {
			b.runAICheck(123, 1)
		} else {
			b.checkAIHealth(t.Context(), time.Now)
		}
		// Ровно одна запись даже при одном отказе ниже порога оповещения.
		var event struct {
			Level, Source, Provider, Model, Reason string
			ElapsedMS                              *int64 `json:"elapsed_ms"`
		}
		if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
			t.Fatalf("%s: expected one event, got %q: %v", source, logs.String(), err)
		}
		if event.Level != "WARN" || event.Source != source || event.Provider != "groq" ||
			event.Model != "fake" || event.Reason != "таймаут" || event.ElapsedMS == nil || *event.ElapsedMS < 0 {
			t.Fatal(logs.String())
		}
	}
	if fc.callCount("sendMessage") != 0 || fc.callCount("editMessageText") != 1 {
		t.Fatal(fc.callList())
	}

	b.cloudflare = &fakeLLM{enabled: true, err: errors.New("cloudflare status 429: SECRET")}
	for i := range 2 {
		logs.Reset()
		b.checkAIHealth(t.Context(), time.Now)
		if bytes.Count(logs.Bytes(), []byte(`"level":"WARN"`)) != 2 || !strings.Contains(logs.String(), "HTTP 429") ||
			strings.Contains(logs.String(), "SECRET") || fc.callCount("sendMessage") != 1 {
			t.Fatalf("check %d: daily limit should only suppress Telegram alerts: %s", i, logs.String())
		}
	}

	logs.Reset()
	b.cfg.AIProviderOrder = []string{"groq"}
	b.groqc = &fakeLLM{enabled: true, err: context.Canceled}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	b.checkAIProviders(ctx, "scheduled")
	if logs.Len() != 0 {
		t.Fatal("shutdown was reported as provider failure")
	}
}

func TestProviderCheckReason(t *testing.T) {
	for input, want := range map[string]string{
		"gemini status 400: User location is not supported SECRET":                        "HTTP 400 (unsupported region)",
		"gigachat oauth status 503: SECRET":                                               "HTTP 503",
		"openrouter request: SECRET: connection reset by peer":                            "connection reset by peer",
		"gigachat request: tls: SECRET":                                                   "TLS failed",
		"groq request: Post https://example.invalid/SECRET: dial tcp: connection refused": "нет соединения",
		"no unambiguous SPAM/OK verdict":                                                  "no unambiguous SPAM/OK verdict",
		"gigachat: empty choices":                                                         "empty choices",
		"unknown error with SECRET":                                                       "provider request failed",
	} {
		if got := providerCheckReason(errors.New(input)); got != want {
			t.Errorf("reason = %q, want %q", got, want)
		}
	}
}

func TestProviderErrorStatusOnlyFromHTTP(t *testing.T) {
	for code, want := range map[string]string{"401": "ключ отклонён", "403": "ключ отклонён", "429": "лимит запросов"} {
		account := code + strings.Repeat("a", 29)
		err := errors.New("cloudflare request: Post https://api.cloudflare.com/client/v4/accounts/" + account +
			"/ai/v1/chat/completions: tls: failed to verify certificate: x509: unknown authority")
		if got := providerCheckReason(err); got != "TLS failed" || friendlyProviderErr(err) != "" {
			t.Errorf("account containing %s: log=%q, menu=%q", code, got, friendlyProviderErr(err))
		}
		err = errors.New("cloudflare status " + code)
		if got := providerCheckReason(err); got != "HTTP "+code || friendlyProviderErr(err) != want {
			t.Errorf("HTTP %s: log=%q, menu=%q", code, got, friendlyProviderErr(err))
		}
	}
}

func TestFormatProviderCheck(t *testing.T) {
	ok := formatProviderCheck("groq", "llama-3.1-8b-instant", false, 700*time.Millisecond, nil)
	for _, want := range []string{"✅ groq", "llama-3.1-8b-instant", "ответ за 0.7 с", "вердикт: не спам"} {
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
	openRouterPos := strings.Index(body, "openrouter")
	gigaChatPos := strings.Index(body, "gigachat")
	cloudflarePos := strings.Index(body, "cloudflare")
	if strings.Contains(body, "groq") || openRouterPos < 0 || openRouterPos >= gigaChatPos || gigaChatPos >= cloudflarePos {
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
