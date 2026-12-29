package graphql_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSpaceTagsCountsTheReadableStageAndContributionsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	var stages uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice_set(owner_entity_id,attribute_type_id,name,settings)
 SELECT $1,id,options->>'instance_name','{"min":1,"max":8}' FROM attribute_type
 WHERE namespace='core' AND name='stage' RETURNING id`, f.space).Scan(&stages))
	stage := func(name string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice(choice_set_id,value) VALUES($1,$2) RETURNING id`, stages, name).Scan(&id))
		return id
	}
	active, other := stage("Current"), stage("Other")
	post := func(parent, creator uuid.UUID, phase *uuid.UUID, state string, tags ...string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,stage_id,allowed_response_types)
 VALUES(create_entity_with_profile('post',$1,NULL,'Tag fixture',NULL,NULL,$2),'text',$3,
 CASE WHEN $3::uuid IS NULL THEN '{}'::text[] ELSE ARRAY['post'] END) RETURNING id`,
			parent, creator, phase).Scan(&id))
		_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,$2::text)::authz_scalar
 WHERE entity_id=$1 AND fact_id='draft_filter'`, id, state)
		require.NoError(t, err)
		_, err = f.pool.Exec(ctx, `WITH tagset AS (
 INSERT INTO choice_set(owner_entity_id,attribute_type_id,name)
 SELECT $1,id,COALESCE(options->>'instance_name','default') FROM attribute_type
 WHERE namespace='core' AND name='tags' RETURNING id
 ), added AS (
 INSERT INTO choice(choice_set_id,value) SELECT tagset.id,v.tag FROM tagset CROSS JOIN unnest($2::text[]) v(tag) RETURNING id
 ) INSERT INTO label(entity_id,value_id) SELECT $1,id FROM added`, id, tags)
		require.NoError(t, err)
		return id
	}
	visible := post(f.space, f.admin, &active, "published", "Zebra", "Bee")
	post(visible, f.member, nil, "published", "Bee", "Aster")
	post(f.space, f.admin, &active, "draft", "Draft")
	post(f.space, f.admin, &other, "published", "Other")
	const query = `query($space:UUID!,$stage:UUID){spaceTags(space:$space,stage:$stage){tag count}}`
	const stageFeed = `query($space:UUID!,$stage:UUID,$kinds:[String!]){
 spacePosts(space:$space,stage:$stage,kinds:$kinds,first:1){tagCounts{tag count} edges{node{id sortOrder}}}
}`
	read := func(caller uuid.UUID, phase *uuid.UUID) string {
		t.Helper()
		response := f.do(t, caller, query, map[string]any{"space": f.space, "stage": phase})
		require.Empty(t, response.Errors)
		if caller == f.member || caller == f.admin {
			feed := f.do(t, caller, stageFeed, map[string]any{"space": f.space, "stage": phase})
			require.Empty(t, feed.Errors)
			var page struct{ TagCounts json.RawMessage }
			require.NoError(t, json.Unmarshal(feed.Data["spacePosts"], &page))
			require.JSONEq(t, string(response.Data["spaceTags"]), string(page.TagCounts))
			filtered := f.do(t, caller, stageFeed, map[string]any{"space": f.space, "stage": phase, "kinds": []string{"text"}})
			require.Empty(t, filtered.Errors)
			require.NoError(t, json.Unmarshal(filtered.Data["spacePosts"], &page))
			require.JSONEq(t, `null`, string(page.TagCounts))
		}
		return string(response.Data["spaceTags"])
	}
	require.JSONEq(t, `[{"tag":"Bee","count":2},{"tag":"Aster","count":1},{"tag":"Zebra","count":1}]`, read(f.member, &active))
	require.JSONEq(t, `[{"tag":"Other","count":1}]`, read(f.member, &other))
	require.JSONEq(t, `[{"tag":"Bee","count":2},{"tag":"Aster","count":1},{"tag":"Other","count":1},{"tag":"Zebra","count":1}]`, read(f.member, nil))
	require.JSONEq(t, `[{"tag":"Bee","count":2},{"tag":"Aster","count":1},{"tag":"Draft","count":1},{"tag":"Zebra","count":1}]`, read(f.admin, &active))
	require.JSONEq(t, `[]`, read(f.stranger, &active))
	require.JSONEq(t, `[]`, read(uuid.Nil, &active))
}
