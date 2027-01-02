package kind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

const PlatformSupportDestination = "platform_support"

type NotificationRenderInput struct {
	Event       OutboxEvent
	Recipient   *uuid.UUID
	FirstName   string
	ProfilePath *string
	Channel     string
	Push        PushActions // the recipient's push rules' decision, for a purpose about a chat event (#375)
	InboxID     *uuid.UUID  // the recipient's in-app row of the same notice, which a push names (#264)
}

type NotificationRenderer func(context.Context, NotificationRenderInput) (json.RawMessage, error)

type NotificationFace struct {
	Type        string
	DisplayName string
	FirstName   string
	Email       string
	Path        string
}

type NotificationFaces func(context.Context, ...uuid.UUID) (map[uuid.UUID]NotificationFace, error)
type NotificationResolve func(context.Context, OutboxEvent, string, NotificationReads) (NotificationAudience, NotificationRenderer, error)
type NotificationDue func(context.Context, NotificationRenderInput, string, NotificationReads) (json.RawMessage, error)

type NotificationReads struct {
	OccurredAt time.Time

	Faces   NotificationFaces
	Chat    func(context.Context, ChatNotificationFact) (ChatNotificationSource, error)
	Unread  func(context.Context, uuid.UUID, string, string) ([]NotificationUnreadRoom, string, error) // a chat digest's e-mail
	Contact func(context.Context, ContactNotificationFact) (ContactNotificationSource, error)

	Membership  func(context.Context, uuid.UUID, *uuid.UUID, uuid.UUID) (MembershipNotificationSource, error)
	Content     func(context.Context, uuid.UUID) (ContentNotificationSource, error)
	SpaceAdmins func(context.Context, uuid.UUID) ([]NotificationSpaceAdmin, error)
}

type NotificationAudience struct {
	Push        *ChatPush         `json:"-"`
	Recipients  []uuid.UUID       `json:"recipients,omitempty"`
	ResourceID  *uuid.UUID        `json:"resource_id,omitempty"`
	Roles       []credential.Role `json:"roles,omitempty"`
	Audiences   []string          `json:"audiences,omitempty"`
	ReplaceKey  *uuid.UUID        `json:"-"`
	Exclude     *uuid.UUID        `json:"exclude,omitempty"`
	ActorType   string            `json:"actor_type,omitempty"`
	ExcludePush *uuid.UUID        `json:"-"`

	OnlyActor         *uuid.UUID  `json:"only_actor,omitempty"`
	ExcludeOthers     []uuid.UUID `json:"exclude_others,omitempty"`
	ResourceIDs       []uuid.UUID `json:"resource_ids,omitempty"`
	ResourceType      string      `json:"resource_type,omitempty"`
	FallbackToSupport bool        `json:"-"`
	NoEmail           bool        `json:"-"`
	NoPush            bool        `json:"-"`
}

func recipientsNamed(ids ...uuid.UUID) NotificationAudience {
	return NotificationAudience{Recipients: ids}
}

func recipientsAt(scope uuid.UUID, roles ...credential.Role) NotificationAudience {
	return NotificationAudience{ResourceID: &scope, Roles: roles}
}

func (a NotificationAudience) users() NotificationAudience {
	a.ActorType = "user"
	return a
}

func (a NotificationAudience) except(actor uuid.UUID, others ...uuid.UUID) NotificationAudience {
	a.Exclude, a.ExcludeOthers = &actor, others
	return a
}

func (a NotificationAudience) exceptPush(actor uuid.UUID) NotificationAudience {
	a.ExcludePush = &actor
	return a
}

func (a NotificationAudience) when(matches bool) NotificationAudience {
	if matches {
		return a
	}
	return NotificationAudience{}
}

func (a NotificationAudience) hasRecipients() bool {
	return a.ResourceID != nil || len(a.Recipients)+len(a.ResourceIDs)+len(a.Audiences) > 0
}

type NotificationHandler struct {
	Resolve NotificationResolve
	Due     NotificationDue
}

var notificationHandlers = map[string]NotificationHandler{}

func RegisterNotification(purpose string, handler NotificationHandler) {
	if _, exists := notificationHandlers[purpose]; exists {
		panic("kind: duplicate notification purpose " + purpose)
	}
	if handler.Resolve == nil {
		panic("kind: incomplete notification purpose " + purpose)
	}
	notificationHandlers[purpose] = handler
}

func Notification(purpose string) (NotificationHandler, error) {
	if handler, exists := notificationHandlers[purpose]; exists {
		return handler, nil
	}
	return NotificationHandler{}, fmt.Errorf("notification purpose %q: %w", purpose, domain.ErrKindUnbound)
}

func resolveNotificationFact[T any](resolve func(context.Context, OutboxEvent, string, NotificationReads, T) (NotificationAudience, NotificationRenderer, error)) NotificationResolve {
	return func(ctx context.Context, event OutboxEvent, origin string, reads NotificationReads) (NotificationAudience, NotificationRenderer, error) {
		var fact T
		if err := json.Unmarshal(event.Payload, &fact); err != nil {
			return NotificationAudience{}, nil, err
		}
		return resolve(ctx, event, origin, reads, fact)
	}
}

func readLiveNotificationSource[T any](value T, err error) (T, error) {
	if errors.Is(err, domain.ErrNotFound) {
		err = ErrNotificationSourceRemoved
	}
	return value, err
}
