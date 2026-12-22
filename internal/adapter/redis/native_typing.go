package redis

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

const typingChannel = "alkemio:ntyping"

// Typing implements app.SyncTyping: a hash of typists and their expiry per room. A write that starts or stops an
// actor's typing publishes the room on typingChannel, so that only the syncs holding it wake.
type Typing struct {
	rdb     *goredis.Client
	horizon time.Duration
}

var (
	_ app.SyncTyping         = (*Typing)(nil)
	_ app.NativeTypingWriter = (*Typing)(nil)
)

func NewTyping(rdb *goredis.Client, horizon time.Duration) *Typing {
	return &Typing{rdb: rdb, horizon: horizon}
}

func typingKey(room uuid.UUID) string { return "alkemio:ntyping:{" + room.String() + "}" }

func (t *Typing) Set(ctx context.Context, room, actor uuid.UUID, until time.Time) error {
	return t.write(ctx, room, actor, until)
}

func (t *Typing) Clear(ctx context.Context, room, actor uuid.UUID) error {
	return t.write(ctx, room, actor, time.Time{})
}

// write records the actor typing until the given time, or stopped for the zero time, and reads its previous expiry in
// the same transaction. Only a start by an actor who was not typing, or a stop by one who was, changes the typists a
// sync shows; anything else, such as a client renewing its typing every few seconds, publishes nothing and wakes no one.
func (t *Typing) write(ctx context.Context, room, actor uuid.UUID, until time.Time) error {
	now, key := time.Now(), typingKey(room)
	pipe := t.rdb.TxPipeline()
	prior := pipe.HMGet(ctx, key, actor.String())
	if until.IsZero() {
		pipe.HDel(ctx, key, actor.String())
	} else {
		ttl := until.Sub(now) + t.horizon
		pipe.HSet(ctx, key, actor.String(), until.UnixMilli())
		pipe.ExpireNX(ctx, key, ttl) // a new hash gets a lifetime; an existing one only ever extends
		pipe.ExpireGT(ctx, key, ttl)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("typing write: %w", err)
	}
	entry, _ := prior.Val()[0].(string) // nil when the actor had no entry
	was, err := strconv.ParseInt(entry, 10, 64)
	if (err == nil && was > now.UnixMilli()) == !until.IsZero() {
		return nil
	}
	if err := t.rdb.Publish(ctx, typingChannel, room.String()).Err(); err != nil {
		return fmt.Errorf("typing publish: %w", err)
	}
	return nil
}

func (t *Typing) Expiry(ctx context.Context, room, actor uuid.UUID) (time.Time, error) {
	ms, err := t.rdb.HGet(ctx, typingKey(room), actor.String()).Int64()
	if errors.Is(err, goredis.Nil) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("typing expiry: %w", err)
	}
	return time.UnixMilli(ms), nil
}

func (t *Typing) Typists(ctx context.Context, rooms []uuid.UUID, now time.Time) (map[uuid.UUID][]uuid.UUID, error) {
	pipe := t.rdb.Pipeline()
	cmds := make([]*goredis.MapStringStringCmd, len(rooms))
	for i, room := range rooms {
		cmds[i] = pipe.HGetAll(ctx, typingKey(room))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, fmt.Errorf("typists: %w", err)
	}
	out := make(map[uuid.UUID][]uuid.UUID, len(rooms))
	for i, room := range rooms {
		var typists []uuid.UUID
		for actor, until := range cmds[i].Val() {
			ms, err := strconv.ParseInt(until, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("typist expiry %q: %w", until, err)
			}
			id, err := uuid.Parse(actor)
			if err != nil {
				return nil, fmt.Errorf("typist %q: %w", actor, err)
			}
			if ms > now.UnixMilli() {
				typists = append(typists, id)
			}
		}
		slices.SortFunc(typists, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		out[room] = typists
	}
	return out, nil
}

// RunTypingWakes passes each published typing change's room to wake until ctx ends; a lost subscription is
// re-established by the client, and waiters time out anyway.
func RunTypingWakes(ctx context.Context, rdb *goredis.Client, wake func(room string), logger *zap.Logger) {
	sub := rdb.Subscribe(ctx, typingChannel)
	defer func() {
		if err := sub.Close(); err != nil {
			logger.Debug("typing wake close", zap.Error(err))
		}
	}()
	ch := sub.Channel()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			wake(msg.Payload)
		}
	}
}
