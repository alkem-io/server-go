package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

type matrixReadMarks struct {
	store        *Store
	normalizer   kind.MessageHandler
	declarations map[uuid.UUID]kind.MessageDeclaration
}

var matrixReadMarkerWireTypes = map[string]string{
	"receipt": "m.read", "private_receipt": "m.read.private", "fully_read": "m.fully_read",
}

func (s *Store) MatrixReadMarks(ctx context.Context) (app.NativeMessageControlRepository, map[string]uuid.UUID, error) {
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.MatrixReadMarkerKindsRow, error) {
		return bound.q.MatrixReadMarkerKinds(ctx)
	})
	if err != nil {
		return nil, nil, err
	}
	wireTypes := matrixReadMarkerWireTypes
	bindings := make(map[string]uuid.UUID, len(wireTypes))
	declarations := make(map[uuid.UUID]kind.MessageDeclaration, len(wireTypes))
	for _, row := range rows {
		wire, ok := wireTypes[row.Name]
		if !ok {
			continue
		}
		options, err := kind.ParseNativeMessageOptions(row.Options)
		if err != nil {
			return nil, nil, err
		}
		options.WireType = wire
		state := "receipt"
		if row.Name == "fully_read" {
			options.Relation = row.Name
			state = "wire_type"
		}
		if options.State != state || options.Action != "READ" || options.Relation == "" {
			return nil, nil, fmt.Errorf("read marker binding %s: %w", row.Name, domain.ErrKindUnbound)
		}
		normalizedOptions, err := json.Marshal(options)
		if err != nil {
			return nil, nil, err
		}
		bindings[wire] = row.ID
		declarations[row.ID] = kind.MessageDeclaration{ID: row.ID, Namespace: "native", Name: row.Name, Options: normalizedOptions}
	}
	if len(bindings) != len(wireTypes) {
		return nil, nil, fmt.Errorf("read marker bindings: %w", domain.ErrKindUnbound)
	}
	normalizer, err := kind.Message("native_message")
	if err != nil {
		return nil, nil, err
	}
	return &matrixReadMarks{store: s, normalizer: normalizer, declarations: declarations}, bindings, nil
}

func (s *Store) ReadMatrixRoomMarkers(ctx context.Context, rooms []uuid.UUID, sinceSnapshot *string, fullyReadOnly bool) (map[uuid.UUID][]app.SyncStateRecord, error) {
	if len(rooms) == 0 {
		return nil, nil
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (map[uuid.UUID][]app.SyncStateRecord, error) {
		return bound.readMatrixRoomMarkers(ctx, rooms, sinceSnapshot, nil, fullyReadOnly, false)
	})
}

// readChecked means the sync reader already admitted every room in this transaction. Without a position, or for a
// room fresh to the client, a room's current markers are read in full; otherwise only those changed after the position.
func (s *BoundStore) readMatrixRoomMarkers(ctx context.Context, rooms []uuid.UUID, sinceSnapshot *string, fresh []uuid.UUID, fullyReadOnly, readChecked bool) (map[uuid.UUID][]app.SyncStateRecord, error) {
	if len(rooms) == 0 {
		return nil, nil
	}
	full, changed := rooms, []uuid.UUID(nil)
	if sinceSnapshot != nil {
		full, changed = nil, nil
		for _, room := range rooms {
			if slices.Contains(fresh, room) {
				full = append(full, room)
			} else {
				changed = append(changed, room)
			}
		}
	}
	var rows []sqlc.ReadMatrixRoomMarkersRow
	if len(full) != 0 {
		read, err := s.q.ReadMatrixRoomMarkers(ctx, sqlc.ReadMatrixRoomMarkersParams{
			Rooms: full, FullyReadOnly: fullyReadOnly, ReadChecked: readChecked,
		})
		if err != nil {
			return nil, err
		}
		rows = read
	}
	if len(changed) != 0 {
		read, err := s.q.ReadMatrixRoomMarkersSince(ctx, sqlc.ReadMatrixRoomMarkersSinceParams{
			Rooms: changed, SinceSnapshot: *sinceSnapshot, FullyReadOnly: fullyReadOnly, ReadChecked: readChecked,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range read {
			rows = append(rows, sqlc.ReadMatrixRoomMarkersRow(row))
		}
	}
	marks := make(map[uuid.UUID][]app.SyncStateRecord, len(rooms))
	for _, row := range rows {
		record, err := matrixReadMarkerRecord(row)
		if err != nil {
			return nil, err
		}
		marks[row.RoomID] = append(marks[row.RoomID], record)
	}
	return marks, nil
}

// A read_marker row renders as the sync record of its kind: a receipt on the receipt channel with its category, private
// to its reader unless public, and fully_read as the reader's room account data named by its wire type.
func matrixReadMarkerRecord(row sqlc.ReadMatrixRoomMarkersRow) (app.SyncStateRecord, error) {
	wire := matrixReadMarkerWireTypes[row.Kind]
	reader, target := row.ReaderID, row.TargetID
	record := app.SyncStateRecord{ScopeID: row.RoomID, Kind: row.Kind, Channel: "receipt", State: "receipt",
		WireType: wire, SenderID: &reader, RelationID: &target, CreatedAt: row.ReadAt}
	if row.Kind != "receipt" {
		record.OwnerActorID = &reader
	}
	if row.Kind == "fully_read" {
		record.Channel, record.State, record.StateKey = "account_data", "wire_type", &wire
		return record, nil
	}
	payload, err := json.Marshal(struct {
		Category string `json:"category"`
	}{row.Category})
	if err != nil {
		return app.SyncStateRecord{}, err
	}
	record.Payload = payload
	return record, nil
}

func (m *matrixReadMarks) QueueNativeState(ctx context.Context, writes []app.MessageWrite) ([]app.MessageWriteResult, error) {
	actor := app.ActorFrom(ctx).Effective
	prepared := make([]sqlc.WriteMatrixReadMarkerParams, len(writes))
	for i, write := range writes {
		decl, ok := m.declarations[write.KindID]
		if !ok || write.RelationID == nil || write.ClientTxnID != "" || write.Operation != "" || len(write.Attachments) != 0 {
			return nil, domain.ErrInvalid
		}
		columns, err := m.normalizer.Normalize(ctx, kind.MessageNormalizeInput{
			Declaration: decl, Schemas: m.store.schemas, ActorID: actor, ScopeID: write.ScopeID, Payload: write.Payload,
			Target: &kind.MessageTarget{ID: *write.RelationID, ScopeID: write.ScopeID},
		})
		if err != nil {
			return nil, err
		}
		// fully_read is room-wide; a receipt names its category (unthreaded, main or root:<thread root>).
		body := struct {
			Category string `json:"category"`
		}{"unthreaded"}
		if decl.Name != "fully_read" {
			if err := json.Unmarshal(columns.Payload, &body); err != nil {
				return nil, domain.ErrInvalid
			}
		}
		prepared[i] = sqlc.WriteMatrixReadMarkerParams{
			Room: write.ScopeID, Event: *write.RelationID, Kind: decl.Name, Category: body.Category,
			Root: columns.ReplyRootID, WakeChannel: pgscope.NativeStreamChannel,
		}
	}
	results := make([]app.MessageWriteResult, len(prepared))
	err := m.store.writeRoomMessage(ctx, func(ctx context.Context, bound *BoundStore) error {
		for i, mark := range prepared {
			result, err := bound.writeMatrixReadMarker(ctx, mark)
			if err != nil {
				return err
			}
			results[i] = result
		}
		return nil
	})
	if err != nil {
		return nil, mapErr(err)
	}
	return results, nil
}

// A read marker is keyed by its reader, room, kind and category, so its result names no record of its own.
func (s *BoundStore) writeMatrixReadMarker(ctx context.Context, mark sqlc.WriteMatrixReadMarkerParams) (app.MessageWriteResult, error) {
	row, err := s.q.WriteMatrixReadMarker(ctx, mark)
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	if !row.Allowed {
		return app.MessageWriteResult{}, domain.ErrForbidden
	}
	if !row.Valid {
		return app.MessageWriteResult{}, domain.ErrInvalid
	}
	outcome := app.MessageUnchanged
	if row.Written {
		outcome = app.MessageInserted
	}
	if row.Written && row.Messaging && mark.Kind != "fully_read" {
		// A receipt that moved the reader's position in a direct or group room tells their Matrix pushers their counts.
		reader := app.ActorFrom(ctx).Effective
		payload, _ := json.Marshal(struct {
			Room   uuid.UUID    `json:"room_id"`
			Reader uuid.UUID    `json:"reader_id"`
			Refs   chatFactRefs `json:"refs"`
		}{mark.Room, reader, chatFactRefs{Actors: []uuid.UUID{reader}, Subjects: []uuid.UUID{mark.Room}}})
		tx := transaction{BoundStore: s}
		if err := tx.enqueue(ctx, []kind.OutboxEvent{{Kind: kind.ChatReceiptSourceKind, AggregateID: mark.Room, Payload: payload}}, nil, nil); err != nil {
			return app.MessageWriteResult{}, err
		}
	}
	return app.MessageWriteResult{ScopeID: mark.Room, Outcome: outcome}, nil
}
