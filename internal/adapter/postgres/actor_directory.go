package postgres

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// DirectoryActors reads one directory page's actors (Query.actors' ordinary path) in rounds of the page's span, its
// readable candidates up to query.Limit; allowed is its gate's verdict.
func (s *Store) DirectoryActors(ctx context.Context, query app.DirectoryQuery) (bool, []app.DirectoryCursor, error) {
	allowed := false
	page, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (page []app.DirectoryCursor, err error) {
		params := sqlc.DirectoryActorsParams{Terms: query.Terms}
		for _, kind := range query.Types {
			params.Types = append(params.Types, sqlc.AuthzEntityType(kind))
		}
		slices.Sort(params.Types) // the round walks each kind once
		params.Types = slices.Compact(params.Types)
		if query.After != nil {
			params.AfterAt, params.AfterID = &query.After.At, &query.After.ID
		}
		err = keysetRounds(ctx, query.Limit, func(ctx context.Context, span int32) (int, bool, error) {
			params.Span = span
			rows, err := bound.q.DirectoryActors(ctx, params)
			if allowed = err == nil && len(rows) != 0 && rows[0].Allowed; !allowed {
				return 0, true, err
			}
			read := 0
			for _, row := range rows {
				if row.ID == nil {
					continue
				}
				read++
				params.AfterAt, params.AfterID = row.CreatedAt, row.ID
				if row.Readable && len(page) < int(query.Limit) {
					page = append(page, app.DirectoryCursor{At: *row.CreatedAt, ID: *row.ID})
				}
			}
			return read, len(page) == int(query.Limit), nil
		})
		return page, err
	})
	return allowed, page, mapErr(err)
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

// RoomMentionCandidates reads a room's mention candidates in rounds of the page's span, its readable candidates up to limit;
// allowed is the room's READ.
func (s *Store) RoomMentionCandidates(ctx context.Context, room uuid.UUID, prefix string, after *app.DirectoryCursor, limit int32) (bool, []app.RoomMentionCandidate, error) {
	allowed := false
	page, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (page []app.RoomMentionCandidate, err error) {
		params := sqlc.RoomMentionCandidatesParams{Room: room, Prefix: prefix}
		for _, kind := range s.deployment.Matrix.MentionableActorKinds {
			params.ActorKinds = append(params.ActorKinds, sqlc.AuthzEntityType(kind))
		}
		slices.Sort(params.ActorKinds) // the round walks each kind once
		params.ActorKinds = slices.Compact(params.ActorKinds)
		if after != nil {
			params.AfterAt, params.AfterID = &after.At, &after.ID
		}
		err = keysetRounds(ctx, limit, func(ctx context.Context, span int32) (int, bool, error) {
			params.Span = span
			rows, err := bound.q.RoomMentionCandidates(ctx, params)
			if allowed = err == nil && len(rows) != 0 && rows[0].Allowed; !allowed {
				return 0, true, err
			}
			read := 0
			for _, row := range rows {
				if row.ID == nil {
					continue
				}
				read++
				params.AfterAt, params.AfterID = row.CreatedAt, row.ID
				if row.Readable && len(page) < int(limit) {
					page = append(page, app.RoomMentionCandidate{
						DirectoryCursor: app.DirectoryCursor{At: *row.CreatedAt, ID: *row.ID}, GuestName: row.GuestName,
					})
				}
			}
			return read, len(page) == int(limit), nil
		})
		return page, err
	})
	return allowed, page, mapErr(err)
}
