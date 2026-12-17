package postgres

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

// RecheckWOPITokens invalidates only the token IDs in this snapshot.
func (s *Store) RecheckWOPITokens(ctx context.Context, scope app.AccessScope,
	check func(context.Context, app.LiveAccessRequest) (map[app.LiveAccessPair]app.LiveAccessLevel, error),
) error {
	var actor *uuid.UUID
	if scope.Kind == "actor" {
		actor = &scope.ID
	}
	q := unboundQueries(s.source)
	tokens, err := q.SnapshotWOPIAccessTokens(ctx, actor)
	if err != nil {
		return err
	}
	var remove []uuid.UUID
	pairs := map[app.LiveAccessPair]struct{}{}
	for _, token := range tokens {
		if token.DocumentID == uuid.Nil {
			remove = append(remove, token.ID)
		} else {
			pairs[app.LiveAccessPair{Document: token.DocumentID, Actor: token.ActorID}] = struct{}{}
		}
	}
	if len(pairs) > 0 {
		levels, err := check(ctx, app.LiveAccessRequest{Scope: scope, Pairs: slices.Collect(maps.Keys(pairs))})
		if err != nil {
			return err
		}
		for _, token := range tokens {
			level := levels[app.LiveAccessPair{Document: token.DocumentID, Actor: token.ActorID}]
			if level.Loses(slices.Contains(strings.Split(token.Permissions, ","), "write")) {
				remove = append(remove, token.ID)
			}
		}
	}
	if len(remove) == 0 {
		return nil
	}
	return q.DeleteWOPIAccessTokens(ctx, remove)
}
