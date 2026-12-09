package app

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
)

type inspectionAudit struct {
	audit.Repository
	entries []*audit.Write
}

func (r *inspectionAudit) Append(_ context.Context, entry *audit.Write) error {
	r.entries = append(r.entries, entry)
	return nil
}

type inspectionTransaction struct {
	Transaction
	log      *inspectionAudit
	result   *AccessInspection
	failure  error
	selected [2]uuid.UUID
	calls    int
}

func (tx *inspectionTransaction) InspectAccess(_ context.Context, actor, target uuid.UUID, _ AccessInspectionSelection) (*AccessInspection, error) {
	tx.selected = [2]uuid.UUID{actor, target}
	tx.calls++
	return tx.result, tx.failure
}

func (tx *inspectionTransaction) Audit() audit.Repository { return tx.log }

type inspectionStore struct {
	Transactor
	tx *inspectionTransaction
}

func (s inspectionStore) WithTx(ctx context.Context, fn func(context.Context, Transaction) error) error {
	return fn(ctx, s.tx)
}

func TestInspectionUsesCheckedReportOnceAndAuditsOnlySuccess(t *testing.T) {
	actor, target := uuid.New(), uuid.New()
	for _, failure := range []error{nil, domain.ErrForbidden, domain.ErrInvalid} {
		tx := &inspectionTransaction{log: &inspectionAudit{}, failure: failure,
			result: &AccessInspection{Actor: actor, Target: target}}
		service := OpsService{Store: inspectionStore{tx: tx}}
		result, err := service.InspectAccess(t.Context(), actor, target, AccessInspectionSelection{Privileges: true})
		require.Equal(t, [2]uuid.UUID{actor, target}, tx.selected)
		require.Equal(t, 1, tx.calls)
		if failure != nil {
			require.ErrorIs(t, err, failure)
			require.Nil(t, result)
			require.Empty(t, tx.log.entries)
			continue
		}
		require.NoError(t, err)
		require.Same(t, tx.result, result)
		require.Len(t, tx.log.entries, 1)
		require.Equal(t, target, *tx.log.entries[0].SubjectID)
	}
}
