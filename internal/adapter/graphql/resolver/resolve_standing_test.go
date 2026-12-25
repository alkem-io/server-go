package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// A resolved path's asks come from the part that makes them: the ancestors' own faces ask every ancestor, closestReadable and
// space ask the one face each picks out of the chain, and the structural faces, spaces content and containing spaces that a part
// reaches through paths of its own are asked beside them, whichever part reaches them.
func TestComposeResolvedAsksFromTheSelectionsOfEachPart(t *testing.T) {
	t.Parallel()
	var composed app.SpaceSelection
	composeResolved(&composed,
		app.SpaceSelection{MembershipStatus: true, Requested: app.StandingRequests{Page: true}},
		app.SpaceSelection{RefStanding: 1 << 1, Requested: app.StandingRequests{Ref: 1 << 1}},
		app.SpaceSelection{MembershipStatus: true, AncestorStanding: 1 << 1, ContentStanding: 1},
		app.SpaceSelection{Requested: app.StandingRequests{Page: true}, SpaceStanding: 1 << 2})
	require.True(t, composed.MembershipStatus, "the resolved node's own faces ask")
	require.True(t, composed.Requested.Page)
	require.Zero(t, composed.AncestorStanding, "structural faces reached under ancestors do not ask the ancestors themselves")
	require.Equal(t, uint64(1<<1), composed.RefStanding, "a structural face under ancestors is asked")
	require.Equal(t, uint64(1<<1), composed.Requested.Ref)
	require.Equal(t, uint64(1|1<<1), composed.ClosestStanding, "closestReadable asks its face and its parent")
	require.Equal(t, uint64(1), composed.ContentStanding, "a spaces content under closestReadable is asked")
	require.Zero(t, composed.Requested.Closest, "no request is asked of the closest readable face")
	require.Equal(t, uint64(1<<2), composed.SpaceStanding, "a containing space reached beneath space is asked at its depth")

	var ancestors app.SpaceSelection
	composeResolved(&ancestors, app.SpaceSelection{}, app.SpaceSelection{MembershipStatus: true, Requested: app.StandingRequests{Page: true}}, app.SpaceSelection{}, app.SpaceSelection{})
	require.Equal(t, app.AllAncestors, ancestors.AncestorStanding, "an ancestors selection asks every ancestor")
	require.Equal(t, app.AllAncestors, ancestors.Requested.Ancestors)
}
