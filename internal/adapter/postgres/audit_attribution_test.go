package postgres

import (
	"context"
	"testing"

	"github.com/alkem-io/server-go/internal/testkit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/user"
)

func TestAuditAttributionRoundTripsBothInsertPaths(t *testing.T) {
	t.Parallel()
	store, subject, pool, ctx := auditAdmissionFixture(t)
	requester := &user.User{Email: "requester@example.test"}
	_, err := testkit.SeedUserGraph(ctx, pool, requester, "Requester")
	require.NoError(t, err)
	effective := &user.User{Email: "effective@example.test"}
	_, err = testkit.SeedUserGraph(ctx, pool, effective, "Effective actor")
	require.NoError(t, err)
	for _, actor := range []struct {
		name string
		id   uuid.UUID
	}{{"ordinary", requester.ID}, {"delegated", effective.ID}} {
		for _, path := range []struct {
			name   string
			insert func(context.Context, *audit.Write) error
		}{{"append", store.Audit().Append}, {"intent", store.Audit().BeginIntent}} {
			t.Run(actor.name+"/"+path.name, func(t *testing.T) {
				entry := emailAuditEntry(subject)
				callCtx := app.WithActor(ctx, app.ActorContext{Requester: requester.ID, Effective: actor.id})
				require.NoError(t, path.insert(callCtx, entry))
				var initiatorID, effectiveID uuid.UUID
				require.NoError(t, pool.QueryRow(ctx, `SELECT initiator_id,effective_actor_id FROM audit_entry WHERE id=$1`, entry.ID).Scan(&initiatorID, &effectiveID))
				require.Equal(t, requester.ID, initiatorID)
				require.Equal(t, actor.id, effectiveID)
				found, err := store.Audit().FindByID(callCtx, entry.ID)
				require.NoError(t, err)
				require.Equal(t, &requester.ID, found.InitiatorID)
				require.Equal(t, actor.id, found.EffectiveActorID)
				entries, err := store.Audit().FindBySubject(callCtx, subject, entry.Category, nil, 10)
				require.NoError(t, err)
				var matched bool
				for _, row := range entries {
					if row.ID == entry.ID {
						matched = true
						require.Equal(t, &requester.ID, row.InitiatorID)
						require.Equal(t, actor.id, row.EffectiveActorID)
					}
				}
				require.True(t, matched)
			})
		}
	}
}

func TestAuditAttributionPreservesDeadLetterActorPair(t *testing.T) {
	t.Parallel()
	store, subject, pool, ctx := auditAdmissionFixture(t)
	requester := app.ActorFrom(ctx).Requester
	callCtx := app.WithActor(ctx, app.ActorContext{Requester: requester, Effective: subject})
	letter := app.DeadLetter{Capability: "audit-fixture", Message: app.OutboxMessage{ID: 1, AggregateID: subject}}
	require.NoError(t, store.DeadLetter(callCtx, letter))
	require.NoError(t, store.DeadLetter(callCtx, letter))
	var initiatorID, effectiveID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT initiator_id,effective_actor_id FROM audit_entry
 WHERE category='outbox' AND action='dead_letter' AND subject_id=$1`, subject).Scan(&initiatorID, &effectiveID))
	require.Equal(t, requester, initiatorID)
	require.Equal(t, subject, effectiveID)
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry
 WHERE category='outbox' AND action='dead_letter' AND subject_id=$1`, subject).Scan(&count))
	require.Equal(t, 1, count)
}

func TestAuditAttributionRefusesMissingBoundIdentity(t *testing.T) {
	t.Parallel()
	store, subject, pool, ctx := auditAdmissionFixture(t)
	for _, insert := range []func(context.Context, *audit.Write) error{store.Audit().BeginIntent, store.Audit().Append} {
		entry := emailAuditEntry(subject)
		require.ErrorIs(t, insert(context.Background(), entry), app.ErrActorUnbound)
		require.Equal(t, uuid.Nil, entry.ID)
	}
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE subject_id=$1`, subject).Scan(&count))
	require.Zero(t, count, "missing attribution never inserts an audit row")
}

func TestAuditIntentProofRequiresADurableOutcome(t *testing.T) {
	t.Parallel()
	store, subject, _, ctx := auditAdmissionFixture(t)
	_, err := store.Audit().FindByID(ctx, uuid.New())
	require.ErrorIs(t, err, domain.ErrNotFound)
	entry := emailAuditEntry(subject)
	require.NoError(t, store.Audit().BeginIntent(ctx, entry))
	require.Equal(t, entry.ID, *entry.CorrelationID)
	require.Equal(t, audit.OutcomeRequested, entry.Outcome)
	proof := func(action string, correlation uuid.UUID, outcome audit.Outcome) bool {
		found, err := store.Audit().HasOutcome(ctx, entry.Category, action, correlation, outcome)
		require.NoError(t, err)
		return found
	}
	require.True(t, proof(entry.Action, entry.ID, audit.OutcomeRequested))
	require.False(t, proof(entry.Action, entry.ID, audit.OutcomeCompleted))
	completed := *entry
	completed.ID, completed.Outcome = uuid.Nil, audit.OutcomeCompleted
	err = store.WithTx(ctx, func(ctx context.Context, port app.Transaction) error {
		tx := port.(*transaction)
		require.NoError(t, tx.Audit().Append(ctx, &completed))
		return domain.ErrConflict
	})
	require.ErrorIs(t, err, domain.ErrConflict)
	_, err = store.Audit().FindByID(ctx, completed.ID)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.False(t, proof(entry.Action, entry.ID, audit.OutcomeCompleted), "rollback cannot establish a completion proof")
	require.NoError(t, store.Audit().Append(ctx, &completed))
	require.True(t, proof(entry.Action, entry.ID, audit.OutcomeCompleted))
	require.False(t, proof("session_invalidation", entry.ID, audit.OutcomeCompleted))
	require.False(t, proof(entry.Action, uuid.New(), audit.OutcomeCompleted))
	refused := emailAuditEntry(subject)
	refused.CorrelationID = nil
	require.Error(t, store.Audit().BeginIntent(context.Background(), refused), "an unbound insert cannot return an accepted intent")
	require.Equal(t, uuid.Nil, refused.ID)
	require.Nil(t, refused.CorrelationID)
}
