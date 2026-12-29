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

// ChatCallRingingKind is a ringing call signal; ChatCallPurpose rings the room's other members on their call-capable
// push registrations at once (#265).
const ChatCallRingingKind = "chat.call.ringing.v1"
const ChatCallPurpose = "user_conversation_call"

// ChatMatrixEventPurpose is the per-event push to Matrix pushers' gateways.
const ChatMatrixEventPurpose = "user_conversation_event"

// UnbudgetedPushPurposes draw on no per-minute push budget, neither counting against it nor held back by it: a ring
// (a missed call is no notice to catch up on) and a Matrix pusher's per-event push (a Matrix server sends every event
// its rules notify of to the pusher).
var UnbudgetedPushPurposes = []string{ChatCallPurpose, ChatMatrixEventPurpose}

var ErrNotificationSourceRemoved = errors.New("notification source removed")

type ChatNotificationFact struct {
	Room      uuid.UUID   `json:"room_id"`
	Message   uuid.UUID   `json:"message_id"`
	Operation string      `json:"operation"`
	ReplyTo   *uuid.UUID  `json:"reply_to_id"`
	Mentioned []uuid.UUID `json:"mentioned_actor_ids"`
	Video     bool        `json:"video"` // a ring's m.call.intent is video
	// Expires is when a ring stops ringing, its sender_ts plus lifetime (unix ms), if it states them.
	Expires *int64 `json:"expires_ms"`
	// Edit is the edit event of a message's text change, the event its own push rules evaluate (#375).
	Edit *uuid.UUID `json:"edit_id"`
}

type ChatNotificationSource struct {
	Kind, Body, AuthorType, ParentType, RoomName string
	EventBody                                    string // the pushed event's own text: an edit's, else the message as sent
	Parent, Author                               uuid.UUID
	ReplyAuthor                                  *uuid.UUID
	Notice                                       bool // an m.notice, which Matrix's suppress_notices rule keeps out of every notification
	// The event's intentional mentions (m.mentions): whether it carries them, its room mention, and the local users a
	// call signal's mentions name (a message's are its fact's).
	HasMentions, RoomMention bool
	Mentioned                []uuid.UUID
	Joined                   int64 // the room's joined members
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
	RegisterNotification(ChatCallPurpose, NotificationHandler{Resolve: chatNoticeFor(callRecipients, false, callRing)})
	RegisterNotification(ChatMatrixEventPurpose, NotificationHandler{Resolve: matrixEvent})
	for _, roomKind := range []string{"direct", "group"} {
		purpose := "user_conversation_message_" + roomKind
		RegisterNotification(purpose, NotificationHandler{Resolve: chatNoticeFor(chatParticipants(roomKind), false, nil), Due: chatDigest(roomKind, purpose)})
	}
}

func chatNoticeFor(recipients chatRecipients, needsPost bool, render chatRenderer) NotificationResolve {
	return resolveNotificationFact(func(ctx context.Context, _ OutboxEvent, origin string, reads NotificationReads, fact ChatNotificationFact) (NotificationAudience, NotificationRenderer, error) {
		room, err := readLiveNotificationSource(reads.Chat(ctx, fact))
		if err != nil || room.Notice { // a notice raises no notification of any kind, mentions and replies included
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
		if audience.Push != nil {
			if err := completePush(ctx, reads, fact, room, audience.Push); err != nil {
				return NotificationAudience{}, nil, err
			}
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
		audience.MuteRoom, audience.Mentioned = fact.Room, append([]uuid.UUID{}, fact.Mentioned...)
		audience.Push = &PushEvent{OneToOne: room.Joined == 2, Body: room.Body}
		if room.Kind == roomKind && roomKind == "group" && len(fact.Mentioned) > 0 {
			audience.SupersededBy = ChatMentionPurpose
		}
		return audience
	}
}

// completePush fills a chat event's push facts that hold for every reader: its intentional mentions and, when it asks
// to notify the whole room, whether its sender may (sender_notification_permission).
func completePush(ctx context.Context, reads NotificationReads, fact ChatNotificationFact, room ChatNotificationSource, push *PushEvent) error {
	push.HasMentions, push.RoomMention = room.HasMentions, room.RoomMention
	if !MentionsRoom(push.RoomMention, push.Body) {
		return nil
	}
	var err error
	push.SenderNotifies, err = reads.NotifiesRoom(ctx, fact.Room, room.Author, room.Kind == "direct" || room.Kind == "group")
	return err
}

// A ring alerts whom its sender's ring rules reach (a mute silences it, FC-CHAT-MUTE); the caller's own devices do not
// ring.
func callRecipients(fact ChatNotificationFact, room ChatNotificationSource, _ ContentNotificationSource) NotificationAudience {
	audience := recipientsAt(fact.Room, "member", "admin").users().except(room.Author).when(room.Kind == "direct" || room.Kind == "group")
	audience.MuteRoom, audience.Mentioned = fact.Room, room.Mentioned
	audience.Push = &PushEvent{Ring: true}
	return audience
}

// matrixEvent pushes each event a stock Matrix client's pusher should hear of to its push gateway, as event_id_only
// (seed decision 2026-12-29, #375): a message sent or edited, or a ring, in a direct or group room, to each other member
// with a pusher whose push rules notify them, at the priority those rules give it.
var matrixEvent = resolveNotificationFact(func(ctx context.Context, event OutboxEvent, _ string, reads NotificationReads, fact ChatNotificationFact) (NotificationAudience, NotificationRenderer, error) {
	ring := event.Kind == ChatCallRingingKind
	if !ring && fact.Operation != "sent" && fact.Edit == nil {
		return NotificationAudience{}, nil, nil
	}
	room, err := readLiveNotificationSource(reads.Chat(ctx, fact))
	if err != nil {
		return NotificationAudience{}, nil, err
	}
	audience := recipientsAt(fact.Room, "member", "admin").users().except(room.Author).when(room.Kind == "direct" || room.Kind == "group")
	audience.MuteRoom, audience.Mentioned, audience.PushersOnly = fact.Room, append([]uuid.UUID{}, fact.Mentioned...), true
	audience.Push = &PushEvent{OneToOne: room.Joined == 2, Ring: ring, Notice: room.Notice, Edit: fact.Edit != nil}
	if ring {
		audience.Mentioned = room.Mentioned
	} else {
		audience.Push.Body = room.EventBody // Synapse judges each event by its own content, an earlier one by no later edit
	}
	if err := completePush(ctx, reads, fact, room, audience.Push); err != nil {
		return NotificationAudience{}, nil, err
	}
	pushed := fact.Message
	if fact.Edit != nil {
		pushed = *fact.Edit
	}
	return audience, func(_ context.Context, input NotificationRenderInput) (json.RawMessage, error) {
		if input.Channel != "push" {
			return nil, domain.ErrInvalid
		}
		prio := "low" // a homeserver's priority: high for what the recipient's rules sound or highlight
		if input.Push.Highlight || input.Push.Sound != "" {
			prio = "high"
		}
		return json.Marshal(map[string]any{"room": fact.Room, "event": pushed, "prio": prio})
	}, nil
})

func callRing(ctx context.Context, read NotificationFaces, _ string, fact ChatNotificationFact, room ChatNotificationSource, _ ContentNotificationSource) (NotificationRenderer, error) {
	faces, err := read(ctx, room.Author)
	payload, _ := json.Marshal(map[string]any{"title": "", "body": "", "url": "/?chat=" + fact.Room.String(), "room": fact.Room,
		"event": fact.Message, "caller": room.Author, "caller_name": faces[room.Author].DisplayName, "video": fact.Video, "expires": fact.Expires})
	return func(_ context.Context, input NotificationRenderInput) (json.RawMessage, error) {
		if input.Channel != "push" {
			return nil, domain.ErrInvalid
		}
		return payload, nil
	}, err
}

func mentionedUsers(fact ChatNotificationFact, room ChatNotificationSource, _ ContentNotificationSource) NotificationAudience {
	audience := recipientsNamed(fact.Mentioned...).users().except(room.Author).when(room.Kind != "direct")
	// A group-chat mention has no setting of its own yet: in-app and push follow "You are mentioned", and it sends no
	// e-mail (S29-GROUP-MENTION-APP-PUSH).
	if room.Kind == "group" {
		audience.MuteRoom, audience.NoEmail = fact.Room, true
		audience.Push, audience.Mentioned = &PushEvent{OneToOne: room.Joined == 2, Body: room.Body, Edit: fact.Edit != nil}, append([]uuid.UUID{}, fact.Mentioned...)
	}
	return audience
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
		rooms, firstName, err := reads.Unread(ctx, *input.Recipient, roomKind, purpose, input.Channel)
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
		path, title := "/?chat="+room.ID.String(), room.Name
		body, subject := "sent you "+count+" "+word, title+" sent you "+count+" "+word
		if total == 1 {
			subject = title + " sent you a message"
		}
		if roomKind == "group" {
			body, subject = count+" new "+word, count+" new "+word+" in "+title
			if total == 1 {
				subject = "New message in " + title
			}
		}
		if len(rooms) > 1 {
			path, title = "/?chat=all", "New messages"
			place := "from " + strconv.Itoa(len(rooms)) + " people"
			if roomKind == "group" {
				place = "in " + strconv.Itoa(len(rooms)) + " conversations"
			}
			body, subject = count+" messages "+place, count+" new messages "+place
		}
		if input.Channel == "push" {
			push := map[string]any{"title": title, "body": body, "url": path, "tag": "messaging-digest-" + roomKind}
			if len(rooms) == 1 { // a configured push app opens this room (#264)
				push["room"] = room.ID
			}
			return json.Marshal(push)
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
