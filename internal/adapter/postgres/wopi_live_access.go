package postgres

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// RecheckWOPITokens invalidates only the token IDs in this snapshot.
func (s *Store) RecheckWOPITokens(ctx context.Context, scope domain.AccessScope,
	check func(context.Context, domain.LiveAccessRequest) (map[domain.LiveAccessPair]domain.LiveAccessLevel, error),
) error {
	q := unboundQueries(s.source)
	tokens, err := q.SnapshotWOPIAccessTokens(ctx, time.Now())
	if err != nil {
		return err
	}
	var remove []uuid.UUID
	pairs := map[domain.LiveAccessPair]struct{}{}
	candidates := tokens[:0]
	for _, token := range tokens {
		token.ActorID = entity.ActorOrAnonymous(token.ActorID)
		if !scope.MatchesActor(token.ActorID) {
			continue
		}
		if token.DocumentID == nil {
			remove = append(remove, token.ID)
			continue
		}
		pairs[domain.LiveAccessPair{Document: *token.DocumentID, Actor: token.ActorID}] = struct{}{}
		candidates = append(candidates, token)
	}
	if len(pairs) > 0 {
		levels, err := check(ctx, domain.LiveAccessRequest{Scope: scope, Pairs: slices.Collect(maps.Keys(pairs))})
		if err != nil {
			return err
		}
		for _, token := range candidates {
			level := levels[domain.LiveAccessPair{Document: *token.DocumentID, Actor: token.ActorID}]
			if level.Loses(strings.Contains(token.Permissions, "write")) {
				remove = append(remove, token.ID)
			}
		}
	}
	if len(remove) == 0 {
		return nil
	}
	return q.DeleteWOPIAccessTokens(ctx, remove)
}
