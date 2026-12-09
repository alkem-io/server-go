package app_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// The platform origin (V2Foundation's resolve(url:$origin) homepage) is an ordinary NOT_FOUND without a homepage and
// without a read; a declared hub host uses the hub’s ordinary node projection.
func TestResolveAnswersThePlatformOriginAndMarksHostsAndOtherTargets(t *testing.T) {
	hubID := uuid.New()
	probe := &subtreeReaderProbe{batch: &app.SubtreeListing{FiltersValid: true, CursorValid: true, Ended: true, Headers: app.BootDocument{}},
		hubs: map[string]*uuid.UUID{"hub": &hubID}}
	boot := &app.BootService{Reader: &app.SubtreeService{Repository: probe}, Domain: "platform.test"}
	for _, origin := range []string{"https://platform.test/", "https://platform.test", "/"} {
		resolved, err := boot.ResolveSpace(t.Context(), origin, app.SpaceSelection{})
		require.NoError(t, err, origin)
		require.Equal(t, "NOT_FOUND", resolved.State)
		require.Nil(t, resolved.Homepage)
	}
	require.Zero(t, probe.calls, "the platform origin does not read a page")
	probe.batch.Rows = []uuid.UUID{hubID}
	probe.batch.Headers[hubID] = &app.NodeHeader{ID: hubID, Type: "innovation_hub", Privileges: []string{"READ"},
		Details: app.NodeDetails{BootSupported: true}}
	for _, path := range []string{"/", "/home"} {
		resolved, err := boot.ResolveSpace(t.Context(), "https://hub.platform.test"+path, app.SpaceSelection{})
		require.NoError(t, err)
		require.Equal(t, "OK", resolved.State)
		require.Equal(t, hubID, resolved.Homepage.ID)
		require.Equal(t, hubID, resolved.Node.ID)
	}
	var removed *app.RemovedReadPathError
	resolved, err := boot.ResolveSpace(t.Context(), "https://elsewhere.platform.test/some/path", app.SpaceSelection{})
	require.NoError(t, err, "an undeclared host has nothing to resolve")
	require.Equal(t, "NOT_FOUND", resolved.State)
	id := uuid.New()
	probe.batch.Rows, probe.batch.Headers[id] = []uuid.UUID{id}, &app.NodeHeader{ID: id, Type: "forum", Privileges: []string{"READ_META"}}
	_, err = boot.ResolveSpace(t.Context(), "/forum", app.SpaceSelection{})
	require.True(t, errors.As(err, &removed))
	require.Equal(t, "reader-3", removed.Site)
	require.ErrorIs(t, err, domain.ErrUnavailable)
}
