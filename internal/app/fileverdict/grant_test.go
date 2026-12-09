package fileverdict_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app/fileverdict"
)

type transport struct {
	file   func(fileverdict.FileRequest) error
	matrix func() (fileverdict.MatrixRead, error)
}

func (t transport) CheckFile(_ context.Context, r fileverdict.FileRequest) error { return t.file(r) }
func (t transport) CheckMatrixMedia(context.Context, fileverdict.MatrixRequest) (fileverdict.MatrixRead, error) {
	return t.matrix()
}

func TestGrantsBindOnlyTheCoreCheckedFileAndOccurrence(t *testing.T) {
	file, owner, role := uuid.New(), uuid.New(), "attachment"
	original := owner
	calls := 0
	client, err := fileverdict.NewCoreVerdictClient(transport{file: func(r fileverdict.FileRequest) error {
		calls++
		require.Equal(t, original, *r.Owner)
		owner, role = uuid.New(), "secret"
		return nil
	}})
	require.NoError(t, err)
	grant, err := client.FileAccess(t.Context(), fileverdict.FileRequest{FileID: file, Owner: &owner, Slot: &role})
	require.NoError(t, err)
	gotOwner, gotRole, selected := grant.Occurrence()
	require.True(t, selected)
	require.Equal(t, original, gotOwner)
	require.Equal(t, "attachment", gotRole)
	require.Equal(t, file, grant.FileID())
	_, err = client.FileAccess(t.Context(), fileverdict.FileRequest{FileID: file, Owner: &owner})
	require.ErrorIs(t, err, fileverdict.ErrInvalidOccurrence)
	require.Equal(t, 1, calls, "invalid occurrence never reaches a verdict")
}

func TestMatrixGrantsDenyFalseMissingFileAndUnavailableCore(t *testing.T) {
	coreDown := errors.New("core unavailable")
	for _, tc := range []struct {
		result fileverdict.MatrixRead
		err    error
	}{
		{result: fileverdict.MatrixRead{FileID: uuid.New()}},
		{result: fileverdict.MatrixRead{CanRead: true}},
		{err: coreDown},
	} {
		client, err := fileverdict.NewCoreVerdictClient(transport{matrix: func() (fileverdict.MatrixRead, error) { return tc.result, tc.err }})
		require.NoError(t, err)
		grant, err := client.MatrixMediaRead(t.Context(), fileverdict.MatrixRequest{})
		require.Error(t, err)
		require.Equal(t, uuid.Nil, grant.FileID())
	}
}

func TestGrantRefusesMissingTransportAndZeroFileBeforeVerdict(t *testing.T) {
	client, err := fileverdict.NewCoreVerdictClient(nil)
	require.Error(t, err)
	require.Nil(t, client)
	client, err = fileverdict.NewCoreVerdictClient(transport{})
	require.NoError(t, err)
	grant, err := client.FileAccess(t.Context(), fileverdict.FileRequest{})
	require.ErrorIs(t, err, fileverdict.ErrDenied)
	require.Equal(t, uuid.Nil, grant.FileID())
}
