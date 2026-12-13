package main

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
)

func TestImporterKeepsOneKratosIdentityPerEmail(t *testing.T) {
	f := newImportFixture(t, "Bound by ID", "Bound by email")
	ctx := t.Context()
	kratos := f.kratos
	if url := os.Getenv("KRATOS_IMPORT_TEST_DATABASE_URL"); url != "" {
		var err error
		kratos, err = pgxpool.New(ctx, url)
		require.NoError(t, err)
		t.Cleanup(kratos.Close)
		t.Setenv("KRATOS_DATABASE_URL", url)
	}
	var identities int
	require.NoError(t, kratos.QueryRow(ctx, `SELECT count(*) FROM identities`).Scan(&identities))
	require.Zero(t, identities, "the Kratos fixture must be empty")
	bound := *f.users[0].AuthID
	old, latest, extra, orphan := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := kratos.Exec(ctx, `INSERT INTO identities(id,schema_id,traits,created_at,updated_at) VALUES
 ($1,'default','{"email":"different@example.test"}',now(),'2020-01-01'),
 ($2,'default','{"email":"fixture1@example.test"}',now(),'2021-01-01'),
 ($3,'default','{"email":"Fixture1@Example.Test"}',now(),'2022-01-01'),
 ($4,'default','{"email":"fixture0@example.test"}',now(),'2023-01-01'),
 ($5,'default','{"email":"orphan@example.test"}',now(),'2024-01-01')`, bound, old, latest, extra, orphan)
	require.NoError(t, err)
	_, err = kratos.Exec(ctx, `INSERT INTO identity_verifiable_addresses
 (id,identity_id,status,via,verified,value,created_at,updated_at)
 VALUES ($1,$2,'completed','email',true,'orphan@example.test',now(),now())`, uuid.New(), orphan)
	require.NoError(t, err)

	f.bindDSNs(t)
	log, err := f.run(t)
	require.NoError(t, err, string(log))
	var identity uuid.UUID
	require.NoError(t, f.target.QueryRow(ctx, `SELECT external_id::uuid FROM identity_binding WHERE actor_id=$1`,
		f.users[1].ID).Scan(&identity))
	require.Equal(t, latest, identity)
	rows, err := kratos.Query(ctx, `SELECT id FROM identities`)
	require.NoError(t, err)
	remaining, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	require.ElementsMatch(t, []uuid.UUID{bound, latest}, remaining)
	var addresses int
	require.NoError(t, kratos.QueryRow(ctx, `SELECT count(*) FROM identity_verifiable_addresses WHERE identity_id=$1`, orphan).Scan(&addresses))
	require.Zero(t, addresses)
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var result struct{ Counts receipt.Report }
	require.NoError(t, json.Unmarshal(raw, &result))
	require.Equal(t, receipt.Count{Written: 1, AlteredIDs: []uuid.UUID{latest}}, result.Counts["kratos/identities_bound_by_email"])
	deleted := result.Counts["kratos/identities_deleted"]
	require.EqualValues(t, 3, deleted.Written)
	require.ElementsMatch(t, []uuid.UUID{old, extra, orphan}, deleted.AlteredIDs)
	require.Contains(t, string(log), "kratos/identities_deleted read=0 written=3 skipped=0")
	require.NotContains(t, string(log), orphan.String())
}
