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

// typingWrite sets one typist's expiry (ARGV[2], in ms) or, when it is empty, clears it, and publishes the room when
// that starts or stops the actor's typing as judged at Redis's own time: one atomic step, so a change is never left
// unpublished and a renewal or a stop by an actor who was not typing publishes nothing.
var typingWrite = goredis.NewScript(`
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local prior = tonumber(redis.call('HGET', KEYS[1], ARGV[1]))
local typing = prior ~= nil and prior > now
if ARGV[2] == '' then
  redis.call('HDEL', KEYS[1], ARGV[1])
else
  redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
  redis.call('PEXPIRE', KEYS[1], ARGV[3], 'NX')
  redis.call('PEXPIRE', KEYS[1], ARGV[3], 'GT')
end
if typing == (ARGV[2] == '') then redis.call('PUBLISH', ARGV[4], ARGV[5]) end
return 1
`)

// write records the actor typing until the given time, or stopped for the zero time. A new hash gets a lifetime of
// the horizon past the expiry; an existing one only ever extends.
func (t *Typing) write(ctx context.Context, room, actor uuid.UUID, until time.Time) error {
	expiry, ttl := "", int64(0)
	if !until.IsZero() {
		expiry, ttl = strconv.FormatInt(until.UnixMilli(), 10), (time.Until(until) + t.horizon).Milliseconds()
	}
	if err := typingWrite.Run(ctx, t.rdb, []string{typingKey(room)}, actor.String(), expiry, ttl, typingChannel, room.String()).Err(); err != nil {
		return fmt.Errorf("typing write: %w", err)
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
