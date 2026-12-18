package bot

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"

	"github.com/menand/AntiSpamBot/internal/storage"
)

func TestModTargetUsernameRequiresCurrentMatch(t *testing.T) {
	for _, tc := range []struct {
		name, current string
		apiError      bool
		want          bool
	}{
		{name: "same", current: "SoMeOnE", want: true},
		{name: "renamed", current: "newname"},
		{name: "removed"},
		{name: "API failure", apiError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, db, fc := newFlowBot(t)
			if err := db.RememberUser(context.Background(), storage.UserInfo{UserID: testUserID, Username: "someone"}); err != nil {
				t.Fatal(err)
			}
			fc.resp["getChatMember"] = fmt.Sprintf(`{"status":"member","user":{"id":%d,"is_bot":false,"first_name":"User","username":%q}}`, testUserID, tc.current)
			if tc.apiError {
				fc.err["getChatMember"] = &telegoapi.Error{ErrorCode: 400, Description: "user unavailable"}
			}
			// Explicit @target must never fall through to an unrelated reply.
			id, _, ok := b.resolveModTarget(telego.Message{
				Chat: telego.Chat{ID: testChatID}, Text: "/ban @someone",
				ReplyToMessage: &telego.Message{From: &telego.User{ID: 99}},
			})
			if ok != tc.want || (ok && id != testUserID) {
				t.Fatalf("resolved id=%d ok=%v, want ok=%v", id, ok, tc.want)
			}
		})
	}
}

func TestModerateOtherBot(t *testing.T) {
	target := telego.User{ID: 555, IsBot: true, Username: "ExampleBot"}
	inviter := &telego.User{ID: 111}
	join := &telego.Message{MessageID: 10, From: inviter, NewChatMembers: []telego.User{target}}
	for _, tc := range []struct {
		name, command      string
		reply              *telego.Message
		mention            *telego.User
		admin              bool
		wantBan, wantUnban int
		wantRestrict       int
	}{
		{name: "kick reply", command: "/kick", reply: &telego.Message{MessageID: 10, From: &target}, wantBan: 1, wantUnban: 1},
		{name: "ban mention", command: "/ban", mention: &target, reply: &telego.Message{From: inviter}, wantBan: 1},
		{name: "ban username", command: "/ban @examplebot", wantBan: 1},
		{name: "kick added bot, not inviter", command: "/kick", reply: join, wantBan: 1, wantUnban: 1},
		{name: "unban username", command: "/unban @examplebot", wantUnban: 1},
		{name: "mute reply", command: "/mute 30", reply: &telego.Message{MessageID: 10, From: &target}, wantRestrict: 1},
		{name: "mute username", command: "/mute @examplebot 1h", wantRestrict: 1},
		{name: "mute admin", command: "/mute 30", reply: join, admin: true},
		{name: "unmute username", command: "/unmute @examplebot", wantRestrict: 1},
		{name: "fullunban username", command: "/fullunban @examplebot", wantUnban: 1},
		{name: "spam added bot", command: "/spam", reply: join, wantBan: 1},
		{name: "spam bot admin", command: "/spam", reply: join, admin: true},
		{name: "spam ambiguous join", command: "/spam", reply: &telego.Message{From: inviter, NewChatMembers: []telego.User{target, {ID: 123}}}},
		{name: "bot admin", command: "/ban", reply: &telego.Message{From: &target}, admin: true},
		{name: "self mention never falls through", command: "/kick", mention: &telego.User{ID: testBotID, IsBot: true}, reply: &telego.Message{From: inviter}},
		{name: "anonymous", command: "/ban", reply: &telego.Message{From: &telego.User{ID: groupAnonymousBotID, IsBot: true}}},
		{name: "channel", command: "/kick", reply: &telego.Message{From: &target, SenderChat: &telego.Chat{ID: -99}}},
		{name: "multiple additions", command: "/ban", reply: &telego.Message{From: inviter, NewChatMembers: []telego.User{target, {ID: 123}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, db, fc := newFlowBot(t)
			serviceableChat(t, b, db, testChatID)
			b.cfg.OwnerIDs = map[int64]struct{}{9: {}}
			msg := telego.Message{
				MessageID: 11, Chat: telego.Chat{ID: testChatID, Type: telego.ChatTypeSupergroup},
				From: &telego.User{ID: 9}, Text: tc.command, ReplyToMessage: tc.reply,
			}
			if tc.mention != nil {
				msg.Entities = []telego.MessageEntity{{Type: telego.EntityTypeTextMention, User: tc.mention}}
			}
			if strings.Contains(tc.command, "@") {
				if err := b.handleGroupMessage(nil, telego.Message{Chat: msg.Chat, NewChatMembers: join.NewChatMembers}); err != nil {
					t.Fatal(err)
				}
			}
			status := "member"
			if tc.admin {
				status = "administrator"
			} else if strings.Contains(tc.command, "unban") {
				status = "kicked"
			}
			fc.respSeq["getChatMember"] = []string{
				"",
				fmt.Sprintf(`{"status":%q,"user":{"id":555,"is_bot":true,"username":"ExampleBot"}}`, status),
			}
			handler := b.handleBanCommand
			switch strings.Fields(tc.command)[0] {
			case "/kick":
				handler = b.handleKickCommand
			case "/unban":
				handler = b.handleUnbanCommand
			case "/mute":
				handler = b.handleMuteCommand
			case "/unmute":
				handler = b.handleUnmuteCommand
			case "/fullunban":
				handler = b.handleFullunbanCommand
			case "/spam":
				// У владельца первый getChatMember проверяет сразу цель.
				fc.respSeq["getChatMember"] = fc.respSeq["getChatMember"][1:]
				handler = b.handleSpamCommand
			}
			if err := handler(nil, msg); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(tc.command, "/fullunban") {
				waitFor(t, func() bool { return fc.callCount("sendMessage") >= 2 })
			}
			for method, want := range map[string]int{"banChatMember": tc.wantBan, "unbanChatMember": tc.wantUnban, "restrictChatMember": tc.wantRestrict} {
				bodies := fc.callBodies(method)
				if len(bodies) != want || (want == 1 && !strings.Contains(bodies[0], `"user_id":555`)) {
					t.Fatalf("%s = %v, want %d for bot 555, calls %v", method, bodies, want, fc.callList())
				}
			}
		})
	}
}
