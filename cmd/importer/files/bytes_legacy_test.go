package files

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func writeLegacySettings(t *testing.T, settings map[string]any) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "legacy-storage.json")
	raw, err := json.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	return path
}

func destinationStore(t *testing.T) *importStorage {
	t.Helper()
	store, err := openStorage(t.Context(), []app.FileStorageTarget{{Name: "destination", Kind: "fs", Endpoint: t.TempDir()}})
	require.NoError(t, err)
	return store
}

// TestLegacyStorageSettingsAreExplicit: the operator states the volume, the replicas (an empty list for none) and the
// ledger exactly when replicas exist; nothing is defaulted or ignored.
func TestLegacyStorageSettingsAreExplicit(t *testing.T) {
	volume := t.TempDir()
	for name, settings := range map[string]map[string]any{
		"unknown field":           {"volume": volume, "replicas": []any{}, "ledger_dsn_file": "", "retain": true},
		"replicas not listed":     {"volume": volume, "ledger_dsn_file": ""},
		"relative volume":         {"volume": "volume", "replicas": []any{}, "ledger_dsn_file": ""},
		"replicas without ledger": {"volume": volume, "replicas": []any{map[string]string{"name": "r", "kind": "fs", "endpoint": volume}}, "ledger_dsn_file": ""},
		"ledger without replicas": {"volume": volume, "replicas": []any{}, "ledger_dsn_file": "/ledger.dsn"},
	} {
		t.Run(name, func(t *testing.T) {
			err := destinationStore(t).migrateLegacy(t.Context(), writeLegacySettings(t, settings), nil, receipt.Report{})
			require.ErrorContains(t, err, "legacy storage file")
		})
	}
	_, err := readLegacySettings(filepath.Join(t.TempDir(), "absent.json"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// TestLegacyInventoryRefusesWhatItCannotList: a replica that cannot be opened or listed, an unknown adapter, duplicate
// replica names, unreadable credentials or an unreadable volume leave the inventory incomplete, so the run fails.
func TestLegacyInventoryRefusesWhatItCannotList(t *testing.T) {
	volume, replica := t.TempDir(), t.TempDir()
	run := func(t *testing.T, replicas []any) error {
		t.Helper()
		settings := map[string]any{"volume": volume, "replicas": replicas, "ledger_dsn_file": "/unused.dsn"}
		return destinationStore(t).migrateLegacy(t.Context(), writeLegacySettings(t, settings), nil, receipt.Report{})
	}
	noReplicas := map[string]any{"volume": volume, "replicas": []any{}, "ledger_dsn_file": ""}
	fs := func(name, endpoint string) map[string]string {
		return map[string]string{"name": name, "kind": "fs", "endpoint": endpoint}
	}
	require.ErrorContains(t, run(t, []any{fs("same", replica), fs("same", replica)}), "nonempty and unique")
	require.ErrorContains(t, run(t, []any{map[string]string{"name": "s3", "kind": "s3", "endpoint": "http://127.0.0.1:1", "bucket": "b"}}), `open legacy replica "s3"`)
	require.ErrorContains(t, run(t, []any{map[string]string{"name": "ftp", "kind": "ftp", "endpoint": replica}}), "unsupported storage adapter")
	require.ErrorContains(t, run(t, []any{fs("absent", filepath.Join(replica, "absent"))}), `open legacy replica "absent"`)

	stray := filepath.Join(replica, "stray")
	require.NoError(t, os.WriteFile(stray, nil, 0o600))
	require.ErrorContains(t, run(t, []any{fs("strays", replica)}), "1 objects outside the blob layout")
	require.NoError(t, os.Remove(stray))
	sealed := filepath.Join(replica, "sealed")
	require.NoError(t, os.Mkdir(sealed, 0o700))
	require.NoError(t, os.Chmod(sealed, 0))           //nolint:gosec // a deliberately unlistable directory inside the fixture replica
	t.Cleanup(func() { _ = os.Chmod(sealed, 0o700) }) //nolint:gosec // restores owner access for cleanup
	require.ErrorContains(t, run(t, []any{fs("sealed", replica)}), `list legacy replica "sealed"`)

	store := destinationStore(t)
	t.Setenv("FILE_STORAGE_CREDENTIALS", "not JSON")
	require.ErrorContains(t, store.migrateLegacy(t.Context(), writeLegacySettings(t, noReplicas), nil, receipt.Report{}), "FILE_STORAGE_CREDENTIALS")
	t.Setenv("FILE_STORAGE_CREDENTIALS", "")
	file := filepath.Join(t.TempDir(), "volume-file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	settings := map[string]any{"volume": file, "replicas": []any{}, "ledger_dsn_file": ""}
	err := destinationStore(t).migrateLegacy(t.Context(), writeLegacySettings(t, settings), nil, receipt.Report{})
	require.ErrorContains(t, err, "list the legacy volume")
}

// TestLegacyLedgerCompletesTheInventory: the replica ledger adds the objects it records, counts a stored copy its target's
// listing lacks, and fails the run when it cannot be read, names a target the settings omit, or names a non-blob object.
func TestLegacyLedgerCompletesTheInventory(t *testing.T) {
	volume, replica := t.TempDir(), t.TempDir()
	held, recorded, unstored := legacyName([]byte("held")), legacyName([]byte("recorded only")), legacyName([]byte("unstored"))
	path := filepath.Join(replica, storage.BlobPath(held))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("held"), 0o600))
	ddl, err := os.ReadFile("../../file/replication/db/migrations/000001_ledger.up.sql")
	require.NoError(t, err)
	ledgerFile := func(t *testing.T, rows func(context.Context, func(string, ...any))) string {
		t.Helper()
		ledger := testkit.EmptyDatabase(t)
		_, err := ledger.Exec(t.Context(), string(ddl))
		require.NoError(t, err)
		rows(t.Context(), func(sql string, args ...any) {
			_, err := ledger.Exec(t.Context(), sql, args...)
			require.NoError(t, err)
		})
		path := filepath.Join(t.TempDir(), "ledger.dsn")
		testkit.WriteImportFixtureDSN(t, path, ledger)
		return path
	}
	run := func(t *testing.T, dsnFile string, counts receipt.Report) error {
		t.Helper()
		settings := map[string]any{"volume": volume, "replicas": []any{map[string]string{"name": "offsite", "kind": "fs", "endpoint": replica}}, "ledger_dsn_file": dsnFile}
		return destinationStore(t).migrateLegacy(t.Context(), writeLegacySettings(t, settings), nil, counts)
	}
	counts := receipt.Report{}
	require.NoError(t, run(t, ledgerFile(t, func(_ context.Context, exec func(string, ...any)) {
		for _, name := range []string{held, recorded, unstored} {
			exec(`INSERT INTO file_backup_object("externalID",size) VALUES($1,4)`, name)
		}
		exec(`INSERT INTO file_backup_target_status("externalID",target,state) VALUES($1,'offsite','stored'),($2,'offsite','stored')`, held, recorded)
	}), counts))
	require.Equal(t, int64(3), counts["EXT02/legacy_ledger"].Read)
	require.Equal(t, int64(1), counts["EXT02/legacy_ledger_stored_not_listed"].Read, "the ledger says stored, the listing lacks it")
	require.Equal(t, int64(1), counts["EXT02/legacy_replica/offsite"].Written)
	require.ElementsMatch(t, []string{recorded, unstored}, counts["EXT02/legacy_missing"].SourceObjectKeys)

	require.ErrorContains(t, run(t, ledgerFile(t, func(_ context.Context, exec func(string, ...any)) {
		exec(`INSERT INTO file_backup_object("externalID",size) VALUES($1,4)`, held)
		exec(`INSERT INTO file_backup_target_status("externalID",target,state) VALUES($1,'elsewhere','stored')`, held)
	}), receipt.Report{}), `names target "elsewhere"`)
	require.ErrorContains(t, run(t, ledgerFile(t, func(_ context.Context, exec func(string, ...any)) {
		exec(`INSERT INTO file_backup_object("externalID",size) VALUES('Not-A-Name',4)`)
	}), receipt.Report{}), "outside the blob layout")

	empty := testkit.EmptyDatabase(t)
	noTables := filepath.Join(t.TempDir(), "no-tables.dsn")
	testkit.WriteImportFixtureDSN(t, noTables, empty)
	require.ErrorContains(t, run(t, noTables, receipt.Report{}), "read the legacy replica ledger")
	unreachable := filepath.Join(t.TempDir(), "unreachable.dsn")
	require.NoError(t, os.WriteFile(unreachable, []byte("postgres://nobody@127.0.0.1:1/none?sslmode=disable&connect_timeout=1"), 0o600))
	require.ErrorContains(t, run(t, unreachable, receipt.Report{}), "connect the legacy replica ledger")
	require.ErrorIs(t, run(t, filepath.Join(t.TempDir(), "absent.dsn"), receipt.Report{}), os.ErrNotExist)
}

// TestLegacyCIDNamedByARecordIsMigrated: a CID-named volume object a legacy file record names keeps the migrate-everything
// rule: its bytes become a blob (without a file row, the record itself being skipped), named by the naming
// function; one no record names is ignored and counted.
func TestLegacyCIDNamedByARecordIsMigrated(t *testing.T) {
	volume, destination := t.TempDir(), t.TempDir()
	named, orphan := "QmYwAPJzv5CZsnA625s3Xf2nemtYgPpHdWEz79ojWnPbdG", "QmT78zSuBmuS4z925WZfrqQ1qHaJ56DQaTfyMUF7F8ff5o"
	require.NoError(t, os.WriteFile(filepath.Join(volume, named), []byte("leftover a record names"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(volume, orphan), []byte("leftover no record names"), 0o600))
	store, err := openStorage(t.Context(), []app.FileStorageTarget{{Name: "destination", Kind: "fs", Endpoint: destination}})
	require.NoError(t, err)
	counts := receipt.Report{}
	require.NoError(t, store.migrateLegacy(t.Context(), legacySettingsFile(t, volume), map[string]bool{named: true}, counts))
	require.Equal(t, receipt.Count{Read: 1, Written: 1}, counts["EXT02/legacy_cid_named"])
	require.Equal(t, receipt.Count{Read: 1, Written: 1}, counts["EXT02/legacy_volume"])
	require.Equal(t, receipt.Count{Read: 1, Skipped: 1}, counts["EXT02/legacy_cid_ignored"])
	require.EqualValues(t, 1, counts["EXT02/legacy_blobs"].Written)
	require.EqualValues(t, 1, counts["EXT02/legacy_blobs_without_file_record"].Written)
	require.Empty(t, counts["EXT02/legacy_volume_name_mismatch"].SourceObjectKeys, "a CID is no SHA3 name to mismatch")
	blob, ok := store.blob(named)
	require.True(t, ok)
	require.NoError(t, storage.ValidateBlobName(blob.Name))
	body, err := os.ReadFile(filepath.Join(destination, filepath.FromSlash(storage.BlobPath(blob.Name)))) //nolint:gosec // validated name under a test target
	require.NoError(t, err)
	require.Equal(t, []byte("leftover a record names"), body)
	_, ok = store.blob(orphan)
	require.False(t, ok)
	require.Len(t, store.blobs, 1)
}

// TestLegacyMigrationFailsWhenNoStageCanBeMade: a destination that cannot stage fails the run, never counting the object as
// lost.
func TestLegacyMigrationFailsWhenNoStageCanBeMade(t *testing.T) {
	volume, destination := t.TempDir(), t.TempDir()
	name := legacyName([]byte("bytes"))
	require.NoError(t, os.WriteFile(filepath.Join(volume, name), []byte("bytes"), 0o600))
	store, err := openStorage(t.Context(), []app.FileStorageTarget{{Name: "destination", Kind: "fs", Endpoint: destination}})
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(destination))
	err = store.migrateLegacy(t.Context(), legacySettingsFile(t, volume), nil, receipt.Report{})
	require.ErrorContains(t, err, "migrate a legacy object from EXT02/legacy_volume")
}
