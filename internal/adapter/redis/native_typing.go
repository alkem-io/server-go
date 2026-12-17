package redis

import (
	"bytes"
	"context"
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

const (
	typingChanges = "alkemio:ntyping:changes"
	typingChannel = "alkemio:ntyping"
)

// Typing implements app.SyncTyping: a hash of typists and their expiry per room, and one change log of write and
// expiry times that sync reads to find the rooms to re-read. History beyond horizon is pruned; a pull that slept
// longer re-reads every eligible room.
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
	now := time.Now()
	pipe := t.rdb.TxPipeline()
	ttl := until.Sub(now) + t.horizon
	pipe.HSet(ctx, typingKey(room), actor.String(), until.UnixMilli())
	pipe.ExpireNX(ctx, typingKey(room), ttl) // a new hash gets a lifetime; an existing one only ever extends
	pipe.ExpireGT(ctx, typingKey(room), ttl)
	t.logChange(ctx, pipe, room, now, until)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("typing set: %w", err)
	}
	return nil
}

func (t *Typing) Clear(ctx context.Context, room, actor uuid.UUID) error {
	now := time.Now()
	pipe := t.rdb.TxPipeline()
	pipe.HDel(ctx, typingKey(room), actor.String())
	t.logChange(ctx, pipe, room, now)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("typing clear: %w", err)
	}
	return nil
}

// logChange records the change now (and the future expiry), prunes the log behind the horizon and wakes waiters.
func (t *Typing) logChange(ctx context.Context, pipe goredis.Pipeliner, room uuid.UUID, at ...time.Time) {
	for _, ts := range at {
		ms := ts.UnixMilli()
		pipe.ZAdd(ctx, typingChanges, goredis.Z{Score: float64(ms), Member: room.String() + "|" + strconv.FormatInt(ms, 10)})
	}
	pipe.ZRemRangeByScore(ctx, typingChanges, "-inf", "("+strconv.FormatInt(at[0].Add(-t.horizon).UnixMilli(), 10))
	pipe.Publish(ctx, typingChannel, room.String())
}

func (t *Typing) Changed(ctx context.Context, since, now time.Time) ([]uuid.UUID, bool, error) {
	if since.Before(now.Add(-t.horizon)) {
		return nil, false, nil
	}
	members, err := t.rdb.ZRangeArgs(ctx, goredis.ZRangeArgs{Key: typingChanges, ByScore: true,
		Start: "(" + strconv.FormatInt(since.UnixMilli(), 10), Stop: strconv.FormatInt(now.UnixMilli(), 10)}).Result()
	if err != nil {
		return nil, false, fmt.Errorf("typing changes: %w", err)
	}
	seen := map[uuid.UUID]bool{}
	for _, m := range members {
		raw, _, _ := strings.Cut(m, "|")
		id, err := uuid.Parse(raw)
		if err != nil {
			return nil, false, fmt.Errorf("typing change %q: %w", m, err)
		}
		seen[id] = true
	}
	out := make([]uuid.UUID, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	return out, true, nil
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
