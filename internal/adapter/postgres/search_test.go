package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/entity"
)

func (f *searchFixture) tag(t *testing.T, owner uuid.UUID, values ...string) {
	t.Helper()
	_, err := f.pool.Exec(f.ctx, `WITH tagset AS (
 INSERT INTO choice_set(owner_entity_id,attribute_type_id,name)
 SELECT $1,id,COALESCE(options->>'instance_name','default') FROM attribute_type WHERE namespace='core' AND name='tags'
 ON CONFLICT DO NOTHING RETURNING id
), added AS (
 INSERT INTO choice(choice_set_id,value) SELECT tagset.id,v FROM tagset CROSS JOIN unnest($2::text[]) v RETURNING id
) INSERT INTO label(entity_id,value_id) SELECT $1,id FROM added`, owner, values)
	require.NoError(t, err)
}

func TestSearchRowsReadEachIndexedTypeAsStored(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	var deep uuid.UUID // a response's document: four levels below the platform
	require.NoError(t, f.pool.QueryRow(f.ctx, `INSERT INTO document(id,doc_type,role)
 VALUES(create_entity_with_profile('document',$1,NULL,'Deep',NULL,NULL,$2,'richtext'),'richtext','content') RETURNING id`, f.response, f.user).Scan(&deep))
	_, err := f.pool.Exec(f.ctx, `UPDATE profile SET tagline='Tag line',description='Body',location='{"city":"Delft","country":"NL"}' WHERE entity_id=$1`, f.callout)
	require.NoError(t, err)
	f.tag(t, f.callout, "Zebra", "Bee")
	_, err = f.pool.Exec(f.ctx, "ANALYZE public.choice, public.choice_set")
	require.NoError(t, err)
	var template, templatePost uuid.UUID
	require.NoError(t, f.pool.QueryRow(f.ctx, `INSERT INTO template(id,kind,settings) VALUES(create_entity_with_profile('template',$1,NULL,'Search template',p_created_by=>$2),'post','{}') RETURNING id`, f.space, f.user).Scan(&template))
	require.NoError(t, f.pool.QueryRow(f.ctx, `INSERT INTO post(id,content_kind) VALUES(create_entity_with_profile('post',$1,NULL,'Template body',NULL,NULL,$2),'text') RETURNING id`, template, f.user).Scan(&templatePost))
	_, err = f.pool.Exec(f.ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1,id,'true',$1 FROM attribute_type WHERE namespace='core' AND name='service_profile'`, f.user)
	require.NoError(t, err)

	_, err = f.pool.Exec(f.ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1,id,'{"why":"Test reason","who":"Test people"}',$2 FROM attribute_type WHERE namespace='core' AND name='purpose'`, f.space, f.user)
	require.NoError(t, err)

	rows, err := f.store.SearchEntities(f.ctx, []uuid.UUID{f.space, f.callout, f.response, f.doc, deep, f.user, f.org, templatePost, entity.PlatformID, uuid.New()})
	require.NoError(t, err)
	byID := map[uuid.UUID]SearchEntity{}
	for _, r := range rows {
		byID[r.ID] = r
	}
	require.Len(t, byID, 9, "an unknown id has no row")
	callout := byID[f.callout]
	require.Equal(t, "post", callout.Type)
	require.Equal(t, "text", callout.ContentKind)
	require.Equal(t, "Search callout", *callout.DisplayName)
	require.JSONEq(t, `{"city":"Delft","country":"NL"}`, string(callout.Location))
	require.ElementsMatch(t, []string{"Zebra", "Bee"}, callout.Tags)
	require.Empty(t, byID[f.space].Tags)
	require.Equal(t, "Test reason", byID[f.space].Why)
	require.Equal(t, "Test people", byID[f.space].Who)
	require.Empty(t, callout.Why)
	require.Nil(t, byID[f.doc].ContentFile)
	require.Empty(t, byID[f.doc].ContentHash)
	require.Equal(t, []uuid.UUID{f.space, entity.PlatformID}, ids(callout.Ancestors))
	require.Equal(t, "excalidraw", byID[f.doc].DocType)
	require.Equal(t, "content", byID[f.doc].DocRole)
	require.Equal(t, []uuid.UUID{f.response, f.callout, f.space, entity.PlatformID}, ids(byID[deep].Ancestors), "the walk ends at the platform")
	require.Empty(t, byID[entity.PlatformID].Ancestors, "the platform's own walk stops at itself")
	require.True(t, byID[f.user].ServiceProfile)
	require.False(t, byID[f.org].ServiceProfile)
	require.True(t, byID[templatePost].Authoring)
	require.False(t, callout.Authoring)

	var tombstone uuid.UUID
	require.NoError(t, f.pool.QueryRow(f.ctx, `WITH gone AS (DELETE FROM post WHERE id=$1) UPDATE entity SET entity_type='tombstone' WHERE id=$1 RETURNING id`, f.response).Scan(&tombstone))
	rows, err = f.store.SearchEntities(f.ctx, []uuid.UUID{tombstone})
	require.NoError(t, err)
	require.Equal(t, "tombstone", rows[0].Type)

	descendants, err := f.store.SearchDescendants(f.ctx, []uuid.UUID{f.space}, []string{"post", "document"})
	require.NoError(t, err)
	require.ElementsMatch(t, []uuid.UUID{f.callout, f.doc, deep, templatePost}, descendants, "the tombstone is not an indexed type; a template body is (it is judged later)")
}

func TestSearchRowsDeclarationsAndKeysetWalk(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	// With real statistics PostgreSQL can choose a sequential scan for the small startup catalogue.
	_, err := f.pool.Exec(f.ctx, "ANALYZE entity_type_allowed_hierarchy")
	require.NoError(t, err)
	declarations, err := f.store.SearchDeclarations(f.ctx)
	require.NoError(t, err)
	names := make([]string, len(declarations.Categories))
	for i, c := range declarations.Categories {
		names[i] = c.Name
		require.NotEmpty(t, c.Tuples, c.Name)
	}
	require.Equal(t, []string{"SPACES", "COLLABORATION_TOOLS", "FRAMINGS", "CONTRIBUTIONS", "CONTRIBUTORS"}, names)
	require.True(t, declarations.Types["user"].ServiceProfileExcluded)
	require.True(t, declarations.Types["guest"].Excluded)
	require.Equal(t, []bool{false, false, false, false, true}, []bool{declarations.Categories[0].Members, declarations.Categories[1].Members,
		declarations.Categories[2].Members, declarations.Categories[3].Members, declarations.Categories[4].Members},
		"the declared hierarchy places spaces, posts and documents under a space, and no actor")
	require.ElementsMatch(t, []string{"space", "post", "document", "user", "organization"}, declarations.Indexed)

	seen := map[uuid.UUID]int{}
	var after uuid.UUID
	for {
		page, err := f.store.SearchEntityIDsAfter(f.ctx, []string{"post", "document"}, after, 2)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		for _, id := range page {
			seen[id]++
		}
		after = page[len(page)-1]
	}
	for _, id := range []uuid.UUID{f.callout, f.response, f.doc} {
		require.Equal(t, 1, seen[id], "the keyset walk visits every id once")
	}
}

func ids(ancestors []SearchAncestor) []uuid.UUID {
	out := make([]uuid.UUID, len(ancestors))
	for i, a := range ancestors {
		out[i] = a.ID
	}
	return out
}
