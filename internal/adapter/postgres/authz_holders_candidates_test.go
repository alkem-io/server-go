package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/entity"
)

// authz_holders with candidates answers for those actors only, each acting as itself (its own audiences, no mask): the
// set is bounded, so the classes refused without candidates (audience, identity, forward credential step) are
// answered; an unknown or non-live candidate is absent; an empty list holds nothing. The notification worker asks each
// recipient's READ this way. An unknown target answers nobody; a non-actor candidate never
// enters; matches select grants by their head criterion, whose required criteria are decided as usual.
func TestHoldersCandidatesAreEachActorAsItself(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	w := newHolderWitness(t, ctx)
	setup, err := w.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = setup.Rollback(context.Background()) })
	var space uuid.UUID
	require.NoError(t, setup.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Public space',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "public-"+uuid.NewString(), w.owner).Scan(&space))
	require.NoError(t, setup.Commit(ctx))
	unknown := uuid.Must(uuid.NewV7())
	candidates := []uuid.UUID{w.owner, w.admin, w.other, unknown}
	asked := func(target uuid.UUID, privileges, classes string, of []uuid.UUID) map[holderPair]bool {
		tx := w.bound(t, ctx, w.pool)
		defer func() { _ = tx.Rollback(context.Background()) }()
		rows, err := tx.Query(ctx, `SELECT actor,privilege::text FROM public.authz_holders(ARRAY[$1::uuid],`+privileges+`,`+classes+
			`::public.authz_subject_match[],$2)`, target, of)
		require.NoError(t, err)
		defer rows.Close()
		out := map[holderPair]bool{}
		for rows.Next() {
			var p holderPair
			require.NoError(t, rows.Scan(&p.actor, &p.privilege))
			require.False(t, out[p], "a pair is returned once")
			out[p] = true
		}
		require.NoError(t, rows.Err())
		return out
	}
	itselfOf := func(target uuid.UUID, privileges string, of []uuid.UUID) map[holderPair]bool {
		rows, err := w.pool.Query(ctx, `SELECT s.actor,r.privilege::text FROM unnest($2::uuid[]) c(id)
 CROSS JOIN LATERAL public.authz_subject_row(c.id) s
 CROSS JOIN LATERAL public.authz_native_check(s,ARRAY(SELECT ROW($1::uuid,p)::public.authz_demand FROM unnest(`+privileges+`) p),false) r
 WHERE s.live AND r.allowed`, target, of)
		require.NoError(t, err)
		defer rows.Close()
		out := map[holderPair]bool{}
		for rows.Next() {
			var p holderPair
			require.NoError(t, rows.Scan(&p.actor, &p.privilege))
			out[p] = true
		}
		require.NoError(t, rows.Err())
		return out
	}
	itself := func(target uuid.UUID, privileges string) map[holderPair]bool {
		return itselfOf(target, privileges, candidates)
	}
	// held class: the candidates' share of the unrestricted answer, the same as their own verdicts
	all, mine := w.holders(t, ctx, w.bound(t, ctx, w.pool)), asked(w.target, holderPrivileges, `'{held}'`, candidates)
	for p := range all {
		require.Equal(t, p.actor == w.owner || p.actor == w.admin || p.actor == w.other, mine[p], p)
	}
	require.Equal(t, itself(w.target, holderPrivileges), mine)
	require.True(t, mine[holderPair{w.owner, "UPDATE"}])
	// audience and identity classes on a public space: refused without candidates, answered per candidate with them
	read := `'{READ}'::public.authz_privilege[]`
	public := asked(space, read, `'{held,identity,audience}'`, candidates)
	require.Equal(t, itself(space, read), public)
	require.True(t, public[holderPair{w.other, "READ"}], "a public space is read by an unrelated user")
	require.False(t, public[holderPair{unknown, "READ"}], "an unknown candidate is absent")
	require.Empty(t, asked(space, read, `'{held,identity,audience}'`, []uuid.UUID{}))
	// an unknown target answers nobody, as the three-argument form does (a deleted target is nobody)
	require.Empty(t, asked(uuid.Must(uuid.NewV7()), read, `'{held,identity,audience}'`, candidates))
	var category uuid.UUID
	require.NoError(t, w.pool.QueryRow(ctx, `SELECT g.target_id FROM grant_rule g JOIN criterion c ON c.id=g.criterion
 JOIN criterion_requirement r ON r.criterion=c.id JOIN criterion s ON s.id=r.required
 WHERE g.privilege='CREATE' AND g.target_id IS NOT NULL AND c.audience='registered' AND s.relation='support'
  AND s.subject_match='held' ORDER BY g.target_id LIMIT 1`).Scan(&category))
	// a non-actor candidate (the platform, a forum category) never enters the answer: no row, no error;
	// a space is an actor type, so a public space reads itself
	require.Empty(t, asked(space, read, `'{held,identity,audience}'`, []uuid.UUID{entity.PlatformID, category}))
	require.True(t, asked(space, read, `'{held,identity,audience}'`, []uuid.UUID{space})[holderPair{space, "READ"}],
		"a space is an actor and reads a public space")
	// matches select a grant by its head criterion's class; its required criteria are decided as usual:
	// the seeded forum categories' registered CREATE requires held platform support
	grant, err := w.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = grant.Rollback(context.Background()) })
	_, err = grant.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = grant.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type)
 VALUES ($1,platform_id(),'support','user','platform')`, w.other)
	require.NoError(t, err)
	require.NoError(t, grant.Commit(ctx))
	create := `'{CREATE}'::public.authz_privilege[]`
	pair := []uuid.UUID{w.other, w.admin} // a registered supporter and a registered user without support
	premise := itselfOf(category, create, pair)
	require.True(t, premise[holderPair{w.other, "CREATE"}], "the supporter creates on the category (premise)")
	require.False(t, premise[holderPair{w.admin, "CREATE"}], "a registered user without support does not (premise)")
	byAudience := asked(category, create, `'{audience}'`, pair)
	require.Equal(t, premise, byAudience, "the audience-headed grant keeps its held prerequisite")
	require.Equal(t, asked(category, create, `'{held,identity,audience}'`, pair), byAudience)
}
