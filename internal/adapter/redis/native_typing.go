package redis

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

const typingChannel = "alkemio:ntyping"

// Typing implements app.SyncTyping and app.NativeTypingWriter: a hash per room of each typing device and its expiry. A
// write that makes an actor start or stop showing as typing publishes the room on typingChannel, so that only the syncs
// holding it wake.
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

// typingKey names a room's hash of typing devices. The hash holds one field per device, so it is not the per-actor
// hash earlier Cores wrote, and a Core of either kind never reads the other's.
func typingKey(room uuid.UUID) string { return "alkemio:ntyping:devices:{" + room.String() + "}" }

// typingField names one device of an actor: the actor, a slash, then the device.
func typingField(actor uuid.UUID, device string) string { return actor.String() + "/" + device }

// Set records the device typing until the given time. A write that makes the actor show as typing (announce) publishes
// the room in the same transaction; a renewal publishes nothing. The caller decides announce from its read before the
// write, so one user's requests in the same instant (a device's renewal overtaking its own stop, or one device starting
// as another stops) can store the typist unannounced: others see it at their next wake if it is still live then,
// otherwise not at all. A new hash gets a lifetime of the horizon past the expiry; an existing one only ever extends.
func (t *Typing) Set(ctx context.Context, room, actor uuid.UUID, device string, until time.Time, announce bool) error {
	key, ttl := typingKey(room), time.Until(until)+t.horizon
	pipe := t.rdb.TxPipeline()
	pipe.HSet(ctx, key, typingField(actor, device), until.UnixMilli())
	pipe.ExpireNX(ctx, key, ttl)
	pipe.ExpireGT(ctx, key, ttl)
	if announce {
		pipe.Publish(ctx, typingChannel, room.String())
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("typing set: %w", err)
	}
	return nil
}

// Clear stops the device's typing. When that drops the actor from the typists (announce), it publishes the room in the
// same transaction.
func (t *Typing) Clear(ctx context.Context, room, actor uuid.UUID, device string, announce bool) error {
	pipe := t.rdb.TxPipeline()
	pipe.HDel(ctx, typingKey(room), typingField(actor, device))
	if announce {
		pipe.Publish(ctx, typingChannel, room.String())
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("typing clear: %w", err)
	}
	return nil
}

func (t *Typing) Expiries(ctx context.Context, room, actor uuid.UUID) (map[string]time.Time, error) {
	fields, err := t.rdb.HGetAll(ctx, typingKey(room)).Result()
	if err != nil {
		return nil, fmt.Errorf("typing expiries: %w", err)
	}
	out := make(map[string]time.Time)
	for field, until := range fields {
		typist, device, ms, err := typingEntry(field, until)
		if err != nil {
			return nil, err
		}
		if typist == actor {
			out[device] = time.UnixMilli(ms)
		}
	}
	return out, nil
}

// typingEntry reads one field of a room's hash: the actor, the device and its expiry in Unix milliseconds.
func typingEntry(field, until string) (uuid.UUID, string, int64, error) {
	ms, err := strconv.ParseInt(until, 10, 64)
	if err != nil {
		return uuid.Nil, "", 0, fmt.Errorf("typist expiry %q: %w", until, err)
	}
	actor, device, found := strings.Cut(field, "/")
	id, err := uuid.Parse(actor)
	if err == nil && !found {
		err = errors.New("no device")
	}
	if err != nil {
		return uuid.Nil, "", 0, fmt.Errorf("typist %q: %w", field, err)
	}
	return id, device, ms, nil
}

// Typists names each actor once while any of their devices types.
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
		for field, until := range cmds[i].Val() {
			id, _, ms, err := typingEntry(field, until)
			if err != nil {
				return nil, time.Time{}, err
			}
			if ms > now.UnixMilli() {
				typists = append(typists, id)
				if earliest == 0 || ms < earliest {
					earliest = ms
				}
			}
		}
		slices.SortFunc(typists, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		out[room] = slices.Compact(typists)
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
