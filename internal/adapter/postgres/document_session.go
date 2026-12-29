package postgres

import (
	"bytes"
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

// liveAccessGroup is documents that were asked about exactly the same actors.
type liveAccessGroup struct{ documents, actors []uuid.UUID }

// liveAccessGroups splits the pairs into groups of documents asked about the same actors, in the order the documents were
// asked. The holders evaluation weighs every document of a statement against every actor of it, so a group is evaluated
// as one statement without weighing a combination that was not asked: its documents times its actors are its pairs.
func liveAccessGroups(pairs []domain.LiveAccessPair) []liveAccessGroup {
	var documents []uuid.UUID
	asked := map[uuid.UUID][]uuid.UUID{}
	for _, pair := range pairs {
		if _, seen := asked[pair.Document]; !seen {
			documents = append(documents, pair.Document)
		}
		asked[pair.Document] = append(asked[pair.Document], pair.Actor)
	}
	var groups []liveAccessGroup
	same := map[string]int{} // the actors, as one key, to their group
	for _, document := range documents {
		actors := asked[document]
		slices.SortFunc(actors, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		actors = slices.Compact(actors)
		key := make([]byte, 0, len(actors)*len(uuid.UUID{}))
		for _, actor := range actors {
			key = append(key, actor[:]...)
		}
		index, found := same[string(key)]
		if !found {
			index = len(groups)
			same[string(key)] = index
			groups = append(groups, liveAccessGroup{actors: actors})
		}
		groups[index].documents = append(groups[index].documents, document)
	}
	return groups
}

// LiveAccess answers every requested pair, one group of documents asked about the same actors at a time. A statement has
// a cost of its own before it weighs anything, so documents that share their actors share it; the combinations weighed
// are exactly the pairs asked, never the documents times the actors of the whole request. The statements run one after
// another and one that fails fails the request, which is delivered again.
func (s *Store) LiveAccess(ctx context.Context, request domain.LiveAccessRequest) ([]domain.LiveAccessVerdict, error) {
	ctx = context.WithValue(ctx, app.SingleStatementReadKey{}, true)
	verdicts := make([]domain.LiveAccessVerdict, 0, len(request.Pairs))
	for _, group := range liveAccessGroups(request.Pairs) {
		arg := sqlc.ReadLiveAccessParams{}
		for _, document := range group.documents {
			for _, actor := range group.actors {
				arg.DocumentIds, arg.ActorIds = append(arg.DocumentIds, document), append(arg.ActorIds, actor)
			}
		}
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
