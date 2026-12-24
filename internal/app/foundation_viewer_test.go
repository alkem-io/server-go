package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type viewerReaderProbe struct {
	listing *app.SubtreeListing
	err     error
	queries []app.SubtreeQuery
}

func (p *viewerReaderProbe) HubHostID(context.Context, string) (*uuid.UUID, error) { return nil, nil }

func (p *viewerReaderProbe) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return read(ctx)
}

func (p *viewerReaderProbe) ResolveStanding(context.Context, app.BootDocument, app.SpaceSelection) error {
	return domain.ErrUnavailable
}

func (p *viewerReaderProbe) ReadSubtreePage(_ context.Context, query app.SubtreeQuery, _ *uuid.UUID, _ *string, _ int) (*app.SubtreeListing, error) {
	p.queries = append(p.queries, query)
	return p.listing, p.err
}

func TestFoundationViewerKeepsEffectiveIdentityAndRequesterSessionDistinct(t *testing.T) {
	requester, subject := uuid.New(), uuid.New()
	issued := time.Now().Add(-time.Minute)
	session := app.SessionInfo{Authenticated: true, IssuedAt: &issued, Fresh: true, AuthMethods: []string{"pwd"}}
	for _, kind := range []string{"user", "guest", "organization"} {
		t.Run(kind, func(t *testing.T) {
			face := &app.NodeHeader{ID: subject, Type: kind, Privileges: []string{"READ_META"}, Details: app.NodeDetails{IsActor: true}}
			probe := &viewerReaderProbe{listing: &app.SubtreeListing{Headers: app.BootDocument{subject: face}}}
			service := &app.ViewerService{Reader: probe}
			ctx := app.WithActor(t.Context(), app.ActorContext{Requester: requester, Effective: subject, Authentication: session})
			selection := app.SpaceSelection{ActorFields: []string{"id"}}
			viewer, err := service.Viewer(ctx, selection, nil)
			require.NoError(t, err)
			require.Equal(t, subject, viewer.ID)
			require.Same(t, face, viewer.Identity.Actor)
			require.Equal(t, session, viewer.Session)
			require.Nil(t, viewer.Identity.Language)
			require.Nil(t, viewer.Identity.HomeSpace)
			require.Equal(t, []app.SubtreeQuery{{Actors: []uuid.UUID{subject}, Viewer: true, Selection: selection}}, probe.queries, "the effective actor's face, no root walk")
			for _, refusal := range []error{domain.ErrUnavailable, domain.ErrForbidden} {
				probe.err = refusal
				viewer, err = service.Viewer(ctx, selection, nil)
				require.ErrorIs(t, err, refusal)
				require.Nil(t, viewer, "a missing current projection is never a fabricated empty preference document")
			}
			probe.err, face.Privileges = nil, nil
			_, err = service.Viewer(ctx, selection, nil)
			require.ErrorIs(t, err, domain.ErrUnavailable, "a hidden effective actor has no viewer face")
		})
	}
}

func TestFoundationViewerAnonymousAndSessionOnlyReadNothing(t *testing.T) {
	probe := &viewerReaderProbe{err: domain.ErrForbidden}
	service := &app.ViewerService{Reader: probe}
	viewer, err := service.Viewer(app.WithActor(t.Context(), app.ActorContext{Anonymous: true}), app.SpaceSelection{ActorFields: []string{"settings"}}, nil)
	require.NoError(t, err)
	require.Equal(t, uuid.Nil, viewer.ID)
	require.Nil(t, viewer.Identity.Actor)
	require.False(t, viewer.Session.Authenticated)
	actor := uuid.New()
	viewer, err = service.Viewer(app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor}), app.SpaceSelection{}, nil)
	require.NoError(t, err)
	require.Equal(t, actor, viewer.ID)
	require.Nil(t, viewer.Identity.Actor)
	require.Empty(t, probe.queries)
}

// Selected settings keep the old distinction: refused settings answer no language and no home; allowed settings
// without a stored value refuse; a malformed language refuses.
func TestFoundationViewerSettingsLanguageAndHome(t *testing.T) {
	actor, home := uuid.New(), uuid.New()
	face := &app.NodeHeader{ID: actor, Type: "user", Privileges: []string{"READ_META"}, Details: app.NodeDetails{IsActor: true,
		ReadFieldVerdicts: map[string]bool{"settings": true}, Settings: map[string]any{"language": "nl"}, HomeSpaceID: &home}}
	homeHeader := &app.NodeHeader{ID: home, Type: "space", Privileges: []string{"READ_META"}}
	probe := &viewerReaderProbe{listing: &app.SubtreeListing{Headers: app.BootDocument{actor: face, home: homeHeader}}}
	service := &app.ViewerService{Reader: probe}
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	selection := app.SpaceSelection{ActorFields: []string{"settings", "settings.home_space.id"}}
	viewer, err := service.Viewer(ctx, selection, nil)
	require.NoError(t, err)
	require.Equal(t, "nl", *viewer.Identity.Language)
	require.Nil(t, viewer.Identity.HomeSpace, "a home without READ is no home")
	homeHeader.Privileges = []string{"READ"}
	viewer, err = service.Viewer(ctx, selection, nil)
	require.NoError(t, err)
	require.Same(t, homeHeader, viewer.Identity.HomeSpace)
	face.Details.ReadFieldVerdicts["settings"] = false
	viewer, err = service.Viewer(ctx, selection, nil)
	require.NoError(t, err)
	require.Nil(t, viewer.Identity.Language)
	require.Nil(t, viewer.Identity.HomeSpace)
	face.Details.ReadFieldVerdicts["settings"], face.Details.Settings = true, nil
	_, err = service.Viewer(ctx, selection, nil)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	face.Details.Settings = map[string]any{"language": 7}
	_, err = service.Viewer(ctx, selection, nil)
	require.ErrorIs(t, err, domain.ErrUnavailable)
}
