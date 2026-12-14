package bot

import (
	"strings"
	"testing"

	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"
)

func TestAdminAccessRequiresLiveConfirmation(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cacheAdmin(testChatID, testUserID, true)
	fc.err["getChatMember"] = &telegoapi.Error{ErrorCode: 429}

	if b.canManageChat(b.runCtx, testUserID, testChatID) {
		t.Fatal("cached administrator could manage the chat during an API error")
	}
	if chats, err := b.userChats(b.runCtx, testUserID); err != nil || len(chats) != 0 {
		t.Fatalf("cached administrator could view chats: %v / %v", chats, err)
	}
}

func TestModTargetRequiresLiveConfirmation(t *testing.T) {
	b, db, fc := newFlowBot(t)
	serviceableChat(t, b, db, testChatID)
	b.cfg.OwnerIDs = map[int64]struct{}{9: {}}
	b.cacheAdmin(testChatID, testUserID, false)
	fc.errSeq["getChatMember"] = []*telegoapi.Error{nil, {ErrorCode: 429}}

	if err := b.handleBanCommand(nil, telego.Message{
		Chat:      telego.Chat{ID: testChatID, Type: telego.ChatTypeSupergroup},
		From:      &telego.User{ID: 9},
		Text:      "/ban",
		MessageID: 10,
		ReplyToMessage: &telego.Message{
			From:      &telego.User{ID: testUserID},
			MessageID: 9,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if fc.callCount("banChatMember") != 0 || fc.callCount("deleteMessage") != 0 {
		t.Fatalf("moderation acted on an unverified target: %v", fc.callList())
	}
	if !strings.Contains(strings.Join(fc.callBodies("sendMessage"), ""), "Не удалось проверить роль участника") {
		t.Fatalf("expected a role verification error: %v", fc.callBodies("sendMessage"))
	}
}
