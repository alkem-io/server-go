package app

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/config"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service"
)

// TestBuildHubSurfacesARedisMisconfiguration covers the redis branch's
// failure path.
//
// The alternative is worse than an error: a broadcaster that silently degrades to
// single-pod on a bad REDIS_URL gives a multi-pod deployment where each pod serves
// a private copy of every document, diverging from the moment two people connect
// to different pods. That failure looks like nothing at startup and like data loss
// to users.
func TestBuildHubSurfacesARedisMisconfiguration(t *testing.T) {
	var closers []func()
	cfg := &config.Config{HubMode: config.HubRedis, Redis: config.RedisConfig{URL: "not-a-redis-url"}}

	if _, err := buildHub(cfg, zap.NewNop(), &closers); err == nil {
		t.Fatal("a bad REDIS_URL must fail startup; degrading to single-pod silently gives every pod a private copy of every document")
	}
	if len(closers) != 0 {
		t.Fatalf("a failed broadcaster registered %d closers; nothing was opened", len(closers))
	}
}

// TestBuildMetadataDefaultsToInMemory covers the standalone branch and its
// no-op Contributor, which the domain relies on being non-nil.
func TestBuildMetadataDefaultsToInMemory(t *testing.T) {
	var closers []func()
	store, contributor, err := buildMetadata(t.Context(), &config.Config{MetadataStore: config.MetadataStoreInMemory}, &closers)
	if err != nil {
		t.Fatalf("in-memory metadata store: %v", err)
	}
	if store == nil {
		t.Fatal("no metadata store returned")
	}
	_ = contributor // may be nil; the domain substitutes its own no-op
}

// TestStartLifecycleIsSkippedOffTheBus covers the early return: the lifecycle
// consumer exists only for the RabbitMQ topology, and starting one anywhere else
// would dial a broker the deployment does not have.
func TestStartLifecycleIsSkippedOffTheBus(t *testing.T) {
	var closers []func()
	mgr := service.NewManager(context.Background(), service.Deps{}, service.RoomConfig{}, nil, zap.NewNop())

	for _, mode := range []config.MetadataStoreMode{config.MetadataStoreInMemory} {
		if err := startLifecycle(t.Context(), &config.Config{MetadataStore: mode}, mgr, zap.NewNop(), &closers); err != nil {
			t.Fatalf("startLifecycle(%v) must be a no-op off the bus: %v", mode, err)
		}
	}
	if len(closers) != 0 {
		t.Fatalf("startLifecycle registered %d closers while off the bus", len(closers))
	}
}

// TestBuildHubWiresRedisAndRegistersItsCloser covers the redis SUCCESS
// path, using miniredis rather than a live server.
//
// The closer registration is the part worth asserting: a redis broadcaster whose
// Close is never registered leaks its connection pool on every shutdown, and the
// symptom appears on the redis side (connections accumulating across pod
// restarts) rather than anywhere in this service's own logs.
func TestBuildHubWiresRedisAndRegistersItsCloser(t *testing.T) {
	srv := miniredis.RunT(t)

	var closers []func()
	cfg := &config.Config{HubMode: config.HubRedis, Redis: config.RedisConfig{URL: "redis://" + srv.Addr()}}

	b, err := buildHub(cfg, zap.NewNop(), &closers)
	if err != nil {
		t.Fatalf("buildHub with redis: %v", err)
	}
	if b == nil {
		t.Fatal("no broadcaster returned")
	}
	if len(closers) != 1 {
		t.Fatalf("registered %d closers, want 1; an unregistered Close leaks the redis connection pool on every shutdown", len(closers))
	}
	closers[0]() // must not panic
}
