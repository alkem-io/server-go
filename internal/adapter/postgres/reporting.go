package postgres

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/reporting"
)

func (t *transaction) freezeReporting(ctx context.Context, events []kind.OutboxEvent, payloads [][]byte, first *reporting.Snapshot) error {
	observations := make(map[int]reporting.Observation)
	subjects, actors, docs, links := map[uuid.UUID]bool{}, map[uuid.UUID]bool{}, map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
	for i, event := range events {
		if !t.registry.reportingKinds[event.Kind] || i == 0 && first != nil && len(first.Chain) == 0 {
			continue
		}
		observation, err := reporting.Observe(event.Kind, payloads[i])
		if err != nil {
			return err
		}
		if observation.Subject == uuid.Nil {
			continue
		}
		observations[i] = observation
		if i != 0 || first == nil {
			subjects[observation.Subject] = true
		}
		for _, actor := range observation.Actors {
			actors[actor] = true
		}
		if observation.Document {
			docs[observation.Subject] = true
		}
		if observation.Link {
			links[observation.Subject] = true
		}
	}
	if len(observations) == 0 {
		return nil
	}
	rows, err := t.q.ReportingObservation(ctx, sqlc.ReportingObservationParams{
		Subjects: slices.Collect(maps.Keys(subjects)), Actors: slices.Collect(maps.Keys(actors)),
		DocumentPosts: slices.Collect(maps.Keys(docs)), LinkPosts: slices.Collect(maps.Keys(links)),
	})
	if err != nil {
		return fmt.Errorf("observe reporting facts: %w", mapErr(err))
	}
	return freezeReportingRows(payloads, observations, rows, first)
}

func freezeReportingRows(payloads [][]byte, observations map[int]reporting.Observation, rows []sqlc.ReportingObservationRow, first *reporting.Snapshot) error {
	nodes, actors := map[uuid.UUID]sqlc.ReportingObservationRow{}, map[uuid.UUID]reporting.Actor{}
	docs, links := map[uuid.UUID][]reporting.Document{}, map[uuid.UUID][]reporting.Link{}
	for _, row := range rows {
		switch row.Section {
		case "node":
			nodes[row.ID] = row
		case "actor":
			actors[row.ID] = reporting.Actor{ID: row.ID, EntityType: row.EntityType, GuestName: row.Name, Alkemio: row.Alkemio}
		case "document":
			docs[row.ParentID] = []reporting.Document{{ID: row.ID, DocType: row.DocumentType, Handle: row.Handle}}
		case "link":
			links[row.ParentID] = []reporting.Link{{ID: row.ID, Title: row.Name}}
		}
	}
	for i, observation := range observations {
		snapshot := reporting.Snapshot{Docs: docs[observation.Subject], Links: links[observation.Subject]}
		if i == 0 && first != nil {
			snapshot = *first
		} else {
			for row, ok := nodes[observation.Subject]; ok; row, ok = nodes[row.ParentID] {
				snapshot.Chain = append(snapshot.Chain, reporting.Node{ID: row.ID, EntityType: row.EntityType, Handle: row.Handle, Name: row.Name,
					PostKind: row.PostKind, State: row.State, DocType: row.DocumentType, RoomKind: row.RoomKind, PollQuestion: row.PollQuestion, FormTitle: row.FormTitle})
				if row.ID == row.ParentID {
					break
				}
			}
		}
		payload, err := reporting.Freeze(payloads[i], snapshot, observation.Actors, actors)
		if err != nil {
			return err
		}
		payloads[i] = payload
	}
	return nil
}

// ReportingPayload uses the retained fact and the existing actor-erasure filter, even if its subject was deleted.
func (s *Store) ReportingPayload(ctx context.Context, event app.OutboxMessage) ([]byte, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]byte, error) {
		source, err := retainedActivitySource(ctx, bound.q, event)
		if err != nil {
			return nil, err
		}
		if source.Kind != event.Kind || source.AggregateID != event.AggregateID || !source.CreatedAt.Equal(event.CreatedAt) {
			return nil, domain.ErrConflict
		}
		payload, err := bound.q.RedactActivityPayload(ctx, source.Payload)
		return payload, mapErr(err)
	})
}
