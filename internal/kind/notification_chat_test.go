package kind

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestChatMentionRecipients(t *testing.T) {
	author, mentioned := uuid.New(), uuid.New()
	fact := ChatNotificationFact{Room: uuid.New(), Mentioned: []uuid.UUID{mentioned}}
	for _, roomKind := range []string{"group", "direct", "comments", "updates"} {
		t.Run(roomKind, func(t *testing.T) {
			room := ChatNotificationSource{Kind: roomKind, Author: author, AuthorType: "user"}
			audience := mentionedUsers(fact, room, ContentNotificationSource{})
			if roomKind == "group" || roomKind == "direct" {
				require.False(t, audience.hasRecipients())
				return
			}
			require.Equal(t, []uuid.UUID{mentioned}, audience.Recipients)
			require.Equal(t, &author, audience.Exclude)
		})
	}
}

func TestNoticeRaisesNoChatNotification(t *testing.T) {
	author, mentioned := uuid.New(), uuid.New()
	payload, err := json.Marshal(ChatNotificationFact{Room: uuid.New(), Message: uuid.New(), Mentioned: []uuid.UUID{mentioned}})
	require.NoError(t, err)
	for _, notice := range []bool{false, true} {
		reads := NotificationReads{Chat: func(context.Context, ChatNotificationFact) (ChatNotificationSource, error) {
			return ChatNotificationSource{Kind: "comments", Author: author, AuthorType: "user", Notice: notice}, nil
		}}
		audience, _, err := chatNoticeFor(mentionedUsers, false, nil)(t.Context(), OutboxEvent{Payload: payload}, "", reads)
		require.NoError(t, err)
		require.Equal(t, !notice, audience.hasRecipients(), "a mention raises a notification unless the message is a notice")
	}
}
