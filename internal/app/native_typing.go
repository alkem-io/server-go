package app

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type NativeTypingPolicy struct {
	Allowed        bool
	TimeoutDefault time.Duration
	TimeoutMax     time.Duration
}

type NativeTypingRepository interface {
	TypingPolicy(context.Context, uuid.UUID) (NativeTypingPolicy, error)
}

type NativeTypingWriter interface {
	Set(ctx context.Context, room, actor uuid.UUID, until time.Time) error
	Clear(ctx context.Context, room, actor uuid.UUID) error
}

type NativeTypingService struct {
	Repository NativeTypingRepository
	Store      NativeTypingWriter
}

func (s *NativeTypingService) Validate() error {
	if s == nil || s.Repository == nil || s.Store == nil {
		return fmt.Errorf("native typing requires the policy repository and store: %w", domain.ErrKindUnbound)
	}
	return nil
}

type SetTypingInput struct {
	RoomID        uuid.UUID
	Typing        bool
	TimeoutMillis *int64
}

func (s *NativeTypingService) SetTyping(ctx context.Context, in SetTypingInput) error {
	if in.RoomID == uuid.Nil || (in.TimeoutMillis != nil && *in.TimeoutMillis <= 0) {
		return domain.ErrInvalid
	}
	actor, policy, err := s.typingPolicy(ctx, in.RoomID)
	if err != nil {
		return err
	}
	if !in.Typing {
		if err := s.Store.Clear(ctx, in.RoomID, actor); err != nil {
			return fmt.Errorf("clear typing: %w", err)
		}
		return nil
	}
	timeout := policy.TimeoutDefault
	if in.TimeoutMillis != nil {
		timeout = policy.TimeoutMax
		if *in.TimeoutMillis <= int64(timeout/time.Millisecond) {
			timeout = time.Duration(*in.TimeoutMillis) * time.Millisecond
		}
	}
	if err := s.Store.Set(ctx, in.RoomID, actor, time.Now().Add(timeout)); err != nil {
		return fmt.Errorf("set typing: %w", err)
	}
	return nil
}

func typingActor(ctx context.Context) (uuid.UUID, error) {
	actor := ActorFrom(ctx)
	identity, verified := MessageIdentityFrom(ctx)
	if actor.Anonymous || actor.Requester == uuid.Nil || actor.Effective == uuid.Nil || !verified || identity.Transport != MessageTransportMatrix {
		return uuid.Nil, domain.ErrForbidden
	}
	return actor.Effective, nil
}

func (s *NativeTypingService) typingPolicy(ctx context.Context, room uuid.UUID) (uuid.UUID, NativeTypingPolicy, error) {
	actor, err := typingActor(ctx)
	if err != nil {
		return uuid.Nil, NativeTypingPolicy{}, err
	}
	policy, err := s.Repository.TypingPolicy(ctx, room)
	if err != nil {
		return uuid.Nil, NativeTypingPolicy{}, fmt.Errorf("typing policy: %w", err)
	}
	if !policy.Allowed {
		return uuid.Nil, NativeTypingPolicy{}, domain.ErrForbidden
	}
	return actor, policy, nil
}
