package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	searchadapter "github.com/alkem-io/server-go/internal/adapter/search"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/secretbox"
	"github.com/alkem-io/server-go/internal/testkit"
)

type searchedBucket struct {
	Category string
	Total    *int
	Cursor   *string
	Hits     []struct {
		Score                   float64
		Matched                 []string
		Snippet                 *string
		Node, Space, ParentPost *struct{ ID uuid.UUID }
		Room                    *struct{ ID uuid.UUID }
	}
}

const bucketsDocument = `query($input:SearchInput!){search(input:$input){category total cursor
 hits{score matched snippet room{id} node{id} space{id} parentPost{id}}}}`

// TestSearchBucketsOverHTTP serves the five buckets from the search index: each actor receives what its verdict admits,
// content needing READ on itself and every ancestor below the platform, spaces and actors their face.
func TestSearchBucketsOverHTTP(t *testing.T) {
	// Serial: writes to the shard's Elasticsearch.
	endpoint := config.IntegrationElasticsearchURL()
	require.NotEmpty(t, endpoint, "ELASTICSEARCH_URL required")
	index := newSearchIndex(t, endpoint, "search-buckets-"+strings.ReplaceAll(uuid.NewString(), "-", ""))
	key, err := secretbox.NewKey(app.MCPCursorKeyVersion, make([]byte, 32))
	require.NoError(t, err)
	var search *app.SearchService
	var store *postgres.Store
	f := newFileFixture(t, func(s *app.Services, st *postgres.Store) {
		search, store = s.Search, st
		search.Index, search.CursorKey = index.Index, key
	})
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	token := "bucket" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	var account, root uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.admin).Scan(&account))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,$2,'{"allow_subspaces":true,"allow_callouts":true,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',$3,$4)`,
		"bucket-"+uuid.NewString()[:8], token+" root", account, f.admin).Scan(&root))
	var stages, now, later uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice_set(owner_entity_id,attribute_type_id,name)
 SELECT $1,id,COALESCE(options->>'instance_name','default') FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id`, root).Scan(&stages))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice(choice_set_id,value,sort_order) VALUES($1,'Now',0) RETURNING id`, stages).Scan(&now))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice(choice_set_id,value,sort_order) VALUES($1,'Later',1) RETURNING id`, stages).Scan(&later))
	post := func(parent uuid.UUID, name, state string, stage *uuid.UUID) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,allowed_response_types,stage_id)
 VALUES(create_entity_with_profile('post',$1,NULL,$2,NULL,NULL,$3),'text',ARRAY['post'],$4) RETURNING id`, parent, name, f.admin, stage).Scan(&id))
		_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,$2::text)::authz_scalar WHERE entity_id=$1 AND fact_id='draft_filter'`, id, state)
		require.NoError(t, err)
		return id
	}
	callout, draft := post(root, token+" callout", "published", &now), post(root, token+" draft", "draft", &now)
	response, reply := post(callout, token+" response", "published", nil), post(draft, token+" reply", "published", nil)
	var framing, user, org uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role) VALUES(create_entity_with_profile('document',$1,NULL,$2,NULL,NULL,$3,
 'excalidraw'),'excalidraw','content') RETURNING id`, callout, token+" framing", f.admin).Scan(&framing))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Bucket','User',$2)->>'user_id')::uuid`, token+"@example.test", token+" user").Scan(&user))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization(NULL,$1,p_created_by=>$2)->>'organization_id')::uuid`, token+" organization", f.admin).Scan(&org))
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, user, root)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE profile SET display_name=$2 WHERE entity_id=$1`, f.post, token+" gallery")
	require.NoError(t, err)
	index.put(t, index.entry(t, ctx, store, root, token+" root", "space", ""),
		index.entry(t, ctx, store, callout, token+" callout", "text", "callout"), index.entry(t, ctx, store, draft, token+" draft", "text", "callout"),
		index.entry(t, ctx, store, f.post, token+" gallery", "gallery", "callout"),
		index.entry(t, ctx, store, framing, token+" framing", "excalidraw", "callout"),
		index.entry(t, ctx, store, response, token+" response", "text", "response"), index.entry(t, ctx, store, reply, token+" reply", "text", "response"),
		index.entry(t, ctx, store, user, token+" user", "user", ""), index.entry(t, ctx, store, org, token+" organization", "organization", ""))
	// An entry left behind for an entity that is gone, as a race of two replicas can leave one: it matches, and the
	// verdict refuses it, because visibility and the rendered fields come from the database, never from the index.
	ghost := uuid.New()
	index.put(t, searchadapter.Document{ID: ghost, EntityType: "post", Kind: "text", Position: "callout", Ancestors: []uuid.UUID{root, entity.PlatformID},
		DisplayName: token + " ghost"})

	searchAs := func(actor uuid.UUID, input map[string]any) ([]searchedBucket, fileAnswer) {
		var answer fileAnswer
		if actor == entity.AnonymousActorID {
			answer = f.doAnonymous(t, bucketsDocument, map[string]any{"input": input})
		} else {
			answer = f.do(t, actor, bucketsDocument, map[string]any{"input": input})
		}
		var data struct{ Search []searchedBucket }
		if len(answer.Errors) == 0 {
			require.NoError(t, json.Unmarshal(answer.Data, &data))
		}
		return data.Search, answer
	}
	ids := func(b searchedBucket) []uuid.UUID {
		out := make([]uuid.UUID, 0, len(b.Hits))
		for _, hit := range b.Hits {
			out = append(out, hit.Node.ID)
		}
		return out
	}
	filtered, replyByType := searchAs(f.admin, map[string]any{
		"terms": []string{token}, "categories": []string{"FRAMINGS", "CONTRIBUTORS"}, "types": []string{"WHITEBOARD", "USER"},
	})
	require.Empty(t, replyByType.Errors)
	require.Len(t, filtered, 2)
	require.Equal(t, []uuid.UUID{framing}, ids(filtered[0]))
	require.Equal(t, []uuid.UUID{user}, ids(filtered[1]))
	require.Equal(t, new(1), filtered[0].Total)
	require.Equal(t, new(1), filtered[1].Total)
	memos, replyByType := searchAs(f.admin, map[string]any{
		"terms": []string{token}, "categories": []string{"FRAMINGS"}, "types": []string{"MEMO"},
	})
	require.Empty(t, replyByType.Errors)
	require.Len(t, memos, 1)
	require.Empty(t, memos[0].Hits)
	require.Equal(t, new(0), memos[0].Total)

	for _, c := range []struct {
		name  string
		actor uuid.UUID
		want  [][]uuid.UUID
	}{
		{"an admin of both spaces", f.admin, [][]uuid.UUID{{root}, {callout, draft, f.post}, {framing}, {response, reply}, {user, org}}},
		{"a member without access to the draft", f.outsider, [][]uuid.UUID{{root}, {callout}, {framing}, {response}, {user, org}}},
		{"the anonymous actor", entity.AnonymousActorID, [][]uuid.UUID{{root}, {callout}, {framing}, {response}, {user, org}}},
	} {
		buckets, answer := searchAs(c.actor, map[string]any{"terms": []string{token}, "size": 8})
		require.Empty(t, answer.Errors, c.name)
		require.Len(t, buckets, 5, c.name)
		for i, b := range buckets {
			require.Equal(t, []string{"SPACES", "COLLABORATION_TOOLS", "FRAMINGS", "CONTRIBUTIONS", "CONTRIBUTORS"}[i], b.Category)
			require.ElementsMatch(t, c.want[i], ids(b), "%s: %s", c.name, b.Category)
			require.Equal(t, new(len(c.want[i])), b.Total, "%s: %s", c.name, b.Category)
			require.Nil(t, b.Cursor)
			for j, hit := range b.Hits {
				require.Equal(t, 1/float64(j+1), hit.Score, "the score is the rank among the readable")
				require.Contains(t, hit.Matched, token)
				require.Nil(t, hit.Snippet, "not built yet")
				require.Nil(t, hit.Room, "not built yet")
				switch hit.Node.ID {
				case response, framing:
					require.Equal(t, []uuid.UUID{root, callout}, []uuid.UUID{hit.Space.ID, hit.ParentPost.ID}, "the nearest space and the containing callout")
				case callout:
					require.Nil(t, hit.ParentPost)
					require.Equal(t, root, hit.Space.ID)
				case user, org:
					require.Nil(t, hit.Space)
				}
			}
		}
	}

	// a hit's node is its authorized face read: a document hit answers the face fields the search overlay selects
	faced := f.do(t, f.outsider, `query($input:SearchInput!){search(input:$input){hits{node{
 ... on Document{id updatedAt docType engine} ... on Post{id updatedAt}}}}}`,
		map[string]any{"input": map[string]any{"terms": []string{token}, "categories": []string{"COLLABORATION_TOOLS", "FRAMINGS"}}})
	require.Empty(t, faced.Errors)
	var faces struct {
		Search []struct {
			Hits []struct {
				Node struct {
					ID        uuid.UUID
					UpdatedAt time.Time
					DocType   string
					Engine    string
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(faced.Data, &faces))
	require.Equal(t, callout, faces.Search[0].Hits[0].Node.ID)
	require.False(t, faces.Search[0].Hits[0].Node.UpdatedAt.IsZero(), "a post hit answers its face")
	document := faces.Search[1].Hits[0].Node
	require.Equal(t, framing, document.ID)
	require.False(t, document.UpdatedAt.IsZero())
	require.Equal(t, []string{"EXCALIDRAW", "yjs"}, []string{document.DocType, document.Engine})

	paged, answer := searchAs(f.admin, map[string]any{"terms": []string{token}, "size": 1, "categories": []string{"CONTRIBUTIONS"}})
	require.Empty(t, answer.Errors)
	require.NotNil(t, paged[0].Cursor)
	next, answer := searchAs(f.admin, map[string]any{"terms": []string{token}, "size": 1, "categories": []string{"CONTRIBUTIONS"},
		"cursors": map[string]string{"CONTRIBUTIONS": *paged[0].Cursor}})
	require.Empty(t, answer.Errors)
	require.Nil(t, next[0].Cursor, "no cursor after the last readable entry")
	require.Equal(t, 0.5, next[0].Hits[0].Score)
	require.ElementsMatch(t, []uuid.UUID{response, reply}, append(ids(paged[0]), ids(next[0])...))
	_, answer = searchAs(f.outsider, map[string]any{"terms": []string{token}, "size": 1, "categories": []string{"CONTRIBUTIONS"},
		"cursors": map[string]string{"CONTRIBUTIONS": *paged[0].Cursor}})
	require.Equal(t, []string{"VALIDATION"}, answer.codes(), "a cursor is bound to its actor")

	staged, answer := searchAs(f.outsider, map[string]any{"terms": []string{token}, "size": 4, "stage": now})
	require.Empty(t, answer.Errors)
	require.Equal(t, [][]uuid.UUID{{root}, {callout}, {framing}, {response}, ids(staged[4])},
		[][]uuid.UUID{ids(staged[0]), ids(staged[1]), ids(staged[2]), ids(staged[3]), ids(staged[4])}, "a stage narrows the content buckets only")
	require.Len(t, staged[4].Hits, 2)
	staged, answer = searchAs(f.outsider, map[string]any{"terms": []string{token}, "size": 4, "stage": later, "categories": []string{"COLLABORATION_TOOLS"}})
	require.Empty(t, answer.Errors)
	require.Empty(t, staged[0].Hits)

	scoped, answer := searchAs(f.admin, map[string]any{"terms": []string{token}, "size": 4, "scope": root})
	require.Empty(t, answer.Errors)
	require.ElementsMatch(t, []uuid.UUID{callout, draft}, ids(scoped[1]), "content under the scope only")
	require.Equal(t, []uuid.UUID{user}, ids(scoped[4]), "contributors holding the scope's entry role")
	require.Equal(t, new(2), scoped[1].Total, "content under the scope")
	require.Equal(t, new(1), scoped[4].Total, "contributors holding the scope's entry role")
	_, err = f.pool.Exec(ctx, `UPDATE credential SET expires_at=now()-interval '1 hour' WHERE actor_id=$1 AND resource_id=$2 AND role::text='member'`, user, root)
	require.NoError(t, err)
	expired, answer := searchAs(f.admin, map[string]any{"terms": []string{token}, "size": 4, "scope": root, "categories": []string{"CONTRIBUTORS"}})
	require.Empty(t, answer.Errors)
	require.Empty(t, expired[0].Hits, "an expired membership does not qualify as a scoped contributor")
	missing := uuid.New()
	for name, input := range map[string]map[string]any{
		"a scope the actor may not read": {"scope": f.space},
		"a scope that is no space":       {"scope": callout},
		"a scope that does not exist":    {"scope": missing},
		"a stage that does not exist":    {"stage": missing},
	} {
		input["terms"], input["size"], input["categories"] = []string{token}, 4, []string{"SPACES", "COLLABORATION_TOOLS", "CONTRIBUTORS"}
		buckets, answer := searchAs(f.outsider, input)
		require.Empty(t, answer.Errors, name)
		for _, b := range buckets {
			require.Empty(t, b.Hits, name)
			require.Nil(t, b.Cursor, name)
			require.Equal(t, new(0), b.Total, "counts as an empty scope: "+name)
		}
	}

	for name, input := range map[string]map[string]any{
		"six terms":              {"terms": []string{"a", "b", "c", "d", "e", "f"}},
		"a term of 129":          {"terms": []string{strings.Repeat("x", 129)}},
		"size × buckets > 40":    {"terms": []string{token}, "size": 9},
		"a repeated category":    {"terms": []string{token}, "categories": []string{"SPACES", "SPACES"}},
		"an unknown category":    {"terms": []string{token}, "categories": []string{"spaces"}},
		"a cursor not asked for": {"terms": []string{token}, "categories": []string{"SPACES"}, "cursors": map[string]string{"FRAMINGS": "x"}},
	} {
		_, answer := searchAs(f.outsider, input)
		require.Equal(t, []string{"VALIDATION"}, answer.codes(), name)
	}
	twice := f.do(t, f.outsider, `query($input:SearchInput!){a:search(input:$input){category} b:search(input:$input){category}}`,
		map[string]any{"input": map[string]any{"terms": []string{token}}})
	require.NotEmpty(t, twice.codes())
	for _, code := range twice.codes() {
		require.Equal(t, "VALIDATION", code, "one search selection per operation")
	}

	absent, err := searchadapter.New(searchadapter.Config{URL: endpoint, Prefix: "search-absent-" + strings.ReplaceAll(uuid.NewString(), "-", "")})
	require.NoError(t, err)
	search.Index = absent
	_, answer = searchAs(f.outsider, map[string]any{"terms": []string{token}})
	require.Equal(t, []string{"UNAVAILABLE"}, answer.codes(), "a missing index is unavailable, not empty")
	search.Index = index.Index

	assertSearchFaults(t, f, store, ctx, response, func() fileAnswer {
		_, answer := searchAs(f.admin, map[string]any{"terms": []string{token}, "size": 4, "scope": root, "stage": now})
		return answer
	})
	assertSearchBudget(t, f, index, store, ctx, token, post)
	assertSearchMovedContentScope(t, f, index, index.entry(t, ctx, store, f.post, token+"moved", "gallery", "callout"), root)
}

func assertSearchMovedContentScope(t *testing.T, f *fileFixture, index *searchIndex, current searchadapter.Document, oldScope uuid.UUID) {
	t.Helper()
	read := func(actor uuid.UUID, scope *uuid.UUID, visible bool) int {
		t.Helper()
		input := map[string]any{"terms": []string{current.DisplayName}, "categories": []string{"COLLABORATION_TOOLS"}}
		if scope != nil {
			input["scope"] = *scope
		}
		variables := map[string]any{"input": input}
		var answer fileAnswer
		if actor == entity.AnonymousActorID {
			answer = f.doAnonymous(t, bucketsDocument, variables)
		} else {
			answer = f.do(t, actor, bucketsDocument, variables)
		}
		require.Empty(t, answer.Errors)
		var data struct{ Search []searchedBucket }
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		require.Len(t, data.Search, 1)
		if visible {
			require.Len(t, data.Search[0].Hits, 1)
			require.Equal(t, current.ID, data.Search[0].Hits[0].Node.ID)
		} else {
			require.Empty(t, data.Search[0].Hits)
		}
		return answer.Extensions.SQLQueries + answer.Extensions.SQLControls
	}
	index.put(t, current)
	t.Logf("scope budget stable: member global=%d private=%d; anonymous global=%d private=%d",
		read(f.admin, nil, true), read(f.admin, &f.space, true),
		read(entity.AnonymousActorID, nil, false), read(entity.AnonymousActorID, &f.space, false))
	stale := current
	stale.Ancestors = []uuid.UUID{oldScope, entity.PlatformID}
	index.put(t, stale)
	read(f.admin, &oldScope, false) // The candidate is readable in its current space but belongs outside this scope.
	read(entity.AnonymousActorID, &oldScope, false)
	read(entity.AnonymousActorID, nil, false)
	read(f.admin, &f.space, false) // The index has yet to offer the candidate under its new scope.
	index.put(t, current)
	read(f.admin, &f.space, true)
}

// assertSearchFaults: a failing read of the read side fails the request, and a failing row read fails its caller.
func assertSearchFaults(t *testing.T, f *fileFixture, store *postgres.Store, ctx context.Context, response uuid.UUID, scoped func() fileAnswer) {
	t.Helper()
	for _, statement := range []string{"SearchSpineRows", "SearchStageOwner", "SearchScopeMembers"} {
		f.faults.fail.Store(&statement)
		answer := scoped()
		f.faults.fail.Store(nil)
		require.NotEmpty(t, answer.codes(), "a failed %s fails the request, never an empty answer", statement)
	}
	for _, statement := range []string{"SearchCategoryRows", "SearchTypeRows", "SearchHierarchyRows"} {
		f.faults.fail.Store(&statement)
		_, err := store.SearchDeclarations(ctx)
		f.faults.fail.Store(nil)
		require.Error(t, err, statement)
	}
	statement := "SearchSpineRows"
	f.faults.fail.Store(&statement)
	_, err := store.SearchEntities(ctx, []uuid.UUID{response})
	f.faults.fail.Store(nil)
	require.Error(t, err, statement)
}

// assertSearchBudget measures the anonymous five-bucket request whose content candidates are all unreadable.
func assertSearchBudget(t *testing.T, f *fileFixture, index *searchIndex, store *postgres.Store, ctx context.Context, token string,
	post func(parent uuid.UUID, name, state string, stage *uuid.UUID) uuid.UUID) {
	t.Helper()
	hidden := make([]searchadapter.Document, 0, 90)
	for range 30 {
		parent := post(f.space, token+" hidden", "published", nil)
		under := post(parent, token+" hidden", "published", nil)
		var doc uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role) VALUES(create_entity_with_profile('document',$1,NULL,'d',NULL,NULL,$2,
 'excalidraw'),'excalidraw','content') RETURNING id`, parent, f.admin).Scan(&doc))
		hidden = append(hidden, index.entry(t, ctx, store, parent, "hidden"+token, "text", "callout"),
			index.entry(t, ctx, store, under, "hidden"+token, "text", "response"), index.entry(t, ctx, store, doc, "hidden"+token, "excalidraw", "callout"))
	}
	index.put(t, hidden...)
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range testkit.BudgetWarmups + testkit.BudgetMeasurements {
		start := time.Now()
		answer := f.doAnonymous(t, bucketsDocument, map[string]any{"input": map[string]any{"terms": []string{"hidden" + token}, "size": 8}})
		require.Empty(t, answer.Errors)
		var data struct{ Search []searchedBucket }
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		for _, b := range data.Search {
			require.Empty(t, b.Hits)
		}
		samples = append(samples, testkit.BudgetSample{SQLQueries: answer.Extensions.SQLQueries, Elapsed: time.Since(start)})
	}
	t.Logf("anonymous five buckets, %d unreadable candidates: %d statements", len(hidden), samples[0].SQLQueries)
	testkit.AssertBudget(t, bucketsDocument, "five buckets, every content candidate unreadable", samples)
}
