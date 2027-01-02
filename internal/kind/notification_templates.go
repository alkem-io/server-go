package kind

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type liveNoticeMail struct {
	noticeCopy
	Origin, ScopeType, ItemType, Role, Emoji string
	ResponseVisibility                       string
	Scope, Target, Item                      NotificationFace
	Ancestors                                []NotificationFace
	Spaces                                   []NotificationFace
	Calendar                                 NotificationCalendar
	Withheld, WithheldRoles                  []string // the e-mail labels and the in-app role names of offered roles not given
	OldEmail, NewEmail, MaskedEmail, Reason  string
	Approver                                 *emailNoticeApprover
	SelfInitiated                            bool
	PushTag, Outcome                         string
	RoleChanges                              *notificationRoleChanges
	Support                                  bool
	ChatName                                 string
}

type notificationRoleChanges struct {
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
}

type NotificationCalendar struct {
	Type, When, End, Location, Google, Outlook, ICS string
}

type liveNotice struct {
	title, body, path, email string
}

func renderLiveNotice(origin string, notice liveNotice, content liveNoticeMail, refs map[string][]uuid.UUID) NotificationRenderer {
	content.Origin = origin
	return func(_ context.Context, input NotificationRenderInput) (json.RawMessage, error) {
		switch input.Channel {
		case "inapp":
			return json.Marshal(struct {
				Refs        map[string][]uuid.UUID   `json:"refs"`
				Emoji       string                   `json:"emoji,omitempty"`
				RoleChanges *notificationRoleChanges `json:"role_changes,omitempty"`
				Outcome     string                   `json:"outcome,omitempty"`
				ChatName    string                   `json:"chat_name,omitempty"`
				Withheld    []string                 `json:"withheld_roles,omitempty"`
			}{refs, content.Emoji, content.RoleChanges, content.Outcome, content.ChatName, content.WithheldRoles})
		case "push":
			push := map[string]any{"title": notice.title, "body": notice.body, "url": notice.path}
			if content.PushTag != "" {
				push["tag"] = content.PushTag
			}
			// The one room and message a notice concerns, and the inbox row it stands for, for a configured app (#264).
			if rooms, messages := refs["rooms"], refs["messages"]; len(rooms) == 1 {
				push["room"] = rooms[0]
				if len(messages) == 1 {
					push["event"] = messages[0]
				}
			}
			if input.InboxID != nil {
				push["notification_id"] = *input.InboxID
			}
			return json.Marshal(push)
		case "email":
			data := content
			data.FirstName, data.Support = input.FirstName, input.Recipient == nil
			if input.ProfilePath != nil {
				data.Preferences = origin + *input.ProfilePath + "/settings/notifications"
			}
			return renderNotificationEmail(notice.email, data.ReplyTo, data)
		}
		return nil, domain.ErrInvalid
	}
}
