package files

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/gabriel-vasile/mimetype"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

// The legacy storage migration: a
// complete inventory of the legacy volume, every legacy replica and the legacy replica ledger, reconciled with the legacy
// file records; every object becomes a committed blob, named by the one naming function like every blob
// and written to aa/bb/<name> on every destination target, whether or not a file record names it;
// its legacy key stays only a lookup locator. A denied or incomplete inventory fails the run.
//
// The volume is what legacy serves, so its bytes are carried as stored: the legacy name only locates them and a
// name that does not hash to them is counted, not refused. A replica copy is used only when the volume lacks the object,
// and only after it decodes and verifies against its SHA3 name, which is how legacy tells its zstd from raw copies.

type legacySettings struct {
	Volume        string          `json:"volume"`
	Replicas      []legacyReplica `json:"replicas"`
	LedgerDSNFile string          `json:"ledger_dsn_file"`
	LegacyOrigins []string        `json:"legacy_origins"`
}

type legacyReplica struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Endpoint string `json:"endpoint"`
	Bucket   string `json:"bucket"`
}

// legacySource is one place legacy bytes are read from: the volume (raw, flat <name>) or a replica (zstd or raw, at the
// one path aa/bb/<name>, which the legacy replication service already used).
type legacySource struct {
	area   string
	volume bool
	listed map[string]bool
	fetch  func(context.Context, string) (io.ReadCloser, error)
}

// legacyCID is an IPFS CIDv0 name: the volume's pre-SHA3 leftovers.
var legacyCID = regexp.MustCompile(`^Qm[1-9A-HJ-NP-Za-km-z]{44}$`)

func readLegacySettings(path string) (legacySettings, error) {
	var settings legacySettings
	raw, err := os.ReadFile(path) //nolint:gosec // offline operator configuration
	if err != nil {
		return settings, err
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&settings); err != nil {
		return settings, fmt.Errorf("legacy storage file: %w", err)
	}
	if settings.Replicas == nil {
		return settings, errors.New("legacy storage file: replicas must be listed, empty for a run without replicas")
	}
	if !filepath.IsAbs(settings.Volume) {
		return settings, errors.New("legacy storage file: the volume must be an absolute directory")
	}
	if (len(settings.Replicas) == 0) != (settings.LedgerDSNFile == "") {
		return settings, errors.New("legacy storage file: a replica ledger DSN file is required exactly when replicas are listed")
	}
	return settings, nil
}

// migrateLegacy runs the migration before any file row is built; records then find their blob by their legacy key.
func (s *importStorage) migrateLegacy(ctx context.Context, settingsPath string, recordKeys map[string]bool, counts receipt.Report) error {
	settings, err := readLegacySettings(settingsPath)
	if err != nil {
		return err
	}
	sources, cids, err := openLegacySources(ctx, settings, counts)
	if err != nil {
		return err
	}
	inventory := map[string]bool{}
	for _, source := range sources {
		for name := range source.listed {
			inventory[name] = true
		}
	}
	if err := readLegacyLedger(ctx, settings, sources, inventory, counts); err != nil {
		return err
	}
	for name := range recordKeys {
		if storage.ValidateBlobName(name) == nil {
			inventory[name] = true
		}
	}
	// A CID-named volume object a legacy record names is migrated like any other (its record is skipped, so
	// it becomes a blob without a file row); one no record names is ignored and counted.
	named := map[string]bool{}
	for _, cid := range cids {
		if recordKeys[cid] {
			named[cid], inventory[cid], sources[0].listed[cid] = true, true, true
		}
	}
	volume := counts["EXT02/legacy_volume"] // an admitted CID is a volume object read like the others
	volume.Read += int64(len(named))
	counts["EXT02/legacy_volume"] = volume
	ignored := len(cids) - len(named)
	counts["EXT02/legacy_cid_ignored"] = receipt.Count{Read: int64(ignored), Skipped: int64(ignored)}
	return s.migrateInventory(ctx, slices.Sorted(maps.Keys(inventory)), sources, recordKeys, named, counts)
}

func (s *importStorage) migrateInventory(ctx context.Context, names []string, sources []legacySource, recordKeys, cids map[string]bool, counts receipt.Report) error {
	var unverified, missing, mismatched []string
	withRecord, withoutRecord, cidsMigrated := 0, 0, 0
	for _, name := range names {
		listed, migrated, matches, err := s.migrateKey(ctx, name, sources, counts)
		if err != nil {
			return err
		}
		if migrated && !matches && !cids[name] {
			mismatched = append(mismatched, name)
		}
		switch {
		case migrated && cids[name]:
			cidsMigrated++
			withoutRecord++
		case migrated && recordKeys[name]:
			withRecord++
		case migrated:
			withoutRecord++
		case listed:
			unverified = append(unverified, name)
		default:
			missing = append(missing, name)
		}
	}
	counts["EXT02/legacy_blobs"] = receipt.Count{Read: int64(len(names)), Written: int64(withRecord + withoutRecord)}
	counts["EXT02/legacy_blobs_without_file_record"] = receipt.Count{Written: int64(withoutRecord)}
	counts["EXT02/legacy_unverified"] = receipt.Count{Read: int64(len(unverified)), Skipped: int64(len(unverified)), SourceObjectKeys: unverified}
	counts["EXT02/legacy_missing"] = receipt.Count{Read: int64(len(missing)), Skipped: int64(len(missing)), SourceObjectKeys: missing}
	counts["EXT02/legacy_volume_name_mismatch"] = receipt.Count{Read: int64(len(mismatched)), Written: int64(len(mismatched)), SourceObjectKeys: mismatched}
	counts["EXT02/legacy_cid_named"] = receipt.Count{Read: int64(len(cids)), Written: int64(cidsMigrated)}
	// A complete inventory needs a usable copy of every listed key.
	if len(unverified) > 0 {
		return fmt.Errorf("legacy storage inventory has %d listed objects without a verified copy", len(unverified))
	}
	return nil
}

// migrateKey migrates one legacy key from the first source holding a usable copy (the volume first); listed reports whether
// any source lists the key, matches whether the migrated bytes hash to it.
func (s *importStorage) migrateKey(ctx context.Context, key string, sources []legacySource, counts receipt.Report) (listed, migrated, matches bool, err error) {
	for _, source := range sources {
		if !source.listed[key] {
			continue
		}
		listed = true
		hashes, failure := s.migrateObject(ctx, source, key)
		if failure == nil {
			count := counts[source.area]
			count.Written++
			counts[source.area] = count
			return true, true, hashes, nil
		}
		if !errors.Is(failure, errLegacyMismatch) && !errors.Is(failure, errLegacyOverLimit) {
			return true, false, false, fmt.Errorf("migrate a legacy object from %s: %w", source.area, failure)
		}
	}
	return listed, false, false, nil
}

// migrateObject stages one legacy object (the volume's bytes as stored; a replica's verified plaintext) and commits it as
// a blob named by the naming function; its legacy key only locates it. matches reports whether the bytes hash to the key.
func (s *importStorage) migrateObject(ctx context.Context, source legacySource, name string) (matches bool, err error) {
	stage, err := s.stager.Stage(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = stage.Discard() }()
	// Match the upload MIME probe. Only the bytes that reach the committed stage count, including after a replica retry.
	var prefix [3072]byte
	var prefixSize int
	// A zstd-magic object read raw restarts in a fresh stage (decodeLegacy's reset).
	reset := func() error {
		if err := stage.Discard(); err != nil {
			return err
		}
		stage, err = s.stager.Stage(ctx)
		prefixSize = 0
		return err
	}
	write := writerFunc(func(p []byte) (int, error) {
		prefixSize += copy(prefix[prefixSize:], p)
		return stage.Write(p)
	})
	fetch := func() (io.ReadCloser, error) { return source.fetch(ctx, name) }
	matches = true
	if source.volume {
		matches, err = copyLegacy(ctx, fetch, name, write)
	} else {
		err = decodeLegacy(ctx, fetch, name, write, reset)
	}
	if err != nil {
		return false, err
	}
	blob, err := s.store(ctx, stage)
	if err != nil {
		return false, err
	}
	if !blob.svg && mimetype.Detect(prefix[:prefixSize]).Is(svgMIME) {
		blob.svg = true
		s.blobs[blob.Hash] = blob
	}
	s.legacy[name] = blob.Hash
	return matches, nil
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

// legacyStore is a legacy replica: its complete listing and its reads at the one path.
type legacyStore interface {
	Names(context.Context, func(string) error) (int, error)
	Open(context.Context, string) (app.BlobReader, error)
}

func openLegacySources(ctx context.Context, settings legacySettings, counts receipt.Report) ([]legacySource, []string, error) {
	volume, cids, err := listLegacyVolume(settings.Volume)
	if err != nil {
		return nil, nil, err
	}
	counts["EXT02/legacy_volume"] = receipt.Count{Read: int64(len(volume))}
	sources := []legacySource{{area: "EXT02/legacy_volume", volume: true, listed: volume, fetch: func(_ context.Context, name string) (io.ReadCloser, error) {
		return os.Open(filepath.Join(settings.Volume, name)) //nolint:gosec // a validated blob name under the configured volume
	}}}
	credentials, err := config.LoadFileStorageCredentials()
	if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	for _, replica := range settings.Replicas {
		if replica.Name == "" || seen[replica.Name] {
			return nil, nil, errors.New("legacy replica names must be nonempty and unique")
		}
		seen[replica.Name] = true
		var store legacyStore
		switch replica.Kind {
		case "fs":
			store, err = storage.OpenLocal(ctx, replica.Endpoint)
		case "s3":
			store, err = storage.NewS3Source(ctx, replica.Endpoint, replica.Bucket, credentials[replica.Name])
		default:
			err = errors.New("unsupported storage adapter")
		}
		if err != nil {
			return nil, nil, fmt.Errorf("open legacy replica %q: %w", replica.Name, err)
		}
		listed := map[string]bool{}
		unexpected, err := store.Names(ctx, func(name string) error {
			listed[name] = true
			return nil
		})
		if err != nil {
			return nil, nil, fmt.Errorf("list legacy replica %q: %w", replica.Name, err)
		}
		if unexpected > 0 {
			return nil, nil, fmt.Errorf("legacy replica %q holds %d objects outside the blob layout", replica.Name, unexpected)
		}
		area := "EXT02/legacy_replica/" + replica.Name
		counts[area] = receipt.Count{Read: int64(len(listed))}
		sources = append(sources, legacySource{area: area, listed: listed, fetch: func(ctx context.Context, name string) (io.ReadCloser, error) {
			return store.Open(ctx, name)
		}})
	}
	return sources, cids, nil
}

// listLegacyVolume lists the flat legacy volume: SHA3 names, and IPFS-CID leftovers; anything else fails the inventory.
func listLegacyVolume(volume string) (map[string]bool, []string, error) {
	entries, err := os.ReadDir(volume)
	if err != nil {
		return nil, nil, fmt.Errorf("list the legacy volume: %w", err)
	}
	names, cids, unexpected := map[string]bool{}, []string{}, 0
	for _, entry := range entries {
		switch {
		case !entry.Type().IsRegular():
			unexpected++
		case storage.ValidateBlobName(entry.Name()) == nil:
			names[entry.Name()] = true
		case legacyCID.MatchString(entry.Name()):
			cids = append(cids, entry.Name())
		default:
			unexpected++
		}
	}
	if unexpected > 0 {
		return nil, nil, fmt.Errorf("the legacy volume holds %d entries that are neither blob names nor IPFS CIDs", unexpected)
	}
	return names, cids, nil
}

// readLegacyLedger adds the replica ledger's objects to the inventory: an object the ledger records but no listing holds
// is counted missing; a ledger target the legacy storage file does not list leaves the inventory incomplete.
func readLegacyLedger(ctx context.Context, settings legacySettings, sources []legacySource, inventory map[string]bool, counts receipt.Report) error {
	if settings.LedgerDSNFile == "" {
		return nil
	}
	dsn, err := os.ReadFile(settings.LedgerDSNFile) //nolint:gosec // offline operator configuration
	if err != nil {
		return err
	}
	connection, err := pgx.Connect(ctx, strings.TrimSpace(string(dsn)))
	if err != nil {
		return fmt.Errorf("connect the legacy replica ledger: %w", err)
	}
	defer func() { _ = connection.Close(context.WithoutCancel(ctx)) }()
	rows, err := connection.Query(ctx, `SELECT o."externalID",s.target FROM file_backup_object o
 LEFT JOIN file_backup_target_status s ON s."externalID"=o."externalID" AND s.state='stored'`)
	if err != nil {
		return fmt.Errorf("read the legacy replica ledger: %w", err)
	}
	listed := map[string]map[string]bool{}
	for _, source := range sources {
		listed[strings.TrimPrefix(source.area, "EXT02/legacy_replica/")] = source.listed
	}
	objects, unlisted := map[string]bool{}, 0
	for rows.Next() {
		var name string
		var target *string
		if err := rows.Scan(&name, &target); err != nil {
			return err
		}
		if storage.ValidateBlobName(name) != nil {
			return errors.New("the legacy replica ledger names an object outside the blob layout")
		}
		objects[name], inventory[name] = true, true
		if target == nil {
			continue
		}
		held, known := listed[*target]
		if !known {
			return fmt.Errorf("the legacy replica ledger names target %q that the legacy storage file does not list", *target)
		}
		if !held[name] {
			unlisted++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	counts["EXT02/legacy_ledger"] = receipt.Count{Read: int64(len(objects))}
	counts["EXT02/legacy_ledger_stored_not_listed"] = receipt.Count{Read: int64(unlisted)}
	return nil
}
