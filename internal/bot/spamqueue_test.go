package bot

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mymmrac/telego"

	"github.com/menand/AntiSpamBot/internal/groq"
)

// Первая проверка ждёт сигнала теста, остальные сразу возвращают вердикт.
type blockedSpamLLM struct {
	fakeLLM
	release chan struct{}
	mu      sync.Mutex
	inputs  []string
}

func (l *blockedSpamLLM) Classify(ctx context.Context, system, facts string) (bool, error) {
	l.mu.Lock()
	if system == groq.ProfileSystemPrompt {
		facts = "profile"
	}
	l.inputs = append(l.inputs, facts)
	first := len(l.inputs) == 1
	l.mu.Unlock()
	if first {
		select {
		case <-l.release:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	return strings.HasSuffix(facts, "spam"), nil
}

func (l *blockedSpamLLM) callsSnapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.inputs...)
}

func newSpamQueueTest(t *testing.T) (*Bot, *blockedSpamLLM, func()) {
	t.Helper()
	b, db, _ := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	if err := b.setSpamCheckEnabled(testChatID, true); err != nil {
		t.Fatal(err)
	}
	llm := &blockedSpamLLM{fakeLLM: fakeLLM{enabled: true}, release: make(chan struct{})}
	b.groqc = llm
	release := sync.OnceFunc(func() { close(llm.release) })
	drain := func() {
		release()
		waitFor(t, func() bool {
			b.spamMu.Lock()
			defer b.spamMu.Unlock()
			return len(b.spamInflight) == 0
		})
	}
	t.Cleanup(drain)
	return b, llm, drain
}

func spamQueueMessage(id int, text string) telego.Message {
	return telego.Message{
		MessageID: id, Chat: telego.Chat{ID: testChatID, Type: telego.ChatTypeSupergroup},
		From: &telego.User{ID: testUserID}, Text: text, Date: time.Now().Unix(),
	}
}

func TestSpamQueueBehindProfileAndMessage(t *testing.T) {
	for _, initial := range []string{"profile", "message"} {
		t.Run(initial, func(t *testing.T) {
			b, llm, drain := newSpamQueueTest(t)
			if initial == "profile" {
				b.maybeProfileCheck(testChatID, testUserID, 0)
			} else if err := b.handleGroupMessage(nil, spamQueueMessage(1, initial)); err != nil {
				t.Fatal(err)
			}
			waitFor(t, func() bool { return len(llm.callsSnapshot()) == 1 })
			for i, text := range []string{"second", "draft", "after vote"} {
				if err := b.handleGroupMessage(nil, spamQueueMessage(i+2, text)); err != nil {
					t.Fatal(err)
				}
			}
			for i, text := range []string{"edited", "spam"} {
				m := spamQueueMessage(3, text)
				m.EditDate = m.Date + int64(i+1)
				if err := b.handleEditedGroupMessage(nil, m); err != nil {
					t.Fatal(err)
				}
			}
			// Повторная доставка исходной версии не отменяет правку.
			b.maybeSpamCheck(spamQueueMessage(3, "draft"), 3)
			if got := len(llm.callsSnapshot()); got != 1 {
				t.Fatalf("concurrent checks for one author: %d", got)
			}
			drain()
			got := llm.callsSnapshot()
			if len(got) != 3 || !strings.HasSuffix(got[0], initial) || !strings.HasSuffix(got[1], "second") || !strings.HasSuffix(got[2], "spam") {
				t.Fatalf("expected initial check, second message and latest edit, got %v", got)
			}
			vote, found, err := b.db.GetSpamVote(b.runCtx, testChatID, 555)
			if err != nil || !found || vote.TargetMsgID != 3 {
				t.Fatalf("expected a vote for message 3, got %+v, found=%v err=%v", vote, found, err)
			}
		})
	}
}

func TestSpamQueueEditDuringActiveCheck(t *testing.T) {
	b, llm, drain := newSpamQueueTest(t)
	if err := b.handleGroupMessage(nil, spamQueueMessage(1, "original")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(llm.callsSnapshot()) == 1 })
	for _, text := range []string{"edit", "latest"} {
		if err := b.handleEditedGroupMessage(nil, spamQueueMessage(1, text)); err != nil {
			t.Fatal(err)
		}
	}
	drain()
	got := llm.callsSnapshot()
	if len(got) != 2 || !strings.HasSuffix(got[1], "latest") {
		t.Fatalf("expected one check of latest edit, got %v", got)
	}
}

func TestSpamQueueParallelBurst(t *testing.T) {
	b, llm, drain := newSpamQueueTest(t)
	b.maybeProfileCheck(testChatID, testUserID, 0)
	waitFor(t, func() bool { return len(llm.callsSnapshot()) == 1 })
	var wg sync.WaitGroup
	for i := 1; i <= 2*defaultSpamWhitelist; i++ {
		wg.Go(func() {
			if err := b.handleGroupMessage(nil, spamQueueMessage(i, fmt.Sprint(i))); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	drain()
	got := llm.callsSnapshot()
	if len(got) != 1+defaultSpamWhitelist {
		t.Fatalf("expected profile and first %d messages, got %v", defaultSpamWhitelist, got)
	}
	all := strings.Join(got, "\n")
	for i := 1; i <= defaultSpamWhitelist; i++ {
		if !strings.Contains(all, fmt.Sprintf("всего сообщений: %d.", i)) {
			t.Errorf("missing message count %d in %v", i, got)
		}
	}
}

func TestSpamQueueToggleDiscardsOldMessages(t *testing.T) {
	b, llm, drain := newSpamQueueTest(t)
	b.maybeProfileCheck(testChatID, testUserID, 0)
	waitFor(t, func() bool { return len(llm.callsSnapshot()) == 1 })
	b.maybeSpamCheck(spamQueueMessage(1, "old"), 1)
	for _, enabled := range []bool{false, true} {
		if err := b.setSpamCheckEnabled(testChatID, enabled); err != nil {
			t.Fatal(err)
		}
	}
	b.maybeSpamCheck(spamQueueMessage(2, "new"), 2)
	drain()
	got := llm.callsSnapshot()
	if len(got) != 2 || !strings.HasSuffix(got[1], "new") {
		t.Fatalf("expected only fresh message after re-enable, got %v", got)
	}
}
