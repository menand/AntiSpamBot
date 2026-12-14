package bot

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mymmrac/telego"
)

// waitFor крутит fn до успеха или таймаута — для goSafe-горутин (admitTrusted,
// banKnownSpammer, рестарт-очистки), чьё завершение тесту нужно дождаться.
func waitFor(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached in time")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func itoa64(v int64) string {
	return strconv.FormatInt(v, 10)
}

// reportCommand — /spam-команда реплаем на сообщение цели.
func reportCommand(fromID int64, target *telego.User) telego.Message { //nolint:unparam // test helper, keeping flexible signature
	return telego.Message{
		MessageID: 10,
		Chat:      telego.Chat{ID: testChatID, Type: "supergroup"},
		From:      &telego.User{ID: fromID, FirstName: "Репортёр"},
		Text:      "/spam",
		ReplyToMessage: &telego.Message{
			MessageID: 5,
			From:      target,
		},
	}
}

// sendsTo extracts the chat_id from sendMessage call bodies.
func sendsTo(fc *fakeCaller) []int64 {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	var ids []int64
	for i, method := range fc.calls {
		if method != "sendMessage" {
			continue
		}
		body := fc.bodies[i]
		// Parse chat_id from {"chat_id":<id>,...}
		idx := strings.Index(body, `"chat_id":`)
		if idx < 0 {
			continue
		}
		body = body[idx+len(`"chat_id":`):]
		// Read the number.
		end := 0
		for end < len(body) && (body[end] >= '0' && body[end] <= '9' || body[end] == '-') {
			end++
		}
		if end > 0 {
			id, _ := strconv.ParseInt(body[:end], 10, 64)
			ids = append(ids, id)
		}
	}
	return ids
}

func sendsToUser(sends []int64, userID int64) bool {
	for _, id := range sends {
		if id == userID {
			return true
		}
	}
	return false
}
