package graphql_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestReadMetaStartupRejectsMissingVisualConstraints(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	_, err := pool.Exec(ctx, `UPDATE entity_type_config SET options=options-'visual_constraints' WHERE entity_type='platform'`)
	require.NoError(t, err)
	_, err = postgres.LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.ErrorContains(t, err, "registry: platform.visual_constraints is required")
}

const readMetaDocument = `query ReadMeta($id: UUID!) {
  node(id: $id) { id ... on Space { about { displayName location facets { namespace name value } } } }
}`

// ReadMeta over HTTP: the About of a node read carries every configured extension its reader's tier admits, null when unset;
// an extension the tier denies is absent, never null.
func TestReadMetaOverHTTPAsAnonymousMemberAndAdmin(t *testing.T) {
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
	 SELECT $1,t.id,'{"why":"To learn","who":"Everyone"}',$2 FROM attribute_type t WHERE t.namespace='core' AND t.name='purpose'`, f.space, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE profile SET location='{"city":"Delft","country":"NL"}' WHERE entity_id=$1`, f.space)
	require.NoError(t, err)
	ask := func(actor app.ActorContext) map[string]any {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": readMetaDocument, "variables": map[string]any{"id": f.space}})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(ctx, actor), http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
		var result struct {
			Data struct {
				Node struct{ About map[string]any }
			}
			Errors []any
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		require.Empty(t, result.Errors, response.Body.String())
		return result.Data.Node.About
	}
	facets := func(about map[string]any) map[string]any {
		out := map[string]any{}
		for _, raw := range about["facets"].([]any) {
			facet := raw.(map[string]any)
			out[facet["namespace"].(string)+"."+facet["name"].(string)] = facet["value"]
		}
		return out
	}
	for _, actor := range []app.ActorContext{{Requester: f.admin, Effective: f.admin}, {Requester: f.member, Effective: f.member}} {
		about := ask(actor)
		got := facets(about)
		require.Equal(t, map[string]any{"why": "To learn", "who": "Everyone"}, got["core.purpose"])
		require.Contains(t, got, "core.guidelines", "configured: present")
		require.Nil(t, got["core.guidelines"], "configured, unset: null")
		location := about["location"].(map[string]any) // every configured leaf, null when unset
		require.Equal(t, "Delft", location["city"])
		require.Equal(t, "NL", location["country"])
	}
	anonymous := facets(ask(app.ActorContext{Anonymous: true}))
	require.Equal(t, map[string]any{"why": "To learn", "who": "Everyone"}, anonymous["core.purpose"], "READ_META tier: readable")
	require.NotContains(t, anonymous, "core.guidelines", "READ tier denied: absent, not null")
}

// ReadMeta and the tree share their formatter, including the four stored image slots.
func TestReadMetaParentAndChildImagesOverHTTP(t *testing.T) {
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1::text,true),set_config('app.requester',$1::text,true)`, f.admin)
	require.NoError(t, err)
	avatars := map[uuid.UUID]uuid.UUID{}
	for _, owner := range []uuid.UUID{f.space, f.first} {
		hash := sha256.Sum256([]byte("avatar " + owner.String()))
		_, err = tx.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,gen_random_uuid()::text,4,true)`, hash[:])
		require.NoError(t, err)
		var file uuid.UUID
		metadata := `{"format":"png","format_version":1,"imageAspectRatio":7,"imageWidth":800,"imageHeight":100}`
		if owner == f.first {
			metadata = `{"format":"png","format_version":1,"imageHeight":100}`
		}
		require.NoError(t, tx.QueryRow(ctx, `INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
		 VALUES(entity_bucket($1),$2,'image/png',4,'avatar.png',$3,$4::jsonb) RETURNING id`, owner, hash[:], f.admin, metadata).Scan(&file))
		for _, statement := range []string{`UPDATE file SET owner_entity_id=$1 WHERE id=$2`, `UPDATE profile SET avatar_file_id=$2 WHERE entity_id=$1`} {
			_, err = tx.Exec(ctx, statement, owner, file)
			require.NoError(t, err, statement)
		}
		avatars[owner] = file
	}
	_, err = tx.Exec(ctx, `UPDATE profile SET banner_file_id=$2,banner_alt='Visible banner',
		banner_wide_file_id=$2,banner_wide_alt='Wide banner',card_file_id=$2 WHERE entity_id=$1`, f.space, avatars[f.space])
	require.NoError(t, err)
	var reference uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO link(owner_entity_id,role,uri,title,description,sort_order,file_id)
	  SELECT $1,t.id,'https://example.test/reference','Reference title','Reference description',3,$2
	  FROM attribute_type t WHERE t.namespace='core.link_role' AND t.name='reference' RETURNING id`, f.space, avatars[f.space]).Scan(&reference))
	require.NoError(t, tx.Commit(ctx))
	const document = `query($id: UUID!, $ids: [UUID!]!) {
	  node(id: $id) { ... on Space { about { facets { namespace name value } }
	    parent { about { facets { namespace name value } } links { id role uri title description sortOrder file { id mime size url } } } } }
	  readMeta(ids: $ids) { id meta { facets { namespace name value } } }
	}`
	for _, actor := range []app.ActorContext{{Anonymous: true}, {Requester: f.member, Effective: f.member}, {Requester: f.admin, Effective: f.admin},
		{Requester: f.subAdmin, Effective: f.subAdmin}} {
		body, err := json.Marshal(map[string]any{"query": document, "variables": map[string]any{"id": f.first, "ids": []uuid.UUID{f.first, f.space, uuid.New()}}})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(ctx, actor), http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
		var result struct {
			Data struct {
				Node *struct {
					About  struct{ Facets metaResponseFacets }
					Parent *struct {
						About struct{ Facets metaResponseFacets }
						Links []map[string]any
					}
				}
				ReadMeta []struct {
					ID   uuid.UUID
					Meta struct{ Facets metaResponseFacets }
				}
			}
			Errors []any
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		require.Empty(t, result.Errors, response.Body.String())
		metadata := map[uuid.UUID]metaResponseFacets{}
		for _, row := range result.Data.ReadMeta {
			require.Contains(t, avatars, row.ID)
			metadata[row.ID] = row.Meta.Facets
		}
		if result.Data.Node == nil {
			require.NotContains(t, metadata, f.first)
			continue
		}
		about := result.Data.Node.About.Facets
		require.Equal(t, avatars[f.first].String(), about.image("avatar")["file_id"])
		require.Contains(t, about.image("avatar"), "aspect_ratio")
		require.Equal(t, 1.0, about.image("avatar")["aspect_ratio"], "avatar uses its fixed slot ratio")
		require.Equal(t, about, metadata[f.first])
		require.Contains(t, about.profile(), "banner_wide", "an unset configured slot is present")
		require.Nil(t, about.image("banner_wide"))
		parent := result.Data.Node.Parent.About.Facets
		require.Equal(t, avatars[f.space].String(), parent.image("avatar")["file_id"])
		require.Equal(t, 1.0, parent.image("avatar")["aspect_ratio"], "avatar ignores file ratio")
		require.Equal(t, 1.6, parent.image("card")["aspect_ratio"], "card ignores file ratio")
		require.Equal(t, map[string]any{
			"file_id": avatars[f.space].String(), "alt": "Visible banner", "aspect_ratio": 7.0,
		}, parent.image("banner"))
		require.Equal(t, avatars[f.space].String(), parent.image("banner_wide")["file_id"])
		require.Equal(t, 10.0, parent.image("banner_wide")["aspect_ratio"], "wide banner uses its fixed declared ratio")
		require.Equal(t, parent, metadata[f.space])
		if actor.Effective == f.admin || actor.Effective == f.member {
			require.Len(t, result.Data.Node.Parent.Links, 1)
			typedLink := result.Data.Node.Parent.Links[0]
			requireMetaReference(t, typedLink, reference, avatars[f.space])
			require.Equal(t, "/api/files/"+avatars[f.space].String(), typedLink["file"].(map[string]any)["url"])
			assertMetaLinkFacet(t, parent, reference, avatars[f.space])
		}
	}
}

// Declare a second typed links consumer without changing the seeded Space policy.
func declareMetaLinks(t *testing.T, f *spaceWritesFixture, types ...string) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), `UPDATE entity_type_config SET read_field_privileges=ARRAY(
  SELECT ROW(p.field,p.privilege)::authz_read_field_privilege FROM unnest(read_field_privileges) p WHERE p.field<>'links'
  UNION ALL SELECT ROW('links','READ_META')::authz_read_field_privilege)
 WHERE entity_type::text=ANY($1::text[])`, types)
	require.NoError(t, err)
	reloadReadMetaRegistry(t, f)
}

func reloadReadMetaRegistry(t *testing.T, f *spaceWritesFixture) {
	t.Helper()
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	f.store.SetRegistry(registry)
}

func TestReadMetaTypedLinksFollowDeclarationsOverHTTP(t *testing.T) {
	f := newSpaceWritesFixture(t)
	stored := map[uuid.UUID]uuid.UUID{}
	for _, owner := range []uuid.UUID{f.space, f.admin} {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO link(owner_entity_id,role,uri,sort_order)
 SELECT $1,t.id,'https://example.test/reference',0 FROM attribute_type t
 WHERE t.namespace='core.link_role' AND t.name='reference' RETURNING id`, owner).Scan(&id))
		stored[owner] = id
	}
	declareMetaLinks(t, f, "user")
	const query = `query($space: UUID!, $actor: UUID!) {
  space: node(id: $space) { ... on Space { links { id } } }
  actor: node(id: $actor) { ... on User { links { id } } }
}`
	result := f.do(t, f.admin, query, map[string]any{"space": f.space, "actor": f.admin})
	require.Empty(t, result.Errors)
	for node, owner := range map[string]uuid.UUID{"space": f.space, "actor": f.admin} {
		require.JSONEq(t, `{"links":[{"id":"`+stored[owner].String()+`"}]}`, string(result.Data[node]))
	}
	_, err := f.pool.Exec(t.Context(), `UPDATE entity_type_config SET read_field_privileges=ARRAY(
 SELECT ROW(p.field,p.privilege)::authz_read_field_privilege FROM unnest(read_field_privileges) p WHERE p.field<>'links')
 WHERE entity_type='space'`)
	require.NoError(t, err)
	reloadReadMetaRegistry(t, f)
	result = f.do(t, f.admin, query, map[string]any{"space": f.space, "actor": f.admin})
	require.Empty(t, result.Errors)
	require.JSONEq(t, `{"links":null}`, string(result.Data["space"]))
	require.JSONEq(t, `{"links":[{"id":"`+stored[f.admin].String()+`"}]}`, string(result.Data["actor"]))
}

func assertMetaLinkFacet(t *testing.T, facets metaResponseFacets, id, file uuid.UUID) {
	t.Helper()
	for _, facet := range facets {
		if facet.Namespace == "core" && facet.Name == "link_role.reference" {
			links := facet.Value.([]any)
			require.Len(t, links, 1)
			link := links[0].(map[string]any)
			requireMetaReference(t, link, id, file)
			require.Equal(t, map[string]any{"id": file.String(), "mime": "image/png", "size": float64(4)}, link["file"])
			return
		}
	}
	t.Fatal("missing reference link facet")
}

func requireMetaReference(t *testing.T, link map[string]any, id, file uuid.UUID) {
	t.Helper()
	require.Equal(t, id.String(), link["id"])
	require.Equal(t, "reference", link["role"])
	require.Equal(t, "https://example.test/reference", link["uri"])
	require.Equal(t, "Reference title", link["title"])
	require.Equal(t, "Reference description", link["description"])
	require.EqualValues(t, 3, link["sortOrder"])
	require.Equal(t, file.String(), link["file"].(map[string]any)["id"])
}

type metaResponseFacets []struct {
	Namespace, Name string
	Value           any
}

func (facets metaResponseFacets) profile() map[string]map[string]any {
	values := map[string]map[string]any{}
	for _, facet := range facets {
		if facet.Namespace == "profile" {
			value, _ := facet.Value.(map[string]any)
			values[facet.Name] = value
		}
	}
	return values
}

func (facets metaResponseFacets) image(slot string) map[string]any {
	return facets.profile()[slot]
}

func imageFromAbout(about any, slot string) map[string]any {
	for _, raw := range about.(map[string]any)["facets"].([]any) {
		facet := raw.(map[string]any)
		if facet["namespace"] == "profile" && facet["name"] == slot {
			value, _ := facet["value"].(map[string]any)
			return value
		}
	}
	return nil
}

// About.location over HTTP: the location as stored (cmd/importer/about/profiles_write.sql:3-5: top-level lat, lng),
// each stored key by the tier the registry's paths map onto it.
func TestReadMetaLocationOverHTTP(t *testing.T) {
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	// with location.lat's own entry gone, the stored lat takes location.geoLocation.latitude's tier (READ here); lng keeps
	// location.lng's READ_USER_SETTINGS
	_, err := f.pool.Exec(ctx, `UPDATE entity_type_config SET read_field_privileges=ARRAY(SELECT ROW(r.field,CASE WHEN r.field='location.geoLocation.latitude'
	 THEN 'READ'::authz_privilege ELSE r.privilege END)::authz_read_field_privilege FROM unnest(read_field_privileges) r WHERE r.field<>'location.lat')
	 WHERE entity_type='user'`)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE profile SET location='{"city":"Delft","country":"NL","addressLine1":"Main street 1","lat":52.01,"lng":4.36}'
	 WHERE entity_id=$1`, f.member)
	require.NoError(t, err)
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	f.store.SetRegistry(registry) // ReadMeta's definitions load at startup: the changed declaration reads as after a restart
	location := func(actor app.ActorContext) map[string]any {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": `query($id: UUID!) { node(id: $id) { ... on User { about { location } } } }`,
			"variables": map[string]any{"id": f.member}})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(ctx, actor), http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
		var result struct {
			Data struct {
				Node struct {
					About struct{ Location map[string]any }
				}
			}
			Errors []any
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		require.Empty(t, result.Errors, response.Body.String())
		return result.Data.Node.About.Location
	}
	require.Equal(t, map[string]any{"city": "Delft", "country": "NL", "lat": 52.01},
		location(app.ActorContext{Requester: f.stranger, Effective: f.stranger}), "a READ holder: lat by its mapped tier, no street, no lng")
	self := location(app.ActorContext{Requester: f.member, Effective: f.member})
	require.Equal(t, 52.01, self["lat"])
	require.Equal(t, 4.36, self["lng"], "the user: both coordinates")
	require.Equal(t, "Main street 1", self["addressLine1"])
	require.NotContains(t, self, "geoLocation", "served as stored")
}

func TestReadMetaFacetFiltersAndCursorOverHTTP(t *testing.T) {
	f := newSpaceWritesFixture(t)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
  SELECT $1,t.id,'{"why":"To learn","who":"Everyone"}',$2 FROM attribute_type t WHERE t.namespace='core' AND t.name='purpose'`, f.space, f.admin)
	require.NoError(t, err)
	const document = `query($root:UUID!, $names:[String!], $after:String, $include:Boolean!) {
   readMeta(ids:[$root]) { meta {
     ...ProfileFacets
     purpose: facets(names:["purpose"]) { namespace name value }
     none: facets(names:[]) { name }
     skipped: facets @include(if:$include) { name }
   } }
   subtree(root:$root,maxDepth:1,types:["space"],first:1,after:$after) {
     edges { node { id ... on Space { about { ...ProfileFacets } } } }
     pageInfo { endCursor hasNextPage }
   }
 }
 fragment ProfileFacets on About {
   image: facets(namespace:"profile",names:$names) { namespace name value }
 }`
	vars := map[string]any{"root": f.space, "names": []string{"card"}, "include": false}
	response := f.do(t, f.admin, document, vars)
	require.Empty(t, response.Errors)
	var readMeta []any
	require.NoError(t, json.Unmarshal(response.Data["readMeta"], &readMeta))
	require.Len(t, readMeta, 1)
	meta := readMeta[0].(map[string]any)["meta"].(map[string]any)
	card := []any{map[string]any{"namespace": "profile", "name": "card", "value": nil}}
	require.Equal(t, card, meta["image"])
	require.Equal(t, []any{map[string]any{"namespace": "core", "name": "purpose", "value": map[string]any{"why": "To learn", "who": "Everyone"}}}, meta["purpose"])
	require.Equal(t, []any{}, meta["none"])
	require.NotContains(t, meta, "skipped")
	var page map[string]any
	require.NoError(t, json.Unmarshal(response.Data["subtree"], &page))
	node := func(page map[string]any) map[string]any {
		edges := page["edges"].([]any)
		require.Len(t, edges, 1)
		return edges[0].(map[string]any)["node"].(map[string]any)
	}
	first := node(page)
	require.Equal(t, card, first["about"].(map[string]any)["image"])
	info := page["pageInfo"].(map[string]any)
	require.Equal(t, true, info["hasNextPage"])
	vars["after"] = info["endCursor"]
	next := f.do(t, f.admin, document, vars)
	require.Empty(t, next.Errors)
	require.NoError(t, json.Unmarshal(next.Data["subtree"], &page))
	require.NotEqual(t, first["id"], node(page)["id"])
	vars["names"] = []string{"avatar"}
	f.refused(t, f.do(t, f.admin, document, vars), "VALIDATION")
}

func TestReadMetaWithStagesAndStorageOverHTTP(t *testing.T) {
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
	 SELECT $1,t.id,'{"why":"To learn","who":"Everyone"}',$2 FROM attribute_type t
	 WHERE t.namespace='core' AND t.name='purpose'`, f.space, f.admin)
	require.NoError(t, err)
	var stage uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `WITH stage_set AS (
	 INSERT INTO choice_set(owner_entity_id,attribute_type_id,name)
	 SELECT $1,id,options->>'instance_name' FROM attribute_type WHERE namespace='core' AND name='stage'
	 RETURNING id
	)
	INSERT INTO choice(choice_set_id,value,settings) SELECT id,'First','{"visible":true}' FROM stage_set RETURNING id`, f.space).Scan(&stage))
	_, err = f.pool.Exec(ctx, `UPDATE space SET current_stage_id=$2 WHERE id=$1`, f.space, stage)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE storage_bucket SET max_file_size=123456 WHERE entity_id=$1`, f.space)
	require.NoError(t, err)

	const document = `query($id:UUID!){node(id:$id){... on Space{
	  about{facets(namespace:"core",names:["purpose"]){name value}}
	  currentStage{id settings}
	  stages{id}
	  storage{maxFileSize}
	}}}`
	result := f.do(t, f.admin, document, map[string]any{"id": f.space})
	require.Empty(t, result.Errors)
	require.JSONEq(t, `{
	  "about":{"facets":[{"name":"purpose","value":{"why":"To learn","who":"Everyone"}}]},
	  "currentStage":{"id":"`+stage.String()+`","settings":{"visible":true}},
	  "stages":[{"id":"`+stage.String()+`"}],
	  "storage":{"maxFileSize":123456}
	}`, string(result.Data["node"]))
}
