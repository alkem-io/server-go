package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestOutboxRelayKeepsUnconfirmedAndNewerAttemptsPending(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	aggregate := uuid.New()
	var ids [2]int64
	for i := range ids {
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind, aggregate_id, payload)
 VALUES ('fixture.relay.v1', $1, '{"authoring":false}') RETURNING id`, aggregate).Scan(&ids[i]))
	}
	var attempted []int64
	rejected := errors.New("broker rejected the second publication")
	count, err := store.PublishBatch(ctx, 100, func(_ context.Context, message app.OutboxMessage) error {
		require.Nil(t, message.CorrelationID)
		attempted = append(attempted, message.ID)
		if message.ID == ids[1] {
			return rejected
		}
		return nil
	})
	require.ErrorIs(t, err, rejected)
	require.Equal(t, 1, count)
	require.Equal(t, ids[:], attempted)
	var published bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT published_at IS NOT NULL FROM outbox WHERE id=$1`, ids[0]).Scan(&published))
	require.True(t, published)

	count, err = store.PublishBatch(ctx, 1, func(ctx context.Context, message app.OutboxMessage) error {
		require.Equal(t, ids[1], message.ID)
		require.Zero(t, message.Redelivery)
		_, err := pool.Exec(ctx, `UPDATE outbox SET redelivery=redelivery+1 WHERE id=$1`, message.ID)
		return err
	})
	require.NoError(t, err)
	require.Zero(t, count, "the old acknowledgement must not mark the new generation")

	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	count, err = store.PublishBatch(interrupted, 1, func(_ context.Context, message app.OutboxMessage) error {
		require.Equal(t, ids[1], message.ID)
		cancel()
		return nil
	})
	require.ErrorContains(t, err, "mark outbox")
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, count)

	count, err = store.PublishBatch(ctx, 1, func(_ context.Context, message app.OutboxMessage) error {
		require.Equal(t, ids[1], message.ID)
		require.EqualValues(t, 1, message.Redelivery)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

func TestCurrentOutboxAttemptsRequireDeclaredBrokerDelivery(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	_, err := pool.Exec(ctx, `
INSERT INTO attribute_type(namespace,name,kind,governs,value_schema,options) VALUES
 ('fixture.dotted','declared.v1','outbox','payload','{"type":"object"}','{"delivery":"jetstream"}'),
 ('fixture','local.v1','outbox','payload','{"type":"object"}','{"delivery":"local_sql"}'),
 ('fixture','unknown.v1','outbox','payload','{"type":"object"}','{"delivery":"unknown"}'),
 ('fixture','absent.v1','outbox','payload','{"type":"object"}','{}'),
 ('fixture','wrong_kind.v1','setting','value','{"type":"object"}','{"delivery":"jetstream"}'),
 ('other','namespace.v1','outbox','payload','{"type":"object"}','{"delivery":"jetstream"}');`)
	require.NoError(t, err)
	rows, err := pool.Query(ctx, `
INSERT INTO outbox(kind,aggregate_id,payload,redelivery)
SELECT 'fixture.'||n,platform_id(),'{}',a FROM (VALUES
 ('dotted.declared.v1',7),('local.v1',8),('unknown.v1',9),('absent.v1',10),
 ('wrong_kind.v1',11),('namespace.v1',12),('missing.v1',13)) AS fixture(n,a)
RETURNING id;`)
	require.NoError(t, err)
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	require.Len(t, ids, 7)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	// Delivery is code. Every declared outbox kind delivers through JetStream.
	attempts, err := store.CurrentOutboxAttempts(ctx, append(ids, ids[0], -1))
	require.NoError(t, err)
	require.Equal(t, map[int64]int16{ids[0]: 7, ids[1]: 8, ids[2]: 9, ids[3]: 10}, attempts)
	_, err = pool.Exec(ctx, "DELETE FROM attribute_type WHERE namespace='fixture.dotted' AND name='declared.v1'")
	require.NoError(t, err)
	attempts, err = store.CurrentOutboxAttempts(ctx, ids[:1])
	require.NoError(t, err)
	require.Empty(t, attempts, "a removed declaration no longer admits deliveries")
}

func TestOutboxRelayAbandonsExpiredRowsWithAudit(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	source := pgscope.New(pool)
	store := NewStore(source, deploymentconfig.DefaultCorePolicy())
	actors, err := source.Unbound().ServiceActor(ctx, "core")
	require.NoError(t, err)
	require.Len(t, actors, 1)
	ctx = app.WithActor(ctx, app.ActorContext{Requester: actors[0], Effective: actors[0]})
	registry, err := LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)

	expiredDoc := uuid.New()
	extraSubject := uuid.New()
	fallbackDoc := uuid.New()
	freshDoc := uuid.New()
	identityActor := uuid.New()

	expiredPayload, err := json.Marshal(map[string]any{
		"document_id": expiredDoc,
		"refs":        map[string]any{"subjects": []uuid.UUID{expiredDoc, extraSubject}},
	})
	require.NoError(t, err)
	freshPayload, err := json.Marshal(map[string]any{
		"document_id": freshDoc,
		"refs":        map[string]any{"subjects": []uuid.UUID{freshDoc}},
	})
	require.NoError(t, err)

	var expiredID, fallbackID, freshID int64
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO outbox(kind, aggregate_id, payload, created_at) VALUES ('document.edited.v1', $1, $2::jsonb, now() - interval '8 days') RETURNING id`,
		expiredDoc, expiredPayload).Scan(&expiredID))
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO outbox(kind, aggregate_id, payload, created_at) VALUES ('document.deleted.v1', $1, '{}'::jsonb, now() - interval '8 days') RETURNING id`,
		fallbackDoc).Scan(&fallbackID))
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO outbox(kind, aggregate_id, payload, created_at) VALUES ('document.deleted.v1', $1, $2::jsonb, now() - interval '6 days') RETURNING id`,
		freshDoc, freshPayload).Scan(&freshID))

	securityKinds := []string{"identity.deactivate.v1", "identity.delete.v1", "identity.reactivate.v1"}
	securityIDs := make([]int64, len(securityKinds))
	for i, k := range securityKinds {
		require.NoError(t, pool.QueryRow(ctx,
			`INSERT INTO outbox(kind, aggregate_id, payload, created_at) VALUES ($1, $2, '{}'::jsonb, now() - interval '30 days') RETURNING id`,
			k, identityActor).Scan(&securityIDs[i]))
	}

	_, err = pool.Exec(ctx, `ALTER FUNCTION set_write_actor(uuid) RENAME TO unavailable_outbox_actor_binding`)
	require.NoError(t, err)

	var published []app.OutboxMessage
	count, err := store.PublishBatch(ctx, 20, func(_ context.Context, msg app.OutboxMessage) error {
		published = append(published, msg)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 4, count)
	require.Len(t, published, 4)

	publishedIDs := make([]int64, 0, len(published))
	for _, msg := range published {
		publishedIDs = append(publishedIDs, msg.ID)
	}
	wantPublished := append([]int64{freshID}, securityIDs...)
	require.Equal(t, wantPublished, publishedIDs)

	var remaining int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE id = ANY($1)`, []int64{expiredID, fallbackID}).Scan(&remaining))
	require.Zero(t, remaining, "abandoned outbox rows must be removed")

	rows, err := pool.Query(ctx, `SELECT subject_id, payload, initiator_id, effective_actor_id FROM audit_entry WHERE category='outbox' AND action='abandoned' ORDER BY created_at, id`)
	require.NoError(t, err)
	defer rows.Close()

	byOutbox := map[int64]struct {
		subject uuid.UUID
		audit   abandonedOutboxAudit
	}{}
	for rows.Next() {
		var subject uuid.UUID
		var raw []byte
		var initiator, effective uuid.UUID
		require.NoError(t, rows.Scan(&subject, &raw, &initiator, &effective))
		require.Equal(t, actors[0], initiator)
		require.Equal(t, actors[0], effective)
		var audit abandonedOutboxAudit
		require.NoError(t, json.Unmarshal(raw, &audit))
		byOutbox[audit.OutboxID] = struct {
			subject uuid.UUID
			audit   abandonedOutboxAudit
		}{subject: subject, audit: audit}
	}
	require.NoError(t, rows.Err())
	require.Len(t, byOutbox, 2)

	gotExpired := byOutbox[expiredID]
	require.Equal(t, expiredDoc, gotExpired.subject)
	require.Equal(t, "document.edited.v1", gotExpired.audit.Kind)
	require.Equal(t, []uuid.UUID{expiredDoc, extraSubject}, gotExpired.audit.SubjectIDs)
	require.GreaterOrEqual(t, gotExpired.audit.AgeSeconds, int64(7*24*time.Hour/time.Second))

	gotFallback := byOutbox[fallbackID]
	require.Equal(t, fallbackDoc, gotFallback.subject)
	require.Equal(t, "document.deleted.v1", gotFallback.audit.Kind)
	require.Equal(t, []uuid.UUID{fallbackDoc}, gotFallback.audit.SubjectIDs)
	require.GreaterOrEqual(t, gotFallback.audit.AgeSeconds, int64(7*24*time.Hour/time.Second))
}
