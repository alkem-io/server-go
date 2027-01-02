package postgres

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// RecheckWOPITokens invalidates only the token IDs in this snapshot, and of those only the tokens a verdict says lost their
// access. check hands each batch's verdicts to answered when the batch is answered; the lost tokens of a batch are removed
// at once, so a later batch that stalls holds none of them back, and a pair no batch answered keeps its tokens.
func (s *Store) RecheckWOPITokens(ctx context.Context, scope domain.AccessScope,
	check func(ctx context.Context, request domain.LiveAccessRequest, answered func(context.Context, map[domain.LiveAccessPair]domain.LiveAccessLevel)) error,
) error {
	q := unboundQueries(s.source)
	tokens, err := q.SnapshotWOPIAccessTokens(ctx, time.Now())
	if err != nil {
		return err
	}
	var remove []uuid.UUID
	candidates := map[domain.LiveAccessPair][]sqlc.SnapshotWOPIAccessTokensRow{}
	for _, token := range tokens {
		token.ActorID = entity.ActorOrAnonymous(token.ActorID)
		if !scope.MatchesActor(token.ActorID) {
			continue
		}
		if token.DocumentID == nil {
			remove = append(remove, token.ID)
			continue
		}
		pair := domain.LiveAccessPair{Document: *token.DocumentID, Actor: token.ActorID}
		candidates[pair] = append(candidates[pair], token)
	}
	var removed error
	var checked error // a failed batch leaves its pairs unanswered; the others' losses are still removed
	if len(candidates) > 0 {
		checked = check(ctx, domain.LiveAccessRequest{Scope: scope, Pairs: slices.Collect(maps.Keys(candidates))},
			func(ctx context.Context, levels map[domain.LiveAccessPair]domain.LiveAccessLevel) {
				var lost []uuid.UUID
				for pair, level := range levels {
					for _, token := range candidates[pair] {
						if level.Loses(strings.Contains(token.Permissions, "write")) {
							lost = append(lost, token.ID)
						}
					}
				}
				if len(lost) > 0 {
					removed = errors.Join(removed, q.DeleteWOPIAccessTokens(ctx, lost))
				}
			})
	}
	if len(remove) != 0 {
		removed = errors.Join(removed, q.DeleteWOPIAccessTokens(ctx, remove))
	}
	return errors.Join(checked, removed)
}
