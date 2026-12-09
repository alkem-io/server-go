package kind

import (
	"context"
	"encoding/json"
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
	PendingNotificationInvitation(context.Context, int64) (bool, error)
}

type NotificationInvitation struct {
	Resource uuid.UUID
	Author   uuid.UUID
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
		applies, err := reader.PendingNotificationInvitation(ctx, id)
		if err != nil || !applies {
			return nil, err
		}
		return []FixedEmailDraft{{Purpose: "space_community_invitation_user_platform", Selector: "invitation"}}, nil
	},
	"identity.email_changed.v1": fixedEmailChangeReceipts,
}

var notificationAttempts = map[string]NotificationAttempt{
	"invitation": func(ctx context.Context, id int64, origin string, reader NotificationAttemptReader) (string, json.RawMessage, error) {
		invite, faces, err := reader.ReadNotificationInvitation(ctx, id)
		if err != nil {
			return "", nil, err
		}
		space, author := faces[invite.Resource], faces[invite.Author]
		payload, err := emailNotice("invitation", "Invitation to join "+space.DisplayName, noticeCopy{
			Subject: space, Author: author, Message: invite.Message,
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
