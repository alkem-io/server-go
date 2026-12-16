package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// A missing plan must not make either write look successful: callers use this
// distinction to avoid reporting a completed delete or revoke for no object.
func TestPlanRepositoryMissingWritesReturnNotFound(t *testing.T) {
	t.Parallel()
	pool, store := connectForPlans(t)
	user := createTestUser(t, context.Background(), pool, "missing-plan-"+uuid.NewString(), uuid.NewString()+"@example.test")
	ctx := app.WithActor(context.Background(), app.ActorContext{Requester: user.UserID, Effective: user.UserID})
	missing := uuid.New()

	repo := store.Plans()
	require.ErrorIs(t, repo.DeletePlan(ctx, missing), domain.ErrNotFound)
	require.ErrorIs(t, repo.RevokePlan(ctx, missing), domain.ErrNotFound)
}
