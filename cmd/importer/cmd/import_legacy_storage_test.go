package main

import (
	"crypto/sha256"
	"crypto/sha3"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/testkit"
)

// legacyName is the name legacy gave an object: the lowercase hex SHA3-256 of its plaintext.
func legacyName(content []byte) string {
	digest := sha3.Sum256(content)
	return hex.EncodeToString(digest[:])
}

// legacyObject writes a normal legacy object to the legacy volume (flat <name>) and returns its name.
func (f *importFixture) legacyObject(t *testing.T, content []byte) string {
	t.Helper()
	name := legacyName(content)
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "blobs", name), content, 0o600))
	return name
}

// storedObject reads a blob from the fixture's destination target at its one path aa/bb/<name>.
func (f *importFixture) storedObject(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(f.dir, "targets", "fixture", filepath.FromSlash(storage.BlobPath(name)))) // #nosec G304 -- private fixture target and validated blob name.
	require.NoError(t, err)
	return body
}

// migratedBlob checks one migrated legacy object: its committed blob on the fixture target is named by the naming
// function, never by its legacy key, and holds exactly body at that name's path, while the legacy key's path stays empty
// (one naming scheme for every blob; the legacy key only locates the source bytes).
func (f *importFixture) migratedBlob(t *testing.T, legacyKey string, body []byte) string {
	t.Helper()
	digest := sha256.Sum256(body)
	var name string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT b.name FROM blob b JOIN blob_replica r USING(content_hash)
 WHERE b.content_hash=$1 AND b.committed AND r.target='fixture' AND r.state='present'`, digest[:]).Scan(&name))
	require.NotEqual(t, legacyKey, name, "a legacy key is a lookup locator, never a blob name")
	require.NoError(t, storage.ValidateBlobName(name))
	require.Equal(t, body, f.storedObject(t, name))
	require.NoFileExists(t, filepath.Join(f.dir, "targets", "fixture", filepath.FromSlash(storage.BlobPath(legacyKey))))
	return name
}

func writeReplicaObject(t *testing.T, replica, key string, body []byte) {
	t.Helper()
	path := filepath.Join(replica, filepath.FromSlash(key))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, body, 0o600))
}

func zstdCompress(t *testing.T, plaintext []byte) []byte {
	t.Helper()
	encoder, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	compressed := encoder.EncodeAll(plaintext, nil)
	require.NoError(t, encoder.Close())
	return compressed
}

// writeLegacyStorage replaces the fixture's legacy storage file; replicas must be non-nil (empty for none).
func (f *importFixture) writeLegacyStorage(t *testing.T, replicas []map[string]string, ledgerDSNFile string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"volume": filepath.Join(f.dir, "blobs"), "replicas": replicas, "ledger_dsn_file": ledgerDSNFile})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "legacy-storage.json"), raw, 0o600))
}

// legacyLedger creates a fresh legacy replica ledger with the legacy DDL, holding objects (name to size) and their stored
// statuses (name to targets), and returns its DSN file.
func (f *importFixture) legacyLedger(t *testing.T, objects map[string]int, stored map[string][]string) string {
	t.Helper()
	ledger := testkit.EmptyDatabase(t)
	ddl, err := os.ReadFile(filepath.Join(f.root, "cmd/file/replication/db/migrations/000001_ledger.up.sql")) // #nosec G304 -- repository root plus fixed tracked legacy DDL path.
	require.NoError(t, err)
	_, err = ledger.Exec(t.Context(), string(ddl))
	require.NoError(t, err)
	for name, size := range objects {
		_, err = ledger.Exec(t.Context(), `INSERT INTO file_backup_object("externalID",size) VALUES($1,$2)`, name, size)
		require.NoError(t, err)
	}
	for name, targets := range stored {
		for _, target := range targets {
			_, err = ledger.Exec(t.Context(), `INSERT INTO file_backup_target_status("externalID",target,state) VALUES($1,$2,'stored')`, name, target)
			require.NoError(t, err)
		}
	}
	path := filepath.Join(f.dir, "ledger.dsn")
	writeFixtureDSN(t, path, ledger)
	return path
}

func TestImporterCorrectsLegacySVGLabel(t *testing.T) {
	f := newImportFixture(t, "Article author")
	author := f.users[0].ID
	bucket := f.fileBucket(t, author)
	svg := []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg" width="12" height="6"><rect width="12" height="6"/></svg>`)
	key := f.legacyObject(t, svg)
	id := uuid.New()
	f.exec(t, `INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy",content_metadata)
 VALUES($1,1,$2,$3,'Article illustration','image/png',$4,$5,
 '{"format":"image/png","format_version":1,"_decodeFailed":true,"sourceFact":"retained"}')`, id, bucket, key, len(svg), author)
	article := "![](/api/private/rest/storage/document/" + id.String() + ")"
	f.textCallout(t, f.spaces[0], &author, "published", &article)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))

	var mime, metadata, name string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT mime,content_metadata::text,name FROM file WHERE id=$1`,
		id).Scan(&mime, &metadata, &name))
	require.Equal(t, "image/svg+xml", mime)
	require.JSONEq(t, `{"format":"image/svg+xml","format_version":1,"sourceFact":"retained"}`, metadata)
	require.Equal(t, "Article illustration", name)
	f.migratedBlob(t, key, svg)
}

// Legacy migration: an object the volume lacks is restored from a legacy replica only after
// its copy decodes (zstd here) and verifies against its SHA3 name.
func TestImporterLegacyReplicaCopiesVerifyBeforeMigrating(t *testing.T) {
	f := newImportFixture(t, "Legacy replica owner")
	user := f.users[0].ID
	bucket := f.fileBucket(t, user)
	plaintext := []byte("bytes only a legacy replica holds, stored zstd-compressed")
	restored := legacyName(plaintext)
	replica := filepath.Join(f.dir, "legacy-replica")
	writeReplicaObject(t, replica, storage.BlobPath(restored), zstdCompress(t, plaintext))
	ledger := f.legacyLedger(t, map[string]int{restored: len(plaintext)}, map[string][]string{restored: {"legacy-fs"}})
	f.writeLegacyStorage(t, []map[string]string{{"name": "legacy-fs", "kind": "fs", "endpoint": replica}}, ledger)
	restoredFile := uuid.New()
	f.exec(t, `INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy") VALUES
 ($1,1,$2,$3,'Restored','application/octet-stream',$4,$5)`, restoredFile, bucket, restored, len(plaintext), user)
	f.fileVisual(t, user, "avatar", "/api/files/"+restoredFile.String(), nil)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))

	var hash []byte
	var name string
	var size int64
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT f.content_hash,b.name,f.size FROM file f JOIN blob b USING(content_hash)
 JOIN blob_replica r USING(content_hash) WHERE f.id=$1 AND b.committed AND r.target='fixture' AND r.state='present'`, restoredFile).Scan(&hash, &name, &size))
	digest := sha256.Sum256(plaintext)
	require.Equal(t, digest[:], hash)
	require.Equal(t, name, f.migratedBlob(t, restored, plaintext), "the destination holds the verified plaintext, not the zstd copy")
	require.EqualValues(t, len(plaintext), size)
	report := f.report(t)
	require.Empty(t, report["EXT02/legacy_unverified"].SourceObjectKeys)
	require.Empty(t, report["EXT02/legacy_missing"].SourceObjectKeys)
	require.EqualValues(t, 1, report["EXT02/legacy_replica/legacy-fs"].Read)
	require.EqualValues(t, 1, report["EXT02/legacy_replica/legacy-fs"].Written)
	require.EqualValues(t, 1, report["EXT02/legacy_ledger"].Read)
	require.Zero(t, report["EXT02/legacy_ledger_stored_not_listed"].Read)
	require.EqualValues(t, 1, report["EXT02/legacy_blobs"].Written)
}

func TestImporterRejectsAnUnverifiableLegacyReplica(t *testing.T) {
	f := newImportFixture(t, "Legacy replica owner")
	owner := f.users[0].ID
	bucket := f.fileBucket(t, owner)
	missing := []byte("bytes the replica no longer holds")
	key := legacyName(missing)
	replica := filepath.Join(f.dir, "legacy-replica")
	writeReplicaObject(t, replica, storage.BlobPath(key), zstdCompress(t, []byte("not the bytes the name attests")))
	ledger := f.legacyLedger(t, map[string]int{key: len(missing)}, map[string][]string{key: {"legacy-fs"}})
	f.writeLegacyStorage(t, []map[string]string{{"name": "legacy-fs", "kind": "fs", "endpoint": replica}}, ledger)
	f.exec(t, `INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy") VALUES
 ($1,1,$2,$3,'Corrupt','application/octet-stream',$4,$5)`, uuid.New(), bucket, key, len(missing), owner)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.Error(t, err, string(output))
	require.Contains(t, string(output)+err.Error(), "legacy storage inventory has 1 listed objects without a verified copy")
	var users int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE entity_type='user'`).Scan(&users))
	require.Zero(t, users, "the incomplete migration rolls back")
}

// Every volume object is migrated as stored, whether or not a file record names it; an IPFS-CID leftover no
// record names is counted and ignored; a volume object whose bytes do not hash to its name is carried as stored
// and counted. The legacy storage file without replicas imports.
func TestImporterLegacyVolumeObjectsMigrateAsStored(t *testing.T) {
	f := newImportFixture(t, "Legacy volume owner")
	f.writeLegacyStorage(t, []map[string]string{}, "")
	user := f.users[0].ID
	bucket := f.fileBucket(t, user)
	named, unreferenced := []byte("a legacy object a file record names"), []byte("a legacy object no file record names")
	namedKey, unreferencedKey := f.legacyObject(t, named), f.legacyObject(t, unreferenced)
	mismatched, mismatchedKey := []byte("volume bytes that do not hash to their name"), legacyName([]byte("the bytes the name was minted for"))
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "blobs", mismatchedKey), mismatched, 0o600))
	const cid = "QmYwAPJzv5CZsnA625s3Xf2nemtYgPpHdWEz79ojWnPbdG"
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "blobs", cid), []byte("pre-SHA3 leftover"), 0o600))
	namedFile, mismatchedFile := uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy") VALUES
 ($1,1,$3,$4,'Named','application/octet-stream',$6,$7),($2,1,$3,$5,'Mismatched','application/octet-stream',$8,$7)`,
		namedFile, mismatchedFile, bucket, namedKey, mismatchedKey, len(named), user, len(mismatched))
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))

	var files int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE id IN ($1,$2)`, namedFile, mismatchedFile).Scan(&files))
	require.Zero(t, files, "unnamed files leave their migrated bytes without a file row")
	f.migratedBlob(t, namedKey, named)
	f.migratedBlob(t, mismatchedKey, mismatched)
	unreferencedDigest := sha256.Sum256(unreferenced)
	var kept bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT b.name<>$2 AND b.committed
 AND NOT EXISTS(SELECT FROM file f WHERE f.content_hash=b.content_hash)
 AND EXISTS(SELECT FROM blob_replica r WHERE r.content_hash=b.content_hash AND r.target='fixture' AND r.state='present')
 FROM blob b WHERE b.content_hash=$1`, unreferencedDigest[:], unreferencedKey).Scan(&kept))
	require.True(t, kept, "an object no record names is a committed blob without a file row")
	f.migratedBlob(t, unreferencedKey, unreferenced)
	leftover := sha256.Sum256([]byte("pre-SHA3 leftover"))
	var cidKept bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM blob WHERE content_hash=$1) OR (SELECT count(*) FROM blob)<>3`,
		leftover[:]).Scan(&cidKept))
	require.False(t, cidKept, "an IPFS-CID leftover is not migrated")
	report := f.report(t)
	require.EqualValues(t, 3, report["EXT02/legacy_volume"].Read)
	require.EqualValues(t, 3, report["EXT02/legacy_volume"].Written)
	require.EqualValues(t, 1, report["EXT02/legacy_cid_ignored"].Skipped)
	require.Zero(t, report["EXT02/legacy_cid_named"].Read)
	require.EqualValues(t, 1, report["EXT02/legacy_blobs_without_file_record"].Written)
	unused := report["FIL02/unused"]
	require.EqualValues(t, 2, unused.Read)
	require.EqualValues(t, 2, unused.Skipped)
	require.ElementsMatch(t, []uuid.UUID{namedFile, mismatchedFile}, unused.Refusals["no_admitted_owning_use_or_pointer"].IDs)
	require.Equal(t, []string{mismatchedKey}, report["EXT02/legacy_volume_name_mismatch"].SourceObjectKeys)
	require.EqualValues(t, 1, report["EXT02/legacy_volume_name_mismatch"].Written)
	require.EqualValues(t, 3, report["EXT02/legacy_blobs"].Written)
	require.Empty(t, report["EXT02/legacy_unverified"].SourceObjectKeys)
	require.Empty(t, report["EXT02/legacy_missing"].SourceObjectKeys)
}

// requireNothingCommitted asserts a failed run left no import: the parent batch rolled back, triggers re-enabled, no
// receipt written.
func (f *importFixture) requireNothingCommitted(t *testing.T) {
	t.Helper()
	var clean bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT NOT EXISTS(SELECT FROM entity WHERE id=$1)
 AND NOT EXISTS(SELECT FROM file) AND NOT EXISTS(SELECT FROM blob)
 AND NOT EXISTS(SELECT FROM pg_trigger WHERE NOT tgisinternal AND tgenabled='D')`, f.users[0].ID).Scan(&clean))
	require.True(t, clean, "a storage failure must roll back the parent batch and trigger changes")
	_, err := os.Stat(f.output)
	require.ErrorIs(t, err, os.ErrNotExist)
}

// An unreadable legacy storage file, an unreachable replica or a denied or incomplete inventory fails the run
// before anything commits.
func TestImporterLegacyStorageRefusalsRollBackParentWrites(t *testing.T) {
	name := legacyName([]byte("an object the inventory names"))
	for _, c := range []struct {
		failure string
		prepare func(t *testing.T, f *importFixture)
		want    string
	}{
		{"legacy-storage-file-missing", func(t *testing.T, f *importFixture) {
			require.NoError(t, os.Remove(filepath.Join(f.dir, "legacy-storage.json")))
		}, "legacy-storage.json: no such file or directory"},
		{"replica-endpoint-missing", func(t *testing.T, f *importFixture) {
			ledger := f.legacyLedger(t, nil, nil)
			f.writeLegacyStorage(t, []map[string]string{{"name": "legacy-fs", "kind": "fs", "endpoint": filepath.Join(f.dir, "absent")}}, ledger)
		}, `open legacy replica "legacy-fs"`},
		{"replicas-without-ledger", func(t *testing.T, f *importFixture) {
			f.writeLegacyStorage(t, []map[string]string{{"name": "legacy-fs", "kind": "fs", "endpoint": t.TempDir()}}, "")
		}, "a replica ledger DSN file is required exactly when replicas are listed"},
		{"ledger-names-unlisted-target", func(t *testing.T, f *importFixture) {
			ledger := f.legacyLedger(t, map[string]int{name: 1}, map[string][]string{name: {"retired-target"}})
			f.writeLegacyStorage(t, []map[string]string{{"name": "legacy-fs", "kind": "fs", "endpoint": t.TempDir()}}, ledger)
		}, `the legacy replica ledger names target "retired-target" that the legacy storage file does not list`},
		{"replica-object-outside-layout", func(t *testing.T, f *importFixture) {
			replica := t.TempDir()
			writeReplicaObject(t, replica, name, []byte("an object at a flat key, not at aa/bb/<name>"))
			f.writeLegacyStorage(t, []map[string]string{{"name": "legacy-fs", "kind": "fs", "endpoint": replica}}, f.legacyLedger(t, nil, nil))
		}, `legacy replica "legacy-fs" holds 1 objects outside the blob layout`},
		{"volume-entry-not-a-name", func(t *testing.T, f *importFixture) {
			require.NoError(t, os.WriteFile(filepath.Join(f.dir, "blobs", "fixture-media"), []byte("a non-hex key"), 0o600))
			require.NoError(t, os.Mkdir(filepath.Join(f.dir, "blobs", "_parked"), 0o700))
		}, "the legacy volume holds 2 entries that are neither blob names nor IPFS CIDs"},
	} {
		t.Run(c.failure, func(t *testing.T) {
			f := newImportFixture(t, "Failed legacy storage parent")
			c.prepare(t, f)
			f.bindDSNs(t)
			output, err := f.run(t)
			require.ErrorContains(t, err, c.want, "%s", output)
			require.NotContains(t, string(output), "import complete")
			f.requireNothingCommitted(t)
		})
	}
}
