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

// Typing implements app.SyncTyping and app.NativeTypingWriter: a hash of typists and their expiry per room. A write
// that starts or stops an actor's typing publishes the room on typingChannel, so that only the syncs holding it wake.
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

// Set records the actor typing until the given time. A start publishes the room in the same transaction; a renewal
// publishes nothing. A renewal racing its own actor's stop can write the typist back unannounced: a waiting sync shows
// it at its next wake, at the latest when its wait ends. A new hash gets a lifetime of the horizon past the expiry; an
// existing one only ever extends.
func (t *Typing) Set(ctx context.Context, room, actor uuid.UUID, until time.Time, start bool) error {
	key, ttl := typingKey(room), time.Until(until)+t.horizon
	pipe := t.rdb.TxPipeline()
	pipe.HSet(ctx, key, actor.String(), until.UnixMilli())
	pipe.ExpireNX(ctx, key, ttl)
	pipe.ExpireGT(ctx, key, ttl)
	if start {
		pipe.Publish(ctx, typingChannel, room.String())
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("typing set: %w", err)
	}
	return nil
}

// Clear stops the actor's typing and publishes the room in the same transaction.
func (t *Typing) Clear(ctx context.Context, room, actor uuid.UUID) error {
	pipe := t.rdb.TxPipeline()
	pipe.HDel(ctx, typingKey(room), actor.String())
	pipe.Publish(ctx, typingChannel, room.String())
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("typing clear: %w", err)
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

func (t *Typing) Typists(ctx context.Context, rooms []uuid.UUID, now time.Time) (map[uuid.UUID][]uuid.UUID, time.Time, error) {
	pipe := t.rdb.Pipeline()
	cmds := make([]*goredis.MapStringStringCmd, len(rooms))
	for i, room := range rooms {
		cmds[i] = pipe.HGetAll(ctx, typingKey(room))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, time.Time{}, fmt.Errorf("typists: %w", err)
	}
	out, earliest := make(map[uuid.UUID][]uuid.UUID, len(rooms)), int64(0)
	for i, room := range rooms {
		var typists []uuid.UUID
		for actor, until := range cmds[i].Val() {
			ms, err := strconv.ParseInt(until, 10, 64)
			if err != nil {
				return nil, time.Time{}, fmt.Errorf("typist expiry %q: %w", until, err)
			}
			id, err := uuid.Parse(actor)
			if err != nil {
				return nil, time.Time{}, fmt.Errorf("typist %q: %w", actor, err)
			}
			if ms > now.UnixMilli() {
				typists = append(typists, id)
				if earliest == 0 || ms < earliest {
					earliest = ms
				}
			}
		}
		slices.SortFunc(typists, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		out[room] = typists
	}
	if earliest == 0 {
		return out, time.Time{}, nil
	}
	return out, time.UnixMilli(earliest), nil
}

// RunTypingWakes passes each published typing change's room to wake until ctx ends; a lost subscription is
// re-established by the client, and waiters time out anyway.
func RunTypingWakes(ctx context.Context, rdb *goredis.Client, wake func(room uuid.UUID), logger *zap.Logger) {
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
			room, err := uuid.Parse(msg.Payload)
			if err != nil {
				logger.Warn("typing wake: not a room id", zap.Error(err))
				continue
			}
			wake(room)
		}
	}
}
