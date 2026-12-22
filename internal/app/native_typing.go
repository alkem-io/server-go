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

// NativeTypingWriter keeps typing per device: an actor types while any of their devices does.
type NativeTypingWriter interface {
	// Set records the device typing until the given time and, when announce is set, wakes the room's syncs.
	Set(ctx context.Context, room, actor uuid.UUID, device string, until time.Time, announce bool) error
	// Clear stops the device's typing and, when announce is set, wakes the room's syncs.
	Clear(ctx context.Context, room, actor uuid.UUID, device string, announce bool) error
	// Expiries are the stored typing expiries of the actor's devices in the room.
	Expiries(ctx context.Context, room, actor uuid.UUID) (map[string]time.Time, error)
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
	actor, device, err := typingActor(ctx)
	if err != nil {
		return err
	}
	changes, flips, err := s.change(ctx, actor, device, in)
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
		if err := s.Store.Clear(ctx, in.RoomID, actor, device, flips); err != nil {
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
	if err := s.Store.Set(ctx, in.RoomID, actor, device, time.Now().Add(timeout), flips); err != nil {
		return fmt.Errorf("set typing: %w", err)
	}
	return nil
}

// typingActor is the typing actor and the device of the request's verified Matrix session.
func typingActor(ctx context.Context) (uuid.UUID, string, error) {
	actor := ActorFrom(ctx)
	identity, verified := MessageIdentityFrom(ctx)
	if actor.Anonymous || actor.Requester == uuid.Nil || actor.Effective == uuid.Nil || !verified || identity.Transport != MessageTransportMatrix {
		return uuid.Nil, "", domain.ErrForbidden
	}
	return actor.Effective, identity.DeviceID, nil
}

// change reads the stored expiries of the actor's devices, before the authorization read, and answers whether the
// request changes anything and whether it flips the actor's showing as typing. A stop by a device that is not typing
// changes nothing, nor does a start while the device's entry still lasts half the requested timeout, as a client
// renewing its typing every few seconds sends: such a request writes nothing, and the entry it would have refreshed
// expires by itself. A change flips the actor only when none of their other devices is typing.
func (s *NativeTypingService) change(ctx context.Context, actor uuid.UUID, device string, in SetTypingInput) (changes, flips bool, err error) {
	expiries, err := s.Store.Expiries(ctx, in.RoomID, actor)
	if err != nil {
		return false, false, fmt.Errorf("typing expiry: %w", err)
	}
	now, others := time.Now(), false
	for other, until := range expiries {
		others = others || (other != device && until.After(now))
	}
	remaining := expiries[device].Sub(now).Milliseconds()
	if !in.Typing {
		return remaining > 0, remaining > 0 && !others, nil
	}
	requested := NativeTypingTimeoutDefault.Milliseconds()
	if in.TimeoutMillis != nil {
		requested = *in.TimeoutMillis
	}
	return remaining*2 < requested, remaining <= 0 && !others, nil
}
