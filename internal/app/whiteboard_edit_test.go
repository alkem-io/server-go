package app

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

type whiteboardProbeGuard struct {
	Guard
	check func(context.Context, uuid.UUID, uuid.UUID, credential.Privilege) (bool, error)
}

func (g whiteboardProbeGuard) CheckPrivilege(ctx context.Context, subject, target uuid.UUID, privilege credential.Privilege) (bool, error) {
	return g.check(ctx, subject, target, privilege)
}

type whiteboardEditorFunc func(context.Context, uuid.UUID, WhiteboardEdit) (WhiteboardEditResult, error)

func (f whiteboardEditorFunc) EditWhiteboard(ctx context.Context, id uuid.UUID, edit WhiteboardEdit) (WhiteboardEditResult, error) {
	return f(ctx, id, edit)
}

func TestWhiteboardEditUsesTheAdmittedEffectiveActor(t *testing.T) {
	requester, effective, board := uuid.New(), uuid.New(), uuid.New()
	ctx := WithActor(t.Context(), ActorContext{Requester: requester, Effective: requester})
	ctx, err := ActAs(ctx, ActingIdentity{Requester: requester, Effective: effective})
	require.NoError(t, err)
	gotVerdicts, gotEdits := 0, 0
	shape := "rectangle"
	operations := []WhiteboardOperation{{Op: "addShape", Shape: &shape}}
	svc := WhiteboardEditService{
		Guard: whiteboardProbeGuard{check: func(ctx context.Context, subject, target uuid.UUID, privilege credential.Privilege) (bool, error) {
			gotVerdicts++
			require.Equal(t, effective, subject)
			require.Equal(t, effective, ActorFrom(ctx).Effective)
			require.Equal(t, board, target)
			require.Equal(t, credential.PrivilegeUpdateContent(), privilege)
			return true, nil
		}},
		Editor: whiteboardEditorFunc(func(_ context.Context, target uuid.UUID, edit WhiteboardEdit) (WhiteboardEditResult, error) {
			gotEdits++
			require.Equal(t, board, target)
			require.Equal(t, effective, edit.Actor)
			require.Equal(t, operations, edit.Operations)
			return WhiteboardEditResult{Outcome: WhiteboardEditSuccess}, nil
		}),
	}
	result, err := svc.Edit(ctx, board, operations)
	require.NoError(t, err)
	require.Equal(t, WhiteboardEditSuccess, result.Outcome)
	require.Equal(t, 1, gotVerdicts)
	require.Equal(t, 1, gotEdits)

	svc.Guard = whiteboardProbeGuard{check: func(context.Context, uuid.UUID, uuid.UUID, credential.Privilege) (bool, error) {
		return false, domain.ErrUnavailable
	}}
	_, err = svc.Edit(ctx, board, operations)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	require.Equal(t, 1, gotEdits)
}
