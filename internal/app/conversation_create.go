package app

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type CreateConversationInput struct {
	Direct        bool
	Invitees      []uuid.UUID
	Name          string
	Topic         string
	AvatarLocator uuid.UUID
	OnBehalfOf    *uuid.UUID
}

type ConversationRoomWriter interface {
	ActorDelegationRepository
	WriteConversationRoom(context.Context, CreateConversationInput) (uuid.UUID, error)
}

type ConversationService struct {
	Rooms ConversationRoomWriter
}

const MaxConversationMembers = 100

func (s *ConversationService) CreateConversation(ctx context.Context, in CreateConversationInput) (uuid.UUID, error) {
	actor := ActorFrom(ctx)
	switch {
	case actor.Anonymous, actor.Effective == uuid.Nil, actor.Requester == uuid.Nil:
		return uuid.Nil, domain.ErrForbidden
	}
	if in.OnBehalfOf != nil {
		identity, err := ResolveActingIdentity(ctx, s.Rooms, in.OnBehalfOf)
		if err != nil {
			return uuid.Nil, err
		}
		ctx, err = ActAs(ctx, identity)
		if err != nil {
			return uuid.Nil, err
		}
		actor = ActorFrom(ctx)
	}
	if len(in.Invitees) == 0 || len(in.Invitees) >= MaxConversationMembers || in.Direct && len(in.Invitees) != 1 {
		return uuid.Nil, domain.ErrInvalid
	}
	seen := map[uuid.UUID]bool{actor.Effective: true}
	for _, id := range in.Invitees {
		if id == uuid.Nil || seen[id] {
			return uuid.Nil, domain.ErrInvalid
		}
		seen[id] = true
	}
	if in.Direct {
		in.Name, in.Topic, in.AvatarLocator = "", "", uuid.Nil
	} else {
		in.Name = strings.TrimSpace(in.Name)
		if !in.validGroupAbout() {
			return uuid.Nil, domain.ErrInvalid
		}
	}
	return s.Rooms.WriteConversationRoom(ctx, in)
}

func (in CreateConversationInput) validGroupAbout() bool {
	count := utf8.RuneCountInString(in.Name)
	return count <= 128 && (count >= 3 || (in.Name == "" && in.Topic == "" && in.AvatarLocator == uuid.Nil))
}
