package kind

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

const ContactNotificationSourceKind = "contact.message.v1"

var ErrNotificationSenderErased = errors.New("notification sender or contact source erased")

type ContactNotificationFact struct {
	Message   uuid.UUID `json:"message_id"`
	Recipient uuid.UUID `json:"recipient_id"`
}

type ContactNotificationSource struct {
	Sender              uuid.UUID
	RecipientType, Body string
	Author, Subject     NotificationFace
}

func init() {
	RegisterNotification("message_received", NotificationHandler{Resolve: resolveContactNotice("user", false,
		func(f ContactNotificationFact, s ContactNotificationSource) NotificationAudience {
			return recipientsNamed(f.Recipient).exceptPush(s.Sender)
		})})
	RegisterNotification("organization_message", NotificationHandler{Resolve: resolveContactNotice("organization", false,
		func(f ContactNotificationFact, s ContactNotificationSource) NotificationAudience {
			return recipientsAt(f.Recipient, "admin").exceptPush(s.Sender)
		})})
	RegisterNotification("organization_message_sender", NotificationHandler{Resolve: resolveContactNotice("organization", true,
		func(_ ContactNotificationFact, s ContactNotificationSource) NotificationAudience {
			return recipientsNamed(s.Sender)
		})})
}

func resolveContactNotice(recipientType string, confirmation bool, recipients func(ContactNotificationFact, ContactNotificationSource) NotificationAudience) NotificationResolve {
	return resolveNotificationFact(func(ctx context.Context, _ OutboxEvent, origin string, reads NotificationReads, fact ContactNotificationFact) (NotificationAudience, NotificationRenderer, error) {
		source, err := reads.Contact(ctx, fact)
		if errors.Is(err, domain.ErrNotFound) {
			return NotificationAudience{}, nil, ErrNotificationSenderErased
		}
		if err != nil || source.RecipientType != recipientType {
			return NotificationAudience{}, nil, err
		}
		return recipients(fact, source), contactNotice(fact, source, origin, confirmation), nil
	})
}

func contactNotice(fact ContactNotificationFact, source ContactNotificationSource, origin string, confirmation bool) NotificationRenderer {
	author, subject := source.Author, source.Subject
	title, body := "New direct message", author.DisplayName+" sent you a message"
	emailSubject, template, replyTo := author.DisplayName+" sent you a message!", "user_contact", author.Email
	if source.RecipientType == "organization" {
		title, body = "New organization message", "Your organization received a new message"
		emailSubject, template = author.DisplayName+" sent a message to your organization", "organization_contact"
	}
	if confirmation {
		title, body = "Message sent", "Your message to the organization was sent"
		emailSubject, template, replyTo = "You have sent a message to "+subject.DisplayName+"!", "contact_confirmation", ""
	}
	refs := map[string][]uuid.UUID{"actors": {source.Sender}, "messages": {fact.Message}}
	if source.RecipientType == "organization" {
		refs["organizations"] = []uuid.UUID{fact.Recipient}
	}
	data := liveNoticeMail{noticeCopy: noticeCopy{Author: author, Subject: subject, Message: source.Body, ReplyTo: replyTo}, EmailSubject: emailSubject}
	return renderLiveNotice(origin, liveNotice{title, body, "/", template}, data, refs)
}
