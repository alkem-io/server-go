// Non-tagged unit tests for the composition root (app.New / buildDeps / buildBlob
// / policyResolver). These cover the standalone happy path and the
// adapter-selection ERROR branches that need no live backend — the integration
// test (build tag `integration`) covers the durable happy paths that do.
package app

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	metainmem "github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/metadatastore/inmemory"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/config"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
)

// standaloneConfig is the zero-dependency selection (inmemory / inline / open)
// with the limit defaults, the base every error case mutates one field of.
func standaloneConfig() *config.Config {
	return &config.Config{
		Port:            0,
		HubMode:         config.HubInMemory,
		MetadataStore:   config.MetadataStoreInMemory,
		CheckpointStore: config.CheckpointStoreInline,
		AuthMode:        config.AuthModeOpen,
		AuthZMode:       config.AuthZModeOpen,
		Limits: config.LimitsConfig{
			MaxDocBytes: 32 << 20, MaxConnsPerRoom: 50,
			UpdateRatePerSec: 50, UpdateBurst: 50,
			ContributionWindowSeconds: 60,
		},
	}
}

// TestNewStandaloneWiresAndCloses asserts app.New assembles the full standalone
// hexagon (inmemory metadata, inline blob, open auth, in-memory fan-out) without a
// single external dependency, exposes a router + started manager, and tears down
// cleanly on Close — the zero-dependency-binary guarantee, through the REAL
// composition root the production entrypoint uses.
func TestNewStandaloneWiresAndCloses(t *testing.T) {
	application, err := New(t.Context(), standaloneConfig(), zap.NewNop())
	if err != nil {
		t.Fatalf("app.New (standalone): %v", err)
	}
	// Register teardown immediately so a failing assertion below cannot leak the
	// started manager/backends. Close must be safe to call and idempotent.
	t.Cleanup(application.Close)
	if application.Handler == nil {
		t.Fatal("standalone app has no HTTP handler")
	}
	if application.MemoHandler == nil {
		t.Fatal("standalone app must wire the internal memo route without an address override")
	}
	if application.Manager == nil {
		t.Fatal("standalone app has no room manager")
	}

	// The router serves operational endpoints — prove it is mounted and live.
	srv := httptest.NewServer(application.Handler)
	t.Cleanup(srv.Close)
	resp, err := srv.Client().Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("/healthz status = %d, want 200", resp.StatusCode)
	}
}

// TestNewFailsOnHubError asserts a redis fan-out selection with a
// malformed REDIS_URL fails fast in buildHub, so New returns an error and
// (via buildDeps' cleanup) leaves nothing started — no half-configured run.
func TestNewFailsOnHubError(t *testing.T) {
	cfg := standaloneConfig()
	cfg.HubMode = config.HubRedis
	cfg.Redis = config.RedisConfig{URL: "://not-a-redis-url"}

	if _, err := New(t.Context(), cfg, zap.NewNop()); err == nil {
		t.Fatal("New must fail when the redis broadcaster URL is invalid")
	}
}

// TestBuildCheckpointErrorsOnIncompleteConfig asserts the file-service branch
// fails fast when its base URL is missing, rather than constructing a store that
// cannot reach anything.
//
// Restructured from the old buildBlob tests: the removed branches
// are gone. They existed to serve the standalone deployment that was
// withdrawn, and there is no persistence implementation for them —
// a selection config.Load has already accepted resolves to a usable store.
func TestBuildCheckpointErrorsOnIncompleteConfig(t *testing.T) {
	cfg := &config.Config{CheckpointStore: config.CheckpointStoreFileService}
	if _, err := buildCheckpoint(cfg, metainmem.New()); err == nil {
		t.Fatal("buildCheckpoint must error when file-service has no base URL")
	}
}

// TestBuildCheckpointFallsBackToInProcess asserts `inline` resolves to the
// in-process store, which backs the test suite, the local development loop and
// the zero-dependency smoke test.
//
// There are exactly two persistence paths: file-service for production, and the
// in-process store for the test suite and local development. This test used to
// sweep several removed selector values as well, on the reasoning that
// "everything that is not file-service resolves to the in-process store" — which
// described the behaviour accurately and pinned it as if it were desirable. It was
// not: that same fallback is what let an unrecognised selector come up healthy on
// a store that loses everything at restart. The gate now lives in config.Load
// (TestUnsupportedCheckpointStoreValuesFailStartup), so nothing else reaches this
// function, and asserting that it lands somewhere plausible would only
// re-legitimise the hole.
func TestBuildCheckpointFallsBackToInProcess(t *testing.T) {
	store, err := buildCheckpoint(&config.Config{CheckpointStore: config.CheckpointStoreInline}, metainmem.New())
	if err != nil {
		t.Fatalf("buildCheckpoint(inline): %v", err)
	}
	if store == nil {
		t.Fatal("buildCheckpoint(inline) returned no store")
	}
}

// erroringMeta is a MetadataStore whose Load errors, to drive policyResolver's
// load-error branch.
func TestBuildDepsStandaloneSucceeds(t *testing.T) {
	deps, cleanup, err := buildDeps(t.Context(), standaloneConfig(), zap.NewNop())
	if err != nil {
		t.Fatalf("buildDeps (standalone): %v", err)
	}
	if deps.Hub == nil || deps.Metadata == nil || deps.Checkpoint == nil ||
		deps.Auth == nil || deps.AuthZ == nil {
		t.Fatal("buildDeps left an outbound port nil")
	}
	cleanup() // no-op for the standalone backends; must not panic
}

// spyAuth records the credentials the handshake reads, so a test can assert
// buildRouter threads the configured header through to the ws handler. It rejects
// (no upgrade) so the request resolves to a plain 401 over httptest.
type spyAuth struct{ credential string }

func (s *spyAuth) Authenticate(_ context.Context, credential string) (model.Identity, error) {
	s.credential = credential
	return model.Identity{}, errors.New("denied")
}

// TestBuildRouterThreadsAuthTokenHeader asserts buildRouter wires
// cfg.Auth.ActorIDHeader into the ws handshake, so the Alkemio deployment can
// point the handshake at the gateway's resolved actor-id header
// (AUTH_TOKEN_HEADER=X-Alkemio-Actor-Id). Driven through the real router +
// handler with a spy Auth recording which header the value came from — the
// request also carries a decoy Authorization, which must not be read.
func TestBuildRouterThreadsAuthTokenHeader(t *testing.T) {
	cfg := standaloneConfig()
	cfg.Auth.ActorIDHeader = "X-Alkemio-Actor-Id"

	spy := &spyAuth{}
	deps, cleanup, err := buildDeps(t.Context(), cfg, zap.NewNop())
	if err != nil {
		t.Fatalf("buildDeps: %v", err)
	}
	defer cleanup()
	deps.Auth = spy // override the open auth with the recording spy

	router, mgr := buildRouter(context.Background(), cfg, deps, zap.NewNop())
	defer mgr.Close()

	req := httptest.NewRequest("GET", "/collab/doc-route", nil)
	req.Header.Set("Authorization", "auth-tok")
	req.Header.Set("X-Alkemio-Actor-Id", "actor-tok")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if spy.credential != "actor-tok" {
		t.Fatalf("handshake credential = %q, want %q (ActorIDHeader not threaded through buildRouter)", spy.credential, "actor-tok")
	}
}

// TestNewAuthZEvalModeWires asserts header AuthN + authzeval AuthZ selects the
// authzeval AuthZ adapter (buildAuthZ's non-open branch) and New still assembles —
// the breaker is lazy, so no live auth-evaluation service is needed to wire it.
func TestNewAuthZEvalModeWires(t *testing.T) {
	cfg := standaloneConfig()
	cfg.AuthMode = config.AuthModeHeader
	cfg.AuthZMode = config.AuthZModeEval
	cfg.AuthZEval = config.AuthZEvalConfig{
		ServiceURL:              "http://localhost:1",
		BreakerFailureThreshold: 5,
		BreakerTimeoutSeconds:   30,
		BreakerHalfOpenMaxReqs:  1,
	}
	application, err := New(t.Context(), cfg, zap.NewNop())
	if err != nil {
		t.Fatalf("New (authzeval) must wire without a live eval service: %v", err)
	}
	t.Cleanup(application.Close)
	if application.Manager == nil {
		t.Fatal("authzeval-mode app has no manager")
	}
}

// TestBuildAuthNHeaderWires asserts buildAuthN selects the header adapter for
// header mode (no dependencies).
func TestBuildAuthNHeaderWires(t *testing.T) {
	cfg := standaloneConfig()
	cfg.AuthMode = config.AuthModeHeader
	if auth := buildAuthN(cfg); auth == nil {
		t.Fatal("buildAuthN (header) returned no adapter")
	}
}
