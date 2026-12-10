package kind

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
)

type FixedNotificationEmail func(context.Context, OutboxEvent, int64, time.Time, string, NotificationIntakeReader, NotificationFaces) ([]FixedEmailDraft, error)

type FixedEmailDraft struct {
	Purpose, Selector, Address string
	Recipient                  *uuid.UUID
	Payload                    json.RawMessage
}

type NotificationIntakeReader interface {
	PendingNotificationInvitation(context.Context, int64) (string, error)
}

type NotificationInvitation struct {
	Resource uuid.UUID
	Author   uuid.UUID
	Type     string
	Roles    []string
	Address  string
	Message  string
}

type NotificationAttemptReader interface {
	ReadNotificationInvitation(context.Context, int64) (NotificationInvitation, map[uuid.UUID]NotificationFace, error)
}

type NotificationAttempt func(context.Context, int64, string, NotificationAttemptReader) (string, json.RawMessage, error)

var fixedNotificationEmails = map[string]FixedNotificationEmail{
	"membership.requested.v1": func(ctx context.Context, event OutboxEvent, id int64, _ time.Time, _ string,
		reader NotificationIntakeReader, _ NotificationFaces) ([]FixedEmailDraft, error) {
		var fact noticeFact
		if err := json.Unmarshal(event.Payload, &fact); err != nil || fact.Direction != "outbound" {
			return nil, err
		}
		resourceType, err := reader.PendingNotificationInvitation(ctx, id)
		if err != nil || resourceType == "" {
			return nil, err
		}
		purpose := "space_community_invitation_user_platform"
		if resourceType == "organization" {
			purpose = "organization_associate_invitation_user_platform"
		}
		return []FixedEmailDraft{{Purpose: purpose, Selector: "invitation"}}, nil
	},
	"identity.email_changed.v1": fixedEmailChangeReceipts,
}

var notificationAttempts = map[string]NotificationAttempt{
	"invitation": func(ctx context.Context, id int64, origin string, reader NotificationAttemptReader) (string, json.RawMessage, error) {
		invite, faces, err := reader.ReadNotificationInvitation(ctx, id)
		if err != nil {
			return "", nil, err
		}
		resource, author := faces[invite.Resource], faces[invite.Author]
		name, subject := "invitation", "Invitation to join "+resource.DisplayName
		if invite.Type == "organization" {
			name, subject = "organization_email_invitation", "Invitation to associate with "+resource.DisplayName
		}
		payload, err := emailNotice(name, subject, noticeCopy{
			Subject: resource, Author: author, Message: invite.Message, Roles: strings.Join(invite.Roles, ", "),
			SubjectURL: origin + "/home?dialog=invitations", AuthorURL: origin + author.Path,
		})
		return invite.Address, payload, err
	},
}

func NotificationEmailForSource(source string) FixedNotificationEmail {
	return fixedNotificationEmails[source]
}

func NotificationAttemptForKey(key string) NotificationAttempt {
	return notificationAttempts[key]
}
