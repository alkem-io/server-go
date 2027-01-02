package postgres

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// DirectoryActors reads one directory page's actors (Query.actors' ordinary path) in app.CollectPage rounds, its first
// query.First readable candidates and whether one follows them; allowed is its gate's verdict.
func (s *Store) DirectoryActors(ctx context.Context, query app.DirectoryQuery) (bool, []app.DirectoryCursor, bool, error) {
	allowed, hasNext := false, false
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
		page, hasNext, err = app.CollectPage(ctx, query.First, func(ctx context.Context, span int) (read app.RoundRead[app.DirectoryCursor], err error) {
			params.Span = int32(span) // #nosec G115 -- a span is the page size plus one, doubled after each full round.
			rows, err := bound.q.DirectoryActors(ctx, params)
			if allowed = err == nil && len(rows) != 0 && rows[0].Allowed; !allowed {
				return read, err
			}
			return app.SpanRead(rows, func(r sqlc.DirectoryActorsRow) bool { return r.Readable },
				func(r sqlc.DirectoryActorsRow) app.DirectoryCursor {
					return app.DirectoryCursor{At: *r.CreatedAt, ID: *r.ID}
				},
				func(r sqlc.DirectoryActorsRow) { params.AfterAt, params.AfterID = r.CreatedAt, r.ID }), nil
		})
		return page, err
	})
	return allowed, page, hasNext, mapErr(err)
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

// RoomMentionCandidates reads a room's mention candidates in app.CollectPage rounds, its first readable candidates and
// whether one follows them; allowed is the room's READ.
func (s *Store) RoomMentionCandidates(ctx context.Context, room uuid.UUID, prefix string, after *app.DirectoryCursor, first int) (bool, []app.RoomMentionCandidate, bool, error) {
	allowed, hasNext := false, false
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
		page, hasNext, err = app.CollectPage(ctx, first, func(ctx context.Context, span int) (read app.RoundRead[app.RoomMentionCandidate], err error) {
			params.Span = int32(span) // #nosec G115 -- a span is the page size plus one, doubled after each full round.
			rows, err := bound.q.RoomMentionCandidates(ctx, params)
			if allowed = err == nil && len(rows) != 0 && rows[0].Allowed; !allowed {
				return read, err
			}
			return app.SpanRead(rows, func(r sqlc.RoomMentionCandidatesRow) bool { return r.Readable },
				func(r sqlc.RoomMentionCandidatesRow) app.RoomMentionCandidate {
					return app.RoomMentionCandidate{DirectoryCursor: app.DirectoryCursor{At: *r.CreatedAt, ID: *r.ID}, GuestName: r.GuestName}
				},
				func(r sqlc.RoomMentionCandidatesRow) { params.AfterAt, params.AfterID = r.CreatedAt, r.ID }), nil
		})
		return page, err
	})
	return allowed, page, hasNext, mapErr(err)
}
