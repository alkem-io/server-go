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
	// Push is the recipient's push-rule outcome for a chat event, for a purpose that resolved one (#375).
	Push PushOutcome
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

	Faces NotificationFaces
	Chat  func(context.Context, ChatNotificationFact) (ChatNotificationSource, error)
	// NotifiesRoom is whether the actor may notify the whole room: its power level reaches the room's notifications.room
	// level (a direct or group room reads GRANT as such).
	NotifiesRoom func(ctx context.Context, room, actor uuid.UUID, conversation bool) (bool, error)
	Unread       func(context.Context, uuid.UUID, string, string, string) ([]NotificationUnreadRoom, string, error)
	Contact      func(context.Context, ContactNotificationFact) (ContactNotificationSource, error)

	Membership  func(context.Context, uuid.UUID, *uuid.UUID, uuid.UUID) (MembershipNotificationSource, error)
	Content     func(context.Context, uuid.UUID) (ContentNotificationSource, error)
	SpaceAdmins func(context.Context, uuid.UUID) ([]NotificationSpaceAdmin, error)
}

type NotificationAudience struct {
	MuteRoom uuid.UUID `json:"-"`
	// Push, when set, is the chat event in MuteRoom the purpose alerts for: each recipient's push rules (the room's mute
	// and mentions-only rule, keywords, account toggles) decide whether it notifies them; Mentioned are who it mentions
	// (#375). Without it only the room's mute applies.
	Push      *PushEvent  `json:"-"`
	Mentioned []uuid.UUID `json:"-"`
	// PushersOnly keeps the recipients with a Matrix pusher: the per-event Matrix push reaches no one else.
	PushersOnly bool              `json:"-"`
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
	SupersededBy      string      `json:"-"`
	NoEmail           bool        `json:"-"`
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
