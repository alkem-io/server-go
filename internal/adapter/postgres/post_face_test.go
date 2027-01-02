package postgres

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestStatementPrefixClassifiesQueriesWithoutAllocating(t *testing.T) {
	// Serial: testing.AllocsPerRun refuses to run during a parallel test.
	for _, sample := range []struct {
		statement string
		name      string
		control   bool
	}{
		{sqlc.ReadSubtreePage, "ReadSubtreePage", false},
		{sqlc.ReadPostFace, "ReadPostFace", false},
		{"\t--  name:\u2002SpaceBody :one\nSELECT 1", "SpaceBody", false},
		{"\n begin read only", "raw SQL", true},
		{"COMMIT;", "raw SQL", true},
		{" Rollback;", "raw SQL", true},
		{"SELECT 'commit'", "raw SQL", false},
		{"", "raw SQL", false},
	} {
		var name string
		var control bool
		require.Zero(t, testing.AllocsPerRun(20, func() {
			name = pgscope.StatementName(sample.statement)
			control = IsTransactionControl(sample.statement)
		}))
		require.Equal(t, sample.name, name)
		require.Equal(t, sample.control, control)
	}
}

// sharedStatementPlanNodes is the shared page statement's generic plan node count on the padded copy below, as the base
// plans it: the fixed per-request cost F follows it, capped,
// and the Post face adds no node to it.
// 950: the profile visuals read the profile's own slots (file references contract (a)), one unnest over the asked images
// instead of role-keyed rows naming the file's owner.
// 941: the stop-at boundary in the walk (the batch function's plan, its duplicate cursor and visit-cap checks gone);
// the statement's stopAt pass-through adds no node (941 before and after).
// 942: a reference row's allowed_fields mask (its page-only fields never answer a manufactured empty) adds one node.
// 953: a reference row's selected can flags take its declared read_can_rules (type_rule and operand range over the
// non-actor reference rows beside the page rows) adds eleven.
// 1000: ReadMeta - a requested row's raw meta in one hierarchical object (its profile and its extension
// values by carrier under the model's names, folded by path) and its meta leaves' tier demands adds forty-seven; the
// description and location arms are gone.
// stage_set moved to the keyed ReadSpaceStages side read; plan 1000 → 987.
// 801: one F2 call replaces the inline recursive refills. F2 keeps the bounded walk inside the function.
// 809: selected meta carriers, one stored profile per face, declaration-gated typed links, and keyed tag lookups.
// On the 2,399-space Explorer fixture, page two reads 1,763 choices by primary key and no tag choice-set scan.
// 813: share the materialized face set and use its complement for identity-only rows. Profile and space reads stay keyed.
// 814: the optional public filter adds one keyed privacy fact lookup to the space-list candidate arm.
// 831: share the keyed child projection between a single parent scope and the batched membership scopes.
// 835: share parent admission across direct and expanded membership lists.
// 834: a keyed profile lookup for alphabetical child scopes avoids scanning profiles outside those scopes.
// 838: gate separately stored metadata once per selected face kind before scanning faces.
// 894 on the collector: board columns reuse the declared choice projection, and a selected template body shares the page's verdicts.
// Without a child or body selection, collection_child and template_child each emit zero rows, all six keyed scans
// have Actual Loops=0, and per-relation emitted rows equal the base. Fresh serving-role prepare+plan p95 was
// 56.969 ms base and 61.585 ms head over 24 pairs, or 370 ms at the estimated 6x Pi factor.
// The Explorer H replay had identical response bytes. First-500 paired Execute medians rose 3.808 ms
// for member and 2.689 ms for admin, within 9.095/9.860 ms same-base noise. First-1 Execute also stayed within
// noise (48 pairs per case).
// 932: the editable-account picker and declared role and FK references share the page's verdicts.
// 985: selected board children and template bodies share the keyed Post rows.
// Explorer H (48 samples per arm, pinned CPU sets): omitted account, Post, and
// structural child probes read zero rows and buffers. The member/admin first-500 wall p95s were 132.8→100.0
// and 97.3→106.2 ms, and Execute p95s 99.2→87.2 and 95.3→111.9 ms. First-1 wall p95s were 15.0→13.6
// and 14.7→14.3 ms. Fresh prepare+plan p95s at first 500 were 60.6→60.5 and 61.5→97.1 ms; the admin
// tail varied from 51.6 to 129.4 ms across the four head blocks. Response data were byte-identical.
// 977: one exclusion for the contained faces and parent membership keys built only when selected.
// Admin H first 500, pinned: fresh prepare+plan p95 73.2→67.1 ms (403 ms at the estimated 6× Pi factor,
// 96 samples per arm). With 128 request-by-request pairs on warmed connections, wall p50/p95 was 75.7/98.8→76.6/102.2 ms,
// with paired median -0.03 ms (95% interval -1.26..1.96). Page driver p50/p95 was 55.6/74.2→55.3/73.7 ms.
// Data were byte-identical, omitted probes read zero buffers.
// 969 after the stored tag rows replace the reader's tag regroup. Without a tags selection, the label,
// choice and choice-set scans execute zero loops. First-500 member/admin responses remain byte-identical,
// with 42 distinct choice rows in place of 428/437 repeated lookups.
// Fresh prepare+plan p95 moved 48.717→58.932 ms over 24 interleaved pairs, within 14.904 ms
// same-base noise or 354 ms at the estimated 6× Pi factor.
// 968 after the face output reuses one profile join for the disclosed values and the actor avatar locator,
// with a keyed actor membership join for the undeclared-field mask.
// 964: comment rooms share the page's reference verdict and room summary. Can rules, field and metadata
// demands reuse one set of face type keys, and the banner carrier uses the file primary-key set directly.
// 966: a node document's lists walk, to their own bound, only below a root of the type declaring them:
// one keyed lookup of the root's type in the input.
// 971 under the forum route declarations: the seed's forward lookup (entity_by_path, inlined at the
// statement's head) gains its fixed-handle and via arms, +6 (972); the route rule joining the declarations
// directly (one per kind condition, no ordinality sort) with a via declaration's fixed lead by one constant lookup, -1.
// 970: a selected parent chain is every entity below the platform (one comparison with the input's platform id) instead
// of the space chain, -1.
// The counts from 966 on already include deployment configuration's -1 (the video-call base no longer looked up).
// 971: the top-level list reads each candidate's promote fact beside its visibility in the one keyed probe (an Aggregate
// over the same index scan) to list promoted roots first (legacy 29f3090c8 space.service.ts:764-785).
// 972: a user face's phone (READ_USER_PII) beside its names and email, one keyed "user" lookup
// like theirs, evaluated only when the phone is selected and allowed, +1.
// 978: adds the selected platform verdict and the keyed stored-fact/default read. The fact read runs
// only when promote was selected and the evaluator allowed PLATFORM_PROMOTE_MANAGE.
// 990 on the collector after the save-as-template entitlement is batched by containing space.
// 992: the ordinary allowed-fields tier uses the platform verdict for declared platform read fields.
// 991: actor handle policy comes from the existing per-type tier, removing the per-face declaration subplan.
// 989: template_child joins template_kind by its key outside the per-row body read,
// so the kind table is no longer scanned whole once per template row: -2.
// 995: a follow-up resolves the save-as-template entitlement's entity_space once per distinct parent space
// (template_parent) instead of per post row, +6; entity_space calls on a page of 2 spaces and 5 posts 7 -> 1.
// 997: template_root reads template_kind once for the statement instead of once per template row
// (PG kept a per-row Seq Scan), +2, back to the count before the keyed join.
// 1002: template_page reads the page's templates once as a set and template_root reads only their kinds by key once,
// reused through uncorrelated sub-selects, so neither template_kind nor a CTE is scanned per template row,
// +5.
// 1001: read admitted meta_link_file rows by primary key instead of building a hash over the whole file table.
// 1006: preference_overrides reads the selected viewers' preference rows once by user ID before joining purposes, +5.
// 1021: keyed page and face declaration reads and shared fact defaults, +15.
// 1021: a later change (settings binding once per type on tier, platform verdicts once per statement, a user face's
// names, email and phone in one keyed read, wants joined once, comments room joined once by owner, empty list columns NULL)
// leaves the count unchanged.
// 1020: the fixture explicitly analyzes both declaration tables before planning.
// 1024: tier's groups take their type's declared field privileges and the actor bindings in one grouped join (tier_group)
// instead of unnesting the declarations and scanning bound_field per group and selected field, +4.
// 1025: measured on a later batch (boot plan reads, tier group join) with the analyzed fixture, +1.
// 1020: a viewer's notification overrides are read by their key (user, purpose) in place of preference_overrides' CTE, -5.
// 1004: each root's plan entitlements are read by one space_entitlements call for the statement (root_entitlement), shared by
// the page spaces' entitlements and the save-as-template check, in place of one call per page space and per containing space, -16.
// 1017: subtree tags travel as one ordered array on the selected face.
// 1019: the same label read carries selected skills and keywords, keyed by face and choice-set declaration.
// 1040: admits a walked spaces post's selected spaces in listed by keyed probes (+20), its flag read from input (+1).
// templates and the keyed Foundation viewer (+12 on 1019) measured together below.
// 1061: batch the space rows and top-level visibility and promotion facts by candidate keys.
// 1075: ancestry plus the Explorer keyed root details (notifications, measured on this composition), +14.
// 1101: keyed profile and declaration reads, direct meta keys and indexed ancestry and template lookups.
// 1102: join the avatar locator by key and expand the field declarations before matching faces.
// 1106: read notification overrides by admitted user IDs and expand reference privilege arrays before joining.
// 1113: read the answer CTE as keyed batches instead of scanning it for each returned face.
// 1201: batch rule operands, reference targets, type declarations and settings facts. Drop the nine subtree guard exceptions.
// 1196: fold notification defaults from the startup registry and read only stored overrides.
// 1218: a page pack's or hub's catalogue fields (host, discovery pair, subdomain, readable template count) ride the face rows
// as one keyed CTE over the output, the template READ demands joining the page's one verdict call and counted against it as
// one hashed set; the separate ReadCatalogueFaces send is gone (+22).
// 1219: the template READ demands leave the page's verdict call: one keyed (pack, template) workset after the tier, only for
// packs whose templateCount is admitted, asked in its own evaluator call; each carrier read keyed to its type and its
// admitted fields.
// 1218: the catalogue facts travel as carriers of the meta stream the output already pairs by slot, so the final select
// joins no catalogue relation and each catalogue CTE runs once for any batch size.
// 1215: each catalogue carrier is one keyed read of one relation over the selected ids (accounts, packs, hubs, templates),
// with no per-row lateral, so no pack or hub scan repeats on real statistics.
// 1230: each carrier runs under a one-time filter on its own selected keys, so a page selecting no catalogue field
// executes no catalogue scan (+15 gating Result and key nodes).
// 1238: read the declared promote default once per admitted type by key and the stored value by key, not a per-row subplan.
// 1234: test membership in the live, entitled source set for saveAsTemplate.
// 1233: with a 26th entity type (tombstones) promote_default hashes its distinct types instead of sort and unique.
// 1234: a one-time filter skips the participation scan when the request does not select the recent list.
// 1245: a subspace's sidebar is read from its first phase by key (one lateral over the stage set's first choice) adds eleven.
// 1243: the first phase is the first entry of the set's (set, sort order) index, found by the set's id: two joins fewer.
// 1242: the banner metadata takes its profiles by the banner targets' ids instead of joining the two sets.
// 1241: the stored posts drop the collection parents through one hashed set instead of an anti-join per post.
// 1248: the faces' archived facts, read once by the requested keys of the types that declare the fact, add four, and
// their hash join into the output three.
// 1243: a face's set of a declared choice attribute is found by the face's own selected attributes, with the bound
// declarations tested in place instead of expanded per type, and a face finds its label tier in a map of the tiers built
// once instead of a join that rescans the faces per tier.
// 1248: the owners' choice sets are read once by the owners' keys, each owner's type and selected attributes mapped once,
// instead of a probe per facet target that analyzed statistics turn into a sequential scan per target (+5).
// 1266: a shown subspace's first phase is read once for the statement, the spaces' default phase sets by the spaces' keys
// and their phases by the sets' keys, and mapped by space, instead of a probe per card row that analyzed statistics turn
// into a sequential scan per row (+18).
// 1264: the actor faces' declarations take their actor types as one keyed set instead of a join (#451).
// 1266: a walked key's type comes from one join with the carrier rows instead of an entity probe per key (+2).
// 1250: the statement builds no JSON maps: the page keys travel as one array, and the stored references, post publishers,
// undeclared fields, choice sets, first phases, label tiers and the chain's edges are joined as typed rows (-16).
// 1258: an id reached as an actor and as another reference answers its node face and its actor face, never one picked by
// the plan, and reads its labels and meta carriers once for both (+8).
// 1257: the page's boards read the request's read privilege once instead of joining the input per page row (-1).
// 1262: each label owner's labels are read once by its key and matched to the faces that allow them, instead of once per
// face (+5).
// 1261: the bound fields read their attribute types only for the bindings the requested fields match (a fenced match),
// and the archived faces' declaring types are read by the faces' own types (#62, -3). An owner's node and actor face
// fields travel on its one row, so its labels reach both faces without joining the faces again, which the generic plan
// ran as a nested loop rescanning them per owner (#467, +2).
const sharedStatementPlanNodes = 1261

// The Post statement reads by key at the acceptance scale, and the shared page statement keeps its plan: both planned
// generically from sqlc's generated text on a copy padded to 56,541 entities under one parent.
func TestPostStatementReadsByKeyAndLeavesTheSharedPlan(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	owner := testkit.RegistryDatabase(t)
	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	for _, step := range []string{`SET LOCAL session_replication_role=replica`,
		`INSERT INTO entity(id,entity_type,parent_id,handle,created_by) SELECT uuidv7(),'post',platform_id(),'scale-'||g,platform_id()
 FROM generate_series(1,56541) g`} {
		_, err = tx.Exec(ctx, step)
		require.NoError(t, err, step)
	}
	require.NoError(t, tx.Commit(ctx))
	// Collect complete statistics for the padded table and the seeded declarations that can be autoanalyzed.
	_, err = owner.Exec(ctx, `SET default_statistics_target=1000; ANALYZE entity, entity_type_allowed_hierarchy, attribute_type`)
	require.NoError(t, err)
	conn, err := owner.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	plan := func(statement, format string) []string {
		t.Helper()
		// the Post statement's bound_actor() is evaluated when planned, so the plan is made under a bound identity
		results, err := conn.Conn().PgConn().Exec(ctx, "SELECT set_config('app.actor',platform_id()::text,false),set_config('app.requester',platform_id()::text,false);"+
			" SET plan_cache_mode=force_generic_plan; EXPLAIN (GENERIC_PLAN, COSTS OFF"+format+") "+statement).ReadAll()
		require.NoError(t, err)
		require.Len(t, results, 3)
		lines := make([]string, len(results[2].Rows))
		for i, row := range results[2].Rows {
			lines[i] = string(row[0])
		}
		return lines
	}
	for _, line := range plan(sqlc.ReadPostFace, "") {
		require.NotRegexp(t, `Seq Scan on entity\b`, line, "the Post statement reads an entity by key or by the type-parent index")
	}
	shared := plan(sqlc.ReadSubtreePage, ", FORMAT JSON")
	require.Equal(t, sharedStatementPlanNodes, strings.Count(strings.Join(shared, ""), `"Node Type"`),
		"the shared statement has the reviewed generic plan node count")
	// the poll page's three IS TRUE filters (polls, voter polls, banner targets) stay hashed lookups, read once
	hashed := regexp.MustCompile(`\(ANY \((?:\w+\.)?(\w+) = \(hashed SubPlan \d+\)\.col1\)\) IS TRUE`).FindAllStringSubmatch(
		strings.Join(plan(sqlc.ReadPollPage, ""), "\n"), -1)
	columns := make([]string, len(hashed))
	for i, match := range hashed {
		columns[i] = match[1]
	}
	slices.Sort(columns)
	require.Equal(t, []string{"id", "id", "owner"}, columns, "the poll page's membership filters are hashed subplans")
}

func TestRegistryRefusesUnsupportedPageReferenceSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	_, err := pool.Exec(ctx, `UPDATE entity_type_config SET options=jsonb_set(options,'{reference_sources}',
 '{"assignee":{"self":["post","assignee_id"]}}') WHERE entity_type='post'`)
	require.NoError(t, err)

	_, err = LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.ErrorContains(t, err, "post.assignee: unsupported reference source post.assignee_id")
}

func TestPageSelectedReferencesFromStoredForeignKeys(t *testing.T) {
	t.Parallel()
	f, ctx := newActorFactsFixture(t)
	owner, outsider := f.actors[0], f.actors[1]
	_, err := f.pool.Exec(ctx, `UPDATE entity_type_config c SET
 options=jsonb_set(c.options,'{reference_sources}',
  '{"author":{"self":["entity","created_by"]},"publishedBy":{"self":["post","published_by"]}}'),
 read_reference_privileges=ARRAY(SELECT r::authz_read_reference_rule FROM unnest(c.read_reference_privileges) r
  WHERE r.field NOT IN ('author','publishedBy'))
  || ARRAY[ROW('author','privilege','READ_META'),ROW('publishedBy','privilege','READ_META')]::authz_read_reference_rule[]
 WHERE c.entity_type='post'`)
	require.NoError(t, err)

	var space, post, organization, guest uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Private reference source',
 '{"parent_rights_policy":"closed","visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, owner).Scan(&space))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) VALUES(
 create_entity_with_profile('post',$1,NULL,'Reference source',p_created_by=>$2),'text') RETURNING id`, space, owner).Scan(&post))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization($1,'Publisher',p_created_by=>$2)->>'organization_id')::uuid`,
		"publisher-"+uuid.NewString(), owner).Scan(&organization))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_guest_graph('Private guest',$1,now()+interval '1 hour')`, uuid.NewString()).Scan(&guest))

	store := registeredStore(t, pgscope.New(f.pool))
	read := func(reader, root uuid.UUID, fields []string) *app.SubtreeListing {
		t.Helper()
		bound := app.WithActor(ctx, app.ActorContext{Requester: reader, Effective: reader})
		result, err := store.ReadSubtreePage(bound, app.SubtreeQuery{Root: root, IncludeRoot: true,
			Selection: app.SpaceSelection{Fields: fields, ActorFields: []string{"id", "displayName"}}}, nil, nil, 1)
		require.NoError(t, err)
		return result
	}
	fields := []string{"author", "publishedBy"}
	for _, sample := range []struct {
		name                                 string
		author                               uuid.UUID
		publisher, wantAuthor, wantPublisher *uuid.UUID
	}{
		{"organization admitted even without an id tier", owner, &organization, &owner, &organization},
		{"denied author remains masked", guest, &organization, nil, &organization},
		{"denied publisher remains masked", owner, &guest, &owner, nil},
		{"nullable publisher", owner, nil, &owner, nil},
	} {
		t.Run(sample.name, func(t *testing.T) {
			_, err := f.pool.Exec(ctx, `UPDATE entity SET created_by=$2 WHERE id=$1`, post, sample.author)
			require.NoError(t, err)
			_, err = f.pool.Exec(ctx, `UPDATE post SET published_by=$2,published_at=CASE WHEN $2::uuid IS NOT NULL THEN now() END WHERE id=$1`, post, sample.publisher)
			require.NoError(t, err)
			page := read(owner, post, fields)
			require.NotNil(t, page.Headers[post])
			require.Equal(t, map[string]*uuid.UUID{"author": sample.wantAuthor, "publishedBy": sample.wantPublisher},
				page.Headers[post].Details.SelectedReferences)
			if sample.wantPublisher != nil {
				require.True(t, page.Headers.Actor(*sample.wantPublisher).CanReadField("displayName"))
			}
		})
	}
	require.False(t, read(outsider, post, fields).Headers[post].FaceVisible())

	t.Run("selected containment child", func(t *testing.T) {
		var template, body uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO template(id,kind) VALUES(
 create_entity_with_profile('template',$1,NULL,'Post template',p_created_by=>$2),'post') RETURNING id`, space, owner).Scan(&template))
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,published_at,published_by) VALUES(
 create_entity_with_profile('post',$1,NULL,'Template body',p_created_by=>$2),'text',now(),$3) RETURNING id`,
			template, owner, organization).Scan(&body))
		page := read(owner, template, []string{"body", "contentKind", "author", "publishedBy"})
		require.Equal(t, []uuid.UUID{template}, page.Rows)
		require.NotNil(t, page.Headers[body])
		require.Equal(t, map[string]*uuid.UUID{"author": &owner, "publishedBy": &organization}, page.Headers[body].Details.SelectedReferences)
		require.Equal(t, new("text"), page.Headers[body].Details.ContentKind)
	})
}
