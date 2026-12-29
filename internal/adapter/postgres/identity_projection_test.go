package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/kratos"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestIdentityProjectionSuppressesHistoricalFacts(t *testing.T) {
	t.Parallel()
	ctx, pool, store, binding, email := captureFixture(t)
	first := time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC)
	second := first.Add(time.Second)
	observed := &identity.Identity{ID: binding.IdentityID, Email: email, EmailVerified: true, Terms: new(true), UpdatedAt: first, PasswordCredentialUpdatedAt: &first}
	project := func(ctx context.Context, initial bool) error {
		return store.WithIdentityCaptureWrite(ctx, binding.IdentityID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
			return tx.ProjectIdentity(ctx, func(context.Context) (*identity.Identity, error) {
				return observed, nil
			}, captureHint(initial))
		})
	}
	snapshot := func(ctx context.Context) app.IdentityProjection {
		email, verified, terms, cursor, _ := captureSnapshot(t, ctx, pool, binding.ActorID)
		return app.IdentityProjection{Email: email, EmailVerified: verified, Terms: terms, PasswordCredentialUpdatedAt: cursor}
	}
	factCount := func(ctx context.Context, expected int) {
		var count int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind IN ('identity.email_verified.v1','identity.password_changed.v1')`, binding.ActorID).Scan(&count))
		require.Equal(t, expected, count)
	}
	require.NoError(t, project(ctx, true))
	initial := snapshot(ctx)
	require.True(t, initial.EmailVerified)
	require.True(t, initial.Terms)
	require.True(t, initial.PasswordCredentialUpdatedAt.Equal(first))
	factCount(ctx, 0)
	observed.EmailVerified, observed.Terms = false, new(false)
	require.NoError(t, project(ctx, false))
	require.False(t, snapshot(ctx).EmailVerified)
	require.False(t, snapshot(ctx).Terms)
	factCount(ctx, 0)
	observed.Email, observed.EmailVerified, observed.Terms = "changed@example.test", true, new(true)
	observed.UpdatedAt = second
	observed.PasswordCredentialUpdatedAt = &second
	require.NoError(t, project(ctx, false))
	require.Equal(t, observed.Email, snapshot(ctx).Email)
	require.True(t, snapshot(ctx).PasswordCredentialUpdatedAt.Equal(second))
	factCount(ctx, 2)
	require.NoError(t, project(ctx, false))
	observed.PasswordCredentialUpdatedAt = &first
	require.NoError(t, project(ctx, false))
	require.True(t, snapshot(ctx).PasswordCredentialUpdatedAt.Equal(second), "a stale hint must never regress the password cursor")
	factCount(ctx, 2)
	rows, err := pool.Query(ctx, `SELECT kind,payload FROM outbox WHERE aggregate_id=$1 AND kind IN ('identity.email_verified.v1','identity.password_changed.v1') ORDER BY kind`, binding.ActorID)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var name string
		var raw []byte
		require.NoError(t, rows.Scan(&name, &raw))
		require.NoError(t, store.schemas.Validate("identity", name[len("identity."):], raw))
		require.Contains(t, string(raw), binding.ActorID.String())
		require.NotContains(t, string(raw), observed.Email)
		require.NotContains(t, string(raw), "password_hash")
		var fields struct {
			BecameVerified *bool `json:"became_verified"`
		}
		require.NoError(t, json.Unmarshal(raw, &fields))
		if name == "identity.email_verified.v1" {
			require.NotNil(t, fields.BecameVerified)
			require.True(t, *fields.BecameVerified)
		} else {
			require.Nil(t, fields.BecameVerified)
		}
	}
	require.NoError(t, rows.Err())

	observed.EmailVerified = false
	require.NoError(t, project(ctx, false))
	store.SetRegistry(RegistryData{})
	observed.EmailVerified = true
	observed.Terms = new(false)
	err = project(ctx, false)
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	require.False(t, snapshot(ctx).EmailVerified)
	require.True(t, snapshot(ctx).Terms, "a fact append failure rolls back the entire projection")
	factCount(ctx, 2)
}

func TestIdentityProjectionPreservesLegacyTerms(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		traits      string
		storedTerms bool
	}{
		{name: "accepted string", traits: `" YeS "`},
		{name: "unknown value", traits: `"unknown"`, storedTerms: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, pool, store, binding, email := captureFixture(t)
			_, err := pool.Exec(ctx, `UPDATE "user" SET terms=$1 WHERE id=$2`, tt.storedTerms, binding.ActorID)
			require.NoError(t, err)
			kratosServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, `{"id":%q,"traits":{"email":%q,"accepted_terms":%s}}`, binding.IdentityID, email, tt.traits)
			}))
			defer kratosServer.Close()
			provider := kratos.NewClient(kratosServer.URL, kratosServer.URL)
			require.NoError(t, store.WithIdentityCaptureWrite(ctx, binding.IdentityID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
				return tx.ProjectIdentity(ctx, func(ctx context.Context) (*identity.Identity, error) {
					return provider.Identity(ctx, binding.IdentityID)
				}, &app.IdentityCaptureHint{})
			}))
			_, _, terms, _, _ := captureSnapshot(t, ctx, pool, binding.ActorID)
			require.True(t, terms)
		})
	}
}

func TestIdentityProjectionEmitsOnceForAChangedVerifiedAddress(t *testing.T) {
	t.Parallel()
	ctx, pool, store, binding, email := captureFixture(t)
	position := time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC)
	observed := identity.Identity{ID: binding.IdentityID, Email: email, EmailVerified: true, UpdatedAt: position}
	project := func(initial bool) {
		t.Helper()
		require.NoError(t, store.WithIdentityCaptureWrite(ctx, binding.IdentityID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
			return tx.ProjectIdentity(ctx, func(context.Context) (*identity.Identity, error) {
				return &observed, nil
			}, captureHint(initial))
		}))
	}
	project(true)
	observed.Email = "new-verified-" + binding.IdentityID.String() + "@example.test"
	observed.UpdatedAt = position.Add(time.Second)
	project(false)
	project(false)

	actualEmail, verified, _, _, count := captureSnapshot(t, ctx, pool, binding.ActorID)
	require.Equal(t, observed.Email, actualEmail)
	require.True(t, verified)
	require.Equal(t, 1, count)
	var payload []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT payload FROM outbox
 WHERE aggregate_id=$1 AND kind='identity.email_verified.v1'`, binding.ActorID).Scan(&payload))
	require.Contains(t, string(payload), observed.UpdatedAt.Format(time.RFC3339Nano))
	var fields struct {
		BecameVerified *bool `json:"became_verified"`
	}
	require.NoError(t, json.Unmarshal(payload, &fields))
	require.NotNil(t, fields.BecameVerified)
	require.False(t, *fields.BecameVerified)
	require.NotContains(t, string(payload), actualEmail)
}

func TestIdentityCaptureRejectsInvalidStampedFactsAtomically(t *testing.T) {
	t.Parallel()
	ctx, pool, store, binding, email := captureFixture(t)
	observed := &identity.Identity{ID: binding.IdentityID, Email: email, EmailVerified: true, Terms: new(true), UpdatedAt: time.Now().UTC()}
	for _, test := range []struct {
		name, event, fields string
	}{
		{"missing flag", "identity.email_verified.v1", ""},
		{"nonboolean flag", "identity.email_verified.v1", `,"became_verified":"true"`},
		{"password event with flag", "identity.password_changed.v1", `,"became_verified":true`},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload := json.RawMessage(fmt.Sprintf(`{"refs":{"actors":[%q],"subjects":[%q]},"actor_facts":{},"capture_position":%q%s}`,
				binding.ActorID, binding.ActorID, observed.UpdatedAt.Format(time.RFC3339Nano), test.fields))
			err := store.WithIdentityCaptureWrite(ctx, binding.IdentityID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
				if err := tx.ProjectIdentity(ctx, func(context.Context) (*identity.Identity, error) { return observed, nil }, &app.IdentityCaptureHint{}); err != nil {
					return err
				}
				return tx.(*identityCaptureTx).Enqueue(ctx, []kind.OutboxEvent{
					{Kind: test.event, AggregateID: binding.ActorID, Payload: payload},
				})
			})
			require.ErrorIs(t, err, domain.ErrInvalid)
			require.ErrorContains(t, err, "became_verified")
			retained, verified, terms, _, count := captureSnapshot(t, ctx, pool, binding.ActorID)
			require.Equal(t, email, retained)
			require.False(t, verified)
			require.False(t, terms)
			require.Zero(t, count, "the valid verification fact also rolls back")
		})
	}
}

func TestIdentityProjectionCheckedObservationRefusalsAreAtomic(t *testing.T) {
	t.Parallel()
	ctx, pool, store, binding, email := captureFixture(t)
	for _, test := range []struct {
		name string
		read func(context.Context) (*identity.Identity, error)
	}{
		{"missing", func(context.Context) (*identity.Identity, error) { return nil, domain.ErrNotFound }},
		{"empty", func(context.Context) (*identity.Identity, error) { return nil, nil }},
		{"missing-email", func(context.Context) (*identity.Identity, error) {
			return &identity.Identity{ID: binding.IdentityID}, nil
		}},
		{"missing-position", func(context.Context) (*identity.Identity, error) {
			return &identity.Identity{ID: binding.IdentityID, Email: email, EmailVerified: true}, nil
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := store.WithIdentityCaptureWrite(ctx, binding.IdentityID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
				return tx.ProjectIdentity(ctx, test.read, &app.IdentityCaptureHint{})
			})
			if test.name == "missing" {
				require.ErrorIs(t, err, domain.ErrNotFound)
			} else {
				require.ErrorIs(t, err, domain.ErrInvalid)
			}
			retained, verified, terms, cursor, count := captureSnapshot(t, ctx, pool, binding.ActorID)
			require.Equal(t, email, retained)
			require.False(t, verified)
			require.False(t, terms)
			require.Nil(t, cursor)
			require.Zero(t, count)
		})
	}
	calls := 0
	err := store.WithIdentityCaptureWrite(ctx, uuid.New(), func(context.Context, app.IdentityCaptureTx) error { calls++; return nil })
	require.Error(t, err)
	require.Zero(t, calls, "unknown binding must not call authority or create an actor")
	err = store.WithIdentityCaptureWrite(ctx, binding.IdentityID, func(context.Context, app.IdentityCaptureTx) error {
		calls++
		return &pgconn.PgError{Code: "40P01", Message: "authority operation must not replay"}
	})
	require.ErrorContains(t, err, "authority operation must not replay")
	require.Equal(t, 1, calls)
	other := &user.User{Email: "occupied@example.test"}
	_, err = testkit.SeedUserGraph(ctx, pool, other, "Other projection")
	require.NoError(t, err)
	err = store.WithIdentityCaptureWrite(ctx, binding.IdentityID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
		return tx.ProjectIdentity(ctx, func(context.Context) (*identity.Identity, error) {
			return &identity.Identity{ID: binding.IdentityID, Email: other.Email}, nil
		}, &app.IdentityCaptureHint{})
	})
	require.ErrorIs(t, err, domain.ErrConflict)
	retained, _, _, _, count := captureSnapshot(t, ctx, pool, binding.ActorID)
	require.Equal(t, email, retained)
	require.Zero(t, count)
}

func TestIdentityIDReadsBindingWithoutLockingLiveUser(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := NewStore(source, deploymentconfig.DefaultCorePolicy())
	ctx := provisioningFixtureContext(t, store)
	external := uuid.New()
	actor := &user.User{Email: "nonlocking-identity@example.test", KratosIdentityID: &external}
	_, err := testkit.SeedUserGraph(ctx, pool, actor, "Nonlocking identity")
	require.NoError(t, err)
	locked, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = locked.Rollback(ctx) }()
	_, err = locked.Exec(ctx, `SELECT id FROM "user" WHERE id=$1 FOR UPDATE`, actor.ID)
	require.NoError(t, err)
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	require.NoError(t, store.WithIdentityRead(read, actor.ID, func(ctx context.Context, tx app.IdentityProjectionTx) error {
		id, err := tx.IdentityID(ctx)
		require.NoError(t, err)
		require.Equal(t, external, id, "binding read must succeed while another transaction holds the user row")
		return err
	}))
	require.NoError(t, locked.Rollback(ctx))
	setState := func(state string) {
		fixture := beginFixtureView(t, ctx, pool)
		_, err = fixture.Exec(ctx, `UPDATE identity_binding SET state=$2,deleted_at=CASE WHEN $2='deleted' THEN transaction_timestamp() ELSE NULL END WHERE actor_id=$1`, actor.ID, state)
		require.NoError(t, err)
		require.NoError(t, fixture.Commit(ctx))
	}
	setState("unconfirmed")
	require.NoError(t, store.WithIdentityRead(ctx, actor.ID, func(ctx context.Context, tx app.IdentityProjectionTx) error {
		id, err := tx.IdentityID(ctx)
		require.NoError(t, err)
		require.Equal(t, external, id, "unconfirmed reserves the existing identity binding")
		return err
	}))
	fixture := beginFixtureView(t, ctx, pool)
	_, err = fixture.Exec(ctx, `UPDATE identity_binding SET external_id='not-a-uuid' WHERE actor_id=$1`, actor.ID)
	require.NoError(t, err)
	require.NoError(t, fixture.Commit(ctx))
	err = store.WithIdentityRead(ctx, actor.ID, func(ctx context.Context, tx app.IdentityProjectionTx) error {
		_, err := tx.IdentityID(ctx)
		return err
	})
	var malformed *pgconn.PgError
	require.ErrorAs(t, err, &malformed)
	require.Equal(t, "22P02", malformed.Code)
	setState("deleted")
	for _, subject := range []uuid.UUID{actor.ID, uuid.New()} {
		err := store.WithIdentityRead(ctx, subject, func(ctx context.Context, tx app.IdentityProjectionTx) error {
			_, err := tx.IdentityID(ctx)
			return err
		})
		require.ErrorIs(t, err, domain.ErrNotFound, "deleted and unknown bindings have no live provider identity")
	}
}
