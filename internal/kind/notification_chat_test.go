package kind

import (
	"context"
	"encoding/json"
	"net/mail"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestChatMentionRecipients(t *testing.T) {
	author, mentioned := uuid.New(), uuid.New()
	fact := ChatNotificationFact{Room: uuid.New(), Mentioned: []uuid.UUID{mentioned}}
	for _, test := range []struct {
		roomKind string
		muteRoom uuid.UUID
	}{{"group", fact.Room}, {"direct", uuid.Nil}, {"comments", uuid.Nil}, {"updates", uuid.Nil}} {
		t.Run(test.roomKind, func(t *testing.T) {
			room := ChatNotificationSource{Kind: test.roomKind, Author: author, AuthorType: "user"}
			audience := mentionedUsers(fact, room, ContentNotificationSource{})
			if test.roomKind == "direct" {
				require.False(t, audience.hasRecipients(), "a direct message already notifies its one other member")
				return
			}
			require.Equal(t, []uuid.UUID{mentioned}, audience.Recipients)
			require.Equal(t, &author, audience.Exclude, "the sender never hears about their own mention")
			require.Equal(t, test.muteRoom, audience.MuteRoom, "only a muted group chat silences its mentions")
			require.Equal(t, test.roomKind == "group", audience.NoEmail, "only a group chat mention sends no e-mail")
		})
	}
}

// A ring rings the other members of a direct or group room, silenced by the room's mute and never by mentions-only
// (#265); a ring signal in any other room rings no one.
func TestCallRecipients(t *testing.T) {
	author := uuid.New()
	fact := ChatNotificationFact{Room: uuid.New()}
	for _, roomKind := range []string{"direct", "group", "comments", "updates"} {
		audience := callRecipients(fact, ChatNotificationSource{Kind: roomKind, Author: author, AuthorType: "user"}, ContentNotificationSource{})
		if roomKind != "direct" && roomKind != "group" {
			require.False(t, audience.hasRecipients(), roomKind)
			continue
		}
		require.Equal(t, &fact.Room, audience.ResourceID, roomKind)
		require.Equal(t, "user", audience.ActorType, roomKind)
		require.Equal(t, &author, audience.Exclude, "the caller is not rung")
		require.Equal(t, fact.Room, audience.MuteRoom, "a muted room does not ring")
		require.Nil(t, audience.Mentioned, "a ring passes mentions-only")
	}
}

func TestGroupChatMentionReplacesTheDigestForTheMentioned(t *testing.T) {
	room, parent, author, mentioned, message := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	resolve := func(purpose, roomKind, roomName string, mentions ...uuid.UUID) (NotificationAudience, NotificationRenderer) {
		t.Helper()
		payload, err := json.Marshal(ChatNotificationFact{Room: room, Message: message, Operation: "sent", Mentioned: mentions})
		require.NoError(t, err)
		handler, err := Notification(purpose)
		require.NoError(t, err)
		reads := NotificationReads{
			Chat: func(context.Context, ChatNotificationFact) (ChatNotificationSource, error) {
				return ChatNotificationSource{Kind: roomKind, RoomName: roomName, Parent: parent, ParentType: "messaging", Author: author, AuthorType: "user"}, nil
			},
			Faces: func(_ context.Context, ids ...uuid.UUID) (map[uuid.UUID]NotificationFace, error) {
				require.Equal(t, []uuid.UUID{author, parent}, ids)
				return map[uuid.UUID]NotificationFace{author: {DisplayName: "Ada"}}, nil
			},
		}
		audience, render, err := handler.Resolve(t.Context(), OutboxEvent{AggregateID: room, Payload: payload}, "https://platform.test", reads)
		require.NoError(t, err)
		return audience, render
	}
	rendered := func(render NotificationRenderer, channel string) string {
		t.Helper()
		raw, err := render(t.Context(), NotificationRenderInput{Channel: channel, FirstName: "Recipient"})
		require.NoError(t, err)
		return string(raw)
	}
	refs := `"refs":{"actors":["` + author.String() + `"],"rooms":["` + room.String() + `"],"messages":["` + message.String() + `"]}`

	_, render := resolve("mention", "group", " Design  team ", mentioned, author)
	// The room and message ids let a native app open the event (#264).
	require.JSONEq(t, `{"title":"You were mentioned","body":"Ada mentioned you in Design team","url":"/?chat=`+room.String()+
		`","room":"`+room.String()+`","event":"`+message.String()+`"}`, rendered(render, "push"))
	require.JSONEq(t, `{`+refs+`,"chat_name":"Design team"}`, rendered(render, "inapp"))

	for _, name := range []string{"", "group-conversation-3-members"} {
		_, render := resolve("mention", "group", name, mentioned)
		var push map[string]string
		require.NoError(t, json.Unmarshal([]byte(rendered(render, "push")), &push))
		require.Equal(t, "Ada mentioned you in a group chat", push["body"], name)
		require.JSONEq(t, `{`+refs+`}`, rendered(render, "inapp"), name)
	}
	_, render = resolve("mention", "comments", "Design team", mentioned)
	require.NotContains(t, rendered(render, "inapp"), "chat_name", "other notices keep their payload")

	group, _ := resolve("user_conversation_message_group", "group", "Design team", mentioned)
	require.Equal(t, ChatMentionPurpose, group.SupersededBy)
	group, _ = resolve("user_conversation_message_group", "group", "Design team")
	require.Empty(t, group.SupersededBy, "a message that mentions nobody keeps the digest")
	direct, _ := resolve("user_conversation_message_direct", "direct", "Ada", mentioned)
	require.Empty(t, direct.SupersededBy)
}

func TestChatDigestNamesTheRoom(t *testing.T) {
	recipient := uuid.New()
	for _, test := range []struct {
		roomKind, name, title, subject string
	}{
		{"group", "", "a group chat", "New message in a group chat"},
		{"group", "group-conversation-3-members", "a group chat", "New message in a group chat"},
		{"direct", "Ada  Lovelace", "Ada Lovelace", "Ada Lovelace sent you a message"},
	} {
		t.Run(test.roomKind+"/"+test.name, func(t *testing.T) {
			purpose := "user_conversation_message_" + test.roomKind
			handler, err := Notification(purpose)
			require.NoError(t, err)
			reads := NotificationReads{Unread: func(context.Context, uuid.UUID, string, string, string) ([]NotificationUnreadRoom, string, error) {
				return []NotificationUnreadRoom{{ID: uuid.New(), Name: test.name, Count: 1}}, "Recipient", nil
			}}
			push, err := handler.Due(t.Context(), NotificationRenderInput{Recipient: &recipient, Channel: "push"}, "https://platform.test", reads)
			require.NoError(t, err)
			var fields map[string]string
			require.NoError(t, json.Unmarshal(push, &fields))
			require.Equal(t, test.title, fields["title"])
			raw, err := handler.Due(t.Context(), NotificationRenderInput{Recipient: &recipient, Channel: "email"}, "https://platform.test", reads)
			require.NoError(t, err)
			var message []byte
			require.NoError(t, json.Unmarshal(raw, &message))
			email, err := mail.ReadMessage(strings.NewReader(string(message)))
			require.NoError(t, err)
			require.Equal(t, test.subject, email.Header.Get("Subject"))
		})
	}
}

func TestNoticeRaisesNoChatNotification(t *testing.T) {
	author, mentioned := uuid.New(), uuid.New()
	payload, err := json.Marshal(ChatNotificationFact{Room: uuid.New(), Message: uuid.New(), Mentioned: []uuid.UUID{mentioned}})
	require.NoError(t, err)
	for _, roomKind := range []string{"comments", "group"} {
		for _, notice := range []bool{false, true} {
			reads := NotificationReads{Chat: func(context.Context, ChatNotificationFact) (ChatNotificationSource, error) {
				return ChatNotificationSource{Kind: roomKind, Author: author, AuthorType: "user", Notice: notice}, nil
			}}
			audience, _, err := chatNoticeFor(mentionedUsers, false, nil)(t.Context(), OutboxEvent{Payload: payload}, "", reads)
			require.NoError(t, err)
			require.Equal(t, !notice, audience.hasRecipients(), "a mention raises a notification unless the message is a notice")
		}
	}
}
