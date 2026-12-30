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
// first, and whether such an event follows it; query.PerRoot is the page size. The rounds follow app.CollectPages: each
// reads the communities still reading in one statement, their scopes once each, so communities that each need another
// span cost one statement per round together (#237). Each community's scan position stays in the round, and an event
// the caller cannot read never leaves the store.
func (s *Store) ListMCPCommunityActivity(ctx context.Context, query app.MCPCommunityActivityQuery) (map[uuid.UUID]app.MCPActivityWindow, error) {
	scopes := make(map[uuid.UUID][]app.MCPActivityScope, len(query.Roots))
	for _, scope := range query.Scopes {
		scopes[scope.RootID] = append(scopes[scope.RootID], scope)
	}
	after := make(map[uuid.UUID]app.MCPCommunityActivity, len(query.After))
	for i, anchor := range query.After {
		after[query.Roots[i]] = anchor
	}
	pages, err := app.CollectPages(ctx, int(query.PerRoot), query.Roots, func(ctx context.Context, span int, reading []uuid.UUID) (map[uuid.UUID]app.RoundRead[app.MCPCommunityActivity], error) {
		round := query
		round.Roots, round.After, round.Scopes = reading, nil, nil
		round.PerRoot = int32(min(span, math.MaxInt32-1) + 1) // #nosec G115 -- held below math.MaxInt32; the statement decides the first span rows.
		for _, root := range reading {
			round.Scopes = append(round.Scopes, scopes[root]...)
			if anchor, ok := after[root]; ok {
				round.After = append(round.After, anchor) // all or none: a cursor names every community, a scan every reading one
			}
		}
		rows, err := s.mcpActivityRound(ctx, round)
		if err != nil {
			return nil, err
		}
		byRoot := make(map[uuid.UUID][]sqlc.ListMCPCommunityActivityRow, len(reading))
		for _, row := range rows {
			byRoot[row.RootID] = append(byRoot[row.RootID], row)
		}
		reads := make(map[uuid.UUID]app.RoundRead[app.MCPCommunityActivity], len(byRoot))
		for root, rows := range byRoot {
			read := app.RoundRead[app.MCPCommunityActivity]{Read: min(span, len(rows)), Done: len(rows) <= span}
			for _, row := range rows[:read.Read] {
				if row.Readable {
					read.Rows = append(read.Rows, mcpActivity(row))
				}
			}
			after[root], reads[root] = mcpActivity(rows[read.Read-1]), read
		}
		return reads, nil
	})
	windows := make(map[uuid.UUID]app.MCPActivityWindow, len(pages))
	for root, page := range pages {
		windows[root] = app.MCPActivityWindow{Rows: page.Page, HasNext: page.HasNext}
	}
	return windows, err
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

// ListMCPTemplates returns the listed packs the caller can read, newest first, each as its own row (the pack's ID, no
// kind) followed by the templates of kinds it can read in it, through the pack of the page's last template of match. The
// rounds follow app.CollectPage over the templates of match; a round reads whole packs, since the list counts each shown
// pack's templates. The scan position stays in this round, so a pack or template the caller cannot read never leaves the
// store (#237).
func (s *Store) ListMCPTemplates(ctx context.Context, pack *uuid.UUID, kinds, match []string, first int) ([]app.MCPTemplateCandidate, error) {
	params := sqlc.ListMCPTemplateCandidatesParams{PackID: pack, Kinds: kinds, DocumentKind: sqlc.AuthzEntityKindDocument, BoardType: sqlc.AuthzEntityKindExcalidraw}
	var listed []app.MCPTemplateCandidate
	page, _, err := app.CollectPage(ctx, first, func(ctx context.Context, span int) (app.RoundRead[app.MCPTemplateCandidate], error) {
		var read app.RoundRead[app.MCPTemplateCandidate]
		params.Span = int32(min(span, math.MaxInt32)) // #nosec G115 -- held at math.MaxInt32.
		rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ListMCPTemplateCandidatesRow, error) {
			return bound.q.ListMCPTemplateCandidates(ctx, params)
		})
		if err != nil {
			return read, mapErr(err)
		}
		read.Read, read.Done = len(rows), len(rows) < span // whole packs: fewer rows than the span only when the packs end
		for i, row := range rows {
			if !row.PackReadable {
				continue
			}
			if i == 0 || rows[i-1].PackID != row.PackID {
				listed = append(listed, app.MCPTemplateCandidate{PackID: row.PackID, NodeID: row.PackID})
			}
			if template := (app.MCPTemplateCandidate{PackID: row.PackID, NodeID: row.NodeID, Kind: row.Kind}); row.Readable {
				listed = append(listed, template)
				if slices.Contains(match, row.Kind) {
					read.Rows = append(read.Rows, template)
				}
			}
		}
		if len(rows) > 0 {
			params.AfterPack = &rows[len(rows)-1].PackID
		}
		return read, nil
	})
	if err != nil || len(page) == 0 || len(page) < first {
		return listed, err
	}
	last := page[len(page)-1]
	end := slices.Index(listed, last) + 1
	for end < len(listed) && listed[end].PackID == last.PackID {
		end++
	}
	return listed[:end], nil
}

func (s *Store) ReadMCPTemplateSection(ctx context.Context, id uuid.UUID) (json.RawMessage, error) {
	value, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]byte, error) {
		return bound.q.ReadMCPTemplateSection(ctx, id)
	})
	return value, mapErr(err)
}
