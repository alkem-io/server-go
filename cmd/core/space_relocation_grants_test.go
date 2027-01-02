package main

import (
	"maps"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
)

// TestDeletedSpaceGrantsNothingBelowIt: once a deletion moves the
// space under the tombstones node, nobody holds any privilege on anything below it: not its former roles, not the
// platform roles, not a guest, not the authors of its content.
func TestDeletedSpaceGrantsNothingBelowIt(t *testing.T) {
	// Serial: sets the environment for the test.
	r := newRelocated(t)
	f, ctx, author := r.f, t.Context(), r.f.admin
	id := func(statement string, args ...any) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, statement, args...).Scan(&id), statement)
		return id
	}
	post := func(parent uuid.UUID, kind string, responses ...string) uuid.UUID {
		return id(`INSERT INTO post(id,content_kind,allowed_response_types,starts_on) VALUES(create_entity_with_profile('post',$1,NULL,$3,
 p_created_by=>$2),$3::authz_entity_kind,CASE $4::text WHEN 'text' THEN ARRAY['post'] ELSE '{}'::text[] END,CASE $3 WHEN 'event' THEN '2026-11-27'::date END) RETURNING id`,
			parent, author, kind, append(responses, "")[0])
	}
	// every content shape a creator rule names, and for the platform's closed-subspace rules a closed space below a space
	// template's body (a live subspace would block the deletion)
	template := id(`INSERT INTO template(id,kind) VALUES(create_entity_with_profile('template',$1,NULL,'Template',
 p_created_by=>$2),'space') RETURNING id`, r.space, author)
	subspace := func(parent uuid.UUID, policy string) uuid.UUID {
		return id(`SELECT create_space_graph($1,NULL,'Body',jsonb_build_object('allow_subspaces',true,'allow_callouts',true,
 'parent_rights_policy',$3::text),NULL,$2)`, parent, author, policy)
	}
	post(subspace(subspace(template, "inherit"), "closed"), "text")
	post(post(r.space, "text", "text"), "text")
	post(r.space, "event")
	post(post(r.space, "form", "form_response"), "form_response")
	post(post(r.space, "text", "link"), "link")
	post(r.space, "gallery")
	_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'draft')::authz_scalar
 WHERE entity_id=$1 AND fact_id='draft_filter'`, post(r.space, "text"))
	require.NoError(t, err)
	board := post(r.space, "task_board", "task")
	stage := id(`WITH s AS (INSERT INTO choice_set(attribute_type_id,owner_entity_id)
 SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id)
 INSERT INTO choice(choice_set_id,value,sort_order,created_by) SELECT id,'To Do',0,$2 FROM s RETURNING id`, board, author)
	id(`INSERT INTO post(id,content_kind,stage_id,sort_order) VALUES(create_entity_with_profile('post',$1,NULL,'Task',
 p_created_by=>$2),'task',$3,1) RETURNING id`, board, author, stage)

	// one row written by a member, so the creator rules are asked for an author who is not the space's administrator
	id(`INSERT INTO post(id,content_kind) VALUES(create_entity_with_profile('post',$1,NULL,'Member post',p_created_by=>$2),'text') RETURNING id`,
		r.space, r.actors["member"])

	var subtree []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(id) FROM entity_subtree($1)`, r.space).Scan(&subtree))
	// granted lists "type privilege" for every privilege the actor holds on the subtree
	granted := func(actor uuid.UUID) (held []string) {
		t.Helper()
		require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
			if err := pgscope.SetActorContext(ctx, tx, app.ActingIdentity{Requester: actor, Effective: actor}); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT e.entity_type::text||' '||v.privilege::text FROM public.authz_evaluate(ARRAY(
 SELECT ROW(t,p)::public.authz_demand FROM unnest($1::uuid[]) t CROSS JOIN unnest(enum_range(NULL::public.authz_privilege)) p),false) v
 JOIN entity e ON e.id=v.target WHERE v.allowed ORDER BY 1`, subtree)
			if err != nil {
				return err
			}
			held, err = pgx.CollectRows(rows, pgx.RowTo[string])
			return err
		}))
		return held
	}

	platform := granted(r.actors["platform"])
	for _, grant := range []string{"space READ", "space READ_META", "space TRANSFER_RESOURCE_OFFER", "post UPDATE_CALLOUT_PUBLISHER"} {
		require.Contains(t, platform, grant, "the platform roles hold it on the live space")
	}
	require.Contains(t, granted(author), "post READ", "the author reads what they wrote while the space lives")
	require.Contains(t, granted(r.actors["member"]), "post READ", "and so does the member")

	r.delete(t)
	var remaining int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity WHERE id=ANY($1)`, subtree).Scan(&remaining))
	require.Equal(t, len(subtree), remaining, "every entity of the subtree is still there, so an empty grant list is not an empty subtree")
	actors := maps.Clone(r.actors)
	actors["author"] = author
	actors["every platform role"] = id(`WITH u AS (SELECT (create_user_graph($1,$1||'@test.invalid','Every','Role',$1)->>'user_id')::uuid id)
 INSERT INTO credential(actor_id,resource_id,role) SELECT DISTINCT u.id,platform_id(),a.role FROM u
 CROSS JOIN credential_allowed_role a WHERE a.resource_type='platform' RETURNING actor_id`, "relocated-every-role")
	actors["guest"] = id(`SELECT create_guest_graph('Relocated guest',$1,now()+interval '1 hour')`, "relocated-guest-"+uuid.NewString())
	for name, actor := range actors {
		assert.Empty(t, granted(actor), "%s still holds these below the tombstones node", name)
	}
}
