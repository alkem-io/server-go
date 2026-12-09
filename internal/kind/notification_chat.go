package kind

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain/credential"
)

const ChatNotificationSourceKind = "chat.message.changed.v1"
const ChatMentionPurpose = "mention"

var ErrNotificationSourceRemoved = errors.New("notification source removed")

type ChatNotificationFact struct {
	Room      uuid.UUID   `json:"room_id"`
	Message   uuid.UUID   `json:"message_id"`
	Operation string      `json:"operation"`
	ReplyTo   *uuid.UUID  `json:"reply_to_id"`
	Mentioned []uuid.UUID `json:"mentioned_actor_ids"`
}

type ChatNotificationSource struct {
	Kind, Body, AuthorType, ParentType string
	Parent, Author                     uuid.UUID
	ReplyAuthor                        *uuid.UUID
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
	title, action, mailSubject, text string
}

type chatRecipients func(ChatNotificationFact, ChatNotificationSource, ContentNotificationSource) NotificationAudience
type chatRenderer func(context.Context, NotificationFaces, string, ChatNotificationFact, ChatNotificationSource, ContentNotificationSource) (NotificationRenderer, error)

func init() {
	RegisterNotification("organization_mention", NotificationHandler{Resolve: roomNotice("organization", false, organizationMentionRecipients)})
	RegisterNotification("platform_forum_discussion_comment", NotificationHandler{Resolve: roomNotice("forum", true, forumCommentRecipients)})
	RegisterNotification("space_collaboration_callout_post_contribution_comment", NotificationHandler{Resolve: roomNotice("contribution", true, contributionCommentRecipients)})
	RegisterNotification("space_collaboration_callout_comment", NotificationHandler{Resolve: roomNotice("callout", true, calloutCommentRecipients)})
	RegisterNotification(ChatMentionPurpose, NotificationHandler{Resolve: chatNoticeFor(mentionedUsers, false, chatCopy(ChatMentionPurpose,
		chatNotice{"You were mentioned", "mentioned you in a comment on", " mentioned you in a comment on Alkemio", ""}))})
	RegisterNotification("comment_reply", NotificationHandler{Resolve: chatNoticeFor(replyRecipient, false, chatCopy("reply",
		chatNotice{"Reply to your comment", "replied to your comment", "You have a new reply on your comment, have a look!", ""}))})
	RegisterNotification("space_communication_updates", NotificationHandler{Resolve: chatNoticeFor(updateRecipients, false, chatCopy("updates",
		chatNotice{"Update in ", "shared a new update in", " - New update, have a look!", "New update posted in "}))})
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
		if room.Kind == roomKind && roomKind == "group" && len(fact.Mentioned) > 0 {
			audience.SupersededBy = ChatMentionPurpose
		}
		return audience
	}
}

func mentionedUsers(fact ChatNotificationFact, room ChatNotificationSource, _ ContentNotificationSource) NotificationAudience {
	return recipientsNamed(fact.Mentioned...).users().except(room.Author).when(room.Kind != "direct")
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
		groupMention := route == ChatMentionPurpose && source.Kind == "group"
		if groupMention {
			subjectID = fact.Room
		}
		faces, err := read(ctx, source.Author, subjectID)
		author, subject := faces[source.Author], faces[subjectID]
		refs := map[string][]uuid.UUID{"actors": {source.Author}, "rooms": {fact.Room}, "messages": {fact.Message}}
		switch source.ParentType {
		case "space":
			refs["spaces"] = []uuid.UUID{source.Parent}
		case "post":
			refs["posts"] = []uuid.UUID{source.Parent}
		}
		action := spec.action
		if groupMention {
			subject.Path = "/?chat=" + fact.Room.String()
			if subject.DisplayName == "" || unnamedGroup.MatchString(subject.DisplayName) {
				subject.DisplayName = "a group chat"
			}
			action = "mentioned you in"
		}
		path := subject.Path
		title, body, emailSubject, replyTo := spec.title, author.DisplayName+" "+spec.action, spec.mailSubject, ""
		switch route {
		case ChatMentionPurpose:
			body, emailSubject, replyTo = author.DisplayName+" mentioned you", author.DisplayName+spec.mailSubject, author.Email
			if groupMention {
				emailSubject = author.DisplayName + " mentioned you in a group chat on Alkemio"
			}
		case "updates":
			path += "/updates"
			title, body, emailSubject = spec.title+subject.DisplayName, spec.text+subject.DisplayName, subject.DisplayName+spec.mailSubject
		}
		content := liveNoticeMail{noticeCopy: noticeCopy{Author: author, Subject: subject, Action: action, ReplyTo: replyTo,
			Message: source.Body, SubjectURL: origin + path}, EmailSubject: emailSubject, NoPreferencesLink: true}
		mail := "chat_message"
		if groupMention {
			mail = "chat_group_mention" // a nudge to the platform; the chat itself opens from the bell or messages there
		}
		return renderLiveNotice(origin, liveNotice{title, body, path, mail}, content, refs), err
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
			if roomKind == "group" && (rooms[i].Name == "" || unnamedGroup.MatchString(rooms[i].Name)) {
				rooms[i].Name = "a group chat"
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
			return json.Marshal(map[string]string{"title": title, "body": body, "url": path, "tag": "messaging-digest-" + roomKind})
		}
		return emailNotice("chat_digest", subject, noticeCopy{Subject: NotificationFace{DisplayName: subject},
			FirstName: firstName, SubjectURL: origin, UnreadRooms: rooms})
	}
}

var unnamedGroup = regexp.MustCompile(`^group-conversation-[0-9]+-members$`)

func roomNotice(route string, needsPost bool, recipients chatRecipients) NotificationResolve {
	return chatNoticeFor(recipients, needsPost, func(ctx context.Context, read NotificationFaces, origin string, fact ChatNotificationFact, room ChatNotificationSource, post ContentNotificationSource) (NotificationRenderer, error) {
		return roomCopy(ctx, read, origin, route, fact, room, post)
	})
}

func organizationMentionRecipients(fact ChatNotificationFact, room ChatNotificationSource, _ ContentNotificationSource) NotificationAudience {
	return NotificationAudience{ResourceIDs: fact.Mentioned, ResourceType: "organization", Roles: []credential.Role{"admin"}}.users().exceptPush(room.Author).when(room.Kind != "direct" && room.Kind != "group")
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
