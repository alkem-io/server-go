package postgres_test

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The page statement's can operands (source the captured object,
// destination its furthest space, comments its child room of kind comments) and SpaceCan.saveAsTemplate:
// the seeded row's gate (source UPDATE, destination CREATE) and, beside it, the source
// space's space-flag-save-as-template entitlement and a live (non-authoring) source, and PostCan.saveAsTemplate by the
// same facts for a post listed under its space. The witness reads the statement through the store. PostCan.comment's seeded rule is Post-context and no listed row is
// a post, so its operand is witnessed by a test-only Space-context rule (comments, CREATE_MESSAGE).
func TestReadSubtreePageCanOperandsAndTemplateCapture(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	owner := testkit.RegistryDatabase(t)
	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	var creator, account, member uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'Capture','Creator','Capture creator') g) x`, uuid.NewString()+"@example.test").Scan(&creator, &account))
	require.NoError(t, tx.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Capture','Member','Capture member')->>'user_id')::uuid`,
		uuid.NewString()+"@example.test").Scan(&member))
	space := func(parent *uuid.UUID) (id uuid.UUID) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(COALESCE($1,platform_id()),$2,'Capture',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 CASE WHEN $1::uuid IS NULL THEN $3::uuid END,$4)`, parent, "capture-"+uuid.NewString(), account, creator).Scan(&id))
		return id
	}
	entitled, unentitled := space(nil), space(nil)
	sub := space(&entitled) // source the subspace, destination its furthest space
	var room, body uuid.UUID
	// a template body space under the entitled space: an authoring (non-live) source
	require.NoError(t, tx.QueryRow(ctx, `WITH tpl AS (INSERT INTO template(id,kind)
 VALUES(create_entity_with_profile('template',$1,NULL,'Capture template',p_created_by=>$2),'space') RETURNING id)
 SELECT create_space_graph(tpl.id,$3,'Capture body',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false}',
 NULL,$2) FROM tpl`, entitled, creator, "capture-"+uuid.NewString()).Scan(&body))
	posts := map[uuid.UUID]uuid.UUID{} // a post in each owner: its row answers PostCan.saveAsTemplate by the same facts
	for _, owner := range []uuid.UUID{entitled, unentitled, body} {
		var post uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Capture post',NULL,NULL,$2),'text') RETURNING id`, owner, creator).Scan(&post))
		posts[owner] = post
	}
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Comments',p_created_by=>$2),'comments') RETURNING id`, entitled, creator).Scan(&room))
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, member, entitled)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE entity_type_config SET read_can_rules=read_can_rules||
 '(,comment,,"{""(comments,CREATE_MESSAGE)""}","{Node,Space}")'::public.authz_read_can_rule WHERE entity_type='space'`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	// the entitled space's plan carries the save-as-template flag; a plan write takes the account's plan fence
	plans, err := owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plans.Rollback(context.WithoutCancel(ctx)) })
	var plan uuid.UUID
	require.NoError(t, plans.QueryRow(ctx, `INSERT INTO license_plan(name,scope) VALUES($1,'space') RETURNING id`, "capture-"+uuid.NewString()).Scan(&plan))
	_, err = plans.Exec(ctx, `INSERT INTO plan_entitlement(plan_id,entitlement) VALUES($1,'space-flag-save-as-template')`, plan)
	require.NoError(t, err)
	_, err = plans.Exec(ctx, `INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES($1,$2)`, plan, entitled)
	require.NoError(t, err)
	require.NoError(t, plans.Commit(ctx))
	_, err = owner.Exec(ctx, "ANALYZE entity_fact")
	require.NoError(t, err)
	store := postgres.NewStore(pgscope.New(owner), deploymentconfig.DefaultCorePolicy())
	flag := func(actor app.ActorContext, id uuid.UUID, name string) (allowed, known bool) {
		bounded, cancel := context.WithTimeout(app.WithActor(ctx, actor), 10*time.Second)
		defer cancel()
		listing, err := store.ReadSubtreePage(bounded, app.SubtreeQuery{Root: id, IncludeRoot: true, RequireRoot: true,
			Selection: app.SpaceSelection{Fields: []string{}, Can: []string{name}}}, nil, nil, 1)
		require.NoError(t, err)
		require.Contains(t, listing.Headers, id)
		require.Nil(t, listing.Headers[id].Status, "a can-only selection need not read root visibility for the face")
		allowed, known = listing.Headers[id].Details.ReadFieldVerdicts["can."+name]
		return allowed, known
	}
	f1 := func(actor app.ActorContext, target uuid.UUID, privilege string) (allowed bool) {
		require.NoError(t, pgscope.New(owner).Read(app.WithActor(ctx, actor), time.Minute, pgx.TxOptions{}, func(ctx context.Context, view *pgscope.View) error {
			return view.QueryRow(ctx, `SELECT COALESCE(bool_or(v.allowed),false)
 FROM public.authz_evaluate(ARRAY[ROW($1::uuid,$2::public.authz_privilege)::public.authz_demand]) v`, target, privilege).Scan(&allowed)
		}))
		return allowed
	}
	holder, visitor := app.ActorContext{Requester: creator, Effective: creator}, app.ActorContext{Anonymous: true}
	for _, c := range []struct {
		name                string
		actor               app.ActorContext
		source, destination uuid.UUID
		gated, want         bool
	}{
		{"a holder with the entitlement", holder, entitled, entitled, true, true},
		{"a non-holder", visitor, entitled, entitled, false, false},
		{"a holder without the entitlement", holder, unentitled, unentitled, true, false},
		{"a holder on a non-live (template body) source", holder, body, entitled, true, false},
		{"a subspace: source the subspace, destination the top space", holder, sub, entitled, true, true},
	} {
		gated := f1(c.actor, c.source, "UPDATE") && f1(c.actor, c.destination, "CREATE")
		require.Equal(t, c.gated, gated, "%s: the row's own gate per F1", c.name)
		allowed, known := flag(c.actor, c.source, "saveAsTemplate")
		require.True(t, known, c.name)
		require.Equal(t, c.want, allowed, c.name)
	}
	// PostCan.saveAsTemplate: each post listed under its space carries the facts
	// of its containing space, read once per space, and its own liveness; the gate is the post's own row
	postFlag := func(actor app.ActorContext, owner uuid.UUID) (allowed, known bool) {
		bounded, cancel := context.WithTimeout(app.WithActor(ctx, actor), 10*time.Second)
		defer cancel()
		listing, err := store.ReadSubtreePage(bounded, app.SubtreeQuery{Root: owner, IncludeRoot: true, RequireRoot: true, MaxDepth: 1,
			Types: []string{"space", "post"}, Selection: app.SpaceSelection{Fields: []string{}, Can: []string{"saveAsTemplate"}}}, nil, nil, 10)
		require.NoError(t, err)
		require.Contains(t, listing.Headers, posts[owner])
		allowed, known = listing.Headers[posts[owner]].Details.ReadFieldVerdicts["can.saveAsTemplate"]
		return allowed, known
	}
	for _, c := range []struct {
		name  string
		actor app.ActorContext
		owner uuid.UUID
		want  bool
	}{
		{"a post of an entitled space", holder, entitled, true},
		{"a post of an unentitled space", holder, unentitled, false},
		{"a post of a template body (non-live)", holder, body, false},
	} {
		gated := f1(c.actor, posts[c.owner], "UPDATE") && f1(c.actor, c.owner, "CREATE")
		require.True(t, gated, "%s: the holder passes the post's own gate", c.name)
		allowed, known := postFlag(c.actor, c.owner)
		require.True(t, known, c.name)
		require.Equal(t, c.want, allowed, c.name)
	}
	// comments: F1's verdict on the child room, a known false without one
	commented := map[bool]int{}
	for name, actor := range map[string]app.ActorContext{"creator": holder, "member": {Requester: member, Effective: member}, "visitor": visitor} {
		allowed, known := flag(actor, entitled, "comment")
		require.True(t, known, "%s: the comments operand is decided", name)
		require.Equal(t, f1(actor, room, "CREATE_MESSAGE"), allowed, "%s: the flag is F1's verdict on the comments room", name)
		commented[allowed]++
		allowed, known = flag(actor, unentitled, "comment")
		require.True(t, known, "%s: an owner without a comments room is decided too", name)
		require.False(t, allowed, "%s: no comments room answers false", name)
	}
	require.Positive(t, commented[true], "a comments room holder answers true")
	require.Positive(t, commented[false], "a non-holder answers false")
	// The page's ancestry gives the containing space for the five posts and the root's own template check.
	for range 4 {
		_, err := owner.Exec(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Capture post',NULL,NULL,$2),'text')`, entitled, creator)
		require.NoError(t, err)
	}
	calls := func(can []string) (n int64) {
		require.NoError(t, pgscope.New(owner).Read(app.WithActor(ctx, holder), time.Minute, pgx.TxOptions{}, func(ctx context.Context, view *pgscope.View) error {
			count := `SELECT COALESCE(sum(calls),0)::bigint FROM pg_stat_xact_user_functions WHERE funcname='entity_space'`
			var before int64
			if _, err := view.Exec(ctx, `SET LOCAL track_functions='all'`); err != nil {
				return err
			}
			if err := view.QueryRow(ctx, count).Scan(&before); err != nil {
				return err
			}
			listing, err := store.BindView(view).ReadSubtreePage(ctx, app.SubtreeQuery{Root: entitled, IncludeRoot: true, RequireRoot: true, MaxDepth: 1,
				Types: []string{"space", "post"}, Selection: app.SpaceSelection{Fields: []string{}, Can: can}}, nil, nil, 10)
			if err != nil {
				return err
			}
			listed := 0
			for _, id := range listing.Rows {
				if listing.Headers[id].Type == "post" {
					listed++
				}
			}
			require.Equal(t, 5, listed, "the page lists the five posts")
			if err := view.QueryRow(ctx, count).Scan(&n); err != nil {
				return err
			}
			n -= before
			return nil
		}))
		return n
	}
	require.Zero(t, calls([]string{}), "no saveAsTemplate, no containing space")
	require.Zero(t, calls([]string{"saveAsTemplate"}), "the page's ancestry supplies the containing space")
}

// The page statement reads every entity, credential and reference a row names by its key, never a table whole: at the
// acceptance copy's scale (56,541 entities, 13,881 credentials, where
// refs and parent_type hashed a full entity scan, and lead a full credential scan once the credentials are there) its
// generic plan, the plan the core serves (plan_cache_mode force_generic_plan), holds no sequential scan of entity,
// credential or entity_reference, so a one-space read stays bounded by its space and chain.
// The statement is the shipped text sqlc generated; the padding rows are planted with triggers off in this
// test's own database.
func TestReadSubtreePageGenericPlanReadsEntitiesByKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	owner := testkit.RegistryDatabase(t)
	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	for _, step := range []string{`SET LOCAL session_replication_role=replica`,
		`INSERT INTO entity(id,entity_type,parent_id,handle,created_by) SELECT uuidv7(),'post',platform_id(),'scale-'||g,platform_id()
 FROM generate_series(1,56541) g`,
		`WITH p AS (SELECT id,row_number() OVER (ORDER BY id) n FROM entity WHERE handle LIKE 'scale-%')
 INSERT INTO credential(id,actor_id,resource_id,role,created_at,actor_type,resource_type)
 SELECT uuidv7(),a.id,r.id,'member',now(),'user','space' FROM p a JOIN p r ON r.n=(a.n*7)%2400+1 WHERE a.n<=13881`,
		`WITH p AS (SELECT id,row_number() OVER (ORDER BY id) n FROM entity WHERE handle LIKE 'scale-%')
 INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order,created_at)
 SELECT a.id,r.id,'host',0,now() FROM p a JOIN p r ON r.n=(a.n*13)%56000+1 WHERE a.n<=30000`} {
		_, err = tx.Exec(ctx, step)
		require.NoError(t, err, step)
	}
	require.NoError(t, tx.Commit(ctx))
	_, err = owner.Exec(ctx, `ANALYZE entity,credential,entity_reference`)
	require.NoError(t, err)
	conn, err := owner.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	// a raw simple query: the statement's $n parameters stay unbound, as EXPLAIN (GENERIC_PLAN) plans them
	results, err := conn.Conn().PgConn().Exec(ctx, "SET plan_cache_mode=force_generic_plan; EXPLAIN (GENERIC_PLAN, COSTS OFF) "+sqlc.ReadSubtreePage).ReadAll()
	require.NoError(t, err)
	require.Len(t, results, 2)
	plan := results[1].Rows
	require.Greater(t, len(plan), 100, "the whole statement's plan")
	var text strings.Builder
	for _, line := range plan {
		require.NotRegexp(t, `Seq Scan on (entity|credential|entity_reference)\b`, string(line[0]), "a row read by its key is an index probe")
		text.Write(line[0])
		text.WriteByte('\n')
	}
	_, participation, found := strings.Cut(text.String(), "  CTE participation\n")
	require.True(t, found, "the shared plan contains the recent participation read")
	participation, _, _ = strings.Cut(participation, "\n  CTE ")
	recent := regexp.MustCompile(`CASE WHEN (\$[0-9]+)::boolean THEN '-infinity'`).FindStringSubmatch(sqlc.ReadSubtreePage)
	require.Len(t, recent, 2, "the participation date bound identifies the recent parameter")
	_, underFilter, found := strings.Cut(participation, "One-Time Filter: "+recent[1]+"\n")
	require.True(t, found, "participation is gated by the recent parameter")
	require.Regexp(t, `Scan (?:using \S+ )?on activity_default\b`, underFilter, "the gate precedes the default partition scan")
}

// A page space's activity score counts its events over the platform policy's 7-day window, and reads only the
// activity partitions that window reaches: the acceptance copy's monthly partitions were each read whole or by scope
// for a score the window had already bounded (V2DashboardHostedResources). Under the
// generic plan the core serves, the policy row's window prunes the partitions while executing: an old month stays
// unread in the statement's own transaction counters, the window's month is read, and the score counts its events.
func TestReadSubtreePageActivityScoreReadsOnlyTheWindowPartitions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	owner := testkit.RegistryDatabase(t)
	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	var creator, account, space uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'Window','Creator','Window creator') g) x`, uuid.NewString()+"@example.test").Scan(&creator, &account))
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Window',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 $2,$3)`, "window-"+uuid.NewString(), account, creator).Scan(&space))
	for _, step := range []string{
		`CREATE TABLE activity_witness_old PARTITION OF activity FOR VALUES FROM (now()-interval '400 days') TO (now()-interval '30 days')`,
		`CREATE TABLE activity_witness_window PARTITION OF activity FOR VALUES FROM (now()-interval '30 days') TO (now()+interval '30 days')`,
		`INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,created_at)
 SELECT 'callout-published',$2,$1,$1,$1,now()-interval '1 day' FROM generate_series(1,3)`,
		`INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,created_at)
 SELECT 'callout-published',$2,$1,$1,$1,now()-interval '200 days' FROM generate_series(1,4)`,
	} {
		var args []any
		if strings.Contains(step, "$1") {
			args = []any{space, creator}
		}
		_, err = tx.Exec(ctx, step, args...)
		require.NoError(t, err, step)
	}
	require.NoError(t, tx.Commit(ctx))
	read, err := owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = read.Rollback(context.WithoutCancel(ctx)) })
	_, err = read.Exec(ctx, `SELECT set_config('plan_cache_mode','force_generic_plan',true),set_config('app.requester',$1,true),
 set_config('app.actor',$1,true)`, creator.String())
	require.NoError(t, err)
	// the backend's pending counters may still hold the setup's scans: the read is measured as its own difference
	scans := func(partition string) (n int64) {
		require.NoError(t, read.QueryRow(ctx, `SELECT COALESCE(sum(seq_scan+COALESCE(idx_scan,0)),0)::bigint FROM pg_stat_xact_user_tables
 WHERE relname=$1`, partition).Scan(&n))
		return n
	}
	old, window := scans("activity_witness_old"), scans("activity_witness_window")
	rows, err := sqlc.New(read).ReadSubtreePage(ctx, sqlc.ReadSubtreePageParams{Root: &space, RequireRoot: true, IncludeRoot: true,
		First: 1, Fields: []string{"activityScore"}})
	require.NoError(t, err)
	var scored []int64
	for _, row := range rows {
		if row.ID != nil && *row.ID == space && row.ActivityScore != nil {
			scored = append(scored, *row.ActivityScore)
		}
	}
	require.Equal(t, []int64{3}, scored, "the window's events only")
	require.Greater(t, scans("activity_witness_window"), window, "the window's partition is read")
	require.Equal(t, old, scans("activity_witness_old"), "a partition outside the window is never read")
}

// Space.lastActivityAt reads windows back from the current month and its first round stops at the first window holding a
// space's counted events: under the generic plan the core serves, a space active this month never reads an older month, a
// quiet space stops at its event's window, and a space without events reads each month once. Like the feed, it answers
// only an event whose subject the reader may READ: a round whose candidates are all unreadable names their subjects and
// the bound below them, and the next round reads on from that bound without them, never again above it, gathering twice
// the candidates of the round before. The page statement only decides the field's own read label and reads no activity
// for it; the score is counted only when activityScore is selected.
func TestReadLastVisibleActivityWalksBackToTheReadableEvent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	owner := testkit.RegistryDatabase(t)
	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	user := func(name string) (id, account uuid.UUID) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'Last',$2,$2) g) x`, uuid.NewString()+"@example.test", name).Scan(&id, &account))
		return id, account
	}
	space := func(account, creator uuid.UUID, rights string) (id uuid.UUID) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Last',
 jsonb_build_object('allow_subspaces',false,'allow_callouts',false,'inherit_membership',false,'subspace_invites',false,
  'parent_rights_policy',$4::text,'allow_platform_support_as_admin',false,'visibility','active'),$2,$3)`,
			"last-"+uuid.NewString(), account, creator, rights).Scan(&id))
		return id
	}
	creator, account := user("Creator")
	stranger, strangerAccount := user("Stranger")
	active, quiet, never, screened := space(account, creator, "inherit"), space(account, creator, "inherit"),
		space(account, creator, "inherit"), space(account, creator, "inherit")
	crowded := space(account, creator, "inherit")
	hidden := space(strangerAccount, stranger, "closed") // a subject the creator may not READ
	for _, step := range []string{
		`CREATE TABLE activity_witness_current PARTITION OF activity FOR VALUES FROM (date_trunc('month',now())-interval '1 month') TO (date_trunc('month',now())+interval '2 months')`,
		`CREATE TABLE activity_witness_recent PARTITION OF activity FOR VALUES FROM (date_trunc('month',now())-interval '3 months') TO (date_trunc('month',now())-interval '1 month')`,
		`CREATE TABLE activity_witness_old PARTITION OF activity FOR VALUES FROM (date_trunc('month',now())-interval '24 months') TO (date_trunc('month',now())-interval '3 months')`,
	} {
		_, err = tx.Exec(ctx, step)
		require.NoError(t, err, step)
	}
	event := func(scope, subject uuid.UUID, kind, at string) (created time.Time) {
		require.NoError(t, tx.QueryRow(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,created_at)
 VALUES($3,$4,$2,$1,$1,`+at+`) RETURNING created_at`, scope, subject, kind, creator).Scan(&created))
		return created
	}
	activeAt := event(active, active, "callout-published", "now()")
	event(active, active, "callout-published", "date_trunc('month',now())-interval '1 year'")
	quietAt := event(quiet, quiet, "callout-published", "date_trunc('month',now())-interval '2 months'+interval '1 day'")
	event(quiet, quiet, "whiteboard-content-modified", "now()") // excluded by the platform policy
	screenedAt := event(screened, screened, "callout-published", "date_trunc('month',now())-interval '1 year'")
	hiddenAt := make([]time.Time, 0, 9) // newer events on content the creator may not open, more than one round's candidates
	for hours := range cap(hiddenAt) {
		hiddenAt = append(hiddenAt, event(screened, hidden, "callout-published",
			fmt.Sprintf("date_trunc('month',now())-interval '2 months'+interval '%d hours'", hours+1)))
	}
	// 50 newer events, each on its own post in the stranger's closed space: more than the first two rounds take (8 + 16)
	crowdedAt := event(crowded, crowded, "callout-published", "date_trunc('month',now())-interval '1 year'")
	_, err = tx.Exec(ctx, `WITH posts AS (SELECT n,create_entity_with_profile('post',$2,NULL,'Hidden',NULL,NULL,$3) AS id FROM generate_series(1,50) n),
 typed AS (INSERT INTO post(id,content_kind) SELECT id,'text' FROM posts)
 INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,created_at) SELECT 'post-created',$3,p.id,$1,$1,now()-p.n*interval '1 minute' FROM posts p`,
		crowded, hidden, stranger)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	// the candidates meet the readable subjects in one hash join on the subject, not an array search for each candidate
	explainConn, err := owner.Acquire(ctx)
	require.NoError(t, err)
	explained, err := explainConn.Conn().PgConn().Exec(ctx,
		"SET plan_cache_mode=force_generic_plan; EXPLAIN (GENERIC_PLAN, COSTS OFF) "+sqlc.ReadLastVisibleActivity).ReadAll()
	explainConn.Release()
	require.NoError(t, err)
	require.Len(t, explained, 2)
	var shape strings.Builder
	for _, line := range explained[1].Rows {
		shape.Write(line[0])
		shape.WriteByte('\n')
	}
	require.Regexp(t, `Hash Left Join\n\s+Hash Cond: \(c\.subject_id = r\.id\)`, shape.String())
	require.Contains(t, shape.String(), "CTE Scan on readable r")

	read, err := owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = read.Rollback(context.WithoutCancel(ctx)) })
	_, err = read.Exec(ctx, `SELECT set_config('plan_cache_mode','force_generic_plan',true),set_config('app.requester',$1,true),
 set_config('app.actor',$1,true)`, creator.String())
	require.NoError(t, err)
	partitions := []string{"activity_witness_current", "activity_witness_recent", "activity_witness_old"}
	scans := func() map[string]int64 {
		counts := map[string]int64{}
		for _, partition := range partitions {
			var n int64
			require.NoError(t, read.QueryRow(ctx, `SELECT COALESCE(sum(seq_scan+COALESCE(idx_scan,0)),0)::bigint FROM pg_stat_xact_user_tables
 WHERE relname=$1`, partition).Scan(&n))
			counts[partition] = n
		}
		return counts
	}
	partitionsRead := func(before map[string]int64) map[string]bool {
		after, read := scans(), map[string]bool{}
		for _, partition := range partitions {
			read[partition] = after[partition] > before[partition]
		}
		return read
	}
	lastActivity := func(space uuid.UUID, take int32, bound []time.Time, unreadable ...uuid.UUID) (sqlc.ReadLastVisibleActivityRow, map[string]bool) {
		before := scans()
		rows, err := sqlc.New(read).ReadLastVisibleActivity(ctx, sqlc.ReadLastVisibleActivityParams{Spaces: []uuid.UUID{space},
			Before: bound, Unreadable: unreadable, Take: take})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		return rows[0], partitionsRead(before)
	}
	row, read1 := lastActivity(active, 8, nil)
	require.True(t, row.Found)
	require.True(t, activeAt.Equal(row.LastActivityAt))
	require.Equal(t, map[string]bool{"activity_witness_current": true, "activity_witness_recent": false, "activity_witness_old": false},
		read1, "a space active this month reads only this month")
	row, read1 = lastActivity(quiet, 8, nil)
	require.True(t, row.Found)
	require.True(t, quietAt.Equal(row.LastActivityAt), "the excluded newer event is skipped")
	require.Equal(t, map[string]bool{"activity_witness_current": true, "activity_witness_recent": true, "activity_witness_old": false},
		read1, "a quiet space stops at its event's window")
	row, read1 = lastActivity(never, 8, nil)
	require.False(t, row.Found)
	require.Empty(t, row.Unreadable, "nothing to ask again")
	require.False(t, row.More, "the walk read every month")
	require.Equal(t, map[string]bool{"activity_witness_current": true, "activity_witness_recent": true, "activity_witness_old": true},
		read1, "a space without events reads each month once")
	row, read1 = lastActivity(screened, 8, nil)
	require.False(t, row.Found, "the newest candidates are all on content the reader may not open")
	require.Equal(t, []uuid.UUID{hidden}, row.Unreadable)
	require.True(t, row.More, "eight candidates, so older events may remain")
	require.True(t, hiddenAt[1].Add(time.Microsecond).Equal(row.ResumeBefore), "the bound takes in the oldest candidate")
	require.Equal(t, map[string]bool{"activity_witness_current": true, "activity_witness_recent": true, "activity_witness_old": false},
		read1, "the first round stops at the unreadable candidates' window")
	row, read1 = lastActivity(screened, 16, []time.Time{row.ResumeBefore}, row.Unreadable...)
	require.True(t, row.Found, "below the bound and without them the walk reaches the readable event")
	require.True(t, screenedAt.Equal(row.LastActivityAt))
	require.Equal(t, map[string]bool{"activity_witness_current": false, "activity_witness_recent": true, "activity_witness_old": true},
		read1, "the next round reads on from the bound, not again from now")
	// the rounds as the core runs them, each gathering twice the candidates of the one before: E=50 unreadable subjects in
	// front take three, within 1+log2(E/8+1)
	var unreadable []uuid.UUID
	var bound []time.Time
	rounds := 0
	for take := int32(8); rounds < 10; take *= 2 {
		rounds++
		row, _ = lastActivity(crowded, take, bound, unreadable...)
		if row.Found {
			break
		}
		require.True(t, row.More, "round %d", rounds)
		require.Len(t, row.Unreadable, int(take), "round %d gathers its take across windows", rounds)
		unreadable, bound = append(unreadable, row.Unreadable...), []time.Time{row.ResumeBefore}
	}
	require.True(t, row.Found, "the walk reaches the readable event")
	require.Equal(t, 3, rounds)
	require.LessOrEqual(t, float64(rounds), 1+math.Log2(50.0/8+1))
	require.True(t, crowdedAt.Equal(row.LastActivityAt))

	page := func(space uuid.UUID, fields ...string) (sqlc.ReadSubtreePageRow, map[string]bool) {
		before := scans()
		rows, err := sqlc.New(read).ReadSubtreePage(ctx, sqlc.ReadSubtreePageParams{Root: &space, RequireRoot: true, IncludeRoot: true,
			First: 1, Fields: fields})
		require.NoError(t, err)
		for _, row := range rows {
			if row.ID != nil && *row.ID == space {
				return row, partitionsRead(before)
			}
		}
		t.Fatalf("no row for %s", space)
		return sqlc.ReadSubtreePageRow{}, nil
	}
	face, read2 := page(quiet, "lastActivityAt")
	require.Contains(t, face.AllowedFields, "lastActivityAt", "the page decides the field's own label")
	require.Nil(t, face.ActivityScore, "and counts no score")
	require.Equal(t, map[string]bool{"activity_witness_current": false, "activity_witness_recent": false, "activity_witness_old": false},
		read2, "the page reads no activity for it")
	face, read2 = page(quiet, "activityScore")
	require.NotNil(t, face.ActivityScore)
	require.Equal(t, map[string]bool{"activity_witness_current": true, "activity_witness_recent": false, "activity_witness_old": false},
		read2, "the score alone reads its seven days only")
	_, read2 = page(active, "handle")
	require.Equal(t, map[string]bool{"activity_witness_current": false, "activity_witness_recent": false, "activity_witness_old": false},
		read2, "an unselected field reads no activity")
}
