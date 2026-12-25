package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// When some face of the document selects the viewer's standing, the document reads it of every space face it resolved, by id,
// wherever the face sits: a page row, an ancestor, a child or sibling a round loaded, a space a post lists. Nothing counts levels
// or steps from a face, and a document that asks nothing reads nothing.
func TestStandingFacesAreEverySpaceFaceTheDocumentResolved(t *testing.T) {
	t.Parallel()
	face := func(kind, ref string, parent *app.NodeHeader) *app.NodeHeader {
		h := &app.NodeHeader{ID: uuid.New(), Type: kind, Privileges: []string{"READ_META"}}
		h.Details.Ref = ref
		if parent != nil {
			h.ParentID = &parent.ID
			parent.ChildIDs = append(parent.ChildIDs, h.ID)
		}
		return h
	}
	top := face("space", "parent", nil)
	middle := face("space", "parent", top)
	page := face("space", "page", middle)
	sibling := face("space", "page", middle)
	kid := face("space", "page", page)
	grandkid := face("space", "page", kid)
	ref := face("space", "ref", nil)
	post := face("post", "page", middle)
	post.Details.Content = app.PostSpacesContent{Spaces: []uuid.UUID{ref.ID, sibling.ID}}
	organization := face("organization", "actor", nil)
	organization.Details.IsActor = true
	organization.Privileges = append(organization.Privileges, "READ")
	headers := app.BootDocument{}
	spaces := []*app.NodeHeader{top, middle, page, sibling, kid, grandkid, ref}
	for _, h := range append([]*app.NodeHeader{post, organization}, spaces...) {
		headers[h.ID] = h
	}
	ids := func(faces ...*app.NodeHeader) []uuid.UUID {
		result := make([]uuid.UUID, 0, len(faces))
		for _, h := range faces {
			result = append(result, h.ID)
		}
		return result
	}
	for name, tc := range map[string]struct {
		selection app.SpaceSelection
		want      []*app.NodeHeader
	}{
		"nothing asked":                  {app.SpaceSelection{}, nil},
		"some space face asks":           {app.SpaceSelection{MembershipStatus: true}, spaces},
		"the actor faces' membership":    {app.SpaceSelection{ActorFields: []string{"membership"}}, []*app.NodeHeader{organization}},
		"actors' membership and a space": {app.SpaceSelection{MembershipStatus: true, ActorFields: []string{"membership"}}, append([]*app.NodeHeader{organization}, spaces...)},
		"another actor field":            {app.SpaceSelection{ActorFields: []string{"displayName"}}, nil},
		"an account's hosted spaces ask": {app.SpaceSelection{Hosted: &app.SpaceSelection{MembershipStatus: true}}, spaces},
		"an owner's hosted spaces ask":   {app.SpaceSelection{OwnerAccounts: map[string]*app.SpaceSelection{"host": {Hosted: &app.SpaceSelection{MembershipStatus: true}}}}, spaces},
		"hosted spaces that ask nothing": {app.SpaceSelection{Hosted: &app.SpaceSelection{}}, nil},
	} {
		require.ElementsMatch(t, ids(tc.want...), ids(standingFaces(headers, tc.selection)...), name)
	}
}
