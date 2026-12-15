package app

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type ConversationChange uint8

const (
	ConversationRename ConversationChange = iota + 1
	ConversationAvatar
	ConversationInvite
	ConversationKick
	ConversationBan
	ConversationUnban
	ConversationPowerLevels
)

// A group's photo and topic are stored on the profile row that its name creates, so the name cannot be cleared
// while either is set.
var (
	ErrGroupNameHoldsPhoto = errors.New("remove the group photo before clearing the name")
	ErrGroupNameHoldsTopic = errors.New("a group with a topic cannot have its name cleared")
)

type ConversationUpdate struct {
	Room   uuid.UUID
	Change ConversationChange
	Name   string
	Avatar *uuid.UUID
	Target uuid.UUID
	Powers RoomPowerLevels
}

type ConversationUpdateResult struct {
	RoomComputedState
	Powers RoomPowerLevels
}

type ConversationUpdateRepository interface {
	UpdateConversation(context.Context, ConversationUpdate) (ConversationUpdateResult, error)
}

type ConversationModerationService struct {
	Rooms ConversationUpdateRepository
}

func (s *ConversationModerationService) Update(ctx context.Context, in ConversationUpdate) (ConversationUpdateResult, error) {
	actor := ActorFrom(ctx)
	identity, bound := MessageIdentityFrom(ctx)
	if actor.Anonymous || actor.Requester == uuid.Nil || actor.Effective == uuid.Nil ||
		!bound || identity.Transport != MessageTransportMatrix {
		return ConversationUpdateResult{}, domain.ErrForbidden
	}
	if in.Room == uuid.Nil {
		return ConversationUpdateResult{}, domain.ErrInvalid
	}
	switch in.Change {
	case ConversationRename:
		in.Name = strings.TrimSpace(in.Name)
		// An empty name clears the group's name.
		if n := utf8.RuneCountInString(in.Name); n != 0 && n < 3 || n > 128 {
			return ConversationUpdateResult{}, domain.ErrInvalid
		}
	case ConversationInvite, ConversationKick, ConversationBan, ConversationUnban:
		if in.Target == uuid.Nil || in.Target == actor.Effective {
			return ConversationUpdateResult{}, domain.ErrInvalid
		}
	case ConversationAvatar, ConversationPowerLevels:
	default:
		return ConversationUpdateResult{}, domain.ErrInvalid
	}
	return s.Rooms.UpdateConversation(ctx, in)
}
