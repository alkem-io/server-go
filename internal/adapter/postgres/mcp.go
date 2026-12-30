package postgres

import (
	"context"
	"encoding/json"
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

func (s *Store) ListMCPWhiteboardCandidates(ctx context.Context, sortBy string, ownOnly bool, after *uuid.UUID, sample int32) ([]app.MCPBoardCandidate, error) {
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ListMCPWhiteboardCandidatesRow, error) {
		return bound.q.ListMCPWhiteboardCandidates(ctx, sqlc.ListMCPWhiteboardCandidatesParams{SortBy: sortBy, OwnOnly: ownOnly, AfterID: after, Sample: sample})
	})
	result := make([]app.MCPBoardCandidate, len(rows))
	for i, row := range rows {
		if row.ID == uuid.Nil {
			return nil, domain.ErrInvalid
		}
		result[i] = app.MCPBoardCandidate(row)
	}
	return result, mapErr(err)
}

func (s *Store) ListMCPContributionCandidates(ctx context.Context, query app.MCPContributionQuery) ([]app.MCPContributionCandidate, error) {
	params := sqlc.ListMCPContributionCandidatesParams{CalloutID: query.Callout, SpaceID: query.Space, Kinds: query.Kinds,
		DocumentKind: sqlc.AuthzEntityKindDocument, Sample: query.Sample}
	if query.After != nil {
		params.AfterAt, params.AfterID = &query.After.UpdatedAt, &query.After.ID
	}
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ListMCPContributionCandidatesRow, error) {
		return bound.q.ListMCPContributionCandidates(ctx, params)
	})
	result := make([]app.MCPContributionCandidate, len(rows))
	for i, row := range rows {
		result[i] = app.MCPContributionCandidate(row)
	}
	return result, mapErr(err)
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

func (s *Store) ListMCPCommunityActivity(ctx context.Context, query app.MCPCommunityActivityQuery) ([]app.MCPCommunityActivity, error) {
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
	result := make([]app.MCPCommunityActivity, len(rows))
	for i, row := range rows {
		result[i] = app.MCPCommunityActivity{RootID: row.RootID, ID: row.ID, ActorID: row.ActorID, SubjectID: row.SubjectID,
			RowID: row.RowID, Type: row.Type, CreatedAt: row.CreatedAt}
		// The LEFT JOIN supplies both NOT NULL message columns or neither.
		if row.MessageID != nil {
			result[i].Message = &app.NativeMessageRef{RoomID: *row.MessageRoomID, MessageID: *row.MessageID}
		}
	}
	return result, mapErr(err)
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
