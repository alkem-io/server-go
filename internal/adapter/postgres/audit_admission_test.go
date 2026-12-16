package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func auditAdmissionFixture(t *testing.T) (*Store, uuid.UUID, *pgxpool.Pool, context.Context) {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	registry, err := LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(ctx, t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.NoError(t, err)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	store.SetRegistry(registry)
	ctx = provisioningFixtureContext(t, store)
	subject := &user.User{Email: "audit@example.test"}
	_, err = testkit.SeedUserGraph(ctx, pool, subject, "Audit subject")
	require.NoError(t, err)
	return store, subject.ID, pool, ctx
}

func emailAuditEntry(subject uuid.UUID) *audit.Write {
	correlation := uuid.New()
	return &audit.Write{Category: audit.CategoryEmailChange, Action: "email_change", SubjectID: &subject,
		InitiatorRole: audit.InitiatorPlatformAdmin, Outcome: audit.OutcomeCompleted,
		CorrelationID: &correlation, Payload: json.RawMessage(`{"old_email":"old@example.test","new_email":"new@example.test","reason":"Correction","approver":{"name":"Approver","role":"Administrator"}}`)}
}

func TestAuditAdmissionAppliesDeclaredOperationAndOutcomeRules(t *testing.T) {
	t.Parallel()
	store, subject, pool, ctx := auditAdmissionFixture(t)
	for _, tc := range []struct {
		name   string
		mutate func(*audit.Write)
		valid  bool
	}{
		{"confirmed authority", func(*audit.Write) {}, true},
		{"pending", func(e *audit.Write) { e.Outcome = audit.OutcomePending }, true},
		{"failed", func(e *audit.Write) { e.Outcome = audit.OutcomeFailed }, true},
		{"successful session action", func(e *audit.Write) {
			e.Action, e.Payload = "session_invalidation", json.RawMessage(`{"reason_detail":"sessions_invalidated"}`)
		}, true},
		{"completed unavailable authority", func(e *audit.Write) {
			e.Payload = json.RawMessage(`{"new_email":"new@example.test","reason":"Correction","approver":{"name":"Approver","role":"Administrator"},"outcome_detail":"identity_unavailable"}`)
		}, false},
		{"unavailable with prior address", func(e *audit.Write) {
			e.Payload = json.RawMessage(`{"old_email":"old@example.test","new_email":"new@example.test","reason":"Correction","approver":{"name":"Approver","role":"Administrator"},"outcome_detail":"identity_unavailable"}`)
		}, false},
		{"undeclared category", func(e *audit.Write) { e.Category = "unknown" }, false},
		// The seed declares a category and its read rule only; actions and
		// outcomes stay in the code that writes them, so a declared category admits them.
		{"code-held action", func(e *audit.Write) { e.Action = "unknown" }, true},
		{"code-held outcome", func(e *audit.Write) { e.Outcome = "unknown" }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := emailAuditEntry(subject)
			tc.mutate(entry)
			err := store.Audit().Append(ctx, entry)
			if tc.valid {
				require.NoError(t, err)
				require.NotEqual(t, uuid.Nil, entry.ID)
			} else {
				require.ErrorIs(t, err, domain.ErrInvalid)
				require.Equal(t, uuid.Nil, entry.ID)
			}
		})
	}
	entry := emailAuditEntry(subject)
	entry.Payload = json.RawMessage(`{"new_email":"new@example.test","reason":"Correction","approver":{"name":"Approver","role":"Administrator"},"outcome_detail":"identity_unavailable"}`)
	// BeginIntent admits the outcome it actually inserts, regardless of the caller's entry field.
	require.NoError(t, store.Audit().BeginIntent(ctx, entry))
	require.Equal(t, audit.OutcomeRequested, entry.Outcome)
	var outcome string
	require.NoError(t, pool.QueryRow(ctx, `SELECT outcome FROM audit_entry WHERE id=$1`, entry.ID).Scan(&outcome))
	require.Equal(t, "requested", outcome)
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE subject_id=$1`, subject).Scan(&count))
	require.Equal(t, 7, count, "denied appends and requested intents insert no row")
}

func TestAuditAdmissionUsesTheBoundTransactionPolicy(t *testing.T) {
	t.Parallel()
	store, subject, pool, ctx := auditAdmissionFixture(t)
	require.GreaterOrEqual(t, pool.Config().MaxConns, int32(2), "the isolation witness uses two independent intents")
	policyEntry := func() *audit.Write {
		entry := emailAuditEntry(subject)
		entry.Payload = json.RawMessage(`{"old_email":"old@example.test","new_email":"new@example.test","reason":"Correction","approver":{"name":"Approver","role":"Administrator"},"outcome_detail":"provider_write_failed"}`)
		return entry
	}
	held := make(chan struct{})
	result := make(chan error, 1)
	independent, cancelIndependent := context.WithCancel(ctx)
	defer cancelIndependent()
	go func(ctx context.Context) {
		select {
		case <-held:
			result <- store.Audit().Append(ctx, policyEntry())
		case <-ctx.Done():
			result <- ctx.Err()
		}
	}(independent)
	rollback := domain.ErrConflict
	err := store.WithTx(ctx, func(ctx context.Context, port app.Transaction) error {
		tx := port.(*transaction)
		// The declared policy is the category itself; withdrawing it is the
		// stricter policy the transaction sees.
		_, err := tx.db.Exec(ctx, `UPDATE entity_type_config SET options=options #- '{audit_categories,email_change}' WHERE entity_type='platform'`)
		if err != nil {
			return err
		}
		require.ErrorIs(t, tx.Audit().Append(ctx, policyEntry()), domain.ErrInvalid, "the transaction sees its own stricter declared policy")
		close(held)
		require.NoError(t, <-result, "the outer writer still sees the committed policy")
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	require.NoError(t, store.Audit().Append(ctx, policyEntry()), "rollback restores the category policy")
	call, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, store.Audit().Append(call, emailAuditEntry(subject)), context.Canceled)
}

func TestAuditAdmissionExtendsByDeclaredCategory(t *testing.T) {
	t.Parallel()
	store, subject, pool, ctx := auditAdmissionFixture(t)
	// A category is declared with its read rule; actions, outcomes and
	// detail refusals are code.
	_, err := pool.Exec(ctx, `UPDATE entity_type_config SET options=jsonb_set(options,'{audit_categories,extension}',
 '{"read":{"subject_required":false,"target":"platform","privilege":"PLATFORM_AUDIT_READ"}}') WHERE entity_type='platform'`)
	require.NoError(t, err)
	entry := &audit.Write{Category: "extension", Action: "advance", Outcome: "done", SubjectID: &subject, Payload: json.RawMessage(`{"token":"value"}`)}
	require.NoError(t, store.Audit().Append(ctx, entry), "a new declared category needs no Go branch or second writer")
	_, err = pool.Exec(ctx, `UPDATE entity_type_config SET options=jsonb_set(options,'{audit_categories,extension}','null') WHERE entity_type='platform'`)
	require.NoError(t, err)
	entry = &audit.Write{Category: "extension", Action: "advance", Outcome: "done", SubjectID: &subject, Payload: json.RawMessage(`{"token":"value"}`)}
	require.ErrorIs(t, store.Audit().Append(ctx, entry), domain.ErrInvalid)
	require.Equal(t, uuid.Nil, entry.ID)
}
