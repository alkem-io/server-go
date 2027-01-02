package kind

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

const ChatNotificationSourceKind = "chat.message.changed.v1"
const ChatMentionPurpose = "mention"

// ChatCallPurpose rings whom a ringing call signal's ring rules reach, on their call-capable registrations (#265);
// ChatPusherPurpose is each chat event a reader's rules notify them of, one push to each live registration (#375, #450).
const (
	ChatCallPurpose   = "user_conversation_call"
	ChatPusherPurpose = "user_conversation_event"
)

var ErrNotificationSourceRemoved = errors.New("notification source removed")

type ChatNotificationFact struct {
	Room      uuid.UUID   `json:"room_id"`
	Message   uuid.UUID   `json:"message_id"`
	Operation string      `json:"operation"` // sent, removed, or ring for a ringing call signal
	ReplyTo   *uuid.UUID  `json:"reply_to_id"`
	Mentioned []uuid.UUID `json:"mentioned_actor_ids"`
	Edit      *uuid.UUID  `json:"edit_id"` // a text change's edit event
	// A ring's room mention, video intent and end (its sender_ts plus lifetime, unix ms) when it states them.
	RoomMention bool   `json:"room_mention"`
	Video       bool   `json:"video"`
	Expires     *int64 `json:"expires_ms"`
}

type ChatNotificationSource struct {
	Kind, Body, AuthorType, ParentType, RoomName string
	Parent, Author                               uuid.UUID
	ReplyAuthor                                  *uuid.UUID
	// The pushed event as stored (an edit's own, else the message's), decoded as the unread counts decode it. A notice
	// (Matrix's suppress_notices rule) raises no notification outside the push rules.
	Event StoredEvent
}

// ChatPush is a chat event whose recipients the room's push rules decide, each by their own rules (#375).
type ChatPush struct {
	Room, Sender uuid.UUID
	Messaging    bool        // a direct or group room
	Event        StoredEvent // MentionsMe is set per recipient
	DevicesOnly  bool        // only recipients with a live push registration take it (a Matrix pusher for CountsOnly)
	CountsOnly   bool        // a read receipt's counts, which no rule decides
}

// chatPush is the event the rules judge: the stored event, or a ring, which rings whom its m.mentions name, read at the
// write as actors.
func chatPush(fact ChatNotificationFact, room ChatNotificationSource) *ChatPush {
	push := &ChatPush{Room: fact.Room, Sender: room.Author, Messaging: room.Kind == "direct" || room.Kind == "group", Event: room.Event}
	if fact.Operation == "ring" {
		push.Event = StoredEvent{PushEvent: PushEvent{Type: RingEventType, HasMentions: true, RoomMention: fact.RoomMention},
			Mentioned: fact.Mentioned}
	}
	return push
}

type NotificationUnreadRoom struct {
	ID    uuid.UUID
	Name  string
	Count int64
}

var notificationRemovals = map[string]func(json.RawMessage) (*uuid.UUID, error){
	ChatNotificationSourceKind: func(payload json.RawMessage) (*uuid.UUID, error) {
		var fact ChatNotificationFact
		err := json.Unmarshal(payload, &fact)
		if err != nil || fact.Operation != "removed" {
			return nil, err
		}
		return &fact.Message, nil
	},
}

func NotificationRemovedMessage(event OutboxEvent) (*uuid.UUID, error) {
	if removal := notificationRemovals[event.Kind]; removal != nil {
		return removal(event.Payload)
	}
	return nil, nil
}

type chatNotice struct {
	title, action, text string
}

type chatRecipients func(ChatNotificationFact, ChatNotificationSource, ContentNotificationSource) NotificationAudience
type chatRenderer func(context.Context, NotificationFaces, string, ChatNotificationFact, ChatNotificationSource, ContentNotificationSource) (NotificationRenderer, error)

func init() {
	RegisterNotification("organization_mention", NotificationHandler{Resolve: roomNotice("organization", false, organizationMentionRecipients)})
	RegisterNotification("platform_forum_discussion_comment", NotificationHandler{Resolve: roomNotice("forum", true, forumCommentRecipients)})
	RegisterNotification("space_collaboration_callout_post_contribution_comment", NotificationHandler{Resolve: roomNotice("contribution", true, contributionCommentRecipients)})
	RegisterNotification("space_collaboration_callout_comment", NotificationHandler{Resolve: roomNotice("callout", true, calloutCommentRecipients)})
	RegisterNotification(ChatMentionPurpose, NotificationHandler{Resolve: chatNoticeFor(mentionedUsers, false, chatCopy(ChatMentionPurpose,
		chatNotice{"You were mentioned", "mentioned you in a comment on", ""}))})
	RegisterNotification("comment_reply", NotificationHandler{Resolve: chatNoticeFor(replyRecipient, false, chatCopy("reply",
		chatNotice{"Reply to your comment", "replied to your comment", ""}))})
	RegisterNotification("space_communication_updates", NotificationHandler{Resolve: chatNoticeFor(updateRecipients, false, chatCopy("updates",
		chatNotice{"Update in ", "shared a new update in", "New update posted in "}))})
	RegisterNotification(ChatCallPurpose, NotificationHandler{Resolve: chatNoticeFor(ringRecipients, false, ringCopy)})
	chatPusher := chatNoticeFor(pusherRecipients, false, pusherCopy)
	RegisterNotification(ChatPusherPurpose, NotificationHandler{Resolve: func(ctx context.Context, event OutboxEvent, origin string, reads NotificationReads) (NotificationAudience, NotificationRenderer, error) {
		if event.Kind == ChatReceiptSourceKind {
			return receiptCounts(event)
		}
		return chatPusher(ctx, event, origin, reads)
	}})
	for _, roomKind := range []string{"direct", "group"} {
		purpose := "user_conversation_message_" + roomKind
		RegisterNotification(purpose, NotificationHandler{Resolve: chatNoticeFor(chatParticipants(roomKind), false, nil), Due: chatDigest(roomKind, purpose)})
	}
}

func chatNoticeFor(recipients chatRecipients, needsPost bool, render chatRenderer) NotificationResolve {
	return resolveNotificationFact(func(ctx context.Context, _ OutboxEvent, origin string, reads NotificationReads, fact ChatNotificationFact) (NotificationAudience, NotificationRenderer, error) {
		room, err := readLiveNotificationSource(reads.Chat(ctx, fact))
		if err != nil {
			return NotificationAudience{}, nil, err
		}
		var post ContentNotificationSource
		if needsPost {
			if room.Kind != "comments" || room.ParentType != "post" {
				return NotificationAudience{}, nil, nil
			}
			post, err = readLiveNotificationSource(reads.Content(ctx, room.Parent))
			if err != nil {
				return NotificationAudience{}, nil, err
			}
		}
		audience := recipients(fact, room, post)
		if room.Event.Notice && audience.Push == nil { // outside the push rules a notice raises no notification of any kind
			return NotificationAudience{}, nil, nil
		}
		if render == nil || !audience.hasRecipients() {
			return audience, nil, nil
		}
		renderer, err := render(ctx, reads.Faces, origin, fact, room, post)
		return audience, renderer, err
	})
}

func chatParticipants(roomKind string) chatRecipients {
	return func(fact ChatNotificationFact, room ChatNotificationSource, _ ContentNotificationSource) NotificationAudience {
		audience := recipientsAt(fact.Room, "member", "admin").users().except(room.Author).
			when(room.Kind == roomKind && room.AuthorType != "virtual_contributor" && room.AuthorType != "agent")
		audience.Push = chatPush(fact, room)
		return audience
	}
}

func mentionedUsers(fact ChatNotificationFact, room ChatNotificationSource, _ ContentNotificationSource) NotificationAudience {
	audience := recipientsNamed(fact.Mentioned...).users().except(room.Author).when(room.Kind != "direct")
	// A group chat's mention is the bell's alone: in-app, following "You are mentioned", with no e-mail, and no push of its
	// own: the message's one push carries the mention (the user, 2027-01-02: '"My recommendation: follow everyone else" yes').
	if room.Kind == "group" {
		audience.Push, audience.NoEmail, audience.NoPush = chatPush(fact, room), true, true
	}
	return audience
}

// A ring rings, in a direct or group room, whom its ring rules reach; the caller's own devices do not ring (#265).
func ringRecipients(fact ChatNotificationFact, room ChatNotificationSource, _ ContentNotificationSource) NotificationAudience {
	audience := recipientsAt(fact.Room, "member", "admin").users().except(room.Author).
		when(fact.Operation == "ring" && (room.Kind == "direct" || room.Kind == "group"))
	audience.Push = chatPush(fact, room)
	return audience
}

// Each message sent or edited in a direct or group room that the reader's rules notify them of is one push to each of
// their live registrations, a configured app's, the Alkemio app's, a browser's and a Matrix pusher's alike, as stock
// Matrix clients are pushed (#375; the user, 2027-01-02: '"My recommendation: follow everyone else" yes'). A removed
// edit's text change names no edit: no event was sent, so none is pushed.
func pusherRecipients(fact ChatNotificationFact, room ChatNotificationSource, _ ContentNotificationSource) NotificationAudience {
	audience := recipientsAt(fact.Room, "member", "admin").users().except(room.Author).
		when((room.Kind == "direct" || room.Kind == "group") && (fact.Operation != "" || fact.Edit != nil))
	audience.Push = chatPush(fact, room)
	audience.Push.DevicesOnly = true
	return audience
}

// ChatReceiptSourceKind is a read receipt that moved its reader's position in a direct or group room.
const ChatReceiptSourceKind = "chat.receipt.advanced.v1"

// receiptCounts tells the reader's Matrix pushers their counts after their receipt moved, as a homeserver does: a
// counts-only push, with no event, room or priority, which no push rule decides. The reader still reads the room.
func receiptCounts(event OutboxEvent) (NotificationAudience, NotificationRenderer, error) {
	var receipt struct {
		Room   uuid.UUID `json:"room_id"`
		Reader uuid.UUID `json:"reader_id"`
	}
	if err := json.Unmarshal(event.Payload, &receipt); err != nil {
		return NotificationAudience{}, nil, err
	}
	audience := recipientsNamed(receipt.Reader).users()
	audience.Push = &ChatPush{Room: receipt.Room, DevicesOnly: true, CountsOnly: true}
	return audience, func(_ context.Context, input NotificationRenderInput) (json.RawMessage, error) {
		if input.Channel != "push" {
			return nil, domain.ErrInvalid
		}
		return json.RawMessage(`{"title":"","body":"","url":""}`), nil
	}, nil
}

// ringCopy is a ring's push: its room, event, caller, video intent and end, and no name (contract §3.3). One ring decision
// reaches a call-capable app and a Matrix pusher alike.
func ringCopy(_ context.Context, _ NotificationFaces, _ string, fact ChatNotificationFact, room ChatNotificationSource, _ ContentNotificationSource) (NotificationRenderer, error) {
	return func(_ context.Context, input NotificationRenderInput) (json.RawMessage, error) {
		if input.Channel != "push" {
			return nil, domain.ErrInvalid
		}
		return json.Marshal(map[string]any{"title": "", "body": "", "url": "/?chat=" + fact.Room.String(), "room": fact.Room,
			"event": fact.Message, "caller": room.Author, "video": fact.Video, "expires": fact.Expires,
			"high": input.Push.Highlight || input.Push.Sound != ""}) // high: a Matrix pusher's gateway priority
	}, nil
}

// pusherCopy is a chat event's one push: its room and event (an edit's own id), high priority when the reader's rules
// sound or highlight it, as a homeserver does, and for the Alkemio app and browsers a copy naming the chat. It is tagged
// and collapsed by its room, so a device shows one notification per room that updates; whether it alerts again is the
// device's choice (the user, 2027-01-02: '"What's left on the server: just the collapse key per room." sounds good!'). An
// event a mention rule decided is labelled as the mention it is, with the mention copy; a keyword alone is no mention.
func pusherCopy(ctx context.Context, read NotificationFaces, _ string, fact ChatNotificationFact, room ChatNotificationSource, _ ContentNotificationSource) (NotificationRenderer, error) {
	event := fact.Message
	if fact.Edit != nil {
		event = *fact.Edit
	}
	faces, err := read(ctx, room.Author)
	author := strings.Join(strings.Fields(faces[room.Author].DisplayName), " ")
	title, body, mentioned := author, "sent you a message", author+" mentioned you"
	if room.Kind == "group" {
		title = cmp.Or(groupChatName(room.RoomName), "a group chat")
		body, mentioned = author+" sent a message", mentioned+" in "+title
	}
	return func(_ context.Context, input NotificationRenderInput) (json.RawMessage, error) {
		if input.Channel != "push" {
			return nil, domain.ErrInvalid
		}
		push := map[string]any{"title": title, "body": body, "url": "/?chat=" + fact.Room.String(), "tag": fact.Room, "collapse": true,
			"room": fact.Room, "event": event, "high": input.Push.Highlight || input.Push.Sound != ""}
		if input.Push.Mention {
			push["title"], push["body"], push["purpose"] = "You were mentioned", mentioned, ChatMentionPurpose
		}
		return json.Marshal(push)
	}, err
}

func replyRecipient(_ ChatNotificationFact, room ChatNotificationSource, _ ContentNotificationSource) NotificationAudience {
	if room.Kind == "direct" || room.Kind == "group" || room.ReplyAuthor == nil {
		return NotificationAudience{}
	}
	return recipientsNamed(*room.ReplyAuthor).users().except(room.Author)
}

func updateRecipients(_ ChatNotificationFact, room ChatNotificationSource, _ ContentNotificationSource) NotificationAudience {
	return recipientsAt(room.Parent, "member", "admin", "lead").users().except(room.Author).when(room.Kind == "updates" && room.ParentType == "space")
}

func chatCopy(route string, spec chatNotice) chatRenderer {
	return func(ctx context.Context, read NotificationFaces, origin string, fact ChatNotificationFact, source ChatNotificationSource, _ ContentNotificationSource) (NotificationRenderer, error) {
		subjectID := source.Parent
		faces, err := read(ctx, source.Author, subjectID)
		author, subject := faces[source.Author], faces[subjectID]
		refs := map[string][]uuid.UUID{"actors": {source.Author}, "rooms": {fact.Room}, "messages": {fact.Message}}
		switch source.ParentType {
		case "space":
			refs["spaces"] = []uuid.UUID{source.Parent}
		case "post":
			refs["posts"] = []uuid.UUID{source.Parent}
		}
		path := subject.Path
		title, body, replyTo, chatName := spec.title, author.DisplayName+" "+spec.action, "", ""
		switch route {
		case ChatMentionPurpose:
			body, replyTo = author.DisplayName+" mentioned you", author.Email
			if source.Kind == "group" {
				chatName = groupChatName(source.RoomName)
				path, body = "/?chat="+fact.Room.String(), body+" in "+cmp.Or(chatName, "a group chat")
			}
		case "updates":
			path += "/updates"
			title, body = spec.title+subject.DisplayName, spec.text+subject.DisplayName
		}
		content := liveNoticeMail{noticeCopy: noticeCopy{Author: author, Subject: subject, Action: spec.action, ReplyTo: replyTo,
			Message: source.Body, SubjectURL: origin + path}, ChatName: chatName}
		return renderLiveNotice(origin, liveNotice{title, body, path, route}, content, refs), err
	}
}

func chatDigest(roomKind, purpose string) NotificationDue {
	return func(ctx context.Context, input NotificationRenderInput, origin string, reads NotificationReads) (json.RawMessage, error) {
		if input.Channel != "email" { // a chat's digest is its e-mail: a push window opened before #450 ends empty
			return nil, nil
		}
		rooms, firstName, err := reads.Unread(ctx, *input.Recipient, roomKind, purpose)
		if err != nil || len(rooms) == 0 {
			return nil, err
		}
		var total int64
		for _, room := range rooms {
			total += room.Count
		}
		for i := range rooms {
			rooms[i].Name = strings.Join(strings.Fields(rooms[i].Name), " ")
			if roomKind == "group" {
				rooms[i].Name = cmp.Or(groupChatName(rooms[i].Name), "a group chat")
			}
		}
		room := rooms[0]
		count := strconv.FormatInt(total, 10)
		word := "messages"
		if total == 1 {
			word = "message"
		}
		subject := room.Name + " sent you " + count + " " + word
		if total == 1 {
			subject = room.Name + " sent you a message"
		}
		if roomKind == "group" {
			subject = count + " new " + word + " in " + room.Name
			if total == 1 {
				subject = "New message in " + room.Name
			}
		}
		if len(rooms) > 1 {
			place := "from " + strconv.Itoa(len(rooms)) + " people"
			if roomKind == "group" {
				place = "in " + strconv.Itoa(len(rooms)) + " conversations"
			}
			subject = count + " new messages " + place
		}
		return renderNotificationEmail(purpose, "", noticeCopy{Subject: NotificationFace{DisplayName: subject},
			FirstName: firstName, SubjectURL: origin, UnreadRooms: rooms, Preferences: origin + "/user/me/settings/notifications"})
	}
}

var unnamedGroup = regexp.MustCompile(`^group-conversation-[0-9]+-members$`)

func groupChatName(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	if unnamedGroup.MatchString(name) {
		return ""
	}
	return name
}

func roomNotice(route string, needsPost bool, recipients chatRecipients) NotificationResolve {
	return chatNoticeFor(recipients, needsPost, func(ctx context.Context, read NotificationFaces, origin string, fact ChatNotificationFact, room ChatNotificationSource, post ContentNotificationSource) (NotificationRenderer, error) {
		return roomCopy(ctx, read, origin, route, fact, room, post)
	})
}

// An organisation's admins and owners are told, once each (#394).
func organizationMentionRecipients(fact ChatNotificationFact, room ChatNotificationSource, _ ContentNotificationSource) NotificationAudience {
	return NotificationAudience{ResourceIDs: fact.Mentioned, ResourceType: "organization", Roles: []credential.Role{"admin", "owner"}}.users().exceptPush(room.Author).when(room.Kind != "direct" && room.Kind != "group")
}

func forumCommentRecipients(_ ChatNotificationFact, room ChatNotificationSource, post ContentNotificationSource) NotificationAudience {
	return recipientsNamed(post.Creator).users().except(room.Author).when(post.ParentType == "forum_category")
}

func calendarCommentRecipients(_ ChatNotificationFact, room ChatNotificationSource, post ContentNotificationSource) NotificationAudience {
	return recipientsNamed(post.Creator).users().except(room.Author).when(post.Kind == "event" && post.ParentType == "space")
}

func contributionCommentRecipients(fact ChatNotificationFact, room ChatNotificationSource, post ContentNotificationSource) NotificationAudience {
	if post.Kind != "text" || post.ParentType != "post" || post.Space == uuid.Nil {
		return NotificationAudience{}
	}
	audience := recipientsAt(post.Space, "member").users().except(room.Author, fact.Mentioned...)
	audience.OnlyActor = &post.Creator
	return audience
}

func calloutCommentRecipients(fact ChatNotificationFact, room ChatNotificationSource, post ContentNotificationSource) NotificationAudience {
	return recipientsAt(post.Space, "member").users().except(room.Author, fact.Mentioned...).when(post.ParentType == "space" && post.Kind != "event")
}

func roomCopy(ctx context.Context, read NotificationFaces, origin, route string, fact ChatNotificationFact, room ChatNotificationSource, post ContentNotificationSource) (NotificationRenderer, error) {
	refs := map[string][]uuid.UUID{"actors": {room.Author}, "rooms": {fact.Room}, "messages": {fact.Message}}
	if room.ParentType == "post" {
		refs["posts"] = []uuid.UUID{room.Parent}
	}
	if post.Space != uuid.Nil {
		refs["spaces"] = []uuid.UUID{post.Space}
	}
	subjectID := room.Parent
	if route == "contribution" {
		subjectID = post.Parent
	}
	ids := []uuid.UUID{room.Author, subjectID, post.Space, room.Parent}
	if route == "organization" {
		ids = append(ids, fact.Mentioned...)
	}
	faces, err := read(ctx, ids...)
	if err != nil {
		return nil, err
	}
	author, subject, scope := faces[room.Author], faces[subjectID], faces[post.Space]
	path, title, body := subject.Path, "Comment in "+subject.DisplayName, author.DisplayName+" commented in "+scope.DisplayName
	email, emailPath, item := route+"_comment", path, faces[room.Parent]
	var organizations []string
	switch route {
	case "forum":
		title, body = "Comment on "+subject.DisplayName, author.DisplayName+" commented on a discussion"
	case "calendar":
		title, body = "New comment on calendar event", author.DisplayName+" commented on your calendar event"
	case "contribution":
		title, body = "Comment on your post", author.DisplayName+" commented on your post"
		if item.Path != "" {
			emailPath = item.Path
		}
	case "organization":
		path, title, body, email = "/", "Organization mentioned", "Your organization was mentioned in a conversation", "organization_mention"
		for _, id := range fact.Mentioned {
			if face := faces[id]; face.Type == "organization" {
				organizations = append(organizations, face.DisplayName)
			}
		}
	}
	mailContent := liveNoticeMail{noticeCopy: noticeCopy{Subject: subject, Author: author, AuthorURL: origin + author.Path, SubjectURL: origin + emailPath, Message: room.Body},
		Scope: scope, Item: item, Calendar: post.Calendar, ItemType: post.noticeType(), Target: NotificationFace{DisplayName: strings.Join(organizations, ", ")}}
	return renderLiveNotice(origin, liveNotice{title, body, path, email}, mailContent, refs), nil
}
