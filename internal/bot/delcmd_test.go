package bot

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"

	"github.com/menand/AntiSpamBot/internal/storage"
)

func TestDeleteCommand(t *testing.T) {
	const (
		deleteOnly = `{"status":"administrator","user":{"id":42,"is_bot":true},"can_delete_messages":true}`
		admin      = `{"status":"administrator","user":{"id":9}}`
		member     = `{"status":"member","user":{"id":9}}`
	)
	missing := &telegoapi.Error{ErrorCode: 400, Description: "Bad Request: message to delete not found"}
	denied := &telegoapi.Error{ErrorCode: 400, Description: "Bad Request: message can't be deleted"}
	unavailable := &telegoapi.Error{ErrorCode: 503, Description: "Service Unavailable"}
	for _, tc := range []struct {
		name             string
		restrictOnly     bool
		caller           string
		roles, deletions []*telegoapi.Error
		change           func(*telego.Message)
		wantIDs          []string
		stage, hint      string
		marked           bool
	}{
		{name: "admin without restrict", wantIDs: []string{"100", "101"}, marked: true},
		{name: "basic group admin", restrictOnly: true, change: func(m *telego.Message) { m.Chat.Type = telego.ChatTypeGroup }, wantIDs: []string{"100", "101"}, marked: true},
		{name: "restrict only", restrictOnly: true, stage: "bot_rights", hint: "Удаление сообщений"},
		{name: "bot lookup failed", roles: []*telegoapi.Error{unavailable}, stage: "bot_rights", hint: "проверить мои права"},
		{name: "admin lookup failed", roles: []*telegoapi.Error{nil, unavailable}, stage: "caller_rights", hint: "проверить твои права"},
		{name: "not admin", caller: member},
		{name: "another bot", change: func(m *telego.Message) { m.Text = "/del@SomeOtherBot" }},
		{name: "no reply", change: func(m *telego.Message) { m.ReplyToMessage = nil }, wantIDs: []string{"101"}},
		{name: "topic root", change: func(m *telego.Message) { m.ReplyToMessage.ForumTopicCreated = &telego.ForumTopicCreated{} }, wantIDs: []string{"101"}},
		{name: "target missing", deletions: []*telegoapi.Error{missing}, wantIDs: []string{"100", "101"}, stage: "target", hint: "не нашёл"},
		{name: "old target", change: func(m *telego.Message) {
			m.Text = "/delete@antispam_bot"
			m.ReplyToMessage.Date = time.Now().Add(-49 * time.Hour).Unix()
		}, deletions: []*telegoapi.Error{denied}, wantIDs: []string{"100", "101"}, stage: "target", hint: "48 часов"},
		{name: "two errors one hint", deletions: []*telegoapi.Error{denied, unavailable}, wantIDs: []string{"100", "101"}, stage: "target", hint: "запрещает"},
		{name: "command failure", deletions: []*telegoapi.Error{nil, unavailable}, wantIDs: []string{"100", "101"}, stage: "command", hint: "саму команду", marked: true},
		{name: "command gone", deletions: []*telegoapi.Error{nil, missing}, wantIDs: []string{"100", "101"}, marked: true},
		{name: "anonymous admin", change: func(m *telego.Message) {
			m.From = &telego.User{ID: groupAnonymousBotID, IsBot: true}
			m.SenderChat = &m.Chat
		}, deletions: []*telegoapi.Error{denied}, wantIDs: []string{"100", "101"}, stage: "target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, db, fc := newFlowBot(t)
			serviceableChat(t, b, db, testChatID)
			b.cfg.ReplyWatchEnabled = true
			putReplyWatch(t, db, storage.ReplyWatch{ChatID: testChatID, UserID: testUserID, MessageID: 100, AnsweredAt: time.Now(), NextAt: time.Now().Add(time.Minute)})
			var logs bytes.Buffer
			b.log = slog.New(slog.NewTextHandler(&logs, nil))
			msg := telego.Message{
				Chat: telego.Chat{ID: testChatID, Type: telego.ChatTypeSupergroup},
				From: &telego.User{ID: 9}, MessageID: 101, Text: "/del",
				IsTopicMessage: true, MessageThreadID: 17,
				ReplyToMessage: &telego.Message{MessageID: 100, Text: "private sample"},
			}
			if tc.change != nil {
				tc.change(&msg)
			}
			botRole, callerRole := deleteOnly, admin
			if tc.restrictOnly {
				botRole = ""
			}
			if tc.caller != "" {
				callerRole = tc.caller
			}
			fc.respSeq["getChatMember"] = []string{botRole, callerRole}
			fc.errSeq["getChatMember"] = tc.roles
			fc.errSeq["deleteMessage"] = tc.deletions
			if err := b.handleDeleteCommand(nil, msg); err != nil {
				t.Fatal(err)
			}
			got := fc.callBodies("deleteMessage")
			if len(got) != len(tc.wantIDs) || fc.callCount("restrictChatMember") != 0 {
				t.Fatalf("calls=%v deletes=%v", fc.callList(), got)
			}
			for i, id := range tc.wantIDs {
				if !strings.Contains(got[i], `"message_id":`+id) {
					t.Fatalf("deletes=%v", got)
				}
			}
			w, ok, err := db.GetReplyWatch(t.Context(), testChatID, 100)
			if err != nil || !ok || (w.DeletedBy == replyWatchDeletedByDel) != tc.marked {
				t.Fatalf("deletedBy=%q ok=%v err=%v", w.DeletedBy, ok, err)
			}
			if strings.Contains(logs.String(), "private sample") {
				t.Fatal("quoted message leaked into log")
			}
			if tc.stage != "" {
				for _, field := range []string{"level=WARN", "stage=" + tc.stage, "reason=", "target=100"} {
					if !strings.Contains(logs.String(), field) {
						t.Fatalf("missing %q in %s", field, logs.String())
					}
				}
				if len(tc.deletions) == 2 && tc.deletions[0] != nil && !strings.Contains(logs.String(), "stage=command") {
					t.Fatal("second error not logged")
				}
			}
			sent := fc.callBodies("sendMessage")
			if tc.hint == "" {
				if len(sent) != 0 {
					t.Fatalf("unexpected notice %v", sent)
				}
				return
			}
			if len(sent) != 1 {
				t.Fatalf("notices=%v", sent)
			}
			for _, want := range []string{tc.hint, `"message_thread_id":17`, `"ephemeral_message_parameters"`, `"receiver_user_id":9`} {
				if !strings.Contains(sent[0], want) {
					t.Fatalf("missing %q in %s", want, sent[0])
				}
			}
		})
	}
}
