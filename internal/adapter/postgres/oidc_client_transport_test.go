//go:build oidc_client_transport

package postgres

import (
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestOIDCClientTransportSelectedDeclaration(t *testing.T) {
	ctx := t.Context()
	require.NotEmpty(t, config.IntegrationDatabaseURL(), "dedicated empty DATABASE_URL required")
	pool, err := pgxpool.New(ctx, config.IntegrationDatabaseURL())
	require.NoError(t, err)
	defer pool.Close()
	_, err = pool.Exec(ctx, `CREATE TABLE attribute_type (
 namespace text, name text, kind text, applies_to text[], options jsonb, governs text, value_schema jsonb,
 PRIMARY KEY(namespace,name));`)
	require.NoError(t, err)
	canonical, err := os.ReadFile("../../../db/schema.sql")
	require.NoError(t, err)
	var seeds, schemas []string
	for line := range strings.SplitSeq(string(canonical), "\n") {
		if strings.HasPrefix(line, "  ('oidc.client',") || strings.HasPrefix(line, "  ('oidc.consent',") {
			seeds = append(seeds, strings.TrimRight(line, ",;"))
		}
		if strings.HasPrefix(line, "UPDATE attribute_type SET value_schema=") &&
			(strings.HasSuffix(line, "WHERE namespace='oidc.client';") || strings.HasSuffix(line, "WHERE namespace='oidc.consent';")) {
			schemas = append(schemas, line)
		}
	}
	require.Len(t, seeds, 8)
	require.Len(t, schemas, 2)
	_, err = pool.Exec(ctx, "INSERT INTO attribute_type(namespace,name,kind,applies_to,options,governs) VALUES "+strings.Join(seeds, ",")+";"+strings.Join(schemas, "\n"))
	require.NoError(t, err)
	rows, err := pool.Query(ctx, "SELECT namespace,name,value_schema FROM attribute_type")
	require.NoError(t, err)
	schemaRows := map[string][]byte{}
	for rows.Next() {
		var namespace, name string
		var raw []byte
		require.NoError(t, rows.Scan(&namespace, &name, &raw))
		schemaRows[namespace+"/"+name] = raw
	}
	require.NoError(t, rows.Err())
	rows.Close()
	compiled, err := kind.CompileSchemas(schemaRows)
	require.NoError(t, err)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	store.schemas = compiled
	repo := store.OIDCClients(map[string]string{"public_origin": "https://web.test"})
	row, err := repo.OIDCClient(ctx, "alkemio-web-go")
	require.NoError(t, err)
	require.Equal(t, "alkemio-web-go", row.Client.ClientID)
	require.Equal(t, []string{"https://web.test/api/auth/oidc/callback"}, row.Client.RedirectURIs)
	require.Empty(t, row.Consent.DevicePrefix)
	require.Contains(t, row.Claims, app.ClaimActorID)
	_, err = repo.OIDCClients(ctx)
	require.ErrorIs(t, err, domain.ErrInvalid, "the full reader still requires all clients' real configuration")
	_, err = repo.OIDCClient(ctx, "element-web") // the Synapse client is gone; element-web needs its own origin
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = repo.OIDCClient(ctx, "unknown")
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = store.OIDCClients(nil).OIDCClient(ctx, "alkemio-web-go")
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = pool.Exec(ctx, "DROP TABLE attribute_type")
	require.NoError(t, err)
	_, err = repo.OIDCClient(ctx, "alkemio-web-go")
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "42P01", pgErr.Code)
}
