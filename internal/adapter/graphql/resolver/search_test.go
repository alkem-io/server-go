package resolver

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// TestSearchHitWithoutARenderedNodeIsLeftOut: the face read runs after the verdict; an entity it no longer returns is
// left out of the bucket instead of answering an empty node.
func TestSearchHitWithoutARenderedNodeIsLeftOut(t *testing.T) {
	gone := uuid.New()
	buckets, err := searchBuckets([]app.SearchBucket{{Category: "CONTRIBUTIONS", Hits: []app.SearchHit{{ID: gone, Score: 1}}, Faces: app.BootDocument{}}})
	require.NoError(t, err)
	require.Len(t, buckets, 1)
	require.Empty(t, buckets[0].Hits)
}

func TestOpsRefusesBeforeAnyEffect(t *testing.T) {
	r := &mutationResolver{&Resolver{Svc: &app.Services{Ops: &app.OpsService{}}}}
	_, err := r.Ops(t.Context(), "unknown-command", nil)
	require.ErrorIs(t, err, domain.ErrInvalid, "unsupported command")
	actor := uuid.New()
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	_, err = r.Ops(ctx, "outbox-replay", nil)
	require.ErrorIs(t, err, domain.ErrInvalid, "replay requires arguments")
	_, err = r.Ops(ctx, "prune-notifications", map[string]any{"dryRun": true})
	require.ErrorIs(t, err, domain.ErrInvalid, "prune takes no arguments")
	r.Svc.Ops = nil
	_, err = r.Ops(t.Context(), "reindex", nil)
	require.ErrorIs(t, err, domain.ErrUnavailable, "without the operations service")
}
