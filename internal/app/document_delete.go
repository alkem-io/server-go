package app

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/kind"
)

// Delete is deleteDocument: under DELETE, the tombstone transition in one transaction: the entity keeps its identity, type tombstone and attribution, its content and file rows
// are removed, as legacy deleted the document and its file. Built in the application, with no database
// trigger or guard. It answers the document's parent.
func (s *DocumentService) Delete(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	var parent uuid.UUID
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if err := requireDemands(ctx, tx.Documents(), id, "DELETE"); err != nil {
			return err
		}
		var err error
		if parent, err = deleteDocumentWithFact(ctx, tx, id, RemoveDocument); err != nil {
			return fmt.Errorf("delete document %s: %w", id, err)
		}
		return nil
	})
	return parent, err
}

// deleteDocumentWithFact enqueues the deletion fact in the same transaction as the tombstone (outbox-contract.md).
func deleteDocumentWithFact(ctx context.Context, tx Transaction, id uuid.UUID, mode DocumentRemoval) (uuid.UUID, error) {
	parents, err := deleteDocumentsWithFacts(ctx, tx, []uuid.UUID{id}, mode)
	if err != nil {
		return uuid.Nil, err
	}
	return parents[0], nil
}

func deleteDocumentsWithFacts(ctx context.Context, tx Transaction, ids []uuid.UUID, mode DocumentRemoval) ([]uuid.UUID, error) {
	parents, err := tx.Documents().DeleteDocuments(ctx, ids, mode)
	if err != nil {
		return nil, err
	}
	type refs struct {
		Subjects [1]uuid.UUID `json:"subjects"`
	}
	events := make([]kind.OutboxEvent, 0, len(ids))
	for _, id := range ids {
		payload, err := json.Marshal(struct {
			DocumentID uuid.UUID `json:"document_id"`
			Refs       refs      `json:"refs"`
		}{DocumentID: id, Refs: refs{Subjects: [1]uuid.UUID{id}}})
		if err != nil {
			return nil, err
		}
		events = append(events, kind.OutboxEvent{Kind: "document.deleted.v1", AggregateID: id, Payload: payload})
	}
	return parents, tx.Enqueue(ctx, events)
}
