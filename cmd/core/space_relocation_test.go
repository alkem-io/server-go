package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	searchadapter "github.com/alkem-io/server-go/internal/adapter/search"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/secretbox"
)

// relocated is an open space with content, and one actor for each way into it that a deletion has to cut.
type relocated struct {
	f        *documentFixture
	space    uuid.UUID
	subtree  []uuid.UUID
	authored []uuid.UUID // content the space's creator wrote
	actors   map[string]uuid.UUID
}

func newRelocated(t *testing.T) relocated {
	t.Helper()
	t.Setenv("ELASTICSEARCH_URL", "")
	r := relocated{f: documentFixtureWithSQLStats(t, false)}
	f, ctx := r.f, t.Context()
	id := func(statement string, args ...any) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, statement, args...).Scan(&id), statement)
		return id
	}
	r.space = id(`SELECT create_space_graph(platform_id(),'relocated','Relocated',
 '{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"inherit","allow_platform_support_as_admin":true,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, f.admin)
	post := id(`INSERT INTO post(id,content_kind) VALUES(create_entity_with_profile('post',$1,NULL,'Callout',
 p_created_by=>$2),'text') RETURNING id`, r.space, f.admin)
	memo := id(`INSERT INTO document(id,doc_type,role) VALUES(create_entity_with_profile('document',$1,NULL,'Memo',
 NULL,NULL,$2,'richtext'),'richtext','content') RETURNING id`, post, f.admin)
	board := id(`INSERT INTO document(id,doc_type,role) VALUES(create_entity_with_profile('document',$1,NULL,'Board',
 NULL,NULL,$2,'excalidraw'),'excalidraw','standalone') RETURNING id`, r.space, f.admin)
	id(`INSERT INTO room(id,kind,state) VALUES(create_entity_with_profile('room',$1,NULL,'Updates',
 p_created_by=>$2),'updates','provisioned') RETURNING id`, r.space, f.admin)
	r.authored = []uuid.UUID{post, memo, board}
	person := func(name string, roles ...string) uuid.UUID {
		t.Helper()
		actor := id(`SELECT (create_user_graph($1,$1||'@test.invalid','Re','Located',$1)->>'user_id')::uuid`, name)
		for _, grant := range roles {
			on, role, _ := strings.Cut(grant, ":")
			resource := map[string]string{"space": `$2`, "platform": `platform_id()`,
				"account": `(SELECT account_id FROM space WHERE id=$2)`}[on]
			_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) SELECT $1,`+resource+
				`,$3::public.authz_credential_role WHERE $2::uuid IS NOT NULL`, actor, r.space, role)
			require.NoError(t, err, grant)
		}
		return actor
	}
	r.actors = map[string]uuid.UUID{
		"platform": person("relocated-platform", "platform:content-full-access", "platform:support", "platform:spaces-reader",
			"platform:resource-admin", "platform:license-manager"),
		"host account admin": person("relocated-host", "account:admin"),
		"space admin":        person("relocated-admin", "space:member", "space:admin"),
		"member":             person("relocated-member", "space:member"),
		"invitee":            person("relocated-invitee"),
		"anonymous":          entity.AnonymousActorID,
	}
	var invited struct{ Invite []struct{ Outcome string } }
	require.Empty(t, f.call(t, r.actors["space admin"], `mutation($resource:UUID!,$actor:UUID!){
 invite(resource:$resource,input:{actors:[$actor]}){outcome}}`,
		map[string]any{"resource": r.space, "actor": r.actors["invitee"]}, &invited))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(id) FROM entity_subtree($1)`, r.space).Scan(&r.subtree))
	return r
}

func (r relocated) reads(t *testing.T, actor, id uuid.UUID) bool {
	t.Helper()
	var answer struct{ Node *struct{ ID uuid.UUID } }
	require.Empty(t, r.f.call(t, actor, `query($id:UUID!){node(id:$id){id}}`, map[string]any{"id": id}, &answer), "a hidden node answers null, not an error")
	return answer.Node != nil
}

func (r relocated) delete(t *testing.T) {
	t.Helper()
	var answer struct{ DeleteSpace struct{ DeletedID uuid.UUID } }
	require.Empty(t, r.f.call(t, r.actors["space admin"], `mutation($id:UUID!){deleteSpace(id:$id){deletedId}}`,
		map[string]any{"id": r.space}, &answer))
	require.Equal(t, r.space, answer.DeleteSpace.DeletedID)
}

func (r relocated) listed(t *testing.T, actor uuid.UUID, query string) []uuid.UUID {
	t.Helper()
	var answer struct {
		Spaces *struct {
			Edges []struct{ Node struct{ ID uuid.UUID } }
		}
		Node *struct {
			Hosted struct{ Spaces []struct{ ID uuid.UUID } }
		}
	}
	codes := r.f.call(t, actor, query, nil, &answer)
	if actor != entity.AnonymousActorID {
		require.Empty(t, codes, query)
	}
	var ids []uuid.UUID
	if answer.Spaces != nil {
		for _, edge := range answer.Spaces.Edges {
			ids = append(ids, edge.Node.ID)
		}
	}
	if answer.Node != nil {
		for _, space := range answer.Node.Hosted.Spaces {
			ids = append(ids, space.ID)
		}
	}
	return ids
}

// TestDeletedSpaceIsUnreadable: moved under the tombstones node and purged, a space and
// its content are read by none of those who could reach it, and no list carries it.
func TestDeletedSpaceIsUnreadable(t *testing.T) {
	r := newRelocated(t)
	const top = `{spaces(filter:{depths:[0]}){edges{node{id}}}}`
	const mine = `{spaces(filter:{membership:true}){edges{node{id}}}}`
	// The creator's profile page lists the spaces their account hosts.
	hosted := `{node(id:"` + r.f.admin.String() + `"){... on User{hosted{spaces{id}}}}}`
	for name, actor := range r.actors {
		if name != "invitee" && name != "anonymous" {
			require.True(t, r.reads(t, actor, r.space), "%s reads the live space", name)
		}
	}
	require.Contains(t, r.listed(t, r.actors["platform"], top), r.space)
	require.Contains(t, r.listed(t, r.actors["member"], mine), r.space)
	require.Contains(t, r.listed(t, r.f.admin, hosted), r.space)
	_, err := r.f.pool.Exec(t.Context(), `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id)
 VALUES('post-created',$1,$2,$3,$3)`, r.f.admin, r.authored[0], r.space)
	require.NoError(t, err)
	feed := func(actor uuid.UUID) int {
		var answer struct {
			Activity struct{ Edges []struct{ Cursor string } }
		}
		require.Empty(t, r.f.call(t, actor, `query($space:UUID!){activity(space:$space){edges{cursor}}}`, map[string]any{"space": r.space}, &answer), "the activity read succeeds")
		return len(answer.Activity.Edges)
	}
	require.Equal(t, 1, feed(r.actors["member"]), "the live space's feed carries the entry")
	r.delete(t)
	for name, actor := range r.actors {
		for _, id := range r.subtree {
			assert.False(t, r.reads(t, actor, id), "%s still reads %s", name, id)
		}
		if name != "anonymous" {
			assert.NotContains(t, r.listed(t, actor, mine), r.space, name)
		}
		assert.NotContains(t, r.listed(t, actor, top), r.space, name)
		assert.Zero(t, feed(actor), "%s still reads the activity feed", name)
	}
	assert.False(t, r.reads(t, r.f.admin, r.space), "the creator no longer reads the space itself")
	assert.NotContains(t, r.listed(t, r.f.admin, hosted), r.space)
}

// TestDeletedSpaceKeepsNoReadForItsAuthors: no former role keeps READ, authors
// included: neither the space's creator nor a former member reads what they wrote, under any post creator rule.
func TestDeletedSpaceKeepsNoReadForItsAuthors(t *testing.T) {
	r := newRelocated(t)
	f, ctx := r.f, t.Context()
	type written struct {
		what       string
		author, id uuid.UUID
	}
	var all []written
	for _, id := range r.authored {
		all = append(all, written{"seeded content", f.admin, id})
	}
	post := func(what string, author, parent uuid.UUID, kind string, responses *string) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind,starts_on)
 SELECT create_entity_with_profile('post',$1,NULL,$5,NULL,NULL,$2),$3::public.authz_entity_kind,$4,
 CASE $3 WHEN 'event' THEN '2026-12-10'::date END RETURNING id`, parent, author, kind, responses, what).Scan(&id))
		all = append(all, written{what, author, id})
		return id
	}
	response, task := "text", "task"
	for _, author := range []uuid.UUID{f.admin, r.actors["member"]} {
		draft := post("draft", author, r.space, "text", nil)
		_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'draft')::public.authz_scalar
 WHERE entity_id=$1 AND fact_id='draft_filter'`, draft)
		require.NoError(t, err)
		post("response", author, post("callout", author, r.space, "text", &response), "text", nil)
		post("event", author, r.space, "event", nil)
		post("task", author, post("task board", author, r.space, "task_board", &task), "task", nil)
	}
	for _, w := range all {
		require.True(t, r.reads(t, w.author, w.id), "the author reads the live %s", w.what)
	}
	r.delete(t)
	for _, w := range all {
		assert.False(t, r.reads(t, w.author, w.id), "the %s's author still reads it", w.what)
	}
}

// TestDeletedSpaceFileCreatorRead: a file's creator reads it through the file verdict, not through a node. That rule is
// kept as it is for now: the creator still reads their own file in a deleted space, and no former role does through it.
func TestDeletedSpaceFileCreatorRead(t *testing.T) {
	r := newRelocated(t)
	f, ctx := r.f, t.Context()
	var file uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO file(bucket_id,owner_entity_id,content_hash,mime,size,name,
 content_metadata,created_by,attachment_state) SELECT entity_bucket($2),$2,content_hash,mime,size,name,content_metadata,$3,
 attachment_state FROM file WHERE id=$1 RETURNING id`, f.content, r.space, r.actors["member"]).Scan(&file))
	router := chi.NewRouter()
	httpadapter.AuthzCheckRoutes(router, &app.FileAccessService{Repository: f.store}, func(next http.Handler) http.Handler { return next })
	fileStatus := func(who string) int {
		actor := r.actors[who]
		body, err := json.Marshal(app.FileAuthzCheckRequest{File: file, Actor: &actor})
		require.NoError(t, err)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/authz/file", bytes.NewReader(body)))
		return response.Code
	}
	require.Equal(t, http.StatusOK, fileStatus("member"), "the creator reads the live file")
	require.Equal(t, http.StatusOK, fileStatus("space admin"), "so does an admin of the live space")
	r.delete(t)
	assert.Equal(t, http.StatusForbidden, fileStatus("space admin"), "no former role reads it through the space")
	assert.Equal(t, http.StatusOK, fileStatus("member"), "a file's creator still reads it; this becomes 403 if the creator rule is closed for deleted spaces")
}

// TestNothingMovesIntoADeletedSpace: the hierarchy admits a space under a space, so the move itself refuses a
// destination whose tree no account hosts; a space moved in there could not be moved out again. Nobody holds the right
// to create a subspace under it either.
func TestNothingMovesIntoADeletedSpace(t *testing.T) {
	r := newRelocated(t)
	f := r.f
	var root, child uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),'other-root','Other root',
 '{"allow_subspaces":true,"parent_rights_policy":"closed","visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, f.admin).Scan(&root))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,NULL,'Movable',
 '{"allow_subspaces":true,"parent_rights_policy":"closed"}',NULL,$2)`, root, f.admin).Scan(&child))
	r.delete(t)
	var ignored any
	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, r.actors["platform"],
		`mutation($id:UUID!,$parent:UUID!){moveSpace(id:$id,parent:$parent){id}}`,
		map[string]any{"id": child, "parent": r.space}, &ignored))
	for _, actor := range []uuid.UUID{r.actors["platform"], r.actors["space admin"], f.admin} {
		require.Equal(t, []string{"FORBIDDEN"}, f.call(t, actor, `mutation($parent:UUID!){createSpace(input:{parent:$parent,
 blueprint:{v:1,root:"s",nodes:[{key:"s",parent:null,type:"space",profile:{display_name:"Under it"}}]}}){node{id}}}`,
			map[string]any{"parent": r.space}, &ignored))
	}
}

// TestSpaceDeletionLeavesSearchOverHTTP: the index keeps the document, and no reader is admitted to it.
func TestSpaceDeletionLeavesSearchOverHTTP(t *testing.T) {
	endpoint := config.IntegrationElasticsearchURL()
	require.NotEmpty(t, endpoint, "ELASTICSEARCH_URL required")
	index := newSearchIndex(t, endpoint, "space-delete-"+uuid.NewString())
	key, err := secretbox.NewKey(app.MCPCursorKeyVersion, make([]byte, 32))
	require.NoError(t, err)
	var search *app.SearchService
	p := &producerFixture{}
	p.fileFixture = newFileFixture(t, func(s *app.Services, st *postgres.Store) {
		search, p.svc, p.store = s.Search, s, st
		search.Index, search.CursorKey = index.Index, key
	})
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: p.svc.CoreServiceActor, Effective: p.svc.CoreServiceActor})
	token := "relocated" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	// reconciliation rewrites the entry from the database, so the profile carries the token too
	_, err = p.pool.Exec(ctx, `UPDATE profile SET display_name=$1 WHERE entity_id=$2`, token, p.space)
	require.NoError(t, err)
	index.put(t, searchadapter.Document{ID: p.space, EntityType: "space", Kind: "space", DisplayName: token})
	found := func() (bool, error) {
		answer := p.do(t, p.admin, `query($input:SearchInput!){search(input:$input){hits{node{id}}}}`,
			map[string]any{"input": map[string]any{"terms": []string{token}}})
		if len(answer.Errors) > 0 {
			return false, fmt.Errorf("the search failed: %v", answer.Errors)
		}
		return strings.Contains(string(answer.Data), p.space.String()), nil
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		hit, err := found()
		assert.NoError(c, err)
		assert.True(c, hit)
	}, 8*time.Second, 100*time.Millisecond)
	var node uuid.UUID
	require.NoError(t, p.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='tombstones'`).Scan(&node))

	outbox := explorerSearchOutbox(t, ctx, p.store, pgscope.New(p.pool), index.Index)
	broker := testBroker(t, runtimeStartupNATS(t))
	require.NoError(t, serveWithOutbox(ctx, p.store, outbox, broker, zap.NewNop(), func(context.Context) error {
		// failures return an error instead of ending the test goroutine, so the workers stop before cleanup
		answer := p.do(t, p.admin, `mutation($id:UUID!){deleteSpace(id:$id){deletedId}}`, map[string]any{"id": p.space})
		if len(answer.Errors) > 0 {
			return fmt.Errorf("deleteSpace failed: %v", answer.Errors)
		}
		if !assert.EventuallyWithT(t, func(c *assert.CollectT) {
			stored, err := index.Stored(ctx, []uuid.UUID{p.space})
			if assert.NoError(c, err) && assert.Contains(c, stored, p.space) {
				assert.True(c, slices.Contains(stored[p.space].Ancestors, node), "the entry follows the move")
			}
		}, 8*time.Second, 100*time.Millisecond) {
			return errors.New("the index entry did not follow the move")
		}
		hit, err := found()
		if err != nil {
			return err
		}
		if hit {
			return errors.New("search still admits the deleted space")
		}
		return nil
	}))
}
