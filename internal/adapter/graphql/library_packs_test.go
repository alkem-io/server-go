package graphql_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

const libraryPacks = `query($terms: [String!], $first: Int, $after: String) {
 library(filter: { itemType: INNOVATION_PACK, terms: $terms }, first: $first, after: $after) {
  totalCount edges { cursor node { id entityType ... on InnovationPack { about { displayName description } } } }
  pageInfo { hasNextPage hasPreviousPage endCursor } } }`

// The innovation library lists the listed packs whose discovery scope is public, each term in the display name,
// the description or a tag, promoted first, then newest (legacy library.service.ts:202-223 at 77fb57b60), for an anonymous
// and a signed-in viewer; a page of one crosses from the promoted to the unpromoted group exactly.
func TestLibraryPacksOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	pack := func(name, description, scope string, created time.Time, tags ...string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_entity_with_profile('innovation_pack',$1,$2,$3,NULL,$4,$5)`,
			f.account, "pack-"+uuid.NewString(), name, description, f.owner.Requester).Scan(&id))
		_, err := f.pool.Exec(t.Context(), `INSERT INTO innovation_pack(id,listed,discovery_scope) VALUES($1,true,$2)`, id, scope)
		require.NoError(t, err)
		dateAndTag(t, f, id, created, tags...)
		return id
	}
	day := func(year int) time.Time { return time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC) }
	oldest := pack("Oldest pack", "", "public", day(2020))
	middle := pack("Middle pack", "a garden of ideas", "public", day(2021))
	newer := pack("Newer pack", "", "public", day(2022), "Gardening")
	pack("Organization pack", "garden", "own_organization", day(2023))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	 VALUES($1,'innovation_pack','promote',ROW('boolean',true,NULL,NULL)::authz_scalar),($2,'innovation_pack','promote',ROW('boolean',false,NULL,NULL)::authz_scalar)
	 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`,
		oldest, middle)
	require.NoError(t, err)

	type page struct {
		Library struct {
			TotalCount int
			Edges      []struct {
				Node struct {
					ID         uuid.UUID
					EntityType string
					About      struct{ DisplayName string }
				}
			}
			PageInfo struct {
				HasNextPage, HasPreviousPage bool
				EndCursor                    *string
			}
		}
	}
	read := func(actor app.ActorContext, terms []string, first int, after *string) (page, int) {
		t.Helper()
		answer := f.request(t, actor, libraryPacks, map[string]any{"terms": terms, "first": first, "after": after})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		require.LessOrEqual(t, answer.Extensions.SQLQueries, testkit.Budget(t, libraryPacks).MaxSQL)
		var result page
		require.NoError(t, json.Unmarshal(answer.Data["library"], &result.Library))
		return result, answer.Extensions.SQLQueries
	}
	listed := func(actor app.ActorContext, terms []string) []uuid.UUID {
		t.Helper()
		ids := []uuid.UUID{}
		for after := (*string)(nil); ; {
			result, _ := read(actor, terms, 1, after)
			require.Equal(t, after != nil, result.Library.PageInfo.HasPreviousPage)
			for _, edge := range result.Library.Edges {
				require.Equal(t, "innovation_pack", edge.Node.EntityType)
				ids = append(ids, edge.Node.ID)
			}
			if !result.Library.PageInfo.HasNextPage {
				return ids
			}
			after = result.Library.PageInfo.EndCursor
		}
	}
	for _, viewer := range []app.ActorContext{{Anonymous: true}, f.stranger} {
		require.Equal(t, []uuid.UUID{oldest, f.listed, newer, middle}, listed(viewer, nil))
		require.Equal(t, []uuid.UUID{newer, middle}, listed(viewer, []string{"garden"}))
	}
	full, statements := read(f.stranger, nil, 20, nil)
	require.Equal(t, 4, full.Library.TotalCount)
	require.Equal(t, "Oldest pack", full.Library.Edges[0].Node.About.DisplayName)
	t.Logf("library packs sql=%d", statements)

	// the newest listed pack promoted too, a hidden promoted pack and a hidden oldest one: each visible pack is served once,
	// promoted first, then newest, the total is the walk's length and no hidden pack anchors a page or makes a next page
	hiddenPromoted := pack("Hidden promoted pack", "", "own_organization", day(2019))
	pack("Hidden oldest pack", "", "own_organization", day(2010))
	_, err = f.pool.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	 SELECT id,'innovation_pack','promote',ROW('boolean',true,NULL,NULL)::authz_scalar FROM unnest($1::uuid[]) id
	 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, []uuid.UUID{newer, hiddenPromoted})
	require.NoError(t, err)
	order := []uuid.UUID{newer, oldest, f.listed, middle}
	assertServedCursors(t, order, []int{1, 2, 3, 4, 7}, func(first int, after *string) chunkPage {
		answer := f.request(t, f.stranger, libraryPacks, map[string]any{"first": first, "after": after})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var page chunkPage
		require.NoError(t, json.Unmarshal(answer.Data["library"], &page))
		require.Equal(t, len(order), *page.TotalCount)
		return page
	})

	for _, refused := range []map[string]any{{"after": "not-a-cursor"}, {"first": 0}} {
		answer := f.request(t, f.stranger, libraryPacks, refused)
		require.Len(t, answer.Errors, 1)
		require.Equal(t, "VALIDATION", answer.Errors[0].Extensions.Code)
	}
	answer := f.request(t, f.stranger, `{ library(filter: { itemType: INNOVATION_PACK, kinds: [SPACE] }) { edges { node { id } } } }`, nil)
	require.Len(t, answer.Errors, 1)
	require.Equal(t, "UNAVAILABLE", answer.Errors[0].Extensions.Code)
}

// dateAndTag sets an entity's creation time and its tags.
func dateAndTag(t *testing.T, f *templatesFixture, id uuid.UUID, created time.Time, tags ...string) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), `WITH dated AS (UPDATE entity SET created_at=$2 WHERE id=$1 RETURNING id),
	 tagset AS (INSERT INTO choice_set(owner_entity_id,attribute_type_id,name) SELECT $1,id,COALESCE(options->>'instance_name','default')
	  FROM attribute_type WHERE namespace='core' AND name='tags' AND cardinality($3::text[])>0 RETURNING id),
	 added AS (INSERT INTO choice(choice_set_id,value) SELECT tagset.id,v.tag FROM tagset CROSS JOIN unnest($3::text[]) v(tag) RETURNING id)
	 INSERT INTO label(entity_id,value_id) SELECT $1,id FROM added`, id, created, tags)
	require.NoError(t, err)
}

const libraryTemplates = `query($terms: [String!], $first: Int, $after: String) {
 library(filter: { itemType: TEMPLATE, terms: $terms }, first: $first, after: $after) {
  totalCount edges { node { id } } pageInfo { hasNextPage endCursor } } }`

// The library's templates are the listed public packs' templates, each term in the display name, the description
// or a tag, newest first (legacy library.service.ts:233-262,326-352 at 77fb57b60); a page of one walks the exact order.
func TestLibraryTemplatesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	template := func(name, description string, created time.Time, tags ...string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `WITH e AS (SELECT create_entity_with_profile('template',$1,$2,$3,NULL,$4,$5) AS id)
		 INSERT INTO template(id,kind) SELECT id,'post' FROM e RETURNING id`, f.listed, "tpl-"+uuid.NewString(), name, description, f.owner.Requester).Scan(&id))
		dateAndTag(t, f, id, created, tags...)
		return id
	}
	day := func(year int) time.Time { return time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC) }
	plain := template("Plain", "", day(2019))
	named := template("Garden plan", "", day(2020))
	described := template("Ideas", "a garden of ideas", day(2021))
	tagged := template("Tagged", "", day(2022), "Gardening")
	listed := func(actor app.ActorContext, terms []string) []uuid.UUID {
		t.Helper()
		ids := []uuid.UUID{}
		for after := (*string)(nil); ; {
			answer := f.request(t, actor, libraryTemplates, map[string]any{"terms": terms, "first": 1, "after": after})
			require.Empty(t, answer.Errors, "%+v", answer.Errors)
			var page struct {
				Edges    []struct{ Node struct{ ID uuid.UUID } }
				PageInfo struct {
					HasNextPage bool
					EndCursor   *string
				}
			}
			require.NoError(t, json.Unmarshal(answer.Data["library"], &page))
			for _, edge := range page.Edges {
				ids = append(ids, edge.Node.ID)
			}
			if !page.PageInfo.HasNextPage {
				return ids
			}
			after = page.PageInfo.EndCursor
		}
	}
	for _, viewer := range []app.ActorContext{{Anonymous: true}, f.stranger} {
		require.Equal(t, []uuid.UUID{f.packTemplate, tagged, described, named, plain}, listed(viewer, nil))
		require.Equal(t, []uuid.UUID{tagged, described, named}, listed(viewer, []string{"garden"}))
		require.Equal(t, []uuid.UUID{named}, listed(viewer, []string{"garden", "plan"}))
	}
	answer := f.request(t, f.stranger, libraryTemplates, map[string]any{"after": "not-a-cursor"})
	require.Len(t, answer.Errors, 1)
	require.Equal(t, "VALIDATION", answer.Errors[0].Extensions.Code)
}
