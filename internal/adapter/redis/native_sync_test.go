package redis

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
)

func TestTypingSurfacesOutages(t *testing.T) {
	ctx := context.Background()
	dead := goredis.NewClient(&goredis.Options{Addr: "127.0.0.1:1", DialTimeout: 50 * time.Millisecond, MaxRetries: -1})
	t.Cleanup(func() { _ = dead.Close() })
	actor, room := uuid.New(), uuid.New()
	typing := NewTyping(dead, time.Minute)
	assert.Error(t, typing.Set(ctx, room, actor, time.Now().Add(time.Second)))
	assert.Error(t, typing.Clear(ctx, room, actor))
	_, _, err := typing.Changed(ctx, time.Now().Add(-time.Second), time.Now())
	assert.Error(t, err)
	_, err = typing.Typists(ctx, []uuid.UUID{room}, time.Now())
	assert.Error(t, err)
}
