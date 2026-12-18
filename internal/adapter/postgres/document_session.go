package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) DocumentSessionState(ctx context.Context, id uuid.UUID) (app.DocumentSessionState, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.DocumentSessionState, error) {
		row, err := bound.q.ReadDocumentSession(ctx, sqlc.ReadDocumentSessionParams{ID: id, DefaultLanguage: bound.deployment.Public.DefaultLanguage})
		if err != nil {
			return app.DocumentSessionState{}, mapErr(err)
		}
		return app.DocumentSessionState{ID: row.ID, Engine: row.Engine, ContentFile: row.ContentFileID, Readable: row.Readable,
			Editable: row.Editable, FormatWritable: row.FormatWritable, OwnedDraft: row.OwnedDraft, MultiUser: row.MultiUser, ActorName: row.ActorName, Language: row.Language}, nil
	})
}

func (s *Store) LiveAccess(ctx context.Context, request domain.LiveAccessRequest) ([]domain.LiveAccessVerdict, error) {
	arg := sqlc.ReadLiveAccessParams{
		DocumentIds: make([]uuid.UUID, 0, len(request.Pairs)), ActorIds: make([]uuid.UUID, 0, len(request.Pairs)),
	}
	if request.Scope.Kind == "subtree" {
		arg.SubtreeID = &request.Scope.ID
	}
	for _, pair := range request.Pairs {
		arg.DocumentIds = append(arg.DocumentIds, pair.Document)
		arg.ActorIds = append(arg.ActorIds, pair.Actor)
	}
	ctx = context.WithValue(ctx, app.SingleStatementReadKey{}, true)
	var rows []sqlc.ReadLiveAccessRow
	err := s.WithQueryRead(ctx, func(ctx context.Context) error {
		var err error
		rows, err = readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ReadLiveAccessRow, error) {
			return bound.q.ReadLiveAccess(ctx, arg)
		})
		return err
	})
	verdicts := make([]domain.LiveAccessVerdict, 0, len(rows))
	for _, row := range rows {
		verdicts = append(verdicts, domain.LiveAccessVerdict{
			LiveAccessPair: domain.LiveAccessPair{Document: row.PDocumentID, Actor: row.PActorID},
			Level:          domain.LiveAccessLevel(row.Level),
		})
	}
	return verdicts, err
}
