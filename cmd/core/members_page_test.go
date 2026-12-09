package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/entity"
)

// TestMembersPageTakesFiveHundred: until release a members page is 500, the server default and maximum,
// over core's served handler as an anonymous visitor, a member and the admin; 501 is
// refused, and a page that omits first is the 500 page.
func TestMembersPageTakesFiveHundred(t *testing.T) {
	unsetDocumentOpen(t)
	configureCollab(t)
	f := newDocumentFixture(t)
	const members = `query($space:UUID!,$first:Int!){members(resource:$space,first:$first){edges{node{__typename}}}}`
	for name, id := range map[string]uuid.UUID{"anonymous": entity.AnonymousActorID, "member": f.member, "admin": f.admin} {
		t.Run(name, func(t *testing.T) {
			var data map[string]any
			require.NotContains(t, f.call(t, id, members, map[string]any{"space": f.space, "first": 500}, &data), "VALIDATION")
			require.Equal(t, []string{"VALIDATION"}, f.call(t, id, members, map[string]any{"space": f.space, "first": 501}, &data))
		})
	}
	var page struct{ Members struct{ Edges []any } }
	require.Empty(t, f.call(t, f.admin, members, map[string]any{"space": f.space, "first": 500}, &page))
	require.Len(t, page.Members.Edges, 2, "the admin reads the space's two members on one 500 page")
	// the default page is the 500 page: 500 members past the two, read without first, leave the 501st for the next page
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role)
 SELECT (create_user_graph(NULL,'bulk-'||g||'-'||gen_random_uuid()||'@test.invalid','Bulk','Member','Bulk Member')->>'user_id')::uuid,$1,'member'
 FROM generate_series(1,500) g`, f.space)
	require.NoError(t, err)
	var defaulted struct {
		Members struct {
			Edges    []any
			PageInfo struct{ HasNextPage bool }
		}
	}
	require.Empty(t, f.call(t, f.admin, `query($space:UUID!){members(resource:$space){edges{node{__typename}} pageInfo{hasNextPage}}}`,
		map[string]any{"space": f.space}, &defaulted))
	require.Len(t, defaulted.Members.Edges, 500, "a page without first is 500 members")
	require.True(t, defaulted.Members.PageInfo.HasNextPage, "the 501st and 502nd wait for the next page")
}
