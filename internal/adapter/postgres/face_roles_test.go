package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// An id a page reaches both as an actor and as a parent answers both faces, never one picked by the plan (#452). A face
// batch keys a pack and asks its host as an actor, so the organization hosting the pack is an actor reference and, as the
// pack's ancestor, a parent reference. Its node face serves the display name only the parent selection asks, and its actor
// face, carried on the node face, answers the actor selection, which does not ask it.
func TestAnIDReachedAsActorAndParentAnswersBothFaces(t *testing.T) {
	t.Parallel()
	f, ctx := newActorFactsFixture(t)
	owner := f.actors[0]
	store := registeredStore(t, pgscope.New(f.pool))
	var organization, pack uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization(NULL,'Faced organization',p_created_by=>$1)->>'organization_id')::uuid`,
		owner).Scan(&organization))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('innovation_pack',a.id,'faced-pack','Faced pack',
 p_created_by=>$2,p_detail=>'{"listed":true,"discovery_scope":"public"}') FROM entity a WHERE a.parent_id=$1 AND a.entity_type='account'`,
		organization, owner).Scan(&pack))
	bound := app.WithActor(ctx, app.ActorContext{Requester: owner, Effective: owner})
	page, err := store.ReadSubtreePage(bound, app.SubtreeQuery{IDs: []uuid.UUID{pack}, Actors: []uuid.UUID{organization}, Keyed: true, Selection: app.SpaceSelection{
		Fields: []string{"id", "host", "displayName"}, ActorFields: []string{"id"}, Parents: true}}, nil, nil, 1)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{pack}, page.Rows, "the page lists its key once")
	node := page.Headers[organization]
	require.NotNil(t, node, "the organization is faced")
	require.False(t, node.Details.IsActor, "its node face keeps its slot")
	require.True(t, node.Details.ReadFieldVerdicts["displayName"], "the parent selection's field is allowed")
	require.NotNil(t, node.DisplayName)
	require.Equal(t, "Faced organization", *node.DisplayName, "and served")
	actor := page.Headers.Actor(organization)
	require.NotNil(t, actor, "its actor face answers too")
	require.True(t, actor.Details.IsActor)
	require.Contains(t, actor.Details.ReadFieldVerdicts, "id")
	require.NotContains(t, actor.Details.ReadFieldVerdicts, "displayName", "the actor selection does not ask it")
}

// A board task the page reaches as a child (of a keyed board) and as a parent (of a keyed document) answers one node face
// (#452), with the child's role: a reader gets its board-child extras and the display name the page asks. A child
// reference alone discloses only on READ; a node another reference also reached discloses on READ_META, as that reference
// does (the authorization ruling for #452: a field's verdict is the node's tier, not the path that reached it). A viewer
// holding READ_META but not READ on the task, built here with targeted grants, gets the task's READ_META fields on its one
// face, none of its READ fields, and no board-child extras; reached only as the board's child, the task gives that viewer
// its identity alone. An outsider gets its identity only.
func TestABoardTaskReachedAsChildAndParentAnswersOneFace(t *testing.T) {
	t.Parallel()
	f, ctx := newActorFactsFixture(t)
	owner, viewer := f.actors[0], f.actors[1]
	store := registeredStore(t, pgscope.New(f.pool))
	var outsider uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph($1,$1||'@test.invalid','Overlap','Outsider','Overlap outsider')->>'user_id')::uuid`,
		"overlap-"+uuid.NewString()).Scan(&outsider))
	var space, board, task, document uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Overlap',
 '{"parent_rights_policy":"closed","visibility":"active"}',(SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`,
		owner).Scan(&space))
	require.NoError(t, f.pool.QueryRow(ctx, `WITH board AS (
 INSERT INTO post(id,content_kind,allowed_response_types) VALUES(
  create_entity_with_profile('post',$1,NULL,'Overlap board',p_created_by=>$2),'task_board',ARRAY['task']) RETURNING id
 )
 INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT id,'post','board_framing',ROW('string',NULL,NULL,'text')::authz_scalar FROM board RETURNING entity_id`, space, owner).Scan(&board))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) VALUES(
 create_entity_with_profile('post',$1,NULL,'Overlap task',p_created_by=>$2),'task') RETURNING id`, board, owner).Scan(&task))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role) SELECT
 create_entity_with_profile('document',$1,NULL,'Overlap document',p_created_by=>$2,p_doc_type=>'excalidraw'),'excalidraw','content'
 RETURNING id`, task, owner).Scan(&document))
	// the viewer reads the board and the document, and holds READ_META but not READ on the task: targeted grants on this
	// test's own database, never cascading
	_, err := f.pool.Exec(ctx, `INSERT INTO criterion(id,subject_match,mode,resource,view) VALUES(900001,'identity','exact',$1,'direct')`, viewer)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade)
 VALUES(900001,$1,900001,'READ',false),(900002,$2,900001,'READ',false),(900003,$3,900001,'READ_META',false)`, board, document, task)
	require.NoError(t, err)
	query := app.SubtreeQuery{IDs: []uuid.UUID{board, document}, Keyed: true, Selection: app.SpaceSelection{
		Fields: []string{"id", "displayName", "space", "closestReadable"}, Parents: true, PostFields: app.PostReadFields{Tasks: true}}}
	params, _ := store.fullPageParams(&query, nil, nil, 2)
	read := func(viewer uuid.UUID) (*app.SubtreeListing, []sqlc.ReadKeyedFacesRow) {
		t.Helper()
		bound := app.WithActor(ctx, app.ActorContext{Requester: viewer, Effective: viewer})
		var rows []sqlc.ReadKeyedFacesRow
		require.NoError(t, store.WithReadTransaction(bound, func(ctx context.Context, b *BoundStore) error {
			keyed, err := b.q.ReadKeyedFaces(ctx, sqlc.ReadKeyedFacesParams(params))
			for _, r := range keyed {
				if r.ID != nil && *r.ID == task {
					rows = append(rows, r)
				}
			}
			return err
		}))
		page, err := store.ReadSubtreePage(bound, query, nil, nil, 2)
		require.NoError(t, err)
		return page, rows
	}
	page, rows := read(owner)
	require.Len(t, rows, 1, "the task answers one face")
	require.NotNil(t, rows[0].Ref)
	require.Equal(t, "child", *rows[0].Ref, "with the child's role")
	header := page.Headers[task]
	require.NotNil(t, header)
	require.True(t, header.Has("READ") && header.Has("READ_META"))
	require.NotNil(t, header.PostExtras, "a reader gets the board child's extras")
	require.True(t, header.PostExtras.BoardChild)
	require.True(t, header.Details.ReadFieldVerdicts["displayName"])
	require.NotNil(t, header.DisplayName)
	require.Equal(t, "Overlap task", *header.DisplayName)
	require.ElementsMatch(t, []uuid.UUID{board, document}, page.Rows, "only the keys are listed")
	page, rows = read(viewer)
	require.Len(t, rows, 1, "the task answers one face")
	require.NotNil(t, rows[0].Ref, "its parent reference discloses it on READ_META")
	require.Equal(t, "child", *rows[0].Ref)
	header = page.Headers[task]
	require.NotNil(t, header)
	require.True(t, header.Has("READ_META"))
	require.False(t, header.Has("READ"), "the viewer holds READ_META but not READ on the task")
	require.True(t, header.Details.ReadFieldVerdicts["space"], "a READ_META field is served")
	require.True(t, header.Details.ReadFieldVerdicts["closestReadable"], "a READ_META field is served")
	require.False(t, header.Details.ReadFieldVerdicts["displayName"], "a READ field is refused")
	require.Nil(t, header.DisplayName)
	require.Nil(t, header.PostExtras, "no board-child extras without READ")
	// reached only as the board's child, the task discloses only on READ: the viewer gets its identity alone
	childOnly := query
	childOnly.IDs = []uuid.UUID{board}
	childParams, _ := store.fullPageParams(&childOnly, nil, nil, 1)
	bound := app.WithActor(ctx, app.ActorContext{Requester: viewer, Effective: viewer})
	var childRows []sqlc.ReadKeyedFacesRow
	require.NoError(t, store.WithReadTransaction(bound, func(ctx context.Context, b *BoundStore) error {
		keyed, err := b.q.ReadKeyedFaces(ctx, sqlc.ReadKeyedFacesParams(childParams))
		for _, r := range keyed {
			if r.ID != nil && *r.ID == task {
				childRows = append(childRows, r)
			}
		}
		return err
	}))
	require.NotEmpty(t, childRows, "the board's child reaches the task")
	for _, r := range childRows {
		require.Nil(t, r.Ref, "a child reference alone discloses only on READ")
	}
	page, rows = read(outsider)
	require.LessOrEqual(t, len(rows), 1, "the task answers at most one row")
	for _, r := range rows {
		require.Nil(t, r.Ref, "an outsider gets the task's identity only")
	}
	if header := page.Headers[task]; header != nil {
		require.False(t, header.Has("READ") || header.Has("READ_META"))
		require.Nil(t, header.DisplayName)
		require.Nil(t, header.PostExtras)
	}
}
