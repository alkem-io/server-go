package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// standingFaces names exactly the faces some selection path asks the viewer's standing of: a face reached only through a path
// that asks nothing is never among them, whatever the class the page reached it as.
func TestStandingFacesFollowTheSelectionPath(t *testing.T) {
	t.Parallel()
	face := func(kind, ref string, readable bool, parent *app.NodeHeader) *app.NodeHeader {
		h := &app.NodeHeader{ID: uuid.New(), Type: kind, Privileges: []string{"READ_META"}}
		h.Details.Ref = ref
		if readable {
			h.Privileges = append(h.Privileges, "READ")
		}
		if parent != nil {
			h.ParentID = &parent.ID
		}
		return h
	}
	top := face("space", "parent", false, nil) // the top space is not readable, so a path to the closest readable face stops below it
	middle := face("space", "parent", true, top)
	page := face("space", "page", false, middle)
	sibling := face("space", "page", false, middle)
	ref := face("space", "ref", false, nil)
	child := face("space", "child", false, nil)
	post := face("post", "page", true, middle)
	postRow := face("space", "page", false, nil)
	post.Details.Content = app.PostSpacesContent{Spaces: []uuid.UUID{ref.ID, sibling.ID}}
	organization := face("organization", "actor", true, nil)
	organization.Details.IsActor = true
	headers := app.BootDocument{}
	for _, h := range []*app.NodeHeader{top, middle, page, sibling, ref, child, post, postRow, organization} {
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
		"nothing asked":    {app.SpaceSelection{}, nil},
		"page faces ask":   {app.SpaceSelection{MembershipStatus: true}, []*app.NodeHeader{page, sibling, postRow}},
		"parent asks":      {app.SpaceSelection{AncestorStanding: 1 << 1}, []*app.NodeHeader{middle}},
		"grandparent asks": {app.SpaceSelection{AncestorStanding: 1 << 2}, []*app.NodeHeader{top}},
		"parent and above": {app.SpaceSelection{AncestorStanding: app.AllAncestors}, []*app.NodeHeader{middle, top}},
		"closest readable": {app.SpaceSelection{ChainStanding: app.StandingClosestReadable}, []*app.NodeHeader{middle}},
		"containing space": {app.SpaceSelection{ChainStanding: app.StandingContainingSpace}, []*app.NodeHeader{page, sibling, postRow, middle}},
		"structural faces": {app.SpaceSelection{RefStanding: true}, []*app.NodeHeader{ref, child}},
		"spaces content":   {app.SpaceSelection{ContentStanding: true}, []*app.NodeHeader{ref, sibling}},
		"actor faces":      {app.SpaceSelection{ActorFields: []string{"membership"}}, []*app.NodeHeader{organization}},
		"page faces only":  {app.SpaceSelection{MembershipStatus: true, AncestorStanding: 1 << 1}, []*app.NodeHeader{page, sibling, postRow, middle}},
	} {
		got := standingFaces(headers, tc.selection)
		want := ids(tc.want...)
		require.ElementsMatch(t, want, got, name)
	}
}
