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
		"nothing asked":                       {app.SpaceSelection{}, nil},
		"page faces ask":                      {app.SpaceSelection{MembershipStatus: true}, []*app.NodeHeader{page, sibling, postRow}},
		"parent asks":                         {app.SpaceSelection{AncestorStanding: 1 << 1}, []*app.NodeHeader{middle}},
		"grandparent asks":                    {app.SpaceSelection{AncestorStanding: 1 << 2}, []*app.NodeHeader{top}},
		"parent and above":                    {app.SpaceSelection{AncestorStanding: app.AllAncestors}, []*app.NodeHeader{middle, top}},
		"closest readable":                    {app.SpaceSelection{ClosestStanding: 1}, []*app.NodeHeader{middle}},
		"containing space":                    {app.SpaceSelection{SpaceStanding: 1}, []*app.NodeHeader{page, sibling, postRow, middle}},
		"structural faces":                    {app.SpaceSelection{RefStanding: 1}, []*app.NodeHeader{ref, child}},
		"spaces content":                      {app.SpaceSelection{ContentStanding: 1}, []*app.NodeHeader{ref, sibling}},
		"parent of the closest readable face": {app.SpaceSelection{ClosestStanding: 1 << 1}, []*app.NodeHeader{top, middle}},
		"parent of the containing space":      {app.SpaceSelection{SpaceStanding: 1 << 1}, []*app.NodeHeader{middle, top}},
		"parent of a content space":           {app.SpaceSelection{ContentStanding: 1 << 1}, []*app.NodeHeader{middle}},
		"parent of a structural face":         {app.SpaceSelection{RefStanding: 1 << 1}, nil},
		"actor faces":                         {app.SpaceSelection{ActorFields: []string{"membership"}}, []*app.NodeHeader{organization}},
		"page faces only":                     {app.SpaceSelection{MembershipStatus: true, AncestorStanding: 1 << 1}, []*app.NodeHeader{page, sibling, postRow, middle}},
	} {
		got, _ := standingFaces(headers, tc.selection)
		want := ids(tc.want...)
		require.ElementsMatch(t, want, got, name)
	}

	// among the faces asked, only those whose own path also asks the request or the preview are named for their views
	requested := func(selection app.SpaceSelection) []uuid.UUID {
		_, requests := standingFaces(headers, selection)
		var named []uuid.UUID
		for id, ok := range requests {
			if ok {
				named = append(named, id)
			}
		}
		return named
	}
	require.Empty(t, requested(app.SpaceSelection{MembershipStatus: true, AncestorStanding: 1 << 1}), "a status asks no request")
	require.ElementsMatch(t, ids(page, sibling, postRow), requested(app.SpaceSelection{MembershipStatus: true, AncestorStanding: 1 << 1, Requested: app.StandingRequests{Page: true}}),
		"the page faces ask their request, the parent only its status")
	require.ElementsMatch(t, ids(middle), requested(app.SpaceSelection{MembershipStatus: true, AncestorStanding: 1 << 1, Requested: app.StandingRequests{Ancestors: 1 << 1}}),
		"the parent asks its request, the page faces only their status")
}
