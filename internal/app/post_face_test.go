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

func (c *countedFaces) PostFaces(_ context.Context, rows []PostFaceRow, _ []string) (map[uuid.UUID]PostFaceValues, error) {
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

// A task board's framing document is read and attached only when TaskBoardContent.framing is selected; a document
// post's content document is read either way.
func TestBoardFramingReadsOnlyWhenSelected(t *testing.T) {
	name := func(value string) *string { return &value }
	for _, contentKind := range []string{"task_board", "document"} {
		require.True(t, postHasDocument(&NodeHeader{Post: &PostDocument{ContentKind: contentKind}}), contentKind)
		require.True(t, postHasDocument(&NodeHeader{Details: NodeDetails{ContentKind: name(contentKind)}}), contentKind)
	}
	require.False(t, postHasDocument(&NodeHeader{Post: &PostDocument{ContentKind: "text"}}))
	require.False(t, postHasDocument(&NodeHeader{Details: NodeDetails{ContentKind: name("text")}}))
	require.False(t, postHasDocument(&NodeHeader{}))

	contentRows := func(kind string, framing bool) []PostFaceRow {
		id := uuid.New()
		headers := BootDocument{id: {ID: id, Type: "post", Privileges: []string{"READ"}, Post: &PostDocument{ID: id, ContentKind: kind},
			Details: NodeDetails{ReadFieldVerdicts: map[string]bool{"content": true}}}}
		_, documents := faceRows(headers, []string{"content"}, PostReadFields{Content: true, BoardFraming: framing}, false, nil)
		return documents
	}
	require.Empty(t, contentRows("task_board", false))
	require.Len(t, contentRows("task_board", true), 1)
	require.True(t, contentRows("task_board", true)[0].ContentDocument)
	require.Len(t, contentRows("document", false), 1)
	require.Len(t, contentRows("document", true), 1)

	board := map[uuid.UUID]*PostDocument{uuid.New(): {ContentKind: "task_board"}}
	fields := PostReadFields{Content: true, DocumentFields: []string{"docType"}}
	require.NotContains(t, postFaceSelection(board, fields).Fields, "content")
	fields.BoardFraming = true
	require.Subset(t, postFaceSelection(board, fields).Fields, []string{"content", "docType"})
}
