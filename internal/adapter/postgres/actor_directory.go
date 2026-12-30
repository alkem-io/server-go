package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// DirectoryActors reads one directory page's actors (Query.actors' ordinary path); allowed is its gate's verdict.
func (s *Store) DirectoryActors(ctx context.Context, query app.DirectoryQuery) (bool, []app.DirectoryCursor, error) {
	params := sqlc.DirectoryActorsParams{Terms: query.Terms, PageSize: query.Limit}
	for _, kind := range query.Types {
		params.Types = append(params.Types, sqlc.AuthzEntityType(kind))
	}
	if query.After != nil {
		params.AfterAt, params.AfterID = &query.After.At, &query.After.ID
	}
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.DirectoryActorsRow, error) {
		return bound.q.DirectoryActors(ctx, params)
	})
	if err != nil || len(rows) == 0 {
		return false, nil, mapErr(err)
	}
	page := make([]app.DirectoryCursor, 0, len(rows))
	for _, row := range rows {
		if row.ID != nil {
			page = append(page, app.DirectoryCursor{At: *row.CreatedAt, ID: *row.ID})
		}
	}
	return rows[0].Allowed, page, nil
}

// DirectoryActorKeys orders an ID batch above its page by creation key after the cursor (actors(filter.ids)).
func (s *Store) DirectoryActorKeys(ctx context.Context, ids []uuid.UUID, query app.DirectoryQuery) ([]uuid.UUID, error) {
	params := sqlc.DirectoryActorKeysParams{Ids: ids, Types: query.Types}
	if query.After != nil {
		params.AfterAt, params.AfterID = &query.After.At, &query.After.ID
	}
	keys, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]uuid.UUID, error) {
		return bound.q.DirectoryActorKeys(ctx, params)
	})
	return keys, mapErr(err)
}

func (s *Store) RoomMentionCandidates(ctx context.Context, room uuid.UUID, prefix string, after *app.DirectoryCursor, limit int32) (bool, []app.RoomMentionCandidate, error) {
	params := sqlc.RoomMentionCandidatesParams{
		Room: room, Prefix: prefix, PageSize: limit, ActorKinds: s.deployment.Matrix.MentionableActorKinds,
	}
	if after != nil {
		params.AfterAt, params.AfterID = &after.At, &after.ID
	}
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.RoomMentionCandidatesRow, error) {
		return bound.q.RoomMentionCandidates(ctx, params)
	})
	if err != nil || len(rows) == 0 {
		return false, nil, mapErr(err)
	}
	page := make([]app.RoomMentionCandidate, 0, len(rows))
	for _, row := range rows {
		if row.ID != nil {
			page = append(page, app.RoomMentionCandidate{
				DirectoryCursor: app.DirectoryCursor{At: *row.CreatedAt, ID: *row.ID}, GuestName: row.GuestName,
			})
		}
	}
	return rows[0].Allowed, page, nil
}
