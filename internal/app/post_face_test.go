package app

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type countedFaces struct {
	calls [][]PostFaceRow
}

func (c *countedFaces) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return read(ctx)
}

func (c *countedFaces) PostFaces(_ context.Context, rows []PostFaceRow, _ []string, _ *bool) (map[uuid.UUID]PostFaceValues, error) {
	c.calls = append(c.calls, rows)
	return nil, nil
}

func (c *countedFaces) ViewerOpenRequests(context.Context, uuid.UUID) (*ViewerOpenRequests, error) {
	return &ViewerOpenRequests{}, nil
}

func (c *countedFaces) DocumentFaces(_ context.Context, rows []PostFaceRow, _ DocumentFaceRead) (map[uuid.UUID]*DocumentFace, error) {
	c.calls = append(c.calls, rows)
	values := make(map[uuid.UUID]*DocumentFace, len(rows))
	for _, row := range rows {
		values[row.ID] = &DocumentFace{DocType: "richtext", Privileges: []string{"READ"}}
	}
	return values, nil
}

// The Post statement runs only for a selection naming a face field over a read holding posts, documents or post
// templates: a card selection, or a page of spaces, reads nothing more.
func TestFacesReadNothingWithoutAFaceFieldOrAFacedRow(t *testing.T) {
	faces := &countedFaces{}
	service := &SubtreeService{Faces: faces}
	post, space := uuid.New(), uuid.New()
	headers := BootDocument{post: {ID: post, Type: "post", Privileges: []string{"READ"}}, space: {ID: space, Type: "space", Privileges: []string{"READ"}}}
	require.NoError(t, service.LoadFaces(context.Background(), headers, SpaceSelection{Fields: []string{"id", "about", "contentKind"}}))
	require.NoError(t, service.LoadFaces(context.Background(), BootDocument{space: headers[space]}, SpaceSelection{Fields: []string{"responseKind"}}))
	require.Empty(t, faces.calls)
	require.NoError(t, service.LoadFaces(context.Background(), headers, SpaceSelection{Fields: []string{"responseKind"}}))
	require.Len(t, faces.calls, 1)
	require.Equal(t, []PostFaceRow{{ID: post, Allowed: []string{}}}, faces.calls[0], "the post's tier, not a default, decides its fields")
}
