package main

import (
	"context"
	"net/url"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

func TestMigrationCommandRequiresAnExplicitTargetAndRefusesAStaleSeed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	binary := filepath.Join(t.TempDir(), "migrate")
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, ".") // #nosec G204 -- fixed package and temporary output.
	output, err := build.CombinedOutput()
	require.NoError(t, err, "%s", output)
	pool := testkit.EmptyDatabase(t)
	target, err := url.Parse(pool.Config().ConnString())
	require.NoError(t, err)
	target.Path = pool.Config().ConnConfig.Database
	invoke := func(args ...string) (string, error) {
		command := exec.CommandContext(ctx, binary, args...) // #nosec G204 -- exact temporary binary; no shell.
		output, err := command.CombinedOutput()
		return string(output), err
	}
	for _, args := range [][]string{nil, {"-database", target.String()}, {"-database", "://invalid", "-timeout", "30s"}} {
		output, err := invoke(args...)
		require.Error(t, err, "%s", output)
	}
	args := []string{"-database", target.String(), "-timeout", "30s"}
	outputText, err := invoke(args...)
	require.NoError(t, err, "%s", outputText)
	require.NoError(t, migrations.Check(ctx, pool))
	_, err = pool.Exec(ctx, `COMMENT ON SCHEMA public IS 'different-init'`)
	require.NoError(t, err)
	outputText, err = invoke(args...)
	require.Error(t, err)
	require.Contains(t, outputText, "different-init")
	require.Contains(t, outputText, "embedded=")
}

func TestMakeMigrationTargetsRequireTimeoutAndPreserveInitialization(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	target, err := url.Parse(pool.Config().ConnString())
	require.NoError(t, err)
	target.Path = pool.Config().ConnConfig.Database
	root, err := filepath.Abs("../../..")
	require.NoError(t, err)
	invoke := func(action, timeout string) (string, error) {
		command := exec.CommandContext(ctx, "make", "--no-print-directory", "-C", root, action,
			"DATABASE_URL="+target.String(), "MIGRATE_TIMEOUT="+timeout) // #nosec G204 -- fixed targets and an isolated fixture database.
		output, err := command.CombinedOutput()
		return string(output), err
	}
	output, err := invoke("migrate-up", "")
	require.Error(t, err)
	require.Contains(t, output, "MIGRATE_TIMEOUT is required")
	output, err = invoke("migrate-up", "0")
	require.Error(t, err, "%s", output)
	_, err = invoke("migrate-version", "")
	require.Error(t, err, "reading an uninitialized version cannot create metadata")
	var untouched bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('public.schema_migrations') IS NULL`).Scan(&untouched))
	require.True(t, untouched)
	output, err = invoke("migrate-up", "30s")
	require.NoError(t, err, "%s", output)
	require.NoError(t, migrations.Check(ctx, pool), "make must use the stamped embedded runner")
	output, err = invoke("migrate-version", "")
	require.NoError(t, err, "%s", output)
	require.Regexp(t, `(?m)^[1-9][0-9]*\|f$`, output)
	require.NoError(t, migrations.Check(ctx, pool), "version inspection preserves the initialization stamp")
}

func TestMakeRefusesRollbackAndMigrationCreation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	makefile, err := filepath.Abs("../../../Makefile")
	require.NoError(t, err)
	for _, target := range []string{"migrate-down", "migrate-down-all", "migrate-create"} {
		t.Run(target, func(t *testing.T) {
			command := exec.CommandContext(ctx, "make", "--no-print-directory", "-C", t.TempDir(), "-f", makefile,
				target, "DATABASE_URL=://invalid", "NAME=should_refuse") // #nosec G204 -- fixed targets and temporary working directory.
			output, err := command.CombinedOutput()
			require.Error(t, err, "%s", output)
			require.Contains(t, string(output), "unsupported")
		})
	}
}
