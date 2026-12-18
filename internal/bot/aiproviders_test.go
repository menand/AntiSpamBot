package bot

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mymmrac/telego"

	"github.com/menand/AntiSpamBot/internal/config"
	"github.com/menand/AntiSpamBot/internal/groq"
	"github.com/menand/AntiSpamBot/internal/storage"
)

// fakeLLM — подставной llmClassifier: без сети, поведение задаётся полями.
type fakeLLM struct {
	enabled bool
	spam    bool
	err     error

	calls        int32 // atomic
	mu           sync.Mutex
	deadlinesSet []bool // был ли у ctx вызова дедлайн (бюджет круга classifyVerdict)
}

func (f *fakeLLM) Enabled() bool { return f.enabled }
func (f *fakeLLM) Model() string { return "fake" }

func (f *fakeLLM) Classify(ctx context.Context, _ string, _ string) (bool, error) {
	atomic.AddInt32(&f.calls, 1)
	_, hasDeadline := ctx.Deadline()
	f.mu.Lock()
	f.deadlinesSet = append(f.deadlinesSet, hasDeadline)
	f.mu.Unlock()
	if f.err != nil {
		return false, f.err
	}
	return f.spam, nil
}

func (f *fakeLLM) callCount() int { return int(atomic.LoadInt32(&f.calls)) }

// TestAIProvidersOrder — цепочка собирается в порядке AI_PROVIDER_ORDER,
// неизвестные провайдеры пропускаются, пустой order — дефолт.
func TestAIProvidersOrder(t *testing.T) {
	tests := []struct {
		name  string
		order []string
		want  []string
	}{
		{"пустой order — дефолт", nil, config.DefaultAIProviders},
		{"явный порядок сохраняется", []string{"gemini", "groq"}, []string{"gemini", "groq"}},
		{"неизвестный провайдер пропущен", []string{"groq", "claude", "gigachat"}, []string{"groq", "gigachat"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, _, _ := newFlowBot(t)
			b.cfg.AIProviderOrder = tc.order
			got := make([]string, 0, len(b.aiProviders()))
			for _, p := range b.aiProviders() {
				got = append(got, p.name)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("aiProviders = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestClassifyVerdictFallback — первый упавший провайдер передаёт ход второму,
// все упавшие дают ошибку; каждый вызов идёт под дедлайном своего круга.
func TestClassifyVerdictFallback(t *testing.T) {
	t.Run("первичный упал — фолбек ответил", func(t *testing.T) {
		b, _, _ := newFlowBot(t)
		primary := &fakeLLM{enabled: true, err: errors.New("rate limit")}
		fallback := &fakeLLM{enabled: true, spam: true}
		b.groqc = primary
		b.gemic = fallback

		spam, provider, err := b.classifyVerdict(context.Background(), "sys", "facts", testChatID, testUserID)
		if err != nil || !spam || provider != "gemini" {
			t.Fatalf("spam=%v provider=%q err=%v, want true/gemini/nil", spam, provider, err)
		}
		if primary.callCount() != 1 || fallback.callCount() != 1 {
			t.Fatalf("calls primary=%d fallback=%d, want 1/1", primary.callCount(), fallback.callCount())
		}
	})

	t.Run("все упали — ошибка, fail-open у вызывающих", func(t *testing.T) {
		b, _, _ := newFlowBot(t)
		b.groqc = &fakeLLM{enabled: true, err: errors.New("down")}
		b.gigac = &fakeLLM{enabled: true, err: errors.New("down too")}

		spam, _, err := b.classifyVerdict(context.Background(), "sys", "facts", testChatID, testUserID)
		if err == nil || spam {
			t.Fatalf("want error and no verdict, got spam=%v err=%v", spam, err)
		}
	})

	t.Run("каждый провайдер получает дедлайн круга", func(t *testing.T) {
		b, _, _ := newFlowBot(t)
		primary := &fakeLLM{enabled: true, err: errors.New("slow")}
		fallback := &fakeLLM{enabled: true}
		b.groqc = primary
		b.gemic = fallback

		_, _, _ = b.classifyVerdict(context.Background(), "sys", "facts", testChatID, testUserID)
		primary.mu.Lock()
		defer primary.mu.Unlock()
		if len(primary.deadlinesSet) != 1 || !primary.deadlinesSet[0] {
			t.Fatalf("primary must run under a round deadline, got %v", primary.deadlinesSet)
		}
		fallback.mu.Lock()
		defer fallback.mu.Unlock()
		if len(fallback.deadlinesSet) != 1 || !fallback.deadlinesSet[0] {
			t.Fatalf("fallback must also run under a round deadline, got %v", fallback.deadlinesSet)
		}
	})

	t.Run("все упали в быстром — медленный круг с15с", func(t *testing.T) {
		b, _, _ := newFlowBot(t)
		primary := &fakeLLM{enabled: true, err: errors.New("slow")}
		fallback := &fakeLLM{enabled: true, err: errors.New("also slow")}
		b.groqc = primary
		b.gemic = fallback

		_, _, err := b.classifyVerdict(context.Background(), "sys", "facts", testChatID, testUserID)
		if err == nil {
			t.Fatal("want error when all fail in both rounds")
		}
		primary.mu.Lock()
		defer primary.mu.Unlock()
		if len(primary.deadlinesSet) != 2 || !primary.deadlinesSet[0] || !primary.deadlinesSet[1] {
			t.Fatalf("primary must be called in both rounds, got %v", primary.deadlinesSet)
		}
		fallback.mu.Lock()
		defer fallback.mu.Unlock()
		if len(fallback.deadlinesSet) != 2 || !fallback.deadlinesSet[0] || !fallback.deadlinesSet[1] {
			t.Fatalf("fallback must be called in both rounds, got %v", fallback.deadlinesSet)
		}
	})

	t.Run("один провайдер — дедлайн круга", func(t *testing.T) {
		b, _, _ := newFlowBot(t)
		solo := &fakeLLM{enabled: true}
		b.groqc = solo

		_, _, _ = b.classifyVerdict(context.Background(), "sys", "facts", testChatID, testUserID)
		solo.mu.Lock()
		defer solo.mu.Unlock()
		if len(solo.deadlinesSet) != 1 || !solo.deadlinesSet[0] {
			t.Fatalf("solo provider must get a round deadline, got %v", solo.deadlinesSet)
		}
	})
}

func TestAmbiguousLLMVerdictNeedsValidFallback(t *testing.T) {
	for _, answer := range []string{"SPAM", "OK", "SPAM или OK"} {
		t.Run(answer, func(t *testing.T) {
			b, db, _ := newFlowBot(t)
			serviceableChat(t, b, db, testChatID)
			uncertain, parseErr := groq.ParseVerdict("Не уверен, спам ли это")
			if parseErr == nil || uncertain {
				t.Fatalf("ambiguous primary answer was accepted: %v / %v", uncertain, parseErr)
			}
			fallbackSpam, fallbackErr := groq.ParseVerdict(answer)
			primary := &fakeLLM{enabled: true, err: parseErr}
			fallback := &fakeLLM{enabled: true, spam: fallbackSpam, err: fallbackErr}
			b.groqc, b.gemic = primary, fallback
			b.runSpamCheck(b.runCtx, telego.Message{
				Chat:      telego.Chat{ID: testChatID, Type: telego.ChatTypeSupergroup},
				MessageID: 100, Date: 1700000000, From: &telego.User{ID: testUserID}, Text: "Тестовое сообщение",
			}, storage.ChatSettings{}, 0)
			wantCalls := 1
			if fallbackErr != nil {
				wantCalls = 2
			}
			if primary.callCount() != wantCalls || fallback.callCount() != wantCalls {
				t.Fatalf("provider attempts primary=%d fallback=%d, want %d each", primary.callCount(), fallback.callCount(), wantCalls)
			}
			when := time.Unix(1700000000, 0)
			stats, err := db.QueryStats(b.runCtx, testChatID, when, when.Add(24*time.Hour))
			if err != nil || stats.MsgAI != 1 {
				t.Fatalf("AI messages=%d, want 1 despite retries: %v", stats.MsgAI, err)
			}
			pending, err := db.HasPendingVoteForAuthor(b.runCtx, testChatID, testUserID)
			if err != nil || pending != (answer == "SPAM") {
				t.Fatalf("vote pending=%v for %q: %v", pending, answer, err)
			}
		})
	}
}

// TestSpamGateCacheInvalidation — кэш тумблера антиспама переживает закрытие
// БД (нет походов в базу на каждое сообщение).
func TestSpamGateCacheInvalidation(t *testing.T) {
	ctx := context.Background()

	t.Run("негатив кэшируется", func(t *testing.T) {
		b, db, _ := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		// ИИ доступен (иначе maybeSpamCheck вышел бы раньше гейта)…
		b.groqc = &fakeLLM{enabled: true}
		// …но тумблер чата выключен.
		if b.cachedSpamGate(testChatID, db.GetChatSettings).enabled {
			t.Fatal("default chat must have the check disabled")
		}
		if _, cached := b.spamGateCache[testChatID]; !cached {
			t.Fatal("negative result must be cached")
		}
		msg := telego.Message{Chat: telego.Chat{ID: testChatID}, From: &telego.User{ID: 5}}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		b.maybeSpamCheck(msg, 0) // должен выйти по кэшу без похода в БД и паник
	})

	t.Run("позитив кэшируется", func(t *testing.T) {
		b, db, _ := newFlowBot(t)
		serviceableChat(t, b, db, testChatID)
		if err := db.SetSpamCheckEnabled(ctx, testChatID, true); err != nil {
			t.Fatal(err)
		}
		if !b.cachedSpamGate(testChatID, db.GetChatSettings).enabled {
			t.Fatal("enabled flag must be read and cached")
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if !b.cachedSpamGate(testChatID, db.GetChatSettings).enabled {
			t.Fatal("cached positive must survive a closed DB")
		}
	})
}

func TestCloudflareOpenRouterFallback(t *testing.T) {
	b, _, _ := newFlowBot(t)
	b.cfg.AIProviderOrder = []string{"cloudflare", "openrouter"}
	b.groqc = &fakeLLM{enabled: true, spam: true}
	if b.spamAIEnabled() {
		t.Fatal("excluded provider enabled AI")
	}
	first := &fakeLLM{enabled: true, err: errors.New("rate limited")}
	b.cloudflare = first
	b.openrouter = &fakeLLM{enabled: true}
	if !b.spamAIEnabled() {
		t.Fatal("new providers disabled")
	}
	spam, name, err := b.classifyVerdict(t.Context(), groq.ProfileSystemPrompt, "test", testChatID, testUserID)
	if err != nil || spam || name != "openrouter" || first.callCount() != 1 {
		t.Fatalf("spam=%v name=%s err=%v", spam, name, err)
	}
}
