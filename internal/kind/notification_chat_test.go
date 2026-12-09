package kind

import (
	"context"
	"encoding/json"
	"io"
	"mime/quotedprintable"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestGroupChatMentionReplacesTheDigestForTheMentioned(t *testing.T) {
	room, parent, author, mentioned := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	payload, err := json.Marshal(ChatNotificationFact{Room: room, Message: uuid.New(), Operation: "sent", Mentioned: []uuid.UUID{mentioned, author}})
	require.NoError(t, err)
	resolve := func(purpose, roomKind string) (NotificationAudience, NotificationRenderer) {
		t.Helper()
		handler, err := Notification(purpose)
		require.NoError(t, err)
		reads := NotificationReads{
			Chat: func(context.Context, ChatNotificationFact) (ChatNotificationSource, error) {
				return ChatNotificationSource{Kind: roomKind, Parent: parent, ParentType: "messaging", Author: author, AuthorType: "user"}, nil
			},
			Faces: func(_ context.Context, ids ...uuid.UUID) (map[uuid.UUID]NotificationFace, error) {
				subject := parent
				if roomKind == "group" {
					subject = room
				}
				require.Equal(t, []uuid.UUID{author, subject}, ids)
				return map[uuid.UUID]NotificationFace{room: {DisplayName: "group-conversation-3-members"}}, nil
			},
		}
		audience, render, err := handler.Resolve(t.Context(), OutboxEvent{AggregateID: room, Payload: payload}, "https://platform.test", reads)
		require.NoError(t, err)
		return audience, render
	}

	mention, render := resolve("mention", "group")
	require.Equal(t, []uuid.UUID{mentioned, author}, mention.Recipients)
	require.Equal(t, author, *mention.Exclude, "the sender never hears about their own mention")
	push, err := render(t.Context(), NotificationRenderInput{Channel: "push"})
	require.NoError(t, err)
	require.Contains(t, string(push), `"url":"/?chat=`+room.String()+`"`)
	var raw []byte
	email, err := render(t.Context(), NotificationRenderInput{Channel: "email", FirstName: "Recipient"})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(email, &raw))
	_, body, _ := strings.Cut(string(raw), "\r\n\r\n")
	html, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(body)))
	require.NoError(t, err)
	require.NotContains(t, string(html), "chat=", "the e-mail nudges to the platform; the chat opens from there")
	require.Contains(t, string(html), `<a href="https://platform.test" target="_blank" rel="noopener noreferrer">`)
	group, _ := resolve("user_conversation_message_group", "group")
	require.Empty(t, group.ExcludeOthers, "enabled channels are decided after recipient admission")
	require.Equal(t, ChatMentionPurpose, group.SupersededBy)
	resolve("mention", "comments")

	mention, _ = resolve("mention", "direct")
	require.False(t, mention.hasRecipients(), "a direct message already notifies its one other member")
	direct, _ := resolve("user_conversation_message_direct", "direct")
	require.Empty(t, direct.ExcludeOthers)
	require.Empty(t, direct.SupersededBy)
}
