package app_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type subtreeReaderProbe struct {
	batch *app.SubtreeListing
	calls int
	hubs  map[string]*uuid.UUID
}

func (p *subtreeReaderProbe) ResolveStanding(context.Context, app.BootDocument, app.SpaceSelection) error {
	return domain.ErrUnavailable
}

func (p *subtreeReaderProbe) HubHostID(_ context.Context, host string) (*uuid.UUID, error) {
	return p.hubs[host], nil
}

func (p *subtreeReaderProbe) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return read(ctx)
}

func (p *subtreeReaderProbe) ReadSubtreePage(context.Context, app.SubtreeQuery, *uuid.UUID, *string, int) (*app.SubtreeListing, error) {
	p.calls++
	return p.batch, nil
}

// node(id) answers every node the one page statement admits (a page type, a post) and
// an actor face, whose fields the caller checks.
func TestNodeAnswersPageNodesAndActorFaces(t *testing.T) {
	id := uuid.New()
	probe := &subtreeReaderProbe{batch: &app.SubtreeListing{FiltersValid: true, CursorValid: true, Ended: true, Headers: app.BootDocument{}}}
	boot := &app.BootService{Reader: &app.SubtreeService{Repository: probe}}
	node, headers, err := boot.Node(t.Context(), id, app.SpaceSelection{})
	require.NoError(t, err)
	require.Nil(t, node, "a hidden or unknown node is null")
	require.Nil(t, headers)
	probe.batch.Rows, probe.batch.Headers[id] = []uuid.UUID{id}, &app.NodeHeader{ID: id, Type: "post", Details: app.NodeDetails{BootSupported: true}}
	node, _, err = boot.Node(t.Context(), id, app.SpaceSelection{})
	require.NoError(t, err)
	require.Same(t, probe.batch.Headers[id], node, "a post is served at its face")
	probe.batch.Headers[id] = &app.NodeHeader{ID: id, Type: "user", Details: app.NodeDetails{IsActor: true}}
	node, headers, err = boot.Node(t.Context(), id, app.SpaceSelection{ActorFields: []string{"id", "skills"}})
	require.NoError(t, err, "the caller checks the face for the concrete type")
	require.Same(t, probe.batch.Headers[id], node)
	require.NotNil(t, headers)
	require.Equal(t, 3, probe.calls)
}

// The face boundary: a field beyond the face is reader-2, a selected attribute without its read declaration refuses,
// a face field passes; nodes that are not actor faces pass.
func TestCheckActorFace(t *testing.T) {
	face := &app.NodeHeader{Type: "organization", Details: app.NodeDetails{IsActor: true, UndeclaredFields: []string{"settings"}}}
	require.NoError(t, app.CheckActorFace(face, []string{"id", "about", "displayName", "facets"}))
	require.Error(t, app.CheckActorFace(face, []string{"location.city"}), "only an image's leaves are inside the face")
	var removed *app.RemovedReadPathError
	err := app.CheckActorFace(face, []string{"id", "profile"})
	require.True(t, errors.As(err, &removed))
	require.Equal(t, "reader-2", removed.Site)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	err = app.CheckActorFace(face, []string{"settings"})
	require.ErrorIs(t, err, domain.ErrUnavailable)
	require.False(t, errors.As(err, &removed), "an undeclared attribute is the old refusal, not a placeholder")
	require.NoError(t, app.CheckActorFace(&app.NodeHeader{Type: "space", Details: app.NodeDetails{BootSupported: true}}, []string{"skills"}))
	require.NoError(t, app.CheckActorFace(nil, []string{"skills"}))
}

// The wave base issued these cursors for an Explorer subtree and a native subspaces list.
// Both reject the old scope with the regular invalid-cursor error, before any rows are read.
func TestWaveTwoRejectsPreMetaCursors(t *testing.T) {
	root := uuid.MustParse("00000000-0000-0000-0000-000000000020")
	actor := uuid.MustParse("00000000-0000-0000-0000-000000000022")
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	selection := app.SpaceSelection{Fields: []string{"id", "about", "displayName", "tagline"}, Can: []string{}}
	for _, tc := range []struct {
		name   string
		query  app.SubtreeQuery
		cursor string
	}{
		{"ExplorerSpaceTree", app.SubtreeQuery{Root: root, RequireRoot: true, MaxDepth: 2, Types: []string{"space"}, Selection: selection},
			"eyJ2ZXJzaW9uIjoxLCJpZCI6IjAwMDAwMDAwLTAwMDAtMDAwMC0wMDAwLTAwMDAwMDAwMDAyMSIsInNjb3BlIjoiNzQ4MTNjOTM5NDc2YmNkMTVkZGM3YWJlNTQzZTU3YjQ2ODE1ODQ4MzgxZTcyZWY2YzkzZGYwNzkwYjRlMWUwOCIsIm9yZGVyIjoicHJlb3JkZXIifQ"},
		{"NativeSubspaces", app.SubtreeQuery{Root: root, RequireRoot: true, List: &app.SpaceList{FilterKeys: []string{"parent"}}, Selection: selection},
			"eyJ2ZXJzaW9uIjoxLCJpZCI6IjAwMDAwMDAwLTAwMDAtMDAwMC0wMDAwLTAwMDAwMDAwMDAyMSIsInNjb3BlIjoiMmZjNGNhODVlZDkxN2QxYWU3ODY2YWY0ZmFiOWZjMTJlMDIwY2VjODI3MWUwNGM2YmE0YjRhN2YwYWNhNjhiOSIsIm9yZGVyIjoiQUxQSEFCRVRJQ0FMIn0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorIs(t, app.CheckPage(ctx, tc.query, 20, &tc.cursor), domain.ErrInvalid)
		})
	}
}
