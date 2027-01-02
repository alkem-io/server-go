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
			var rulesRoom uuid.UUID
			if audience.Push != nil {
				rulesRoom = audience.Push.Room
			}
			require.Equal(t, test.muteRoom, rulesRoom, "only a group chat's push rules decide its mentions")
			require.Equal(t, test.roomKind == "group", audience.NoEmail, "only a group chat mention sends no e-mail")
		})
	}
}

func TestGroupChatMentionIsTheBells(t *testing.T) {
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

	group, _ := resolve("mention", "group", "Design team", mentioned)
	require.True(t, group.NoPush, "a group chat's mention is the bell's: the message's one push carries it")
	comment, _ := resolve("mention", "comments", "Design team", mentioned)
	require.False(t, comment.NoPush, "a comment's mention still pushes")
}

// A chat event's one push names the chat and is tagged and collapsed by its room ("just the collapse key per room"); a
// mention rule's decision labels it a mention ("follow everyone else"; both the user's, 2027-01-02).
func TestChatEventPushLabelsAMention(t *testing.T) {
	room, author, message := uuid.New(), uuid.New(), uuid.New()
	faces := func(_ context.Context, ids ...uuid.UUID) (map[uuid.UUID]NotificationFace, error) {
		require.Equal(t, []uuid.UUID{author}, ids)
		return map[uuid.UUID]NotificationFace{author: {DisplayName: " Ada  Lovelace "}}, nil
	}
	for _, test := range []struct {
		kind, name string
		push       PushActions
		want       string
	}{
		{"group", "Design team", PushActions{Notify: true}, `"title":"Design team","body":"Ada Lovelace sent a message","high":false`},
		{"group", "group-conversation-3-members", PushActions{Notify: true, Highlight: true, Mention: true},
			`"title":"You were mentioned","body":"Ada Lovelace mentioned you in a group chat","purpose":"mention","high":true`},
		{"group", "", PushActions{Notify: true, Highlight: true}, `"title":"a group chat","body":"Ada Lovelace sent a message","high":true`},
		{"direct", "", PushActions{Notify: true, Sound: "default", Mention: true},
			`"title":"You were mentioned","body":"Ada Lovelace mentioned you","purpose":"mention","high":true`},
	} {
		render, err := pusherCopy(t.Context(), faces, "", ChatNotificationFact{Room: room, Message: message},
			ChatNotificationSource{Kind: test.kind, RoomName: test.name, Author: author}, ContentNotificationSource{})
		require.NoError(t, err)
		raw, err := render(t.Context(), NotificationRenderInput{Channel: "push", Push: test.push})
		require.NoError(t, err)
		require.JSONEq(t, `{"url":"/?chat=`+room.String()+`","tag":"`+room.String()+`","collapse":true,"room":"`+room.String()+`","event":"`+message.String()+`",`+
			test.want+`}`, string(raw), "%s %s", test.kind, test.name)
	}
}

func TestChatDigestNamesTheRoom(t *testing.T) {
	recipient := uuid.New()
	for _, test := range []struct {
		roomKind, name, subject string
	}{
		{"group", "", "New message in a group chat"},
		{"group", "group-conversation-3-members", "New message in a group chat"},
		{"direct", "Ada  Lovelace", "Ada Lovelace sent you a message"},
	} {
		t.Run(test.roomKind+"/"+test.name, func(t *testing.T) {
			purpose := "user_conversation_message_" + test.roomKind
			handler, err := Notification(purpose)
			require.NoError(t, err)
			reads := NotificationReads{Unread: func(context.Context, uuid.UUID, string, string, string) ([]NotificationUnreadRoom, string, error) {
				return []NotificationUnreadRoom{{ID: uuid.New(), Name: test.name, Count: 1}}, "Recipient", nil
			}}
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

// A notice raises no notification outside the push rules; in a group chat its mention goes to the reader's rules, whose
// suppress_notices stops it unless turned off (#375).
func TestNoticeRaisesNoChatNotification(t *testing.T) {
	author, mentioned := uuid.New(), uuid.New()
	payload, err := json.Marshal(ChatNotificationFact{Room: uuid.New(), Message: uuid.New(), Mentioned: []uuid.UUID{mentioned}})
	require.NoError(t, err)
	for _, roomKind := range []string{"comments", "group"} {
		for _, notice := range []bool{false, true} {
			reads := NotificationReads{Chat: func(context.Context, ChatNotificationFact) (ChatNotificationSource, error) {
				return ChatNotificationSource{Kind: roomKind, Author: author, AuthorType: "user",
					Event: StoredEvent{PushEvent: PushEvent{Type: "m.room.message", Notice: notice}}}, nil
			}}
			audience, _, err := chatNoticeFor(mentionedUsers, false, nil)(t.Context(), OutboxEvent{Payload: payload}, "", reads)
			require.NoError(t, err)
			if roomKind == "comments" {
				require.Equal(t, !notice, audience.hasRecipients(), "a mention raises a notification unless the message is a notice")
				continue
			}
			event := audience.Push.Event.PushEvent
			event.MentionsMe = true
			require.Equal(t, !notice, NewPushRules(PushSettings{}, mentioned, "").Outcome(event, PushRoom{}).Notify, "suppress_notices stops a notice")
			off := PushSettings{Enabled: map[string]bool{"override/.m.rule.suppress_notices": false}}
			require.True(t, NewPushRules(off, mentioned, "").Outcome(event, PushRoom{}).Notify, "without it the mention notifies")
		}
	}
}
