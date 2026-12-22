package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

// tripConn counts round trips: a client write after a server read starts the next one.
type tripConn struct {
	net.Conn
	trips   *atomic.Int32
	pending atomic.Bool
}

func (c *tripConn) Write(b []byte) (int, error) {
	if !c.pending.Swap(true) {
		c.trips.Add(1)
	}
	return c.Conn.Write(b)
}

func (c *tripConn) Read(b []byte) (int, error) {
	c.pending.Store(false)
	return c.Conn.Read(b)
}

// The per-download verdict is one batch under one Sync: the same verdicts as inside a read transaction, one round trip
// once its statements are prepared, and refused when the connection already carries another identity.
func TestFileVerdictIsOneRoundTrip(t *testing.T) {
	t.Parallel()
	base := t.Context()
	pool := testkit.RegistryDatabase(t)
	var platform uuid.UUID
	require.NoError(t, pool.QueryRow(base, "SELECT platform_id()").Scan(&platform))
	file := uuid.New()
	payload := sha256.Sum256([]byte("one round trip"))
	require.NoError(t, pgx.BeginFunc(base, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(base, `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,1,true) RETURNING content_hash)
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,attachment_state)
 SELECT $3,entity_bucket($4),content_hash,'image/svg+xml',1,'a.svg','{"format":"image/svg+xml","format_version":1}','attached' FROM b`,
			payload[:], hex.EncodeToString(payload[:]), file, platform); err != nil {
			return err
		}
		_, err := tx.Exec(base, `INSERT INTO gallery_item(owner_entity_id,file_id,display_name) VALUES($1,$2,'a.svg')`, platform, file)
		return err
	}))
	user := createTestUser(t, base, pool, "one-trip-"+uuid.NewString(), uuid.NewString()+"@example.test").UserID
	own := uuid.New()
	_, err := pool.Exec(base, `WITH f AS (INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,attachment_state,created_by)
 SELECT $1,entity_bucket($2),content_hash,'image/svg+xml',1,'own.svg','{"format":"image/svg+xml","format_version":1}','attached',$2
 FROM blob WHERE content_hash=$3 RETURNING id) INSERT INTO gallery_item(owner_entity_id,file_id,display_name) SELECT $2,id,'own.svg' FROM f`,
		own, user, payload[:])
	require.NoError(t, err)

	trips := new(atomic.Int32)
	config := pool.Config().Copy()
	config.ConnConfig.Tracer = SQLTracer{}
	config.MaxConns = 1
	config.ConnConfig.RuntimeParams["transaction_timeout"] = "5000"
	config.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &tripConn{Conn: conn, trips: trips}, nil
	}
	traced, err := pgxpool.NewWithConfig(base, config)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := NewStore(pgscope.New(traced), deploymentconfig.DefaultCorePolicy())

	gallery := "gallery"
	occurrences := []app.FileAccessRequest{{}, {Owner: &platform, Slot: &gallery}, {Owner: &user, Slot: &gallery}}
	sqlState := func(err error) string {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			return pgErr.Code
		}
		require.NoError(t, err)
		return ""
	}
	core := uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	readable := 0
	for _, actor := range []uuid.UUID{platform, core, user} {
		ctx := app.WithActor(base, app.ActorContext{Requester: actor, Effective: actor})
		for _, target := range []uuid.UUID{file, own, uuid.New()} {
			for _, occurrence := range occurrences {
				alone, err := store.FileOccurrenceAccess(ctx, actor, target, occurrence)
				aloneState := sqlState(err)
				var scoped app.FileOccurrenceVerdict
				err = store.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
					scoped, err = bound.FileOccurrenceAccess(ctx, actor, target, occurrence)
					return err
				})
				require.Equal(t, sqlState(err), aloneState, "the batch refuses as the read transaction does (AKZ01: no declared actor)")
				require.Equal(t, scoped, alone, "the batch decides as the read transaction does")
				if alone.Readable {
					readable++
				}
			}
		}
		if actor == platform {
			continue
		}
		stats := &app.SQLStats{}
		trips.Store(0)
		_, err := store.FileOccurrenceAccess(app.WithSQLStats(ctx, stats), actor, file, occurrences[1])
		require.NoError(t, err)
		require.Equal(t, int32(1), trips.Load(), "one round trip once the statements are prepared")
		queries, _ := stats.Snapshot()
		require.Equal(t, 3, queries, "read-only flag, actor bind and the check")
		require.Zero(t, stats.Controls(), "no BEGIN or COMMIT")
	}
	require.Positive(t, readable, "a readable occurrence is among the compared verdicts")
	_, err = traced.Exec(base, `SELECT set_config('app.actor',$1,false)`, platform.String())
	require.NoError(t, err)
	_, err = store.FileOccurrenceAccess(app.WithActor(base, app.ActorContext{Requester: user, Effective: user}), user, file, occurrences[1])
	require.ErrorIs(t, err, domain.ErrForbidden, "an identity already set on the connection is not rebound")
	_, err = traced.Exec(base, `RESET app.actor`)
	require.NoError(t, err)
	cancelled, cancel := context.WithCancel(app.WithActor(base, app.ActorContext{Requester: user, Effective: user}))
	cancel()
	_, err = store.FileOccurrenceAccess(cancelled, user, file, occurrences[1])
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, func() error {
		_, err := store.FileOccurrenceAccess(app.WithActor(base, app.ActorContext{Effective: user}), user, file, occurrences[1])
		return err
	}(), app.ErrActorUnbound)
}
