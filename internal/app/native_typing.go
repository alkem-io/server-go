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

// NativeTypingTimeoutDefault is the timeout of a typing request that names none, unless the deployment's maximum is lower.
const NativeTypingTimeoutDefault = 30 * time.Second

type NativeTypingWriter interface {
	// Set records the actor typing until the given time and, for a start, wakes the room's syncs.
	Set(ctx context.Context, room, actor uuid.UUID, until time.Time, start bool) error
	// Clear stops the actor's typing and wakes the room's syncs.
	Clear(ctx context.Context, room, actor uuid.UUID) error
	// Expiry is the actor's stored typing expiry in the room, zero when it has none.
	Expiry(ctx context.Context, room, actor uuid.UUID) (time.Time, error)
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
	actor, err := typingActor(ctx)
	if err != nil {
		return err
	}
	changes, starts, err := s.change(ctx, actor, in)
	if err != nil || !changes {
		return err
	}
	policy, err := s.Repository.TypingPolicy(ctx, in.RoomID)
	if err != nil {
		return fmt.Errorf("typing policy: %w", err)
	}
	if !policy.Allowed {
		return domain.ErrForbidden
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
	if err := s.Store.Set(ctx, in.RoomID, actor, time.Now().Add(timeout), starts); err != nil {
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

// change reads the actor's stored expiry, before the authorization read, and answers whether the request changes
// anything and whether it starts the actor's typing. A stop by an actor who is not typing changes nothing, nor does a
// start while the stored entry still lasts half the requested timeout, as a client renewing its typing every few
// seconds sends: such a request writes nothing, and the entry it would have refreshed expires by itself.
func (s *NativeTypingService) change(ctx context.Context, actor uuid.UUID, in SetTypingInput) (changes, starts bool, err error) {
	expiry, err := s.Store.Expiry(ctx, in.RoomID, actor)
	if err != nil {
		return false, false, fmt.Errorf("typing expiry: %w", err)
	}
	remaining := time.Until(expiry).Milliseconds()
	if !in.Typing {
		return remaining > 0, false, nil
	}
	requested := NativeTypingTimeoutDefault.Milliseconds()
	if in.TimeoutMillis != nil {
		requested = *in.TimeoutMillis
	}
	return remaining < requested/2, remaining <= 0, nil
}
