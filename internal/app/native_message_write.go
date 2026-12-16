package app

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

type MessageMentions = kind.MessageMentions

var ErrDuplicateReaction = errors.New("duplicate reaction")

type SendMessageAttachment struct {
	LocatorID  uuid.UUID
	ContentURI func(uuid.UUID) string
	MediaType  string
	Filename   *string
	Info       MessageMediaAssertions
}

type MessageMediaAssertions struct {
	MIME   *string `json:"mimetype"`
	Size   *int64  `json:"size"`
	Width  *int    `json:"w"`
	Height *int    `json:"h"`
}

type SendMessageInput struct {
	RoomID        uuid.UUID
	Body          string
	TextType      string // "" for m.text, "emote" or "notice"
	Format        string
	FormattedBody string
	Mentions      *MessageMentions
	Extra         map[string]json.RawMessage // content keys Core does not read, kept as the client sent them
	Attachment    *SendMessageAttachment
	ReplyTo       *uuid.UUID
	ThreadRoot    *uuid.UUID
	FallingBack   *bool
	TransactionID string
	VCInvocation  *uuid.UUID
}

type EditMessageInput struct {
	RoomID        uuid.UUID
	MessageID     uuid.UUID
	Body          string
	TextType      string
	Format        string
	FormattedBody string
	Mentions      *MessageMentions
	NewMentions   *MessageMentions
	Extra         map[string]json.RawMessage
	TransactionID string
}

type AddReactionInput struct {
	RoomID        uuid.UUID
	MessageID     uuid.UUID
	Key           string
	Extra         map[string]json.RawMessage
	TransactionID string
}

type RemoveReactionInput struct {
	RoomID        uuid.UUID
	ReactionID    uuid.UUID
	TransactionID string
}

type RedactMessageInput struct {
	RoomID        uuid.UUID
	MessageID     uuid.UUID
	Reason        string
	TransactionID string
}

type NativeMessageCommand struct {
	Send           *SendMessageInput
	Edit           *EditMessageInput
	AddReaction    *AddReactionInput
	RemoveReaction *RemoveReactionInput
	Redact         *RedactMessageInput
}

type NativeMessageWriteRepository interface {
	WriteNativeMessage(context.Context, NativeMessageCommand) (MessageWriteResult, error)
}

type NativeMessageControlRepository interface {
	QueueNativeState(context.Context, []MessageWrite) ([]MessageWriteResult, error)
}

type NativeMessageService struct {
	Repository NativeMessageWriteRepository
	Controls   NativeMessageControlRepository
}

type messageIdentityKey struct{}

func WithMessageIdentity(ctx context.Context, identity MessageIdentity) context.Context {
	return context.WithValue(ctx, messageIdentityKey{}, identity)
}

func MessageIdentityFrom(ctx context.Context) (MessageIdentity, bool) {
	identity, ok := ctx.Value(messageIdentityKey{}).(MessageIdentity)
	if !ok {
		return MessageIdentity{}, false
	}
	if identity.DeviceID != "" {
		return identity, validDeviceMessageIdentity(identity)
	}
	if identity.Authority != 0 || identity.GrantRef != nil {
		return identity, false
	}
	switch identity.Transport {
	case MessageTransportServer:
		return identity, identity.ServiceActorID != uuid.Nil
	default:
		return MessageIdentity{}, false
	}
}

func validDeviceMessageIdentity(identity MessageIdentity) bool {
	if identity.ServiceActorID != uuid.Nil || identity.Transport != MessageTransportMatrix {
		return false
	}
	switch identity.Authority {
	case MessageAuthorityBearer:
		return identity.GrantRef != nil && identity.GrantRef.ClientID != "" && identity.GrantRef.ConsentRequestID != uuid.Nil
	case MessageAuthorityPlatformSession:
		return identity.GrantRef == nil
	default:
		return false
	}
}

func (s *NativeMessageService) Send(ctx context.Context, in SendMessageInput) (MessageWriteResult, error) {
	return s.write(ctx, NativeMessageCommand{Send: &in}, in.TransactionID)
}

func (s *NativeMessageService) Edit(ctx context.Context, in EditMessageInput) (MessageWriteResult, error) {
	return s.write(ctx, NativeMessageCommand{Edit: &in}, in.TransactionID)
}

func (s *NativeMessageService) AddReaction(ctx context.Context, in AddReactionInput) (MessageWriteResult, error) {
	return s.write(ctx, NativeMessageCommand{AddReaction: &in}, in.TransactionID)
}

func (s *NativeMessageService) RemoveReaction(ctx context.Context, in RemoveReactionInput) (MessageWriteResult, error) {
	return s.write(ctx, NativeMessageCommand{RemoveReaction: &in}, in.TransactionID)
}

func (s *NativeMessageService) Redact(ctx context.Context, in RedactMessageInput) (MessageWriteResult, error) {
	return s.write(ctx, NativeMessageCommand{Redact: &in}, in.TransactionID)
}

func (s *NativeMessageService) QueueState(ctx context.Context, writes []MessageWrite) ([]MessageWriteResult, error) {
	actor := ActorFrom(ctx)
	identity, ok := MessageIdentityFrom(ctx)
	if actor.Anonymous || actor.Requester == uuid.Nil || actor.Effective == uuid.Nil || !ok || identity.Transport != MessageTransportMatrix {
		return nil, domain.ErrForbidden
	}
	if s.Controls == nil {
		return nil, domain.ErrKindUnbound
	}
	if len(writes) == 0 {
		return nil, domain.ErrInvalid
	}
	prepared := append([]MessageWrite(nil), writes...)
	for i := range prepared {
		if prepared[i].RecordID == uuid.Nil {
			id, err := uuid.NewV7()
			if err != nil {
				return nil, err
			}
			prepared[i].RecordID = id
		}
	}
	return s.Controls.QueueNativeState(ctx, prepared)
}

func (s *NativeMessageService) write(ctx context.Context, command NativeMessageCommand, transactionID string) (MessageWriteResult, error) {
	if s.Repository == nil {
		return MessageWriteResult{}, domain.ErrKindUnbound
	}
	actor := ActorFrom(ctx)
	if actor.Anonymous || actor.Requester == uuid.Nil || actor.Effective == uuid.Nil {
		return MessageWriteResult{}, domain.ErrForbidden
	}
	if identity, ok := MessageIdentityFrom(ctx); !ok || (identity.Transport == MessageTransportServer && identity.ServiceActorID == uuid.Nil) {
		return MessageWriteResult{}, domain.ErrForbidden
	}
	if transactionID == "" {
		return MessageWriteResult{}, domain.ErrInvalid
	}
	return s.Repository.WriteNativeMessage(ctx, command)
}
