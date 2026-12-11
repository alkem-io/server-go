package kind

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain/credential"
)

type ContentNotificationSource struct {
	Parent, Creator, Space, Publisher                     uuid.UUID
	ParentType, Kind, Visibility, ScopeType, DocumentType string
	Calendar                                              NotificationCalendar
	Voters                                                []uuid.UUID
}

type contentNoticeFact struct {
	Notify             bool      `json:"notify"`
	Authoring          bool      `json:"authoring"`
	ParentVisibility   string    `json:"parent_visibility"`
	ResponseVisibility string    `json:"response_visibility"`
	OccurredAt         time.Time `json:"occurred_at"`
	Attribution        struct {
		Effective uuid.UUID `json:"effective"`
	} `json:"attribution"`
	Refs struct {
		Actors []uuid.UUID `json:"actors"`
	} `json:"refs"`
}

type contentRecipients func(ContentNotificationSource, contentNoticeFact) NotificationAudience

func init() {
	RegisterNotification("post_published", NotificationHandler{Resolve: contentNotice("publication", true, publishedCalloutRecipients)})
	RegisterNotification("response_received", NotificationHandler{Resolve: contentNotice("contribution", true, contributionRecipients("member"))})
	RegisterNotification("space_admin_collaboration_callout_contribution_created", NotificationHandler{Resolve: contentNotice("admin_contribution", true, contributionRecipients("admin"))})
	RegisterNotification("space_admin_collaboration_callout_form_response_received", NotificationHandler{Resolve: contentNotice("form", true, formResponseRecipients)})
	RegisterNotification("user_collaboration_callout_form_response_receipt", NotificationHandler{Resolve: contentNotice("form_receipt", false, formReceiptRecipients)})
	calendarComment, calendarEvent := roomNotice("calendar", true, calendarCommentRecipients), contentNotice("calendar", false, calendarEventRecipients)
	RegisterNotification("space_community_calendar_events", NotificationHandler{Resolve: func(ctx context.Context, event OutboxEvent, origin string, reads NotificationReads) (NotificationAudience, NotificationRenderer, error) {
		if event.Kind == ChatNotificationSourceKind {
			return calendarComment(ctx, event, origin, reads)
		}
		return calendarEvent(ctx, event, origin, reads)
	}})
}

func contentNotice(route string, requiresNotify bool, recipients contentRecipients) NotificationResolve {
	return resolveNotificationFact(func(ctx context.Context, event OutboxEvent, origin string, reads NotificationReads, fact contentNoticeFact) (NotificationAudience, NotificationRenderer, error) {
		if fact.Authoring || requiresNotify && !fact.Notify {
			return NotificationAudience{}, nil, nil
		}
		source, err := readLiveNotificationSource(reads.Content(ctx, event.AggregateID))
		if err != nil {
			return NotificationAudience{}, nil, err
		}
		if source.Space == uuid.Nil || source.Visibility != "published" {
			return NotificationAudience{}, nil, nil
		}
		audience := recipients(source, fact)
		if !audience.hasRecipients() {
			return audience, nil, nil
		}
		author := fact.Attribution.Effective
		if author == uuid.Nil && len(fact.Refs.Actors) > 0 {
			author = fact.Refs.Actors[0]
		}
		render, err := contentCopy(ctx, route, origin, event.AggregateID, author, source, reads.Faces, fact)
		if route != "form_receipt" {
			audience = audience.except(author)
		}
		return audience, render, err
	})
}

func publishedCalloutRecipients(source ContentNotificationSource, _ contentNoticeFact) NotificationAudience {
	return recipientsAt(source.Space, "member").users().when(source.ParentType == "space" && source.Kind != "event")
}

func contributionRecipients(role credential.Role) contentRecipients {
	return func(source ContentNotificationSource, fact contentNoticeFact) NotificationAudience {
		return recipientsAt(source.Space, role).users().when(source.ParentType == "post" && fact.ParentVisibility == "published" && slices.Contains([]string{"text", "link", "document"}, source.Kind))
	}
}

func formResponseRecipients(source ContentNotificationSource, fact contentNoticeFact) NotificationAudience {
	return recipientsAt(source.Space, "admin").users().when(source.ParentType == "post" && source.Kind == "form_response" && fact.ParentVisibility == "published")
}

func formReceiptRecipients(source ContentNotificationSource, fact contentNoticeFact) NotificationAudience {
	return recipientsNamed(source.Creator).users().when(source.ParentType == "post" &&
		source.Kind == "form_response" && fact.ParentVisibility == "published" &&
		fact.ResponseVisibility != "" && !fact.OccurredAt.IsZero())
}

func calendarEventRecipients(source ContentNotificationSource, _ contentNoticeFact) NotificationAudience {
	return recipientsAt(source.Space, "member").users().when(source.Kind == "event" && source.ParentType == "space")
}

func contentCopy(ctx context.Context, route, origin string, post, author uuid.UUID, source ContentNotificationSource, faceRead NotificationFaces, fact contentNoticeFact) (NotificationRenderer, error) {
	subjectID := post
	if source.ParentType == "post" {
		subjectID = source.Parent
	}
	faces, err := faceRead(ctx, post, subjectID, source.Space, author)
	if err != nil {
		return nil, err
	}
	subject, found := faces[subjectID]
	if !found {
		return nil, ErrNotificationSourceRemoved
	}
	scope, actor, item := faces[source.Space], faces[author], faces[post]
	title, body, emailPath := subject.DisplayName+" published", "New callout in "+scope.DisplayName, subject.Path
	itemType := source.noticeType()
	refPost := post
	switch route {
	case "calendar":
		title, body = "New calendar event", actor.DisplayName+" created a calendar event in "+scope.DisplayName
	case "form":
		refPost = subjectID
		title, body = "New Form response in "+scope.DisplayName, actor.DisplayName+" responded to "+subject.DisplayName
	case "contribution", "admin_contribution":
		title, body = "New contribution in "+subject.DisplayName, actor.DisplayName+" added a contribution in "+scope.DisplayName
		itemType = strings.ToLower(itemType)
		if item.Path != "" {
			emailPath = item.Path
		}
	}
	refs := map[string][]uuid.UUID{"actors": {author}, "spaces": {source.Space}, "posts": {refPost}}
	mailContent := liveNoticeMail{noticeCopy: noticeCopy{Subject: subject, Author: actor, AuthorURL: origin + actor.Path, SubjectURL: origin + emailPath},
		Scope: scope, Item: item, ItemType: itemType, ScopeType: source.ScopeType, Calendar: source.Calendar}
	if route == "form_receipt" {
		mailContent.Date = fact.OccurredAt.UTC().Format("2 January 2006, 15:04 UTC")
		mailContent.ResponseVisibility = fact.ResponseVisibility
		mailContent.NoPreferencesLink = true
	}
	return renderLiveNotice(origin, liveNotice{title, body, subject.Path, route}, mailContent, refs), nil
}

func noticeNames(pattern, scope, target string) string {
	return strings.NewReplacer("{scope}", scope, "{target}", target).Replace(pattern)
}

var legacyNoticeTypes = map[string]string{
	"text": "Post", "gallery": "media_gallery", "excalidraw": "whiteboard", "richtext": "memo",
	"office_text": "collabora_document", "office_sheet": "collabora_document",
	"office_slides": "collabora_document", "office_drawing": "collabora_document", "pdf": "collabora_document",
}

func (s ContentNotificationSource) noticeType() string {
	name := s.Kind
	if name == "document" {
		name = s.DocumentType
	}
	if label := legacyNoticeTypes[name]; label != "" {
		return label
	}
	return name
}

func titleCase(value string) string {
	if value == "virtual_contributor" {
		return "Virtual Contributor"
	}
	return strings.ToUpper(value[:1]) + value[1:]
}
