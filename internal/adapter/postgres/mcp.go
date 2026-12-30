package postgres

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) ReadMCPChoice(ctx context.Context, tools []string) (string, []string, error) {
	row, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (sqlc.ReadMCPChoiceRow, error) {
		return bound.q.ReadMCPChoice(ctx, tools)
	})
	return row.RequesterKind, row.Selected, mapErr(err)
}

func (s *Store) ReadMCPBoardMetadata(ctx context.Context, id uuid.UUID) (uuid.UUID, json.RawMessage, error) {
	row, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (sqlc.ReadMCPBoardMetadataRow, error) {
		return bound.q.ReadMCPBoardMetadata(ctx, id)
	})
	return row.CreatedBy, row.PreviewSettings, mapErr(err)
}

// ListMCPWhiteboards returns the page of readable boards after the anchor, in the sort's order, and whether a readable
// board follows it. The rounds follow app.CollectPage; the scan position stays in this round, so a board the caller cannot
// read never leaves the store (#237).
func (s *Store) ListMCPWhiteboards(ctx context.Context, sortBy string, ownOnly bool, after *uuid.UUID, first int) ([]app.MCPBoardCandidate, bool, error) {
	return app.CollectPage(ctx, first, func(ctx context.Context, span int) (app.RoundRead[app.MCPBoardCandidate], error) {
		var read app.RoundRead[app.MCPBoardCandidate]
		rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ListMCPWhiteboardCandidatesRow, error) {
			return bound.q.ListMCPWhiteboardCandidates(ctx, sqlc.ListMCPWhiteboardCandidatesParams{SortBy: sortBy, OwnOnly: ownOnly, AfterID: after,
				Sample: int32(min(span, math.MaxInt32-1) + 1)}) // #nosec G115 -- held below math.MaxInt32; the statement decides the first span rows.
		})
		if err != nil {
			return read, mapErr(err)
		}
		if slices.ContainsFunc(rows, func(row sqlc.ListMCPWhiteboardCandidatesRow) bool { return row.ID == uuid.Nil }) {
			return read, domain.ErrInvalid // the anchor names no board of this list
		}
		read.Read, read.Done = min(span, len(rows)), len(rows) <= span
		for _, row := range rows[:read.Read] {
			if row.Readable {
				read.Rows = append(read.Rows, app.MCPBoardCandidate{ID: row.ID, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt})
			}
		}
		if read.Read > 0 {
			after = &rows[read.Read-1].ID
		}
		return read, nil
	})
}

// ListMCPContributions returns the page of readable responses of the scope after the query's anchor, newest first, and
// whether a readable response follows it. The rounds follow app.CollectPage; the scan position stays in this round, so a
// response the caller cannot read never leaves the store (#237).
func (s *Store) ListMCPContributions(ctx context.Context, query app.MCPContributionQuery, first int) ([]app.MCPContributionCandidate, bool, error) {
	params := sqlc.ListMCPContributionCandidatesParams{CalloutID: query.Callout, SpaceID: query.Space, Kinds: query.Kinds,
		DocumentKind: sqlc.AuthzEntityKindDocument}
	if query.After != nil {
		params.AfterAt, params.AfterID = &query.After.UpdatedAt, &query.After.ID
	}
	return app.CollectPage(ctx, first, func(ctx context.Context, span int) (app.RoundRead[app.MCPContributionCandidate], error) {
		var read app.RoundRead[app.MCPContributionCandidate]
		params.Sample = int32(min(span, math.MaxInt32-1) + 1) // #nosec G115 -- held below math.MaxInt32; the statement decides the first span rows.
		rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ListMCPContributionCandidatesRow, error) {
			return bound.q.ListMCPContributionCandidates(ctx, params)
		})
		if err != nil {
			return read, mapErr(err)
		}
		read.Read, read.Done = min(span, len(rows)), len(rows) <= span
		for _, row := range rows[:read.Read] {
			if row.Readable {
				read.Rows = append(read.Rows, app.MCPContributionCandidate{ID: row.ID, CalloutID: row.CalloutID, CreatedBy: row.CreatedBy,
					CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, Kind: row.Kind, HasComments: row.HasComments})
			}
		}
		if read.Read > 0 {
			params.AfterAt, params.AfterID = &rows[read.Read-1].UpdatedAt, &rows[read.Read-1].ID
		}
		return read, nil
	})
}

func (s *Store) ListMCPCommunities(ctx context.Context) ([]app.MCPCommunity, error) {
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ListMCPCommunitiesRow, error) {
		return bound.q.ListMCPCommunities(ctx, sqlc.AuthzEntityTypeSpace)
	})
	result := make([]app.MCPCommunity, len(rows))
	for i, row := range rows {
		result[i] = app.MCPCommunity(row)
	}
	return result, mapErr(err)
}

func (s *Store) ListMCPReadableActivityScopes(ctx context.Context, roots []uuid.UUID) ([]app.MCPActivityScope, error) {
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ListMCPReadableActivityScopesRow, error) {
		return bound.q.ListMCPReadableActivityScopes(ctx, sqlc.ListMCPReadableActivityScopesParams{Roots: roots,
			SpaceType: sqlc.AuthzEntityTypeSpace, ReadPrivilege: sqlc.AuthzPrivilegeREAD})
	})
	result := make([]app.MCPActivityScope, len(rows))
	for i, row := range rows {
		result[i] = app.MCPActivityScope(row)
	}
	return result, mapErr(err)
}

// ListMCPCommunityActivity returns each community's page of events with a readable subject after its anchor, newest
// first, and whether such an event follows it; query.PerRoot is the page size. The first round of every community is one
// statement; a community still short reads on alone. The rounds follow app.CollectPage and the scan position stays in
// them, so an event the caller cannot read never leaves the store (#237).
func (s *Store) ListMCPCommunityActivity(ctx context.Context, query app.MCPCommunityActivityQuery) (map[uuid.UUID]app.MCPActivityWindow, error) {
	first := int(query.PerRoot)
	query.PerRoot = int32(first + 2) // #nosec G115 -- the page size is at most communityActivityLimit; CollectPage's first span is first+1.
	batch, err := s.mcpActivityRound(ctx, query)
	if err != nil {
		return nil, err
	}
	byRoot := make(map[uuid.UUID][]sqlc.ListMCPCommunityActivityRow, len(query.Roots))
	for _, row := range batch {
		byRoot[row.RootID] = append(byRoot[row.RootID], row)
	}
	windows := make(map[uuid.UUID]app.MCPActivityWindow, len(query.Roots))
	for i, root := range query.Roots {
		single := query
		single.Roots, single.After = []uuid.UUID{root}, query.After[min(i, len(query.After)):min(i+1, len(query.After))]
		raw, shared := byRoot[root], true
		var window app.MCPActivityWindow
		window.Rows, window.HasNext, err = app.CollectPage(ctx, first, func(ctx context.Context, span int) (app.RoundRead[app.MCPCommunityActivity], error) {
			var read app.RoundRead[app.MCPCommunityActivity]
			if !shared {
				single.PerRoot = int32(min(span, math.MaxInt32-1) + 1) // #nosec G115 -- held below math.MaxInt32.
				if raw, err = s.mcpActivityRound(ctx, single); err != nil {
					return read, err
				}
			}
			shared = false
			read.Read, read.Done = min(span, len(raw)), len(raw) <= span
			for _, row := range raw[:read.Read] {
				if row.Readable {
					read.Rows = append(read.Rows, mcpActivity(row))
				}
			}
			if read.Read > 0 {
				single.After = []app.MCPCommunityActivity{mcpActivity(raw[read.Read-1])}
			}
			return read, nil
		})
		if err != nil {
			return nil, err
		}
		windows[root] = window
	}
	return windows, nil
}

func (s *Store) mcpActivityRound(ctx context.Context, query app.MCPCommunityActivityQuery) ([]sqlc.ListMCPCommunityActivityRow, error) {
	params := sqlc.ListMCPCommunityActivityParams{Roots: query.Roots,
		Types: query.Types, Since: query.Since, PerRoot: query.PerRoot, WithExcerpts: query.WithExcerpts,
		ScopeRoots: make([]uuid.UUID, len(query.Scopes)), ScopeIds: make([]uuid.UUID, len(query.Scopes)),
		AfterAt: make([]time.Time, len(query.After)), AfterRow: make([]int64, len(query.After))}
	for i, scope := range query.Scopes {
		params.ScopeRoots[i], params.ScopeIds[i] = scope.RootID, scope.ScopeID
	}
	for i, row := range query.After {
		params.AfterAt[i], params.AfterRow[i] = row.CreatedAt, row.RowID
	}
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ListMCPCommunityActivityRow, error) {
		return bound.q.ListMCPCommunityActivity(ctx, params)
	})
	return rows, mapErr(err)
}

func mcpActivity(row sqlc.ListMCPCommunityActivityRow) app.MCPCommunityActivity {
	activity := app.MCPCommunityActivity{RootID: row.RootID, ID: row.ID, ActorID: row.ActorID, SubjectID: row.SubjectID,
		RowID: row.RowID, Type: row.Type, CreatedAt: row.CreatedAt}
	// The LEFT JOIN supplies both NOT NULL message columns or neither.
	if row.MessageID != nil {
		activity.Message = &app.NativeMessageRef{RoomID: *row.MessageRoomID, MessageID: *row.MessageID}
	}
	return activity
}

func (s *Store) ListMCPTemplateCandidates(ctx context.Context, pack *uuid.UUID, kinds []string, after *uuid.UUID, span int32) ([]app.MCPTemplateCandidate, error) {
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ListMCPTemplateCandidatesRow, error) {
		return bound.q.ListMCPTemplateCandidates(ctx, sqlc.ListMCPTemplateCandidatesParams{PackID: pack, Kinds: kinds, AfterPack: after, Span: span,
			DocumentKind: sqlc.AuthzEntityKindDocument, BoardType: sqlc.AuthzEntityKindExcalidraw})
	})
	result := make([]app.MCPTemplateCandidate, len(rows))
	for i, row := range rows {
		result[i] = app.MCPTemplateCandidate(row)
	}
	return result, mapErr(err)
}

func (s *Store) ReadMCPTemplateSection(ctx context.Context, id uuid.UUID) (json.RawMessage, error) {
	value, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]byte, error) {
		return bound.q.ReadMCPTemplateSection(ctx, id)
	})
	return value, mapErr(err)
}
