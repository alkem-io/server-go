package app

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

type deleteLinkRepo struct {
	ActorRepository
	owner     uuid.UUID
	deleteErr error
	deletedBy uuid.UUID
}

func (r *deleteLinkRepo) LinkOwner(context.Context, uuid.UUID) (uuid.UUID, error) {
	return r.owner, nil
}

func (r *deleteLinkRepo) DeleteLink(_ context.Context, _, owner uuid.UUID) error {
	r.deletedBy = owner
	return r.deleteErr
}

type actionGuard struct {
	Guard
	answers []bool
}

func (g actionGuard) CheckPrivileges(context.Context, uuid.UUID, []uuid.UUID, []credential.Privilege) ([]bool, error) {
	return g.answers, nil
}

// The delete is applied to the owner the caller was authorized on, and a link that vanished or moved in between is
// reported as not found, never as a success naming an owner.
func TestDeleteLinkAppliesToTheAuthorizedOwnerAndReportsALostRace(t *testing.T) {
	owner := uuid.New()
	repo := &deleteLinkRepo{owner: owner}
	service := &ActorService{Repo: repo, Guard: actionGuard{answers: []bool{true, true}}}
	got, err := service.DeleteLink(context.Background(), uuid.New())
	require.NoError(t, err)
	require.Equal(t, owner, got)
	require.Equal(t, owner, repo.deletedBy)

	repo.deleteErr = domain.ErrNotFound
	got, err = service.DeleteLink(context.Background(), uuid.New())
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.Equal(t, uuid.Nil, got)

	repo.deletedBy = uuid.Nil
	for _, tc := range []struct {
		visible bool
		want    error
	}{{false, domain.ErrNotFound}, {true, domain.ErrForbidden}} {
		service.Guard = actionGuard{answers: []bool{tc.visible, false}}
		got, err = service.DeleteLink(context.Background(), uuid.New())
		require.ErrorIs(t, err, tc.want)
		require.Equal(t, uuid.Nil, got)
		require.Equal(t, uuid.Nil, repo.deletedBy)
	}
}
