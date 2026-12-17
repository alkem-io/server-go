package postgres

import (
	"cmp"
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

func (r documentWrites) StandaloneDraft(ctx context.Context, draft uuid.UUID) (app.StandaloneDraft, error) {
	row, err := r.q.StandaloneDraft(ctx, draft)
	return app.StandaloneDraft{Space: row.Space, DocType: string(row.DocType)}, mapErr(err)
}

func (r documentWrites) AdoptDraft(ctx context.Context, draft, post, space uuid.UUID, role app.PostDocumentRole, postKind string) (bool, error) {
	origin, err := r.q.AdoptPostDraft(ctx, sqlc.AdoptPostDraftParams{
		Draft: draft, Post: post, Space: space, Role: string(role), PostKind: sqlc.AuthzEntityKind(postKind),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, mapErr(err)
	}
	r.recordAccessChange(accessSubtree, draft)
	if origin != "" && role == app.PostDocumentContent {
		return true, r.Enqueue(ctx, []kind.OutboxEvent{app.ContributionFact(ctx, kind.OfficeCreated, draft, origin)})
	}
	return true, nil
}

func (r documentWrites) PostDocumentSlots(ctx context.Context, post uuid.UUID, roles ...app.PostDocumentRole) ([]app.PostDocumentSlot, error) {
	names := make([]string, len(roles))
	for i, role := range roles {
		names[i] = string(role)
	}
	rows, err := r.q.PostDocumentSlots(ctx, sqlc.PostDocumentSlotsParams{Post: post, Roles: names})
	if err != nil || len(rows) == 0 {
		return nil, mapErr(cmp.Or(err, domain.ErrNotFound))
	}
	slots := make([]app.PostDocumentSlot, 0, len(rows))
	for _, row := range rows {
		if row.HasDocument {
			slots = append(slots, app.PostDocumentSlot{ID: row.ID, Role: app.PostDocumentRole(row.Role), DocType: row.DocType, Staged: row.Staged})
		}
	}
	return slots, nil
}

func (r documentWrites) MovePostDocumentFiles(ctx context.Context, post uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.q.PostDocumentFileMove(ctx, post)
	if err != nil || len(rows) == 0 {
		return nil, mapErr(err)
	}
	moves, quota, err := planPostDocumentFileMoves(rows)
	if err != nil {
		return nil, err
	}
	for bucket, growth := range quota {
		if growth > 0 {
			if err := r.admitBucketQuota(ctx, bucket, growth); err != nil {
				return nil, err
			}
		}
	}
	moved, err := r.q.MovePostDocumentFileRows(ctx, moves)
	if err != nil || len(moved) != len(moves.Files) {
		return nil, mapErr(cmp.Or(err, domain.ErrConflict))
	}
	return moved, nil
}

func planPostDocumentFileMoves(rows []sqlc.PostDocumentFileMoveRow) (sqlc.MovePostDocumentFileRowsParams, map[uuid.UUID]int64, error) {
	var moves sqlc.MovePostDocumentFileRowsParams
	quota := map[uuid.UUID]int64{}
	planned := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, row := range rows {
		if row.Destination == nil {
			return moves, nil, domain.ErrInvalid
		}
		destination := *row.Destination
		if previous, found := planned[row.ID]; found {
			if previous != destination {
				return moves, nil, domain.ErrConflict
			}
			continue
		}
		planned[row.ID] = destination
		moves.Files = append(moves.Files, row.ID)
		moves.SourceBuckets = append(moves.SourceBuckets, row.BucketID)
		moves.Destinations = append(moves.Destinations, destination)
		quota[destination] += row.Size
		quota[row.BucketID] -= row.Size
	}
	return moves, quota, nil
}
