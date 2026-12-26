package app

import (
	"context"
	"errors"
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

type writePrivilegeAdmission struct {
	AttributeAdmission
	label string
}

func (a writePrivilegeAdmission) AttributeDeclarations(_ context.Context, _ uuid.UUID, refs []AttributeInput) ([]AttributeDeclaration, error) {
	out := make([]AttributeDeclaration, len(refs))
	for i := range refs {
		out[i] = AttributeDeclaration{Applicable: true, WritePrivilege: a.label}
	}
	return out, nil
}

type recordingActionGuard struct {
	Guard
	answers []bool
	asked   []credential.Privilege
}

func (g *recordingActionGuard) CheckPrivileges(_ context.Context, _ uuid.UUID, _ []uuid.UUID, privileges []credential.Privilege) ([]bool, error) {
	g.asked = privileges
	return g.answers, nil
}

// An attribute declared under a privilege the schema does not declare keeps the actor's existence mask: an actor the
// requester cannot read is not found, a readable one refuses the write, and the refusal names neither the actor nor the
// label. The repository is never reached.
func TestUpdateActorUnderAnUndeclaredWritePrivilegeKeepsTheVisibilityCheck(t *testing.T) {
	const label = "UPDTE_PROFILE"
	for _, tc := range []struct {
		name    string
		answers []bool
		want    error
	}{
		{"unreadable actor", []bool{false, true}, domain.ErrNotFound},
		{"readable actor", []bool{true, true}, domain.ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, guard := uuid.New(), &recordingActionGuard{answers: tc.answers}
			service := &ActorService{Guard: guard, Attributes: writePrivilegeAdmission{label: label}}
			err := service.UpdateActor(context.Background(), UpdateActorInput{ID: id, Facets: []AttributeInput{{Namespace: "profile", Name: "x"}}})
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, []credential.Privilege{credential.PrivilegeRead(), credential.PrivilegeUpdate()}, guard.asked)
			if errors.Is(tc.want, domain.ErrForbidden) {
				require.NotContains(t, err.Error(), id.String())
				require.NotContains(t, err.Error(), label)
			}
		})
	}
}

type storedHandleRepo struct {
	ActorRepository
	written UpdateActorInput
}

func (r *storedHandleRepo) HandleRenameRequires(context.Context, uuid.UUID, string) ([]string, bool, bool, error) {
	return []string{"UPDATE_NAMEID"}, false, false, nil
}

func (r *storedHandleRepo) UpdateActor(_ context.Context, in UpdateActorInput) error {
	r.written = in
	return nil
}

// Resending the stored handle is no rename: the write gets no handle, so a rename committed meanwhile is not undone.
func TestUpdateActorLeavesTheStoredHandleUnwritten(t *testing.T) {
	repo, handle := &storedHandleRepo{}, "stored"
	service := &ActorService{Repo: repo, Guard: &recordingActionGuard{answers: []bool{true, true}}, Attributes: writePrivilegeAdmission{}}
	require.NoError(t, service.UpdateActor(context.Background(), UpdateActorInput{ID: uuid.New(), Handle: &handle}))
	require.Nil(t, repo.written.Handle)
}
