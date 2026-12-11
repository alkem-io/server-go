package kind

import (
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
