package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type conversationEventEdge struct {
	id       uuid.UUID
	position int64
}

func (s *Store) ReadConversationThreads(ctx context.Context, req app.ConversationThreadRead) (app.ConversationEventPage, error) {
	return s.readConversationEventPage(ctx, req.Room, req.TimelineLimit(), func(ctx context.Context, b *BoundStore, size int64) ([]conversationEventEdge, error) {
		var picks []conversationEventEdge
		if req.Participated {
			rows, err := b.q.NativeSyncParticipatedThreadRoots(ctx, sqlc.NativeSyncParticipatedThreadRootsParams{
				RoomID: req.Room, BeforeTs: req.Before, PageSize: size,
			})
			for _, row := range rows {
				picks = append(picks, conversationEventEdge{id: row.ID, position: row.LatestTs})
			}
			return picks, err
		}
		rows, err := b.q.NativeSyncThreadRoots(ctx, sqlc.NativeSyncThreadRootsParams{RoomID: req.Room, BeforeTs: req.Before, PageSize: size})
		for _, row := range rows {
			picks = append(picks, conversationEventEdge{id: row.ID, position: row.LatestTs})
		}
		return picks, err
	})
}

func (s *Store) ReadConversationRelations(ctx context.Context, req app.ConversationRelationRead) (app.ConversationEventPage, error) {
	return s.readConversationEventPage(ctx, req.Room, req.TimelineLimit(), func(ctx context.Context, b *BoundStore, size int64) ([]conversationEventEdge, error) {
		event, err := conversationEvent(ctx, b, req.Room, req.Event)
		if err != nil {
			return nil, err
		}
		if len(req.Kinds) == 0 {
			return nil, nil
		}
		var picks []conversationEventEdge
		depth := min(max(req.Depth, 1), app.MaxRelationDepth)
		// A thread root is a top-level message, so below the first level there are only annotations and edits. Those of a
		// chain root are read by the chain's key; an event inside a chain walks its own few levels.
		recursive := depth > 1 && slices.ContainsFunc(req.Kinds, func(kind string) bool { return kind != "thread" })
		if recursive && event.ChainRoot && depth == app.MaxRelationDepth {
			rows, err := b.q.NativeSyncEventRelationChain(ctx, sqlc.NativeSyncEventRelationChainParams{
				EventID: req.Event, Forward: req.Forward, FromTs: req.From, Kinds: req.Kinds, PageSize: size,
			})
			for _, row := range rows {
				picks = append(picks, conversationEventEdge{id: row.ID, position: row.OriginServerTs})
			}
			return picks, err
		}
		if recursive {
			rows, err := b.q.NativeSyncEventRelationTree(ctx, sqlc.NativeSyncEventRelationTreeParams{
				RoomID: req.Room, EventID: req.Event, Depth: depth,
				Forward: req.Forward, FromTs: req.From, Kinds: req.Kinds, PageSize: size,
			})
			for _, row := range rows {
				picks = append(picks, conversationEventEdge{id: row.ID, position: row.OriginServerTs})
			}
			return picks, err
		}
		rows, err := b.q.NativeSyncEventRelations(ctx, sqlc.NativeSyncEventRelationsParams{
			EventID: req.Event, Forward: req.Forward, FromTs: req.From, Kinds: req.Kinds, PageSize: size,
		})
		for _, row := range rows {
			picks = append(picks, conversationEventEdge{id: row.ID, position: row.OriginServerTs})
		}
		return picks, err
	})
}

func conversationEvent(ctx context.Context, b *BoundStore, room, event uuid.UUID) (sqlc.NativeSyncConversationEventPositionRow, error) {
	row, err := b.q.NativeSyncConversationEventPosition(ctx, sqlc.NativeSyncConversationEventPositionParams{RoomID: room, EventID: event})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, domain.ErrNotFound
	}
	return row, err
}

func readableTimelineRoom(ctx context.Context, b *BoundStore, room uuid.UUID) error {
	nodes, err := b.ProjectedNodes(ctx, app.ProjectionQuery{ActorID: app.VerdictActor(ctx), IDs: []uuid.UUID{room}})
	if err != nil {
		return err
	}
	if len(nodes) == 0 || nodes[0].IsSpace || !nodes[0].Joined && !app.ActorFrom(ctx).Anonymous {
		return domain.ErrNotFound
	}
	return nil
}

func (s *Store) ReadConversationContext(ctx context.Context, req app.RoomContextRequest) (app.RoomContextPage, error) {
	var page app.RoomContextPage
	err := s.WithReadTransactionOptions(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(ctx context.Context, b *BoundStore) error {
		if err := readableTimelineRoom(ctx, b, req.Room); err != nil {
			return err
		}
		event, err := conversationEvent(ctx, b, req.Room, req.Event)
		if err != nil {
			return err
		}
		position := event.OriginServerTs
		before, after := req.NeighborLimits()
		edges := []conversationEventEdge{{id: req.Event, position: position}}
		if before+after > 0 {
			rows, err := b.q.NativeSyncConversationNeighbors(ctx, sqlc.NativeSyncConversationNeighborsParams{
				RoomID: req.Room, Position: position, BeforeCount: int64(before), AfterCount: int64(after),
			})
			if err != nil {
				return err
			}
			for _, row := range rows {
				edges = append(edges, conversationEventEdge{id: row.ID})
			}
		}
		records, err := materializeConversationEdges(ctx, b, req.Room, edges)
		if err != nil {
			return err
		}
		page = conversationContextPage(position, records)
		if records[0].Redacted {
			return nil
		}
		edit, err := b.q.NativeSyncLatestEdit(ctx, sqlc.NativeSyncLatestEditParams{RoomID: req.Room, EventID: req.Event})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		replaced, err := materializeConversationEdges(ctx, b, req.Room, []conversationEventEdge{{id: edit}})
		if err != nil {
			return err
		}
		page.Event.Replacement = &replaced[0]
		return nil
	})
	return page, err
}

func conversationContextPage(position int64, records []app.MessageRecord) app.RoomContextPage {
	token := strconv.FormatInt(position, 10)
	page := app.RoomContextPage{Event: app.MessageView{Original: records[0]}, Start: token, End: token}
	for _, record := range records[1:] {
		at := record.OriginServerTS.UnixMilli()
		view := app.MessageView{Original: record}
		if at < position {
			page.Before = append(page.Before, view)
			page.Start = strconv.FormatInt(at, 10)
		} else {
			page.After = append(page.After, view)
			page.End = strconv.FormatInt(at, 10)
		}
	}
	return page
}

func (s *Store) readConversationEventPage(ctx context.Context, room uuid.UUID, limit int, selectEvents func(context.Context, *BoundStore, int64) ([]conversationEventEdge, error)) (app.ConversationEventPage, error) {
	var page app.ConversationEventPage
	if limit < 0 {
		return page, domain.ErrInvalid
	}
	err := s.WithReadTransactionOptions(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(ctx context.Context, b *BoundStore) error {
		if err := readableTimelineRoom(ctx, b, room); err != nil {
			return err
		}
		edges, err := selectEvents(ctx, b, int64(limit+1))
		if err != nil || limit == 0 || len(edges) == 0 {
			return err
		}
		if len(edges) > limit {
			edges = edges[:limit]
			page.Next = edges[len(edges)-1].position
		}
		page.Events, err = materializeConversationEdges(ctx, b, room, edges)
		return err
	})
	return page, err
}

func materializeConversationEdges(ctx context.Context, b *BoundStore, room uuid.UUID, edges []conversationEventEdge) ([]app.MessageRecord, error) {
	ids := make([]uuid.UUID, len(edges))
	for i, edge := range edges {
		ids[i] = edge.id
	}
	rooms := []uuid.UUID{room}
	records, err := selectedConversationRecords(ctx, b, rooms, ids)
	if err != nil {
		return nil, err
	}
	ordered := make([]app.MessageRecord, 0, len(edges))
	for _, edge := range edges {
		record, ok := records[edge.id]
		if !ok {
			return nil, fmt.Errorf("missing selected conversation event %s", edge.id)
		}
		ordered = append(ordered, record)
	}
	return ordered, bundleConversationRecords(ctx, b, rooms, ordered)
}

func selectedConversationRecords(ctx context.Context, b *BoundStore, rooms, events []uuid.UUID) (map[uuid.UUID]app.MessageRecord, error) {
	rows, err := b.q.NativeSyncConversationTimeline(ctx, sqlc.NativeSyncConversationTimelineParams{
		Rooms: rooms, EventIds: events, LimitPerRoom: int64(len(events)),
	})
	if err != nil {
		return nil, err
	}
	records := make([]app.MessageRecord, len(rows))
	for i, row := range rows {
		records[i] = conversationRecord(ctx, row)
	}
	if err := attachJoinFaces(ctx, b, records); err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]app.MessageRecord, len(rows))
	for _, record := range records {
		out[record.ID] = record
	}
	return out, nil
}

// attachJoinFaces gives each join among the records its member's current face, as far as the reader may see it, so
// every route that serves the join names the member as the state does.
func attachJoinFaces(ctx context.Context, b *BoundStore, batches ...[]app.MessageRecord) error {
	joins := make(map[uuid.UUID][]*app.MessageRecord)
	for _, batch := range batches {
		for i := range batch {
			var payload struct {
				Membership string `json:"membership"`
			}
			record := &batch[i]
			if record.Kind != "member" || record.Redacted || record.StateKey == nil ||
				json.Unmarshal(record.Payload, &payload) != nil || payload.Membership != "join" {
				continue
			}
			// A malformed target is refused when the event renders.
			if member, err := uuid.Parse(*record.StateKey); err == nil {
				joins[member] = append(joins[member], record)
			}
		}
	}
	if len(joins) == 0 {
		return nil
	}
	faces, err := b.NativeSyncProfiles().Profiles(ctx, app.VerdictActor(ctx), slices.Collect(maps.Keys(joins)))
	if err != nil {
		return err
	}
	for member, face := range faces {
		for _, record := range joins[member] {
			record.MemberFace = &face
		}
	}
	return nil
}

func bundleConversationRecords(ctx context.Context, b *BoundStore, rooms []uuid.UUID, batches ...[]app.MessageRecord) error {
	records := make(map[uuid.UUID]*app.MessageRecord)
	var ids []uuid.UUID
	for _, batch := range batches {
		for i := range batch {
			if !batch[i].Redacted || batch[i].ReplyRootID == nil {
				ids = append(ids, batch[i].ID)
				records[batch[i].ID] = &batch[i]
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	bundles, err := b.q.NativeSyncRelationBundles(ctx, ids)
	if err != nil {
		return err
	}
	latestIDs := appendRecordAnnotations(bundles, records)
	if len(latestIDs) == 0 {
		return nil
	}
	latest, err := selectedConversationRecords(ctx, b, rooms, latestIDs)
	if err != nil {
		return err
	}
	for i, bundle := range bundles {
		if i > 0 && bundle.ID == bundles[i-1].ID {
			continue
		}
		if reply, ok := latest[bundle.LatestID]; ok {
			records[bundle.ID].Thread = &app.MessageThreadSummary{
				Latest: &reply, Count: int(bundle.ReplyCount), Participated: bundle.Participated,
			}
		}
	}
	return nil
}

func appendRecordAnnotations(bundles []sqlc.NativeSyncRelationBundlesRow, records map[uuid.UUID]*app.MessageRecord) []uuid.UUID {
	var latest []uuid.UUID
	for i, bundle := range bundles {
		record := records[bundle.ID]
		if !record.Redacted && bundle.ReactionCount > 0 {
			record.Annotations = append(record.Annotations, app.MessageReactionSummary{
				Key: bundle.ReactionKey, Count: int(bundle.ReactionCount), Mine: bundle.ReactionMine,
			})
		}
		if bundle.LatestID != uuid.Nil && (i == 0 || bundle.ID != bundles[i-1].ID) {
			latest = append(latest, bundle.LatestID)
		}
	}
	return latest
}
