package main

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
)

func w7cContributor(t *testing.T, f *fileFixture, owner uuid.UUID, source uuid.UUID) (id, knowledge, persona uuid.UUID) {
	t.Helper()
	id, knowledge, persona = uuid.New(), uuid.New(), uuid.New()
	_, err := f.pool.Exec(t.Context(), `SELECT create_agent_graph(
  (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),NULL,'Parking witness','expert','{}',
  'space',$2,p_created_by=>$1,p_id=>$3,p_knowledge_base_id=>$4,p_persona_id=>$5)`, owner, source, id, knowledge, persona)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO secret(owner_entity_id,kind,ciphertext) VALUES ($1,'witness','\\x42')`, persona)
	require.NoError(t, err)
	return id, knowledge, persona
}

func TestActorLifecycleParksHostedVCOverHTTP(t *testing.T) {
	t.Parallel()
	var store *postgres.Store
	f := newFileFixture(t, func(_ *app.Services, st *postgres.Store) { store = st })
	ctx := t.Context()
	vc, knowledge, persona := w7cContributor(t, f, f.member, f.space)
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 SELECT $1,id,'admin' FROM entity WHERE parent_id=$1 AND entity_type='account' ON CONFLICT DO NOTHING`, f.member)
	require.NoError(t, err)
	invite, application := uuid.New(), uuid.New()
	_, err = f.pool.Exec(ctx, `SELECT create_membership_request($1,$3,'membership_invitation',$4,NULL,ARRAY['member']::authz_credential_role[],
 'private',NULL,NULL,$5,now(),NULL,false),create_membership_request($2,$3,'membership_application',$4,NULL,
 ARRAY['member']::authz_credential_role[],NULL,'[]',NULL,$4,now(),NULL,NULL)`, invite, application, f.space, vc, f.admin)
	require.NoError(t, err)
	const mutation = `mutation($id:UUID!,$mode:ParkMode!){parkActor(id:$id,mode:$mode){id mode}}`
	require.Equal(t, []string{"SCRUB_NOT_AVAILABLE"}, f.do(t, f.member, mutation, map[string]any{"id": vc, "mode": "SCRUB"}).codes())
	require.NotEmpty(t, f.do(t, f.outsider, mutation, map[string]any{"id": vc, "mode": "KEPT"}).codes())
	result := f.do(t, f.member, mutation, map[string]any{"id": vc, "mode": "KEPT"})
	require.Empty(t, result.Errors)
	w7cAssertVCKept(t, f, vc, knowledge, persona)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES ($1,platform_id(),'content-full-access')`, f.admin)
	require.NoError(t, err)
	var account uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.member).Scan(&account))
	require.Empty(t, f.do(t, f.member, mutation, map[string]any{"id": account, "mode": "KEPT"}).Errors)
	var refused *app.ParkingRefusal
	require.ErrorAs(t, restoreActorForTest(t, store, f.admin, vc), &refused)
	require.Equal(t, "PARKED_PARENT", refused.Code, "a parked VC under a parked account is not restored alone")
	scrubActorForTest(t, store, f.admin, vc)
	w7cAssertVCScrub(t, f, vc, knowledge, persona)
	for id, state := range map[uuid.UUID]string{invite: "cancelled", application: "archived"} {
		var row, fact string
		var stamped bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT r.state,(f.value).string_value,r.decided_at IS NOT NULL AND e.updated_at=r.decided_at
   FROM membership_request r JOIN entity e USING(id) JOIN entity_fact f ON f.entity_id=e.id AND f.fact_id='lifecycle_state'
   WHERE r.id=$1`, id).Scan(&row, &fact, &stamped))
		require.Equal(t, state, row)
		require.Equal(t, state, fact)
		require.True(t, stamped)
	}
}

func w7cAssertVCKept(t *testing.T, f *fileFixture, vc, knowledge, persona uuid.UUID) {
	t.Helper()
	var ok bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT
  EXISTS(SELECT FROM parked_actor WHERE id=$1 AND parked_from='virtual_contributor' AND mode='kept'
    AND retained->>'ai_persona_id'=$3::uuid::text)
  AND EXISTS(SELECT FROM entity WHERE id=$2 AND parent_id=$1 AND entity_type='knowledge_base')
  AND EXISTS(SELECT FROM entity WHERE id=$3 AND entity_type='ai_persona')
  AND EXISTS(SELECT FROM secret WHERE owner_entity_id=$3)
  AND NOT EXISTS(SELECT FROM agent WHERE id=$1)`,
		vc, knowledge, persona).Scan(&ok))
	require.True(t, ok)
}

func w7cAssertVCScrub(t *testing.T, f *fileFixture, vc, knowledge, persona uuid.UUID) {
	t.Helper()
	var ok bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT
  EXISTS(SELECT FROM parked_actor WHERE id=$1 AND parked_from='virtual_contributor' AND mode='scrub')
  AND EXISTS(SELECT FROM entity WHERE id=$2 AND parent_id=$1 AND entity_type='tombstone')
  AND NOT EXISTS(SELECT FROM entity WHERE id=$3)
  AND NOT EXISTS(SELECT FROM secret WHERE owner_entity_id=$3)
  AND EXISTS(SELECT FROM entity WHERE id=$4 AND entity_type='space')
  AND EXISTS(SELECT FROM audit_entry WHERE subject_id=$1 AND category='actor_parked' AND outcome='completed')`,
		vc, knowledge, persona, f.space).Scan(&ok))
	require.True(t, ok)
}

func TestActorLifecycleBoundVCScrubIsAtomicAndBatched(t *testing.T) {
	t.Parallel()
	var store *postgres.Store
	f := newFileFixture(t, func(_ *app.Services, s *postgres.Store) { store = s })
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	first, knowledge, persona := w7cContributor(t, f, f.member, f.space)
	second, knowledge2, persona2 := w7cContributor(t, f, f.member, f.space)
	room, err := (&app.ConversationService{Rooms: store}).CreateConversation(ctx, app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{f.outsider}})
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
  SELECT $1,events.stamp,t.id,events.sender,'{"body":"fixture","refs":{"actors":[],"subjects":[]}}'
  FROM attribute_type t CROSS JOIN (VALUES (1,$2::uuid),(2,$3::uuid)) events(stamp,sender)
  WHERE namespace='native' AND kind='message' AND name='text'`, room, first, second)
	require.NoError(t, err)
	var event int64
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload)
 VALUES ('chat.message.changed.v1',$1,jsonb_build_object(
  'refs',jsonb_build_object('actors',jsonb_build_array($2::uuid,$3::uuid,$4::uuid)),
  'actor_facts',jsonb_build_object(
   $2::uuid::text,jsonb_build_object('display_name','first'),
   $3::uuid::text,jsonb_build_object('display_name','second'),
   $4::uuid::text,jsonb_build_object('display_name','unrelated'))))
 RETURNING id`, room, first, second, f.outsider).Scan(&event))
	together := func(ids []uuid.UUID, source uuid.UUID) error {
		return store.WithCreation(ctx, func(ctx context.Context, tx app.CreationTx) error {
			return tx.ScrubVirtualContributors(ctx, ids, &source)
		})
	}
	require.ErrorIs(t, together([]uuid.UUID{first, uuid.New()}, f.space), domain.ErrConflict)
	require.ErrorIs(t, together([]uuid.UUID{first, second}, uuid.New()), domain.ErrConflict)
	var live int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM agent WHERE id=ANY($1)`, []uuid.UUID{first, second}).Scan(&live))
	require.Equal(t, 2, live)
	require.NoError(t, together([]uuid.UUID{first, second}, f.space))
	w7cAssertVCScrub(t, f, first, knowledge, persona)
	w7cAssertVCScrub(t, f, second, knowledge2, persona2)
	var scrubbed int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1
  AND sender_id=ANY($2) AND NOT payload ? 'body'`, room, []uuid.UUID{first, second}).Scan(&scrubbed))
	require.Equal(t, 2, scrubbed)
	var facts string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload->'actor_facts' FROM outbox WHERE id=$1`, event).Scan(&facts))
	require.JSONEq(t, `{"`+f.outsider.String()+`":{"display_name":"unrelated"}}`, facts)
}

type parkingSourceSwitch struct {
	change func(context.Context)
}

func (s parkingSourceSwitch) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	// The state read and the owned-knowledge write have completed before this first VC parking write.
	if strings.HasPrefix(q.SQL, "-- name: DropPreParkingRows ") {
		s.change(ctx)
	}
	return ctx
}

func (parkingSourceSwitch) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestActorLifecycleBoundVCScrubRejectsConcurrentSourceChange(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	vc, knowledge, persona := w7cContributor(t, f, f.member, f.space)
	var nextSource uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Replacement source','{}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "w7c-source-"+uuid.NewString(), f.admin).Scan(&nextSource))
	cfg := f.pool.Config().Copy()
	cfg.ConnConfig.Tracer = parkingSourceSwitch{change: func(ctx context.Context) {
		_, err := f.pool.Exec(ctx, `UPDATE agent SET knowledge_entity_id=$2 WHERE id=$1`, vc, nextSource)
		require.NoError(t, err)
	}}
	changed, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(changed.Close)
	store := postgres.NewStore(pgscope.New(changed), config.DefaultCorePolicy())
	require.ErrorIs(t, store.WithCreation(ctx, func(ctx context.Context, tx app.CreationTx) error {
		return tx.ScrubVirtualContributors(ctx, []uuid.UUID{vc}, &f.space)
	}), domain.ErrConflict)
	var kept bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT
  EXISTS(SELECT FROM agent WHERE id=$1 AND knowledge_entity_id=$4)
  AND EXISTS(SELECT FROM entity WHERE id=$2 AND entity_type='knowledge_base')
  AND EXISTS(SELECT FROM entity WHERE id=$3 AND entity_type='ai_persona')
  AND NOT EXISTS(SELECT FROM parked_actor WHERE id=$1)`, vc, knowledge, persona, nextSource).Scan(&kept))
	require.True(t, kept)
}
