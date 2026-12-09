package app_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

type countingAccess struct {
	calls     int
	denied    bool
	lastActor uuid.UUID
	asked     []string
}

func (c *countingAccess) Decide(ctx context.Context, actorID uuid.UUID, targets []uuid.UUID, privileges []string) ([]bool, error) {
	c.calls++
	c.lastActor = actorID
	c.asked = privileges
	allowed := make([]bool, 0, len(targets)*len(privileges))
	actor := app.ActorFrom(ctx)
	for range targets {
		for _, p := range privileges {
			allowed = append(allowed, !c.denied && (p == "READ" || p == "CONTRIBUTE" && actor.Requester == actor.Effective))
		}
	}
	return allowed, nil
}

func (c *countingAccess) HasPrivilege(context.Context, uuid.UUID, uuid.UUID, string) (bool, error) {
	return false, nil
}

func TestBoundGuardDoesNotReuseAnEarlierDecision(t *testing.T) {
	access := &countingAccess{}
	guard := &app.AuthzGuard{Access: access, Logger: zap.NewNop()}
	actorID, target := uuid.New(), uuid.New()
	ctx := app.WithActor(context.Background(), app.ActorContext{Requester: actorID, Effective: actorID})
	allowed, err := guard.CheckPrivilege(ctx, actorID, target, "CONTRIBUTE")
	require.NoError(t, err)
	require.True(t, allowed)
	require.Equal(t, []string{"CONTRIBUTE"}, access.asked)
	access.denied = true
	batch, err := guard.CheckPrivileges(ctx, actorID, []uuid.UUID{target}, []string{"READ", "CONTRIBUTE"})
	require.NoError(t, err)
	require.Equal(t, []bool{false, false}, batch)
	require.Equal(t, 2, access.calls)
}

func TestBoundGuardKeepsDistinctRequestersForTheSameEffectiveActor(t *testing.T) {
	access := &countingAccess{}
	guard := &app.AuthzGuard{Access: access, Logger: zap.NewNop()}
	effective, target := uuid.New(), uuid.New()
	for _, tc := range []struct {
		requester uuid.UUID
		allowed   bool
	}{{effective, true}, {uuid.New(), false}, {effective, true}} {
		ctx := app.WithActor(t.Context(), app.ActorContext{Requester: tc.requester, Effective: effective})
		allowed, err := guard.CheckPrivilege(ctx, effective, target, "CONTRIBUTE")
		require.NoError(t, err)
		require.Equal(t, tc.allowed, allowed)
	}
	require.Equal(t, 3, access.calls)
}

func TestBoundGuardKeepsDeclaredAnonymousIdentity(t *testing.T) {
	access := &countingAccess{}
	guard := &app.AuthzGuard{Access: access, Logger: zap.NewNop()}
	ctx := app.WithActor(t.Context(), app.ActorContext{Anonymous: true})
	_, err := guard.CheckPrivilege(ctx, app.VerdictActor(ctx), uuid.New(), "READ")
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, access.lastActor)
	require.Equal(t, app.VerdictActor(ctx), access.lastActor)
}
