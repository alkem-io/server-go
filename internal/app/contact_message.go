package app

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

// contactMessageMax is legacy's @MaxLength(LONG_TEXT_LENGTH) (S:domain/communication/communication/dto/
// communication.dto.send.message.organization.ts:19; constants:6), counted as class-validator 0.14.0's maxLength counts
// through validator 13.15.35's isLength: UTF-16 units minus surrogate pairs minus base+variation-selector pairs, that
// is the characters minus the presentation sequences.
const contactMessageMax = 2048

var presentationSequence = regexp.MustCompile(`[^\x{FE0E}\x{FE0F}][\x{FE0E}\x{FE0F}]`)

// contactPrivilege is each recipient kind's one gating privilege (D26: chat and e-mail contact are separate consents):
// an organization is reached through its chat contact verdict (self.contact), a user by e-mail on its own e-mail
// consent (CONTACT-ADMISSION-v1, self.email_contact), never the chat one. A kind without a row has no contact route and
// is refused.
var contactPrivilege = map[string]string{"organization": "CREATE_MESSAGE", "user": "SEND_CONTACT_MESSAGE"}

type ContactMessageTx interface {
	// ContactAdmission refuses a recipient the bound actor does not face (domain.ErrNotFound) or may not contact by its
	// kind's gating privilege (domain.ErrForbidden).
	ContactAdmission(ctx context.Context, recipient uuid.UUID, privileges map[string]string) error
	ActorFacts(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]ActorFact, error)
	InsertContactMessage(ctx context.Context, recipient, sender uuid.UUID, payload json.RawMessage) (uuid.UUID, error)
	Enqueue(ctx context.Context, events []kind.OutboxEvent) error
}

type ContactMessageTransactor interface {
	WithContactTx(context.Context, func(context.Context, ContactMessageTx) error) error
}

type ContactMessageService struct {
	Tx     ContactMessageTransactor
	Acting ActorDelegationRepository
}

// Send is sendContactMessage: one native.contact body row on the recipient and one contact.message.v1 fact,
// in one transaction run as the admitted acting pair; the body never enters the fact.
func (s *ContactMessageService) Send(ctx context.Context, recipient uuid.UUID, body string, onBehalfOf *uuid.UUID) error {
	if utf8.RuneCountInString(body)-len(presentationSequence.FindAllStringIndex(body, -1)) > contactMessageMax {
		return fmt.Errorf("contact message over %d characters: %w", contactMessageMax, domain.ErrInvalid)
	}
	identity, err := ResolveActingIdentity(ctx, s.Acting, onBehalfOf)
	if err == nil {
		ctx, err = ActAs(ctx, identity)
	}
	if err != nil {
		return err
	}
	return s.Tx.WithContactTx(ctx, func(ctx context.Context, tx ContactMessageTx) error {
		if err := tx.ContactAdmission(ctx, recipient, contactPrivilege); err != nil {
			return err
		}
		sender := AttributedActor(ctx)
		attribution := map[string]uuid.UUID{"effective": identity.Effective}
		actors := []uuid.UUID{sender, recipient}
		if identity.Requester != sender {
			attribution["initiator"] = identity.Requester
			actors = append(actors, identity.Requester)
		}
		slices.SortFunc(actors, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		actors = slices.Compact(actors)
		facts, err := tx.ActorFacts(ctx, actors)
		var source []byte
		if err == nil {
			source, err = json.Marshal(map[string]any{"body": body, "refs": map[string][]uuid.UUID{"actors": actors, "subjects": {recipient}}})
		}
		var message uuid.UUID
		if err == nil {
			message, err = tx.InsertContactMessage(ctx, recipient, sender, source)
		}
		fact := map[string]any{"message_id": message, "recipient_id": recipient, "sender_id": sender, "attribution": attribution,
			"refs": map[string][]uuid.UUID{"actors": actors, "subjects": {recipient, message}}, "actor_facts": facts}
		if onBehalfOf != nil {
			fact["on_behalf_of"] = *onBehalfOf
		}
		var payload []byte
		if err == nil {
			payload, err = json.Marshal(fact)
		}
		if err == nil {
			err = tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: "contact.message.v1", AggregateID: recipient, Payload: payload}})
		}
		return err
	})
}
