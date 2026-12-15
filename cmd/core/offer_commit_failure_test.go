package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/session"
)

type offerCommitWitness struct {
	session.Store
	sid       string
	actor     uuid.UUID
	commitErr error
}

func (w *offerCommitWitness) Create(ctx context.Context, state *session.Session) (string, error) {
	sid, err := w.Store.Create(ctx, state)
	if err == nil {
		w.sid, w.actor = sid, state.ActorID
	}
	return sid, err
}

func (w *offerCommitWitness) TraceQueryStart(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	if w.sid == "" || query.SQL != "commit" {
		return ctx
	}
	// Fail the PostgreSQL commit after the real Redis store has issued a session.
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	return ctx
}

func (w *offerCommitWitness) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryEndData) {
	if ctx.Err() == context.Canceled {
		w.commitErr = query.Err
	}
}

func TestOfferExchangeCommitFailureTombstonesGuestSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	rdb := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	require.NoError(t, rdb.Ping(ctx).Err())
	witness := &offerCommitWitness{Store: redisadapter.NewStore(rdb, time.Minute, time.Minute)}
	f := newDocumentFixture(t, witness)
	grantTestOfferIssuer(t, f)
	_, err := f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	  VALUES($1,'space','allow_guests',ROW('boolean',true,NULL,NULL)::authz_scalar)
	  ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, f.space)
	require.NoError(t, err)
	var created struct {
		CreateOffer struct {
			ID         uuid.UUID
			OfferToken string
		}
	}
	require.Empty(t, f.call(t, f.admin, `mutation($id: UUID!) {
	  createOffer(target:$id, role:"guest-contributor", useLimit:1) { id offerToken }
	}`, map[string]any{"id": f.whiteboard}, &created))

	sc := &middleware.SessionConfig{Store: witness, Key: []byte(strings.Repeat("g", 32)), CookieName: "alkemio_session",
		IdleTTL: time.Minute, GuestIdleTTL: time.Minute, GuestAbsoluteTTL: time.Hour}
	store := postgres.NewStore(pgscope.New(f.serving), config.DefaultCorePolicy())
	svc := &app.OfferService{Repository: store, Sessions: sc.Store, Policy: session.Policy{GuestAbsoluteTTL: sc.GuestAbsoluteTTL}}
	handler := httpadapter.OfferExchangeHandler(svc, buildAuthConfig(ctx, &config.Config{}, store, sc), zap.NewNop())
	res, _ := postOffer(t, handler, `{"token":"`+created.CreateOffer.OfferToken+`"}`, nil)
	require.ErrorIs(t, witness.commitErr, context.Canceled)
	require.NotEmpty(t, witness.sid, "a real Redis session was issued before commit")
	t.Cleanup(func() { require.NoError(t, rdb.Del(context.WithoutCancel(ctx), "alkemio:sid:"+witness.sid).Err()) })
	require.Equal(t, http.StatusServiceUnavailable, res.Code)
	require.Empty(t, res.Result().Cookies())
	_, err = sc.Store.Get(ctx, witness.sid)
	var terminated *session.TerminatedError
	require.ErrorAs(t, err, &terminated)
	require.Equal(t, "offer_exchange_failed", terminated.Reason)
	var guest, grant bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM entity WHERE id=$1),
	  EXISTS(SELECT FROM credential WHERE granted_via=$2)`, witness.actor, created.CreateOffer.ID).Scan(&guest, &grant))
	require.False(t, guest)
	require.False(t, grant)
}
