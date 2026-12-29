package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

func TestCapture(t *testing.T) {
	ctx := context.Background()
	db, admin := kratosFixture(t)
	t.Setenv("KRATOS_DATABASE_URL", db.Config().ConnString())
	invoke := func(command string) string {
		t.Helper()
		var out bytes.Buffer
		require.NoError(t, run(ctx, []string{command}, &out))
		return strings.TrimSpace(out.String())
	}
	for _, source := range shape.Sources {
		execSQL(t, db, "DROP TRIGGER "+pgx.Identifier{source.Trigger}.Sanitize()+" ON "+pgx.Identifier{source.Table}.Sanitize())
	}
	execSQL(t, db, "DROP TABLE kratos_outbox,kratos_capture_state")
	require.Equal(t, "fresh install", invoke("install"))
	var installed string
	require.NoError(t, db.QueryRow(ctx, `SELECT value FROM kratos_capture_state WHERE key='installed_at'`).Scan(&installed))
	require.Equal(t, "already installed", invoke("install"))
	execSQL(t, db, "DROP INDEX kratos_outbox_identity_id_id") // an install from before the hint index gains it on its next start
	require.Equal(t, "already installed", invoke("install"))
	var indexed bool
	require.NoError(t, db.QueryRow(ctx, `SELECT to_regclass('public.kratos_outbox_identity_id_id') IS NOT NULL`).Scan(&indexed))
	require.True(t, indexed)
	require.Equal(t, "verified", invoke("verify"))
	var same string
	require.NoError(t, db.QueryRow(ctx, `SELECT value FROM kratos_capture_state WHERE key='installed_at'`).Scan(&same))
	require.Equal(t, installed, same)

	t.Run("a v1 install gains the change columns in place and keeps its pending notices", func(t *testing.T) {
		execSQL(t, db, `ALTER TABLE kratos_outbox DROP COLUMN tx, DROP COLUMN credential_type, DROP COLUMN old_created_at,
 DROP COLUMN new_created_at, DROP COLUMN old_keys, DROP COLUMN new_keys`)
		execSQL(t, db, `INSERT INTO kratos_outbox(identity_id,source,op) VALUES ($1,'identities','UPDATE')`, uuid.NewString())
		require.ErrorContains(t, run(ctx, []string{"verify"}, io.Discard), "capture table columns")
		require.Equal(t, "repaired install", invoke("install"))
		var pending int
		require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM kratos_outbox WHERE tx IS NOT NULL AND credential_type IS NULL`).Scan(&pending))
		require.Equal(t, 1, pending)
		require.Equal(t, "verified", invoke("verify"))
		execSQL(t, db, `DELETE FROM kratos_outbox`)
	})

	t.Run("admin API captured", func(t *testing.T) {
		identity := apiIdentity(t, admin, http.MethodPost, "/admin/identities", `{"schema_id":"default","traits":{"email":"capture@example.test","accepted_terms":true,"name":{"first":"Capture","last":"Fixture"}},"credentials":{"password":{"config":{"password":"correct horse battery staple"}}}}`)
		id := identity["id"].(string)
		var count int
		for _, declared := range shape.Sources {
			source := declared.Table
			require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM kratos_outbox WHERE identity_id=$1 AND source=$2 AND op='INSERT'`, id, source).Scan(&count))
			expected := 1
			if source == "identity_credentials" {
				expected = 2 // Password plus the WebAuthn identifier entry.
			}
			require.Equal(t, expected, count, source)
		}
		execSQL(t, db, `DELETE FROM kratos_outbox`)
		apiIdentity(t, admin, http.MethodPut, "/admin/identities/"+id, `{"schema_id":"default","state":"active","traits":{"email":"updated@example.test","accepted_terms":true,"name":{"first":"Capture","last":"Fixture"}}}`)
		require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM kratos_outbox WHERE identity_id=$1 AND source='identities' AND op='UPDATE'`, id).Scan(&count))
		require.Positive(t, count)
		execSQL(t, db, `DELETE FROM identities WHERE id=$1`, id)
	})

	t.Run("all source operations atomic and metadata only", func(t *testing.T) {
		id := uuid.NewString()
		inserts := []string{
			`INSERT INTO identities(id,schema_id,traits,created_at,updated_at) VALUES ($1,'default','{}',now(),now())`,
			`INSERT INTO identity_verifiable_addresses(id,identity_id,status,via,verified,value,created_at,updated_at) VALUES (uuidv7(),$1,'pending','email',false,'transaction@example.test',now(),now())`,
			`INSERT INTO identity_credentials(id,identity_id,identity_credential_type_id,config,created_at,updated_at) SELECT uuidv7(),$1,id,'{"secret":"must never be captured"}',now(),now() FROM identity_credential_types WHERE name='password'`,
		}
		for i, declared := range shape.Sources {
			source := declared.Table
			column := "identity_id"
			if source == "identities" {
				column = "id"
			}
			statements := []string{inserts[i], fmt.Sprintf("UPDATE %s SET updated_at=now() WHERE %s=$1", source, column), fmt.Sprintf("DELETE FROM %s WHERE %s=$1", source, column)}
			// Keep the parent while child-table operations run.
			for j, statement := range statements {
				if i == 0 && j == 2 {
					continue
				}
				assertCaptureTransaction(t, db, id, source, []string{"INSERT", "UPDATE", "DELETE"}[j], statement)
			}
		}
		assertCaptureTransaction(t, db, id, "identities", "DELETE", `DELETE FROM identities WHERE id=$1`)
	})

	t.Run("trigger failure aborts authority write", func(t *testing.T) {
		execSQL(t, db, `ALTER TABLE kratos_outbox ADD CONSTRAINT force_error CHECK(false) NOT VALID`)
		_, err := db.Exec(ctx, `INSERT INTO identities(id,schema_id,traits,created_at,updated_at) VALUES ($1,'default','{}',now(),now())`, uuid.NewString())
		require.ErrorContains(t, err, "force_error")
		var count int
		require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM identities`).Scan(&count))
		require.Zero(t, count)
		execSQL(t, db, `ALTER TABLE kratos_outbox DROP CONSTRAINT force_error`)
	})

	t.Run("shape damage fails closed and trigger repair bootstraps", func(t *testing.T) {
		for _, damage := range []string{
			`DROP TRIGGER kratos_capture_identities ON identities`,
			`ALTER TABLE identities DISABLE TRIGGER kratos_capture_identities`,
			`CREATE OR REPLACE FUNCTION capture_identity_change() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`,
		} {
			execSQL(t, db, damage)
			require.ErrorContains(t, run(ctx, []string{"verify"}, io.Discard), "shape mismatch")
			require.Equal(t, "repaired install", invoke("install"))
			require.NoError(t, db.QueryRow(ctx, `SELECT value FROM kratos_capture_state WHERE key='installed_at'`).Scan(&same))
			require.NotEqual(t, installed, same)
			installed = same
		}
		for _, declared := range shape.Sources {
			source := declared.Table
			column := "identity_id"
			if source == "identities" {
				column = "id"
			}
			execSQL(t, db, fmt.Sprintf("ALTER TABLE %s RENAME COLUMN %s TO broken", source, column))
			require.Error(t, run(ctx, []string{"verify"}, io.Discard))
			execSQL(t, db, fmt.Sprintf("ALTER TABLE %s RENAME COLUMN broken TO %s", source, column))
		}
		execSQL(t, db, `ALTER TABLE kratos_outbox ADD COLUMN secret jsonb`)
		require.ErrorContains(t, run(ctx, []string{"verify"}, io.Discard), "capture table columns")
		execSQL(t, db, `ALTER TABLE kratos_outbox DROP COLUMN secret`)
		require.Equal(t, "verified", invoke("verify"))
	})

	t.Run("state loss repairs and concurrent setup verifies", func(t *testing.T) {
		execSQL(t, db, `DELETE FROM kratos_capture_state WHERE key='installed_at'`)
		require.ErrorContains(t, run(ctx, []string{"verify"}, io.Discard), "installation timestamp")
		require.Equal(t, "repaired install", invoke("install"))
		execSQL(t, db, `UPDATE kratos_capture_state SET value='infinity' WHERE key='installed_at'`)
		require.ErrorContains(t, run(ctx, []string{"verify"}, io.Discard), "invalid capture installation timestamp")
		execSQL(t, db, `UPDATE kratos_capture_state SET value=clock_timestamp()::text WHERE key='installed_at'`)
		execSQL(t, db, "DROP TABLE kratos_outbox,kratos_capture_state")
		winner, err := db.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = winner.Rollback(ctx) }()
		status, err := install(ctx, winner)
		require.NoError(t, err)
		require.Equal(t, "fresh install", status)

		observer, err := pgx.Connect(ctx, db.Config().ConnString())
		require.NoError(t, err)
		defer func() { _ = observer.Close(ctx) }()
		raceCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var out bytes.Buffer
		finished := make(chan error, 1)
		go func() { finished <- run(raceCtx, []string{"install"}, &out) }()
		require.Eventually(t, func() bool {
			var waiting bool
			err := observer.QueryRow(raceCtx, `SELECT EXISTS(SELECT FROM pg_stat_activity
				WHERE datname=current_database() AND wait_event_type='Lock'
				AND query LIKE 'CREATE TABLE IF NOT EXISTS public.kratos_outbox%')`).Scan(&waiting)
			return err == nil && waiting
		}, 10*time.Second, 20*time.Millisecond)
		require.NoError(t, winner.Commit(ctx))
		require.NoError(t, <-finished)
		require.Equal(t, "already installed", strings.TrimSpace(out.String()))
		require.Equal(t, "verified", invoke("verify"))
	})
	t.Run("unsupported provider schema rejects atomic install", func(t *testing.T) {
		execSQL(t, db, `ALTER TABLE identity_credentials RENAME COLUMN identity_id TO broken`)
		require.ErrorContains(t, run(ctx, []string{"install"}, io.Discard), "source columns")
		execSQL(t, db, `ALTER TABLE identity_credentials RENAME COLUMN broken TO identity_id`)
		execSQL(t, db, `ALTER TABLE identities RENAME TO missing_identities`)
		err := run(ctx, []string{"install"}, io.Discard)
		require.ErrorContains(t, err, "install capture")
		require.ErrorContains(t, err, "capture shape mismatch")
		execSQL(t, db, `ALTER TABLE missing_identities RENAME TO identities`)
		require.Equal(t, "verified", invoke("verify"))
	})
	t.Run("main verifies successfully", func(t *testing.T) {
		args := os.Args
		t.Cleanup(func() { os.Args = args })
		os.Args = []string{"kratos-capture", "verify"}
		main()
	})
}

func assertCaptureTransaction(t *testing.T, db *pgx.Conn, id, source, op, statement string) {
	t.Helper()
	ctx := context.Background()
	execSQL(t, db, `DELETE FROM kratos_outbox`)
	tx, err := db.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, statement, id)
	require.NoError(t, err)
	var identity, gotSource, gotOp string
	var count int
	require.NoError(t, tx.QueryRow(ctx, `SELECT identity_id::text,source,op FROM kratos_outbox`).Scan(&identity, &gotSource, &gotOp))
	require.Equal(t, []string{id, source, op}, []string{identity, gotSource, gotOp})
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM kratos_outbox`).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, tx.Rollback(ctx))
	require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM kratos_outbox`).Scan(&count))
	require.Zero(t, count)
	_, err = db.Exec(ctx, statement, id)
	require.NoError(t, err)
	require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM kratos_outbox`).Scan(&count))
	require.Equal(t, 1, count)
}

func execSQL(t *testing.T, db *pgx.Conn, sql string, args ...any) {
	t.Helper()
	_, err := db.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

func apiIdentity(t *testing.T, admin, method, path, body string) map[string]any {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, admin+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.True(t, resp.StatusCode < 300, "Kratos status %d: %s", resp.StatusCode, raw)
	var result map[string]any
	require.NoError(t, json.Unmarshal(raw, &result))
	return result
}

func kratosFixture(t *testing.T) (*pgx.Conn, string) {
	t.Helper()
	fixture := testkit.KratosCapture(t)
	return fixture.Owner, fixture.AdminURL
}

func TestCaptureCommandRejectsInvalidInvocation(t *testing.T) {
	for _, args := range [][]string{nil, {"unknown"}, {"install", "verify"}} {
		require.ErrorContains(t, run(context.Background(), args, io.Discard), "usage:")
	}
	t.Setenv("KRATOS_DATABASE_URL", "")
	require.ErrorContains(t, run(context.Background(), []string{"install"}, io.Discard), "required")
	t.Setenv("KRATOS_DATABASE_URL", "invalid")
	require.ErrorContains(t, run(context.Background(), []string{"verify"}, io.Discard), "connect Kratos database")
}

func TestEntrypointStopsBeforeServeOnAnyFailure(t *testing.T) {
	dir := t.TempDir()
	stub := `#!/bin/sh
printf '%s %s\n' "$(basename "$0")" "$1" >> "$CAPTURE_TEST_LOG"
[ "$1" != "$CAPTURE_TEST_FAIL" ]
`
	for _, command := range []string{"kratos", "kratos-capture"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, command), []byte(stub), 0700)) // #nosec G306 -- executable test stub contains no secrets.
	}
	for _, failure := range []string{"migrate", "install", "verify", "none"} {
		t.Run(failure, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "log")
			command := exec.CommandContext(context.Background(), "/bin/sh", "../../deploy/poc/kratos-entrypoint.sh")
			command.Env = append(os.Environ(), "PATH="+dir+":/usr/bin:/bin", "CAPTURE_TEST_LOG="+log, "CAPTURE_TEST_FAIL="+failure)
			output, err := command.CombinedOutput()
			if failure == "none" {
				require.NoError(t, err, "%s", output)
			} else {
				require.Error(t, err)
			}
			raw, err := os.ReadFile(log) // #nosec G304 -- log is inside this test's temporary directory.
			require.NoError(t, err)
			expected := "kratos migrate\n"
			if failure != "migrate" {
				expected += "kratos-capture install\n"
			}
			if failure != "migrate" && failure != "install" {
				expected += "kratos-capture verify\n"
			}
			if failure == "none" {
				expected += "kratos serve\n"
			}
			require.Equal(t, expected, string(raw))
		})
	}
}

func TestEntrypointPrefersLocalProviderProfile(t *testing.T) {
	bin, profiles := t.TempDir(), t.TempDir()
	stub := `#!/bin/sh
[ "$1" = serve ] && printf '%s' "$SELFSERVICE_METHODS_OIDC_CONFIG_PROVIDERS" > "$CAPTURE_TEST_LOG"
exit 0
`
	for _, command := range []string{"kratos", "kratos-capture"} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, command), []byte(stub), 0700)) // #nosec G306 -- executable test stub contains no secrets.
	}
	for name, body := range map[string]string{
		"microsoft.json":       `{"id":"microsoft","client_secret":"REPLACE_WITH_YOUR_CLIENT_SECRET"}`,
		"microsoft.local.json": `{"id":"microsoft","client_secret":"real"}`,
		"github.json":          `{"id":"github","client_secret":"REPLACE_WITH_YOUR_CLIENT_SECRET"}`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(profiles, name), []byte(body), 0600))
	}
	log := filepath.Join(t.TempDir(), "log")
	command := exec.CommandContext(context.Background(), "/bin/sh", "../../deploy/poc/kratos-entrypoint.sh")
	command.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin", "CAPTURE_TEST_LOG="+log,
		"KRATOS_OIDC_PROFILE_DIR="+profiles, "KRATOS_OIDC_ENABLED_PROVIDERS=microsoft, github")
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
	raw, err := os.ReadFile(log) // #nosec G304 -- log is inside this test's temporary directory.
	require.NoError(t, err)
	require.JSONEq(t, `[{"id":"microsoft","client_secret":"real"},{"id":"github","client_secret":"REPLACE_WITH_YOUR_CLIENT_SECRET"}]`, string(raw))
}
