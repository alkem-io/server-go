package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

var captureCore = uuid.MustParse("00000000-0000-0000-0000-00000000000b")

func captureFixture(t *testing.T) (context.Context, *pgxpool.Pool, *Store, app.IdentityCaptureBinding, string) {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	ctx := app.WithServiceCaller(app.WithActor(t.Context(), app.ActorContext{Requester: captureCore, Effective: captureCore}))
	source := pgscope.New(pool)
	registry, err := LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	external := uuid.New()
	email := external.String() + "@example.test"
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, captureCore.String())
	require.NoError(t, err)
	var actor uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Capture','Fixture','Capture fixture',$2)->>'user_id')::uuid`, email, external).Scan(&actor))
	require.NoError(t, tx.Commit(ctx))
	store := captureRuntimeStore(t, ctx, pool, registry)
	return ctx, pool, store, app.IdentityCaptureBinding{ActorID: actor, IdentityID: external, State: "bound", EntityType: "user"}, email
}

func captureRuntimeStore(t *testing.T, ctx context.Context, pool *pgxpool.Pool, registry RegistryData) *Store {
	t.Helper()
	// One database role: the server's own pool uses the owner's connection.
	runtime, err := pgxpool.NewWithConfig(ctx, pool.Config().Copy())
	require.NoError(t, err)
	t.Cleanup(runtime.Close)
	testkit.RequireSchema(t, ctx, runtime)
	store := NewStore(pgscope.New(runtime), deploymentconfig.DefaultCorePolicy())
	store.SetRegistry(registry)
	return store
}

func captureSnapshot(t *testing.T, ctx context.Context, pool *pgxpool.Pool, actor uuid.UUID) (string, bool, bool, *time.Time, int) {
	t.Helper()
	var email string
	var verified, terms bool
	var cursor *time.Time
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT email,email_verified,terms,password_credential_updated_at FROM "user" WHERE id=$1`, actor).Scan(&email, &verified, &terms, &cursor))
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1`, actor).Scan(&count))
	return email, verified, terms, cursor, count
}

// captureHint is the projection's capture batch for a test that names it by whether it is initial: nil, the bootstrap
// walk's, or an empty batch.
func captureHint(initial bool) *app.IdentityCaptureHint {
	if initial {
		return nil
	}
	return &app.IdentityCaptureHint{}
}

func TestIdentityCaptureCheckedProjectionAndFactRollback(t *testing.T) {
	t.Parallel()
	ctx, pool, store, binding, email := captureFixture(t)
	first := time.Date(2026, 10, 31, 1, 0, 0, 0, time.UTC)
	second := first.Add(time.Second)
	observed := &identity.Identity{ID: binding.IdentityID, Email: email, State: "active", EmailVerified: true, Terms: new(true), UpdatedAt: first, PasswordCredentialUpdatedAt: &first}
	project := func(initial bool) error {
		return store.WithIdentityCaptureWrite(t.Context(), binding.IdentityID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
			var unbound bool
			require.NoError(t, tx.(*identityCaptureTx).store.db.QueryRow(ctx, `SELECT nullif(current_setting('app.actor',true),'') IS NULL
 AND nullif(current_setting('app.requester',true),'') IS NULL`).Scan(&unbound))
			require.True(t, unbound)
			return tx.ProjectIdentity(ctx, func(context.Context) (*identity.Identity, error) {
				return observed, nil
			}, captureHint(initial))
		})
	}
	require.NoError(t, project(true))
	retainedEmail, verified, terms, cursor, count := captureSnapshot(t, ctx, pool, binding.ActorID)
	require.Equal(t, email, retainedEmail)
	require.True(t, verified)
	require.True(t, terms)
	require.True(t, cursor.Equal(first))
	require.Zero(t, count)
	observed.EmailVerified = false
	require.NoError(t, project(false))
	observed.EmailVerified = true
	observed.PasswordCredentialUpdatedAt = &second
	observed.UpdatedAt = second
	require.NoError(t, project(false))
	require.NoError(t, project(false))
	_, _, _, cursor, count = captureSnapshot(t, ctx, pool, binding.ActorID)
	require.True(t, cursor.Equal(second))
	require.Equal(t, 2, count)
	observed.PasswordCredentialUpdatedAt = &first
	require.NoError(t, project(false))
	_, _, _, cursor, count = captureSnapshot(t, ctx, pool, binding.ActorID)
	require.True(t, cursor.Equal(second))
	require.Equal(t, 2, count)
	observed.EmailVerified = false
	require.NoError(t, project(false))
	savedProducers := store.producerKinds
	store.producerKinds = nil
	observed.EmailVerified = true
	observed.Terms = new(false)
	require.ErrorIs(t, project(false), domain.ErrKindUnbound)
	_, verified, terms, _, count = captureSnapshot(t, ctx, pool, binding.ActorID)
	require.False(t, verified)
	require.True(t, terms)
	require.Equal(t, 2, count)
	store.producerKinds = savedProducers
	calls := 0
	err := store.WithIdentityCaptureWrite(t.Context(), binding.IdentityID, func(context.Context, app.IdentityCaptureTx) error {
		calls++
		return &pgconn.PgError{Code: "40P01", Message: "external callback failed"}
	})
	require.ErrorContains(t, err, "external callback failed")
	require.Equal(t, 1, calls)
}

func TestIdentityCaptureProjectsCredentialMethodsWithoutAnAccountChange(t *testing.T) {
	t.Parallel()
	ctx, pool, store, binding, email := captureFixture(t)
	store.deployment.Identity.OIDCProviders = []string{"partner-SSO", "apple", "github"}
	observed := &identity.Identity{ID: binding.IdentityID, Email: email, State: "active",
		CredentialTypes: []string{"password", "passkey", "oidc", "passkey"}, OIDCProviders: []string{"partner-SSO", "apple", "github", "partner-SSO"}}
	project := func(initial bool) error {
		return store.WithIdentityCaptureWrite(t.Context(), binding.IdentityID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
			return tx.ProjectIdentity(ctx, func(context.Context) (*identity.Identity, error) { return observed, nil }, captureHint(initial))
		})
	}
	assertMethods := func(expectedMethods, expectedProviders []string) {
		t.Helper()
		var methods, providers []string
		require.NoError(t, pool.QueryRow(ctx, `SELECT credential_types,oidc_providers FROM identity_binding
 WHERE provider='kratos' AND external_id=($1::uuid)::text`, binding.IdentityID).Scan(&methods, &providers))
		require.Equal(t, expectedMethods, methods)
		require.Equal(t, expectedProviders, providers)
	}
	require.NoError(t, project(true))
	assertMethods([]string{"oidc", "passkey", "password"}, []string{"apple", "github", "partner-SSO"})
	store.deployment.Identity.OIDCProviders = []string{"github", "partner-SSO"}
	observed.OIDCProviders = []string{"github", "partner-SSO"}
	require.NoError(t, project(false))
	assertMethods([]string{"oidc", "passkey", "password"}, []string{"github", "partner-SSO"})
	observed.CredentialTypes, observed.OIDCProviders = []string{"passkey"}, nil
	require.NoError(t, project(false))
	require.NoError(t, project(false))
	assertMethods([]string{"passkey"}, []string{})
	observed.EmailVerified = true
	observed.CredentialTypes = []string{"totp"}
	require.ErrorIs(t, project(false), domain.ErrInvalid)
	observed.CredentialTypes, observed.OIDCProviders = []string{"oidc"}, []string{"undeclared"}
	require.ErrorIs(t, project(false), domain.ErrInvalid)
	observed.CredentialTypes, observed.OIDCProviders = []string{"password"}, []string{"github"}
	require.ErrorIs(t, project(false), domain.ErrInvalid)
	assertMethods([]string{"passkey"}, []string{})
	_, verified, _, cursor, facts := captureSnapshot(t, ctx, pool, binding.ActorID)
	require.False(t, verified)
	require.Nil(t, cursor)
	require.Zero(t, facts)
}

// A walk over bindings projected before, such as migration 0055's, keeps the fact of a change still pending: only a
// binding's first projection is initial, so the first walk sets the baseline and a later one tells what changed since.
func TestIdentityCaptureLaterWalkKeepsPendingFacts(t *testing.T) {
	t.Parallel()
	ctx, pool, store, binding, email := captureFixture(t)
	first := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	second := first.Add(time.Hour)
	observed := &identity.Identity{ID: binding.IdentityID, Email: email, State: "active", UpdatedAt: second,
		CredentialTypes: []string{"password"}, PasswordCredentialUpdatedAt: &first}
	walk := func() {
		t.Helper()
		require.NoError(t, store.WithIdentityCaptureWrite(t.Context(), binding.IdentityID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
			return tx.ProjectIdentity(ctx, func(context.Context) (*identity.Identity, error) { return observed, nil }, nil)
		}))
	}
	_, _, _, _, before := captureSnapshot(t, ctx, pool, binding.ActorID)
	walk()
	_, _, _, cursor, facts := captureSnapshot(t, ctx, pool, binding.ActorID)
	require.True(t, cursor.Equal(first))
	require.Equal(t, before, facts, "the first walk sets the baseline and tells nobody")
	observed.PasswordCredentialUpdatedAt = &second // changed in Kratos while Core was down for the upgrade
	walk()
	_, _, _, cursor, facts = captureSnapshot(t, ctx, pool, binding.ActorID)
	require.True(t, cursor.Equal(second))
	var changed int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='identity.password_changed.v1'`, binding.ActorID).Scan(&changed))
	require.Equal(t, 1, changed, "the pending password change keeps its fact")
	require.Equal(t, before+1, facts)
}

// The person is told of each second-factor change from the capture notices of the Kratos transaction that made it, with an
// audit per changed method: a factor added and removed again before Core catches up tells both, as legacy's settings hook
// did; a transaction that keeps the factors (a recovery code used) and the bootstrap walk tell nobody. The binding still
// keeps the factors as read.
func TestIdentityCaptureTellsEachSecondFactorChange(t *testing.T) {
	t.Parallel()
	ctx, pool, store, binding, email := captureFixture(t)
	const totp, codes, regenerated, key = "totp:2026-12-29T08:00:00Z", "lookup_secret:2026-12-29T08:10:00Z", "lookup_secret:2026-12-29T08:20:00Z", "webauthn:2026-12-29T08:30:00Z"
	observed := &identity.Identity{ID: binding.IdentityID, Email: email, State: "active", CredentialTypes: []string{"password"}}
	project := func(hint *app.IdentityCaptureHint, factors ...string) {
		t.Helper()
		observed.SecondFactors = factors
		require.NoError(t, store.WithIdentityCaptureWrite(t.Context(), binding.IdentityID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
			return tx.ProjectIdentity(ctx, func(context.Context) (*identity.Identity, error) { return observed, nil }, hint)
		}))
		var stored []string
		require.NoError(t, pool.QueryRow(ctx, `SELECT second_factors FROM identity_binding WHERE provider='kratos' AND external_id=($1::uuid)::text`,
			binding.IdentityID).Scan(&stored))
		require.Equal(t, append([]string{}, factors...), stored, "the binding keeps the factors as read")
	}
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	change := func(last int64, before, after []string) app.SecondFactorTransition {
		return app.SecondFactorTransition{Before: before, After: after, At: at.Add(time.Duration(last) * time.Minute), Last: last}
	}
	told := func(methods ...string) {
		t.Helper()
		var positions []time.Time
		var audited []string
		require.NoError(t, pool.QueryRow(ctx, `SELECT ARRAY(SELECT (payload->>'capture_position')::timestamptz FROM outbox
 WHERE kind='identity.second_factor_changed.v1' AND aggregate_id=$1 ORDER BY id),
 ARRAY(SELECT payload->>'method' FROM audit_entry WHERE subject_id=$1 AND action='second_factor_changed'
 AND initiator_id=$2 AND initiator_role='system' ORDER BY created_at,id)`, binding.ActorID, captureCore).Scan(&positions, &audited))
		require.Equal(t, append([]string{}, methods...), audited)
		for i := 1; i < len(positions); i++ {
			require.True(t, positions[i].After(positions[i-1]), "each change is told at its own position, in order")
		}
	}
	project(nil, totp)
	told()
	project(&app.IdentityCaptureHint{BatchIDs: []int64{1, 2}, SecondFactors: []app.SecondFactorTransition{
		change(1, []string{}, []string{key}), change(2, []string{key}, []string{})}}, totp)
	told("webauthn", "webauthn")
	project(&app.IdentityCaptureHint{BatchIDs: []int64{3, 4, 5}, SecondFactors: []app.SecondFactorTransition{
		change(4, []string{}, []string{codes}), change(5, []string{codes}, []string{codes})}}, codes, totp)
	told("webauthn", "webauthn", "lookup_secret")
	// The support reset is one Kratos transaction: one notice, an audit per method it removed.
	project(&app.IdentityCaptureHint{BatchIDs: []int64{6}, SecondFactors: []app.SecondFactorTransition{
		change(6, []string{codes, totp}, []string{regenerated})}}, regenerated)
	told("webauthn", "webauthn", "lookup_secret", "totp", "lookup_secret")
	var notices int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='identity.second_factor_changed.v1' AND aggregate_id=$1`,
		binding.ActorID).Scan(&notices))
	require.Equal(t, 4, notices)
	project(nil, regenerated)
	told("webauthn", "webauthn", "lookup_secret", "totp", "lookup_secret")
}

// Each capture notice is told once: a batch read again after its acknowledgement failed, or by a second Core replica,
// tells nothing more, and a projection that another overtook writes nothing and tells nobody, whether the other committed
// before its write or while its write waited for the row. The bootstrap walk keeps the cursor, so a batch told before it
// and read again after it tells nothing more.
func TestIdentityCaptureOvertakenProjectionWritesNothing(t *testing.T) {
	t.Parallel()
	ctx, pool, store, binding, email := captureFixture(t)
	const totp, codes = "totp:2026-12-29T08:00:00Z", "lookup_secret:2026-12-29T08:10:00Z"
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	enabled := &app.IdentityCaptureHint{BatchIDs: []int64{7}, SecondFactors: []app.SecondFactorTransition{{Before: []string{}, After: []string{totp}, At: at, Last: 7}}}
	// Recovery codes generated and removed again: the batch leaves the factors as they were.
	brief := &app.IdentityCaptureHint{BatchIDs: []int64{8, 9}, SecondFactors: []app.SecondFactorTransition{
		{Before: []string{}, After: []string{codes}, At: at, Last: 8}, {Before: []string{codes}, After: []string{}, At: at, Last: 9}}}
	project := func(hint *app.IdentityCaptureHint, factors []string, meanwhile func()) error {
		return store.WithIdentityCaptureWrite(t.Context(), binding.IdentityID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
			return tx.ProjectIdentity(ctx, func(context.Context) (*identity.Identity, error) {
				meanwhile()
				return &identity.Identity{ID: binding.IdentityID, Email: email, State: "active", UpdatedAt: at,
					CredentialTypes: []string{"password"}, SecondFactors: factors}, nil
			}, hint)
		})
	}
	told := func(facts int, cursor *int64, factors ...string) {
		t.Helper()
		var count int
		var stored []string
		var current *int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM outbox WHERE kind='identity.second_factor_changed.v1' AND aggregate_id=$1),
 b.second_factors,b.capture_cursor FROM identity_binding b WHERE b.provider='kratos' AND b.external_id=($2::uuid)::text`,
			binding.ActorID, binding.IdentityID).Scan(&count, &stored, &current))
		require.Equal(t, facts, count)
		require.Equal(t, append([]string{}, factors...), stored)
		require.Equal(t, cursor, current)
	}
	require.NoError(t, project(nil, []string{}, func() {}))
	told(0, nil)
	require.NoError(t, project(enabled, []string{totp}, func() {}))
	told(1, new(int64(7)), totp)
	require.NoError(t, project(enabled, []string{totp}, func() {}), "the same batch, its acknowledgement having failed")
	told(1, new(int64(7)), totp)
	// Two replicas read the same batch: the other commits first, so this one, which read the binding before it, writes
	// nothing, though the factors it would write are the same.
	require.ErrorIs(t, project(brief, []string{totp}, func() {
		require.NoError(t, project(brief, []string{totp}, func() {}))
	}), domain.ErrConflict)
	told(3, new(int64(9)), totp)
	require.NoError(t, project(brief, []string{totp}, func() {}), "its retry tells nothing more")
	told(3, new(int64(9)), totp)
	// The other projection's write holds the row when this one writes; this one read the provider before it.
	require.ErrorIs(t, project(nil, []string{totp}, func() {
		other, err := pool.Begin(ctx)
		require.NoError(t, err)
		var pid int32
		require.NoError(t, other.QueryRow(ctx, `UPDATE identity_binding SET second_factors=$2 WHERE provider='kratos' AND external_id=($1::uuid)::text
 RETURNING pg_backend_pid()`, binding.IdentityID, []string{codes}).Scan(&pid))
		go func() {
			defer func() { _ = other.Commit(ctx) }()
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				var waiting bool
				if pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting) != nil || waiting {
					return
				}
			}
		}()
	}), domain.ErrConflict)
	told(3, new(int64(9)), codes)
	require.NoError(t, project(nil, []string{codes}, func() {}))
	told(3, new(int64(9)), codes)
	require.NoError(t, project(brief, []string{codes}, func() {}), "a batch told before the walk, read again after it")
	told(3, new(int64(9)), codes)
}

func TestIdentityCaptureCheckedReconcileAuditAndRollback(t *testing.T) {
	t.Parallel()
	ctx, pool, store, binding, _ := captureFixture(t)
	reconcile := func(present, rollback bool, contributor uuid.UUID) error {
		return store.WithIdentityCaptureWrite(t.Context(), binding.IdentityID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
			if err := tx.ReconcileIdentityBinding(ctx, present, contributor); err != nil {
				return err
			}
			if rollback {
				return domain.ErrConflict
			}
			return nil
		})
	}
	check := func(state string, count int) {
		var actual string
		var audits int
		require.NoError(t, pool.QueryRow(ctx, `SELECT state FROM identity_binding WHERE actor_id=$1`, binding.ActorID).Scan(&actual))
		require.Equal(t, state, actual)
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE subject_id=$1 AND action='identity_unconfirmed'
 AND initiator_id=$2 AND effective_actor_id=$2`, binding.ActorID, captureCore).Scan(&audits))
		require.Equal(t, count, audits)
	}
	require.ErrorIs(t, reconcile(false, true, captureCore), domain.ErrConflict)
	check("bound", 0)
	require.ErrorIs(t, reconcile(false, false, uuid.New()), domain.ErrNotFound)
	check("bound", 0)
	require.NoError(t, reconcile(false, false, captureCore))
	check("unconfirmed", 1)
	require.NoError(t, reconcile(false, false, captureCore))
	check("unconfirmed", 1)
	require.NoError(t, reconcile(true, false, captureCore))
	check("bound", 1)
}

func TestIdentityCaptureRefusesStaleWritesAndForeignFacts(t *testing.T) {
	t.Parallel()
	ctx, pool, store, binding, email := captureFixture(t)
	captureWrite := func(write func(context.Context, *identityCaptureTx) error) error {
		return store.WithIdentityCaptureWrite(t.Context(), binding.IdentityID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
			return write(ctx, tx.(*identityCaptureTx))
		})
	}
	now := time.Date(2026, 10, 31, 1, 0, 0, 0, time.UTC)
	ref := binding.ActorID
	factFor := func(kindName string, aggregate, subject uuid.UUID) kind.OutboxEvent {
		return kind.OutboxEvent{Kind: kindName, AggregateID: aggregate, Payload: []byte(fmt.Sprintf(
			`{"refs":{"actors":[%q],"subjects":[%q]},"actor_facts":{},"capture_position":%q,"became_verified":true}`,
			ref, subject, now.Format(time.RFC3339Nano)))}
	}
	fact := factFor("identity.email_verified.v1", ref, ref)

	for _, tc := range []struct {
		name  string
		write func(context.Context, *identityCaptureTx) error
	}{
		{"projection", func(ctx context.Context, tx *identityCaptureTx) error {
			value := tx.projection
			value.Email = "stale@example.test"
			return tx.UpdateIdentityProjection(ctx, value)
		}},
		{"reconciliation", func(ctx context.Context, tx *identityCaptureTx) error {
			return tx.ReconcileIdentityBinding(ctx, false, captureCore)
		}},
		{"fact", func(ctx context.Context, tx *identityCaptureTx) error {
			return tx.Enqueue(ctx, []kind.OutboxEvent{fact})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := captureWrite(func(ctx context.Context, tx *identityCaptureTx) error {
				tag, err := pool.Exec(ctx, `UPDATE identity_binding SET state='unconfirmed' WHERE actor_id=$1`, ref)
				require.NoError(t, err)
				require.EqualValues(t, 1, tag.RowsAffected())
				return tc.write(ctx, tx)
			})
			require.ErrorIs(t, err, domain.ErrInvalid)
			require.ErrorContains(t, err, "binding")
			_, err = pool.Exec(ctx, `UPDATE identity_binding SET state='bound' WHERE actor_id=$1`, ref)
			require.NoError(t, err)
			err = captureWrite(func(ctx context.Context, tx *identityCaptureTx) error {
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				return tc.write(cancelled, tx)
			})
			require.ErrorIs(t, err, context.Canceled)
		})
	}

	require.ErrorIs(t, captureWrite(func(ctx context.Context, tx *identityCaptureTx) error {
		return tx.UpdateIdentityProjection(ctx, app.IdentityProjection{})
	}), domain.ErrInvalid)
	newer := now.Add(time.Minute)
	require.ErrorIs(t, captureWrite(func(ctx context.Context, tx *identityCaptureTx) error {
		_, err := pool.Exec(ctx, `UPDATE "user" SET password_credential_updated_at=$2 WHERE id=$1`, ref, newer)
		require.NoError(t, err)
		value := tx.projection
		value.PasswordCredentialUpdatedAt = &now
		return tx.UpdateIdentityProjection(ctx, value)
	}), domain.ErrInvalid)
	for _, invalid := range []kind.OutboxEvent{
		factFor("identity.registered.v1", ref, ref),
		factFor("identity.email_verified.v1", uuid.New(), ref),
		factFor("identity.email_verified.v1", ref, uuid.New()),
	} {
		require.ErrorIs(t, captureWrite(func(ctx context.Context, tx *identityCaptureTx) error {
			return tx.Enqueue(ctx, []kind.OutboxEvent{invalid})
		}), domain.ErrInvalid)
	}
	actual, _, _, cursor, facts := captureSnapshot(t, ctx, pool, ref)
	require.Equal(t, email, actual)
	require.NotNil(t, cursor)
	require.True(t, cursor.Equal(newer))
	require.Zero(t, facts)
}

func TestIdentityCaptureNullableBindingsAndBootstrapMarker(t *testing.T) {
	t.Parallel()
	ctx, pool, store, binding, _ := captureFixture(t)
	completed, err := store.IdentityCaptureBootstrap(t.Context())
	require.NoError(t, err)
	require.Nil(t, completed)
	bindings, err := store.IdentityCaptureBindings(t.Context())
	require.NoError(t, err)
	require.Contains(t, bindings, binding)
	actual, err := store.IdentityCaptureBinding(t.Context(), binding.IdentityID)
	require.NoError(t, err)
	require.Equal(t, binding, actual)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, captureCore.String())
	require.NoError(t, err)
	binding = app.IdentityCaptureBinding{IdentityID: uuid.New(), State: "bound", EntityType: "user"}
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile('user',platform_id(),NULL,'Stored parked fixture',p_id=>$1,p_created_by=>$1)`,
		uuid.Must(uuid.NewV7())).Scan(&binding.ActorID))
	_, err = tx.Exec(ctx, `INSERT INTO "user"(id,email,status) VALUES($1,$2,'active')`, binding.ActorID, binding.IdentityID.String()+"@example.test")
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at) VALUES($1,'kratos',$2,'bound',now())`, binding.ActorID, binding.IdentityID.String())
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,retained)
 SELECT u.id,'user','kept',now(),$2,(to_jsonb(u)-ARRAY['id','verified_by'])||jsonb_build_object('handle',e.handle) FROM "user" u JOIN entity e ON e.id=u.id WHERE u.id=$1`, binding.ActorID, captureCore)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE entity SET entity_type='parked_actor' WHERE id=$1`, binding.ActorID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `DELETE FROM "user" WHERE id=$1`, binding.ActorID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	binding.EntityType = "parked_actor"
	binding.ParkedMode = "kept"
	bindings, err = store.IdentityCaptureBindings(t.Context())
	require.NoError(t, err)
	require.Contains(t, bindings, binding)
	require.NoError(t, store.WithIdentityCaptureWrite(t.Context(), binding.IdentityID, func(ctx context.Context, locked app.IdentityCaptureTx) error {
		actual, err := locked.CaptureBinding(ctx)
		require.NoError(t, err)
		require.Equal(t, binding, actual)
		require.ErrorIs(t, locked.ProjectIdentity(ctx, nil, &app.IdentityCaptureHint{}), domain.ErrInvalid)
		return locked.ReconcileIdentityBinding(ctx, false, captureCore)
	}))
	deleted, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = deleted.Rollback(ctx) }()
	_, err = deleted.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, captureCore.String())
	require.NoError(t, err)
	_, err = deleted.Exec(ctx, `UPDATE identity_binding SET state='deleted',deleted_at=now() WHERE actor_id=$1`, binding.ActorID)
	require.NoError(t, err)
	require.NoError(t, deleted.Commit(ctx))
	binding.State = "deleted"
	bindings, err = store.IdentityCaptureBindings(t.Context())
	require.NoError(t, err)
	require.Contains(t, bindings, binding)
	first := time.Date(2026, 10, 31, 1, 0, 0, 0, time.UTC)
	newer := first.Add(time.Hour)
	require.NoError(t, store.CompleteIdentityCaptureBootstrap(t.Context(), newer, newer, captureCore))
	require.NoError(t, store.CompleteIdentityCaptureBootstrap(t.Context(), first, first, captureCore))
	completed, err = store.IdentityCaptureBootstrap(t.Context())
	require.NoError(t, err)
	require.True(t, completed.Equal(newer))
	require.ErrorIs(t, store.CompleteIdentityCaptureBootstrap(t.Context(), newer, first, captureCore), domain.ErrInvalid)

	closed, err := pgxpool.NewWithConfig(ctx, pool.Config().Copy())
	require.NoError(t, err)
	closed.Close()
	unavailable := NewStore(pgscope.New(closed), deploymentconfig.DefaultCorePolicy())
	_, err = unavailable.IdentityCaptureBinding(t.Context(), binding.IdentityID)
	require.Error(t, err)
	_, err = unavailable.IdentityCaptureBindings(t.Context())
	require.Error(t, err)
	_, err = unavailable.IdentityCaptureBootstrap(t.Context())
	require.Error(t, err)
}

type currentCaptureSource struct {
	app.IdentityCaptureSource
	installed time.Time
}

func (s currentCaptureSource) Check(context.Context) (time.Time, error) { return s.installed, nil }

type currentCaptureProvider struct {
	app.IdentityCaptureProvider
	observed *identity.Identity
}

func (p currentCaptureProvider) Identities(context.Context, string) (identity.Page, error) {
	return identity.Page{IDs: []uuid.UUID{p.observed.ID}}, nil
}
func (p currentCaptureProvider) Identity(context.Context, uuid.UUID) (*identity.Identity, error) {
	return p.observed, nil
}

func TestIdentityCaptureBootstrapThroughCheckedCurrentStore(t *testing.T) {
	t.Parallel()
	ctx, pool, store, binding, email := captureFixture(t)
	installed := time.Date(2026, 10, 31, 3, 0, 0, 0, time.UTC)
	observed := &identity.Identity{ID: binding.IdentityID, Email: email, EmailVerified: true, Terms: new(true), State: "active", UpdatedAt: installed, PasswordCredentialUpdatedAt: &installed}
	service := app.IdentityCaptureService{Source: currentCaptureSource{installed: installed}, Repository: store, Identities: currentCaptureProvider{observed: observed}, Logger: zap.NewNop(), Registration: app.IdentityProvisioner{CoreServiceActor: captureCore}}
	require.NoError(t, service.Bootstrap(t.Context()))
	_, verified, terms, cursor, count := captureSnapshot(t, ctx, pool, binding.ActorID)
	require.True(t, verified)
	require.True(t, terms)
	require.True(t, cursor.Equal(installed))
	require.Zero(t, count)
	marker, err := store.IdentityCaptureBootstrap(t.Context())
	require.NoError(t, err)
	require.True(t, marker.Equal(installed))
	var contributor uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT a.updated_by FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.entity_id=platform_id() AND t.namespace='identity.capture' AND t.name='bootstrapped_at'`).Scan(&contributor))
	require.Equal(t, captureCore, contributor)
	require.NoError(t, service.Bootstrap(t.Context()))
}

func TestIdentityCaptureRejectsMalformedOrMissingBootstrapMarker(t *testing.T) {
	t.Parallel()
	ctx, pool, store, _, _ := captureFixture(t)
	now := time.Date(2026, 10, 31, 1, 0, 0, 0, time.UTC)
	require.ErrorIs(t, store.CompleteIdentityCaptureBootstrap(ctx, now, now, uuid.New()), domain.ErrNotFound)
	value, err := store.IdentityCaptureBootstrap(ctx)
	require.NoError(t, err)
	require.Nil(t, value)
	require.NoError(t, store.CompleteIdentityCaptureBootstrap(ctx, now, now, captureCore))
	storeMarker := func(raw string) {
		t.Helper()
		status, err := pool.Exec(ctx, `UPDATE entity_attribute a SET value=$1::jsonb
 FROM attribute_type t WHERE a.attribute_type_id=t.id AND a.entity_id=platform_id()
 AND t.namespace='identity.capture' AND t.name='bootstrapped_at'`, raw)
		require.NoError(t, err)
		require.EqualValues(t, 1, status.RowsAffected())
	}
	storeMarker(`"2026-10-31 03:00:00+02"`)
	value, err = store.IdentityCaptureBootstrap(ctx)
	require.NoError(t, err)
	require.NotNil(t, value)
	require.True(t, value.Equal(now))
	for _, malformed := range []string{`"infinity"`, `null`, `{"value":"2026-10-31T01:00:00Z"}`} {
		storeMarker(malformed)
		value, err = store.IdentityCaptureBootstrap(ctx)
		require.ErrorIs(t, err, domain.ErrInvalid)
		require.Nil(t, value)
	}

	status, err := pool.Exec(ctx, `UPDATE attribute_type SET name='withdrawn'
 WHERE namespace='identity.capture' AND name='bootstrapped_at'`)
	require.NoError(t, err)
	require.EqualValues(t, 1, status.RowsAffected())
	err = store.CompleteIdentityCaptureBootstrap(ctx, now, now, captureCore)
	require.ErrorIs(t, err, domain.ErrInvalid)
	require.ErrorContains(t, err, "declaration is missing")
}

func TestIdentityCaptureReconcileRequiresPolicyOnlyForFirstAbsence(t *testing.T) {
	t.Parallel()
	ctx, pool, store, binding, _ := captureFixture(t)
	reconcile := func(present bool) error {
		return store.WithIdentityCaptureWrite(ctx, binding.IdentityID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
			return tx.ReconcileIdentityBinding(ctx, present, captureCore)
		})
	}
	assertBinding := func(state string, expectedAudits int) {
		t.Helper()
		actual, err := store.IdentityCaptureBinding(ctx, binding.IdentityID)
		require.NoError(t, err)
		require.Equal(t, binding.ActorID, actual.ActorID)
		require.Equal(t, state, actual.State)
		var audits int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE subject_id=$1 AND action='identity_unconfirmed'`, binding.ActorID).Scan(&audits))
		require.Equal(t, expectedAudits, audits)
	}
	var options []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT options FROM entity_type_config WHERE entity_type='platform'`).Scan(&options))
	removePolicy := func() {
		t.Helper()
		_, err := pool.Exec(ctx, `UPDATE entity_type_config SET options=options#-'{audit_categories,identity_reconcile}' WHERE entity_type='platform'`)
		require.NoError(t, err)
	}
	removePolicy()
	require.NoError(t, reconcile(true))
	bindingVersion := func() (version string) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `SELECT xmin::text FROM identity_binding WHERE provider='kratos' AND external_id=($1::uuid)::text`, binding.IdentityID).Scan(&version))
		return version
	}
	version := bindingVersion()
	err := reconcile(false)
	require.ErrorContains(t, err, "identity audit declaration is missing")
	var postgresErr *pgconn.PgError
	require.ErrorAs(t, err, &postgresErr)
	require.Equal(t, "0A000", postgresErr.Code)
	assertBinding("bound", 0)
	require.Equal(t, version, bindingVersion())
	_, err = pool.Exec(ctx, `UPDATE entity_type_config SET options=$1::jsonb WHERE entity_type='platform'`, options)
	require.NoError(t, err)
	require.NoError(t, reconcile(false))
	assertBinding("unconfirmed", 1)
	removePolicy()
	require.NoError(t, reconcile(false))
	assertBinding("unconfirmed", 1)
	require.NoError(t, reconcile(true))
	assertBinding("bound", 1)
}
