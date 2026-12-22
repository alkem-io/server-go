package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

const requestParentIntentCreate = `SELECT create_membership_request($1,
 '00000000-0000-0000-0000-000000000001',$2,NULL,$3,'{}',NULL,NULL,NULL,'00000000-0000-0000-0000-00000000000b',now(),NULL,$4)`

func TestRequestFactoryPreservesExplicitParentIntent(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	for _, item := range []struct {
		kind   string
		intent *bool
		state  *string
	}{
		{"membership_application", nil, new("new")},
		{"membership_invitation", new(false), new("invited")},
		{"membership_invitation", new(true), new("invited")},
		{"platform_invitation", new(false), new("invited")},
		{"platform_invitation", new(true), new("invited")},
	} {
		id := uuid.New()
		_, err := pool.Exec(ctx, requestParentIntentCreate, id, item.kind, id.String()+"@example.test", item.intent)
		require.NoError(t, err)
		var intent *bool
		var parent *uuid.UUID
		var state *string
		require.NoError(t, pool.QueryRow(ctx, `SELECT invited_to_parent,parent_request_id,state
 FROM membership_request WHERE id=$1`, id).Scan(&intent, &parent, &state))
		require.Equal(t, item.intent, intent)
		require.Nil(t, parent, "ancestor intent never fabricates a request link")
		require.Equal(t, item.state, state)
	}
	var hasDefault bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT atthasdef FROM pg_attribute
 WHERE attrelid='membership_request'::regclass AND attname='invited_to_parent'`).Scan(&hasDefault))
	require.False(t, hasDefault)
}

func TestRequestParentIntentRefusalsAreAtomic(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	for _, item := range []struct {
		kind   string
		intent any
		code   string
	}{
		{"membership_application", true, "23514"},
		{"membership_application", false, "23514"},
		{"membership_invitation", nil, "23514"},
		{"platform_invitation", nil, "23514"},
		{"membership_invitation", "malformed", "22P02"},
	} {
		id := uuid.New()
		// Text decoding is exercised explicitly, as a SQL edge rather than a Go coercion.
		query := requestParentIntentCreate
		if item.code == "22P02" {
			query = `SELECT create_membership_request($1,
 '00000000-0000-0000-0000-000000000001',$2,NULL,$3,'{}',NULL,NULL,NULL,'00000000-0000-0000-0000-00000000000b',now(),NULL,$4::text::boolean)`
		}
		_, err := pool.Exec(ctx, query, id, item.kind, id.String()+"@example.test", item.intent)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, item.code, pgErr.Code)
		var remains bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM entity WHERE id=$1)`, id).Scan(&remains))
		require.False(t, remains, "failed request construction must not leave its spine")
	}
}

func TestHistoricalRequestParentIntentRequiresActualValue(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	for _, intent := range []bool{false, true} {
		for _, item := range []struct {
			kind     string
			state    *string
			progress *bool
		}{
			{"membership_invitation", new("accepting"), nil},
			{"platform_invitation", new("archived"), new(true)},
		} {
			id := uuid.New()
			tx, err := pool.Begin(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
			// The request is parented on its resource and has no resource_id column.
			_, err = tx.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,created_by)
 VALUES($1,'membership_request','00000000-0000-0000-0000-000000000001','00000000-0000-0000-0000-00000000000b')`, id)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO membership_request(id,kind,state,machine,profile_created,email,roles,invited_to_parent)
 VALUES($1,$2,$3,(public.authz_lifecycle_binding('membership_request',$2,'state')).machine_kind,$4,$5,'{}',$6)`,
				id, item.kind, item.state, item.progress, id.String()+"@example.test", intent)
			require.NoError(t, err)
			require.NoError(t, tx.Commit(ctx))
			_, err = pool.Exec(ctx, `UPDATE membership_request SET invited_to_parent=NULL WHERE id=$1`, id)
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, "23514", pgErr.Code)
			var actual bool
			require.NoError(t, pool.QueryRow(ctx, `SELECT invited_to_parent FROM membership_request WHERE id=$1`, id).Scan(&actual))
			require.Equal(t, intent, actual)
		}
	}
}
