package app

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

type documentOf struct {
	document uuid.UUID
	err      error
}

func (d documentOf) ContentDocumentOf(context.Context, uuid.UUID) (uuid.UUID, error) {
	return d.document, d.err
}

type enqueuedTx struct {
	Transaction
	events *[]kind.OutboxEvent
}

func (t enqueuedTx) Enqueue(_ context.Context, events []kind.OutboxEvent) error {
	*t.events = append(*t.events, events...)
	return nil
}

type enqueuing struct{ events []kind.OutboxEvent }

func (e *enqueuing) WithTx(ctx context.Context, fn func(context.Context, Transaction) error) error {
	return fn(ctx, enqueuedTx{events: &e.events})
}

// TestDocumentFactsGoToTheOutbox: a saved window is document.edited.v1, an unsaved one
// document.viewed.v1, an open document.opened.v1, each on the document with its actors referenced once and anonymous viewers
// left out; a file that is not one document's content records nothing.
func TestDocumentFactsGoToTheOutbox(t *testing.T) {
	document, editor, reader := uuid.New(), uuid.New(), uuid.New()
	tx := &enqueuing{}
	events := &DocumentEventService{Transactor: tx, Documents: documentOf{document: document}}
	require.NoError(t, events.Window(t.Context(), DocumentWindow{File: uuid.New(), Modified: true,
		WriteActors: []uuid.UUID{editor, editor}, ReadonlyActors: []uuid.UUID{reader, uuid.Nil, editor}}))
	require.NoError(t, events.Window(t.Context(), DocumentWindow{File: uuid.New(), ReadonlyActors: []uuid.UUID{reader}}))
	opened, err := DocumentOpened(document, editor)
	require.NoError(t, err)
	tx.events = append(tx.events, opened)
	require.Len(t, tx.events, 3)
	payload := func(i int) map[string]any {
		var value map[string]any
		require.NoError(t, json.Unmarshal(tx.events[i].Payload, &value))
		return value
	}
	require.Equal(t, []string{"document.edited.v1", "document.viewed.v1", "document.opened.v1"},
		[]string{tx.events[0].Kind, tx.events[1].Kind, tx.events[2].Kind})
	for _, event := range tx.events {
		require.Equal(t, document, event.AggregateID)
	}
	require.Equal(t, map[string]any{"document_id": document.String(), "write_actors": []any{editor.String()},
		"readonly_actors": []any{reader.String(), editor.String()},
		"refs":            map[string]any{"actors": []any{editor.String(), reader.String()}, "subjects": []any{document.String()}}}, payload(0))
	require.Equal(t, []any{}, payload(1)["write_actors"])
	require.Equal(t, map[string]any{"document_id": document.String(), "actor_id": editor.String(),
		"refs": map[string]any{"actors": []any{editor.String()}, "subjects": []any{document.String()}}}, payload(2))

	orphan := &DocumentEventService{Transactor: tx, Documents: documentOf{err: domain.ErrNotFound}}
	require.ErrorIs(t, orphan.Window(t.Context(), DocumentWindow{File: uuid.New()}), domain.ErrNotFound)
	require.Len(t, tx.events, 3)
}

func TestDocumentWindowEventMatchesWOPIOutbox(t *testing.T) {
	document, file, editor, reader := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, modified := range []bool{true, false} {
		window := DocumentWindow{File: file, Modified: modified,
			WriteActors: []uuid.UUID{editor, editor}, ReadonlyActors: []uuid.UUID{reader, uuid.Nil, editor}}
		built, err := DocumentWindowEvent(document, modified, window.WriteActors, window.ReadonlyActors)
		require.NoError(t, err)
		tx := &enqueuing{}
		service := DocumentEventService{Transactor: tx, Documents: documentOf{document: document}}
		require.NoError(t, service.Window(t.Context(), window))
		require.Equal(t, []kind.OutboxEvent{built}, tx.events, "event metadata and payload bytes")
	}
}
