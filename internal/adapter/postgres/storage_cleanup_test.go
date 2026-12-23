package postgres

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// A browser session's record stores only the session's fixed end and resumes for seven days after its last write,
// as when its stored expiry moved with each write; a record without a session goes after the device idle time (#410).
func TestMatrixSyncDeliveryKeepsTheResumeWindow(t *testing.T) {
	t.Parallel()
	pool, store, purpose := matrixDeliveryFixture(t, config.DefaultCorePolicy())
	owner, _ := modelUser(t, pool)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	coreCtx := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})
	session := fmt.Appendf(nil, `{"protocol":"classic","device":"phone","client_conn_id":"","rooms":[],"expires_at_unix":%d}`,
		time.Now().Add(30*24*time.Hour).Unix())
	recent, stale, stock := uuid.New(), uuid.New(), uuid.New()
	for key, value := range map[uuid.UUID][]byte{recent: session, stale: session, stock: []byte(matrixDeliveryInitial)} {
		saved, err := store.SaveMatrixDelivery(ctx, key, uuid.Nil, nil, value)
		require.NoError(t, err)
		require.True(t, saved)
	}
	_, err = pool.Exec(t.Context(), `UPDATE entity_actor_attribute SET updated_at=now()-CASE state_key
WHEN $2 THEN interval '6 days' WHEN $3 THEN interval '8 days' ELSE interval '4 days' END WHERE attribute_type_id=$1`,
		purpose, recent.String(), stale.String())
	require.NoError(t, err)
	read, _, err := store.ReadMatrixDelivery(ctx, recent)
	require.NoError(t, err)
	require.JSONEq(t, string(session), string(read), "six days after its last write")
	read, _, err = store.ReadMatrixDelivery(ctx, stale)
	require.NoError(t, err)
	require.Nil(t, read, "past the seven-day resume window, though the session lasts longer")
	deleted, err := store.SweepMatrixDelivery(coreCtx)
	require.NoError(t, err)
	require.EqualValues(t, 2, deleted, "the stale browser record and the idle stock record")
}

// With a device idle time above seven days, the sweep keeps a record without a session for the whole idle time (#410).
func TestMatrixSyncDeliverySweepKeepsTheDeviceIdleTime(t *testing.T) {
	t.Parallel()
	deployment := config.DefaultCorePolicy()
	deployment.Matrix.Session.DeviceIdle = 10 * 24 * time.Hour
	pool, store, purpose := matrixDeliveryFixture(t, deployment)
	owner, _ := modelUser(t, pool)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	key := uuid.New()
	saved, err := store.SaveMatrixDelivery(ctx, key, uuid.Nil, nil, []byte(matrixDeliveryInitial))
	require.NoError(t, err)
	require.True(t, saved)
	_, err = pool.Exec(t.Context(), `UPDATE entity_actor_attribute SET updated_at=now()-interval '8 days' WHERE attribute_type_id=$1`, purpose)
	require.NoError(t, err)
	deleted, err := store.SweepMatrixDelivery(app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core}))
	require.NoError(t, err)
	require.Zero(t, deleted)
	read, _, err := store.ReadMatrixDelivery(ctx, key)
	require.NoError(t, err)
	require.JSONEq(t, matrixDeliveryInitial, string(read))
}

// A sync whose position no longer matches its record gets a new one, which replaces the record the position named.
// Another tab of the same device, with the same connection id, keeps its record (#411).
func TestMatrixSyncDeliveryNewRecordReplacesTheOneItCameFrom(t *testing.T) {
	t.Parallel()
	pool, store, purpose := matrixDeliveryFixture(t, config.DefaultCorePolicy())
	owner, _ := modelUser(t, pool)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	value := []byte(`{"protocol":"classic","device":"phone","client_conn_id":"","rooms":[]}`)
	stale, tab, fresh := uuid.New(), uuid.New(), uuid.New()
	for _, key := range []uuid.UUID{stale, tab} {
		saved, err := store.SaveMatrixDelivery(ctx, key, uuid.Nil, nil, value)
		require.NoError(t, err)
		require.True(t, saved)
	}
	saved, err := store.SaveMatrixDelivery(ctx, fresh, stale, nil, value)
	require.NoError(t, err)
	require.True(t, saved)
	var keys []uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT array_agg(state_key::uuid) FROM entity_actor_attribute
WHERE attribute_type_id=$1`, purpose).Scan(&keys))
	require.ElementsMatch(t, []uuid.UUID{tab, fresh}, keys)
}

// A claim in a new window restarts the budget's count in its one row; the old window leaves no row behind. A claim
// that read the clock before the window moved counts against the stored window (#412).
func TestMessageBudgetKeepsOneRowPerScope(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	actor, _ := modelUser(t, pool)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	resource := uuid.New()
	_, err := pool.Exec(ctx, `INSERT INTO message_budget_usage(budget_id,scope_id,window_start,used)
VALUES('invitation-email-actor',$1,now()-interval '2 hours',200)`, actor)
	require.NoError(t, err)
	admit := func(units int) error {
		return store.WithMembership(ctx, func(ctx context.Context, tx app.MembershipTx) error {
			return tx.AdmitMessageBudgets(ctx, "invitation.email.create", actor, resource, nil, units)
		})
	}
	require.NoError(t, admit(5), "the spent window is over")
	require.ErrorIs(t, admit(196), app.ErrMessageBudget, "the new window counts from its first claim")
	var window time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT window_start FROM message_budget_usage
WHERE budget_id='invitation-email-actor' AND scope_id=$1`, actor).Scan(&window))
	late := func(units int64) int64 {
		claimed, err := sqlc.New(pool).ClaimMessageBudget(ctx, sqlc.ClaimMessageBudgetParams{BudgetID: "invitation-email-actor",
			ScopeID: actor, WindowStart: window.Add(-time.Hour), Units: units, BudgetLimit: 200})
		require.NoError(t, err)
		return claimed
	}
	require.EqualValues(t, 1, late(3), "a claim from the previous window counts in the current one")
	require.Zero(t, late(193), "and is refused past the current window's limit")
	var rows, used int
	var start time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*),max(used),max(window_start) FROM message_budget_usage
WHERE budget_id='invitation-email-actor' AND scope_id=$1`, actor).Scan(&rows, &used, &start))
	require.Equal(t, 1, rows)
	require.Equal(t, 8, used)
	require.True(t, start.Equal(window), "the window does not move back")
}

// The retention sweeps remove what is due and read it by key: the plan guard audits each statement (#413).
func TestRetentionSweepsReadDueRowsByKey(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := NewStore(source, config.DefaultCorePolicy())
	actors, err := source.Unbound().ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actors[0], Effective: actors[0]})
	registry, err := LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)

	var due, recent int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload,created_at,published_at)
VALUES('chat.message.changed.v1',gen_random_uuid(),'{}',now()-interval '9 days',now()-interval '8 days') RETURNING id`).Scan(&due))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload,created_at,published_at)
VALUES('chat.message.changed.v1',gen_random_uuid(),'{}',now()-interval '2 days',now()-interval '1 day') RETURNING id`).Scan(&recent))
	require.NoError(t, store.SweepExpiredPublishedOutbox(ctx))
	require.Equal(t, []int64{recent}, outboxIDs(t, pool, due, recent))

	recipient, _ := modelUser(t, pool)
	held, pending := recent, recent+1000
	_, err = pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,state,
attempts,outcome,created_at,updated_at) VALUES
($1,'dead',$2,'actor','inapp','dead_letter',1,'expired',now()-interval '10 years',now()-interval '10 years'),
($3,'gone',$2,'actor','inapp','sent',1,NULL,now()-interval '8 days',now()),
($4,'held',$2,'actor','inapp','sent',1,NULL,now()-interval '8 days',now()),
($4,'recent',$2,'actor','inapp','sent',1,NULL,now()-interval '6 days',now()),
($5,'waits',$2,'actor','inapp','suppressed',1,NULL,now()-interval '8 days',now()),
($5,'pending',$2,'actor','email','sending',0,NULL,now(),now())`, due, recipient, pending+1, held, pending)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at)
SELECT $1,t.id,'https://push.invalid/'||s,s,now() FROM attribute_type t, unnest(ARRAY['expired','active']) s
WHERE t.namespace='push' AND t.name='transport.webpush'`, recipient)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO notification(id,recipient_id,outbox_id,type_id,created_at)
SELECT gen_random_uuid(),$1,o,(SELECT id FROM attribute_type WHERE kind='notification' ORDER BY id LIMIT 1),now()-make_interval(days=>o)
FROM unnest(ARRAY[1,200]) o`, recipient)
	require.NoError(t, err)
	require.NoError(t, store.SweepNotifications(ctx))
	var purposes, devices []string
	var inbox []int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(array_agg(purpose ORDER BY purpose),'{}') FROM notification_delivery
WHERE recipient_id=$1`, recipient).Scan(&purposes))
	require.Equal(t, []string{"pending", "recent"}, purposes,
		"a final row past the lifetime goes, though its event's outbox row or a sibling is still there")
	require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(status) FROM push_subscription WHERE user_id=$1`, recipient).Scan(&devices))
	require.Equal(t, []string{"active"}, devices)
	require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(outbox_id) FROM notification WHERE recipient_id=$1`, recipient).Scan(&inbox))
	require.Equal(t, []int64{1}, inbox, "past the inbox age")

	var issuer, org uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,'sweep-issuer@fixture.invalid','Sweep','Issuer','Sweep issuer')->>'user_id')::uuid`).Scan(&issuer))
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_organization('sweep-org','Sweep org',p_created_by=>$1,p_creator_roles=>false)->>'organization_id')::uuid`, issuer).Scan(&org))
	expired, open := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	past, later := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	require.NoError(t, store.WithOfferExchange(ctx, func(ctx context.Context, tx app.OfferTransaction) error {
		for id, deadline := range map[uuid.UUID]*time.Time{expired: &past, open: &later} {
			offer := app.Offer{ID: id, Target: org, Issuer: issuer, Role: credential.RoleAdmin, CreatedAt: time.Now(), ExpiresAt: deadline,
				TokenHash: sha256.Sum256(id[:])}
			if err := tx.InsertOffer(ctx, offer); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, store.SweepOffers(ctx))
	var offers []uuid.UUID
	rows, err := pool.Query(ctx, `SELECT id FROM membership_request WHERE id=ANY($1)`, []uuid.UUID{expired, open})
	require.NoError(t, err)
	for rows.Next() {
		var id uuid.UUID
		require.NoError(t, rows.Scan(&id))
		offers = append(offers, id)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []uuid.UUID{open}, offers)
}

func outboxIDs(t *testing.T, pool *pgxpool.Pool, ids ...int64) []int64 {
	t.Helper()
	var kept []int64
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT COALESCE(array_agg(id ORDER BY id),'{}') FROM outbox WHERE id=ANY($1)`, ids).Scan(&kept))
	return kept
}

// Uncommitted blob rows older than twice the staging grace go with their replica rows. A prepare restarts the age;
// committed rows stay, and so do rows within twice the grace, which an upload admitted at its deadline may still name (#414).
func TestAbortedUploadRowsAreRemoved(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := NewStore(source, config.DefaultCorePolicy())
	actors, err := source.Unbound().ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actors[0], Effective: actors[0]})
	_, err = pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint) VALUES('only','fs','/only')`)
	require.NoError(t, err)
	q := sqlc.New(pool)
	prepare := func(name string) []byte {
		hash := sha256.Sum256([]byte(name))
		_, err := q.PrepareFileBlob(ctx, sqlc.PrepareFileBlobParams{Hash: hash[:], Name: name, Size: 1})
		require.NoError(t, err)
		return hash[:]
	}
	aborted, retried, recent, committed := prepare("aborted"), prepare("retried"), prepare("recent"), prepare("committed")
	admitted := prepare("admitted")
	_, err = pool.Exec(ctx, `UPDATE blob SET created_at=now()-interval '30 days',committed=(content_hash=$1)
WHERE content_hash=ANY($2::bytea[])`, committed, [][]byte{aborted, retried, committed})
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE blob SET created_at=now()-interval '36 hours' WHERE content_hash=$1`, admitted)
	require.NoError(t, err)
	prepare("retried")
	require.NoError(t, store.RemoveAbortedBlobs(ctx))
	var blobs, replicas [][]byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(content_hash ORDER BY content_hash) FROM blob`).Scan(&blobs))
	require.ElementsMatch(t, [][]byte{retried, recent, committed, admitted}, blobs)
	require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(content_hash ORDER BY content_hash) FROM blob_replica`).Scan(&replicas))
	require.ElementsMatch(t, [][]byte{retried, recent, committed, admitted}, replicas)
}

// An admitted publication keeps its blob until it ends: a removal that comes while it is open, with the blob's last
// prepare past twice the grace, waits for it and then skips the blob it committed (#414).
func TestAdmittedUploadKeepsItsBlobFromTheRemoval(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := NewStore(source, config.DefaultCorePolicy())
	actors, err := source.Unbound().ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actors[0], Effective: actors[0]})
	_, err = pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint) VALUES('only','fs','/only')`)
	require.NoError(t, err)
	hash := sha256.Sum256([]byte("admitted"))
	_, err = sqlc.New(pool).PrepareFileBlob(ctx, sqlc.PrepareFileBlobParams{Hash: hash[:], Name: "admitted", Size: 1})
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE blob SET created_at=now()-interval '3 days' WHERE content_hash=$1`, hash[:])
	require.NoError(t, err)
	removed := make(chan error, 1)
	require.NoError(t, writeOnly(ctx, store, func(txCtx context.Context, bound *BoundStore) error {
		if err := bound.admitStage(txCtx, time.Now(), hash[:]); err != nil {
			return err
		}
		go func() { removed <- store.RemoveAbortedBlobs(ctx) }()
		waiting := func() bool {
			var found bool
			err := pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database()
AND wait_event_type='Lock' AND query LIKE '-- name: RemoveAbortedBlobs%')`).Scan(&found)
			return err == nil && found
		}
		require.Eventually(t, waiting, 10*time.Second, 20*time.Millisecond, "the removal waits for the open publication")
		return bound.q.CommitFileBlob(txCtx, sqlc.CommitFileBlobParams{Hash: hash[:], Target: "only"})
	}))
	require.NoError(t, <-removed)
	var committed bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT committed FROM blob WHERE content_hash=$1`, hash[:]).Scan(&committed))
	require.True(t, committed)
}

// Intake keeps each recipient's inbox at the cap: the newest rows stay, new ones ranked by their own time, older rows
// go, and a recipient without a new row is untouched (#413).
func TestNotificationIntakeKeepsTheInboxCap(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	deployment := config.DefaultCorePolicy()
	deployment.Inbox.Cap = 3
	source := pgscope.New(pool)
	store := NewStore(source, deployment)
	actors, err := source.Unbound().ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actors[0], Effective: actors[0]})
	full, _ := modelUser(t, pool)
	other, _ := modelUser(t, pool)
	var types []uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(id ORDER BY id) FROM (SELECT id FROM attribute_type
WHERE kind='notification' ORDER BY id LIMIT 2) t`).Scan(&types))
	_, err = pool.Exec(ctx, `INSERT INTO notification(id,recipient_id,outbox_id,type_id,created_at)
SELECT gen_random_uuid(),r,o,$2,now()-make_interval(hours=>o) FROM unnest($1::uuid[]) r, generate_series(1,3) o
WHERE r=$1[1] OR o<=2`, []uuid.UUID{full, other}, types[0])
	require.NoError(t, err)
	inbox := func(recipient uuid.UUID) []int64 {
		var outboxes []int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(outbox_id ORDER BY created_at DESC) FROM notification
WHERE recipient_id=$1`, recipient).Scan(&outboxes))
		return outboxes
	}
	draft := func(recipient, typ uuid.UUID) notificationDraft {
		return notificationDraft{ID: uuid.New(), TypeID: typ, NotificationDelivery: app.NotificationDelivery{
			Recipient: &recipient, Purpose: "fixture", Channel: "inapp", Payload: []byte(`{}`)}}
	}
	insert := func(outbox int64, at time.Time, drafts ...notificationDraft) {
		require.NoError(t, writeOnly(ctx, store, func(ctx context.Context, bound *BoundStore) error {
			return bound.insertNotificationRows(ctx, outbox, at, drafts)
		}))
	}
	insert(100, time.Now(), draft(full, types[0]))
	require.Equal(t, []int64{100, 1, 2}, inbox(full))
	require.Equal(t, []int64{1, 2}, inbox(other), "below the cap")
	insert(200, time.Now(), draft(full, types[0]), draft(full, types[1]), draft(other, types[0]))
	require.ElementsMatch(t, []int64{200, 200, 100}, inbox(full), "a fan-out with two rows for one recipient")
	require.Equal(t, []int64{200, 1, 2}, inbox(other))
	insert(300, time.Now().Add(-90*time.Minute), draft(full, types[0]), draft(other, types[0]))
	require.ElementsMatch(t, []int64{200, 200, 100}, inbox(full), "a delayed row older than the newest stays out")
	require.Equal(t, []int64{200, 1, 300}, inbox(other), "a delayed row takes its place by time")
}

// Every outbox kind's published row goes seven days after publication, except the security commands, which never
// expire. Only a row whose notification intake never completed is audited as abandoned. Finished AI invocations go once
// their result's message has expired (#413).
func TestOutboxKindsExpireAfterPublication(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := NewStore(source, config.DefaultCorePolicy())
	actors, err := source.Unbound().ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actors[0], Effective: actors[0]})
	registry, err := LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	aggregate := uuid.New()
	ids := map[string]int64{}
	for _, wire := range []string{"entity.changed.v1", "activity.post.comment.v1", "ai.result.v1", "collab.seed.v1",
		"identity.delete.v1", "document.office_created.v1", "contact.message.v1"} {
		var id int64
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload,created_at,published_at)
VALUES($1,$2,'{}',now()-interval '9 days',now()-interval '8 days') RETURNING id`, wire, aggregate).Scan(&id))
		ids[wire] = id
	}
	user, _ := modelUser(t, pool)
	invocations := map[string]uuid.UUID{"old": uuid.New(), "failed": uuid.New(), "recent": uuid.New(), "pending": uuid.New()}
	_, err = pool.Exec(ctx, `INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id,status,created_at,finished_at)
VALUES ($1,$5,$5,'query',$5,$5,'done',now()-interval '9 days',now()-interval '8 days'),
       ($2,$5,$5,'query',$5,$5,'failed',now()-interval '21 days',now()-interval '20 days'),
       ($3,$5,$5,'query',$5,$5,'done',now()-interval '7 days',now()-interval '6 days'),
       ($4,$5,$5,'query',$5,$5,'pending',now()-interval '30 days',NULL)`,
		invocations["old"], invocations["failed"], invocations["recent"], invocations["pending"], user)
	require.NoError(t, err)
	require.NoError(t, store.SweepExpiredPublishedOutbox(ctx))
	var left []int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(array_agg(id),'{}') FROM outbox WHERE aggregate_id=$1`, aggregate).Scan(&left))
	require.Equal(t, []int64{ids["identity.delete.v1"]}, left,
		"every kind's published row goes after its lifetime; the security command never expires")
	var abandoned []int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(array_agg((payload->>'outbox_id')::bigint),'{}') FROM audit_entry
WHERE subject_id=$1 AND category='outbox' AND action='abandoned'`, aggregate).Scan(&abandoned))
	require.Equal(t, []int64{ids["contact.message.v1"]}, abandoned, "only the row whose notification intake never completed")
	var kept []uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(id ORDER BY created_at) FROM ai_invocation WHERE id=ANY($1)`,
		[]uuid.UUID{invocations["old"], invocations["failed"], invocations["recent"], invocations["pending"]}).Scan(&kept))
	require.Equal(t, []uuid.UUID{invocations["pending"], invocations["recent"]}, kept,
		"finished invocations go past the lifetime; a pending one stays")
}

// An ordinary kind is abandoned unpublished past its lifetime; a security command keeps retrying. An ordinary message
// expires one lifetime after its row's creation, when the row would be abandoned, so no copy outlives its row; a
// security command's carries no TTL (#413).
func TestOutboxKindsPublishWithTheirLifetime(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := NewStore(source, config.DefaultCorePolicy())
	actors, err := source.Unbound().ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actors[0], Effective: actors[0]})
	registry, err := LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	_, err = pool.Exec(ctx, `UPDATE outbox SET published_at=now() WHERE published_at IS NULL`)
	require.NoError(t, err)
	for wire, age := range map[string]string{"entity.changed.v1": "1 hour", "identity.delete.v1": "8 days", "ai.result.v1": "8 days"} {
		_, err := pool.Exec(ctx, `INSERT INTO outbox(kind,aggregate_id,payload,created_at) VALUES($1,gen_random_uuid(),'{}',now()-$2::interval)`,
			wire, age)
		require.NoError(t, err)
	}
	expires, created := map[string]time.Time{}, map[string]time.Time{}
	var published []string
	_, err = store.PublishBatch(ctx, 10, func(_ context.Context, message app.OutboxMessage) error {
		expires[message.Kind], created[message.Kind] = message.ExpiresAt, message.CreatedAt
		published = append(published, message.Kind)
		return nil
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"entity.changed.v1", "identity.delete.v1"}, published,
		"the ai.result row past its lifetime is abandoned; the security command keeps retrying")
	require.True(t, expires["entity.changed.v1"].Equal(created["entity.changed.v1"].Add(7*24*time.Hour)),
		"expires seven days after its row's creation, not its publication an hour later")
	require.True(t, expires["identity.delete.v1"].IsZero(), "the security command waits at the broker for its consumer")
}

// Each sweep run reads one batch, whatever the backlog. The delivery sweep does not read recent finished rows, the push
// sweep does not read native subscriptions, and the outbox sweep reads a kind's due rows oldest first (#413).
func TestRetentionSweepsReadOneBatchWhateverTheBacklog(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	// One connection, so its statistics can be flushed right after each sweep. Sequential scans off, as the plan guard
	// re-plans: on these small tables the planner would scan them whole, where a production table takes the index paths.
	config1 := pool.Config().Copy()
	config1.MaxConns, config1.MinConns = 1, 0
	config1.ConnConfig.RuntimeParams["enable_seqscan"] = "off"
	one, err := pgxpool.NewWithConfig(t.Context(), config1)
	require.NoError(t, err)
	t.Cleanup(one.Close)
	source := pgscope.New(one)
	store := NewStore(source, config.DefaultCorePolicy())
	actors, err := source.Unbound().ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actors[0], Effective: actors[0]})
	registry, err := LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	recipient, _ := modelUser(t, pool)

	var live int64
	require.NoError(t, one.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload,created_at,published_at)
VALUES('chat.message.changed.v1',gen_random_uuid(),'{}',now(),now()) RETURNING id`).Scan(&live))
	_, err = one.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,state,attempts,created_at)
SELECT $1::bigint,'recent'||g,$2::uuid,'actor','inapp','sent',1,now() FROM generate_series(1,3000) g
UNION ALL SELECT $1::bigint+100000,'old'||g,$2::uuid,'actor','inapp','sent',1,now()-interval '8 days' FROM generate_series(1,5) g`, live, recipient)
	require.NoError(t, err)
	_, err = one.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at)
SELECT $1::uuid,t.id,'https://push.invalid/native/'||g,'active',now()-interval '40 days' FROM attribute_type t, generate_series(1,500) g
WHERE t.namespace='push' AND t.name='transport.apns'
UNION ALL SELECT $1::uuid,t.id,'https://push.invalid/browser','expired',now() FROM attribute_type t
WHERE t.namespace='push' AND t.name='transport.webpush'`, recipient)
	require.NoError(t, err)
	_, err = one.Exec(ctx, `INSERT INTO outbox(kind,aggregate_id,payload,created_at,published_at)
SELECT 'chat.message.changed.v1',gen_random_uuid(),'{}',now(),now() FROM generate_series(1,3000)`)
	require.NoError(t, err)
	_, err = one.Exec(ctx, `INSERT INTO outbox(kind,aggregate_id,payload,created_at,published_at)
SELECT 'chat.message.changed.v1',gen_random_uuid(),'{}',now()-interval '9 days',now()-interval '8 days' FROM generate_series(1,3000)`)
	require.NoError(t, err)
	_, err = one.Exec(ctx, `ANALYZE outbox, notification_delivery, push_subscription`)
	require.NoError(t, err)

	reads := func(sweep func(context.Context) error) map[string]int64 {
		count := func() map[string]int64 {
			_, err := one.Exec(ctx, `SELECT pg_stat_force_next_flush()`)
			require.NoError(t, err)
			rows, err := one.Query(ctx, `SELECT relname::text,seq_tup_read+COALESCE(idx_tup_fetch,0) FROM pg_stat_user_tables
WHERE relname IN ('notification_delivery','push_subscription','outbox')`)
			require.NoError(t, err)
			found := map[string]int64{}
			for rows.Next() {
				var name string
				var n int64
				require.NoError(t, rows.Scan(&name, &n))
				found[name] = n
			}
			require.NoError(t, rows.Err())
			return found
		}
		before := count()
		require.NoError(t, sweep(ctx))
		after := count()
		for name := range after {
			after[name] -= before[name]
		}
		return after
	}
	swept := reads(store.SweepNotifications)
	require.Less(t, swept["notification_delivery"], int64(100), "3,000 recent finished deliveries are not read")
	require.Less(t, swept["push_subscription"], int64(50), "500 idle native subscriptions are not read")
	var deliveries, devices int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE recipient_id=$1`, recipient).Scan(&deliveries))
	require.Equal(t, 3000, deliveries, "the old deliveries of the expired event go")
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM push_subscription WHERE user_id=$1`, recipient).Scan(&devices))
	require.Equal(t, 500, devices, "the expired browser subscription goes")
	expired := reads(store.SweepExpiredPublishedOutbox)
	require.Less(t, expired["outbox"], int64(3000), "one batch of 1,000 due rows, not the whole backlog")
	var due int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE published_at<now()-interval '7 days'`).Scan(&due))
	require.Equal(t, 2000, due)
}
