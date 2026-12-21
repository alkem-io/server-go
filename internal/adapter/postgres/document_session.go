package postgres

import (
	"context"
	"slices"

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

// LiveAccess answers every requested pair. The holders evaluation weighs every document of a statement against every actor
// of it, so each document is read in a statement of its own with only the actors asked about it: the combinations
// evaluated are exactly the pairs, and the work grows in step with them. The statements run one after another and one that
// fails fails the request, which is delivered again.
func (s *Store) LiveAccess(ctx context.Context, request domain.LiveAccessRequest) ([]domain.LiveAccessVerdict, error) {
	var documents []uuid.UUID // in the order asked
	actors := map[uuid.UUID][]uuid.UUID{}
	for _, pair := range request.Pairs {
		if _, asked := actors[pair.Document]; !asked {
			documents = append(documents, pair.Document)
		}
		actors[pair.Document] = append(actors[pair.Document], pair.Actor)
	}
	ctx = context.WithValue(ctx, app.SingleStatementReadKey{}, true)
	verdicts := make([]domain.LiveAccessVerdict, 0, len(request.Pairs))
	for _, document := range documents {
		arg := sqlc.ReadLiveAccessParams{DocumentIds: slices.Repeat([]uuid.UUID{document}, len(actors[document])), ActorIds: actors[document]}
		if request.Scope.Kind == "subtree" {
			arg.SubtreeID = &request.Scope.ID
		}
		var rows []sqlc.ReadLiveAccessRow
		err := s.WithQueryRead(ctx, func(ctx context.Context) (err error) {
			rows, err = readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ReadLiveAccessRow, error) {
				return bound.q.ReadLiveAccess(ctx, arg)
			})
			return err
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			verdicts = append(verdicts, domain.LiveAccessVerdict{
				LiveAccessPair: domain.LiveAccessPair{Document: row.PDocumentID, Actor: row.PActorID},
				Level:          domain.LiveAccessLevel(row.Level),
			})
		}
	}
	return verdicts, nil
}
