package app

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/kind"
)

// ContentDocuments names the one document whose content a file is (domain.ErrNotFound when none or several).
type ContentDocuments interface {
	ContentDocumentOf(ctx context.Context, file uuid.UUID) (uuid.UUID, error)
}

// DocumentWindow is one WOPI contribution window's activity on a document's content file (the imported contribution event:
// documentId, writeActors, readonlyActors).
type DocumentWindow struct {
	File                        uuid.UUID
	Modified                    bool
	WriteActors, ReadonlyActors []uuid.UUID
}

// DocumentEventService writes the document facts that go through the outbox to NATS with no consumer:
// an edited or viewed window.
type DocumentEventService struct {
	Transactor Transactor
	Documents  ContentDocuments
}

type documentRefs struct {
	Actors   []uuid.UUID `json:"actors"`
	Subjects []uuid.UUID `json:"subjects"`
}

// Window records a contribution window as document.edited.v1 when a save in it was modified by the user (the imported
// window's criterion), else document.viewed.v1.
func (s *DocumentEventService) Window(ctx context.Context, window DocumentWindow) error {
	document, err := s.Documents.ContentDocumentOf(ctx, window.File)
	var event kind.OutboxEvent
	if err == nil {
		event, err = DocumentWindowEvent(document, window.Modified, window.WriteActors, window.ReadonlyActors)
	}
	if err != nil {
		return fmt.Errorf("document of file %s: %w", window.File, err)
	}
	return s.Transactor.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		return tx.Enqueue(ctx, []kind.OutboxEvent{event})
	})
}

// DocumentWindowEvent builds the edited or viewed fact for a document's contribution window.
func DocumentWindowEvent(document uuid.UUID, modified bool, writeActors, readonlyActors []uuid.UUID) (kind.OutboxEvent, error) {
	writers, readers := knownActors(writeActors), knownActors(readonlyActors)
	event := "document.viewed.v1"
	if modified {
		event = "document.edited.v1"
	}
	payload, err := json.Marshal(struct {
		DocumentID     uuid.UUID    `json:"document_id"`
		WriteActors    []uuid.UUID  `json:"write_actors"`
		ReadonlyActors []uuid.UUID  `json:"readonly_actors"`
		Refs           documentRefs `json:"refs"`
	}{document, writers, readers, documentRefs{Actors: knownActors(append(append([]uuid.UUID{}, writers...), readers...)), Subjects: []uuid.UUID{document}}})
	return kind.OutboxEvent{Kind: event, AggregateID: document, Payload: payload}, err
}

// DocumentOpened is the document.opened.v1 fact of an actor's open, enqueued by openDocument in its own write transaction.
func DocumentOpened(document, actor uuid.UUID) (kind.OutboxEvent, error) {
	payload, err := json.Marshal(struct {
		DocumentID uuid.UUID    `json:"document_id"`
		ActorID    uuid.UUID    `json:"actor_id"`
		Refs       documentRefs `json:"refs"`
	}{document, actor, documentRefs{Actors: []uuid.UUID{actor}, Subjects: []uuid.UUID{document}}})
	return kind.OutboxEvent{Kind: "document.opened.v1", AggregateID: document, Payload: payload}, err
}

// knownActors keeps each actor once, in order, without the anonymous viewer's nil id.
func knownActors(actors []uuid.UUID) []uuid.UUID {
	seen := make(map[uuid.UUID]bool, len(actors))
	known := make([]uuid.UUID, 0, len(actors))
	for _, actor := range actors {
		if actor != uuid.Nil && !seen[actor] {
			seen[actor] = true
			known = append(known, actor)
		}
	}
	return known
}
