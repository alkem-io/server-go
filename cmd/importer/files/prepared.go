package files

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
)

// COPY text has a fixed order, LF line endings and a single spelling for nulls and booleans. All valid fields have no escapes.
const preparedMappingSQL = `COPY (SELECT legacy_key,status,encode(sha256,'hex'),size_bytes,is_svg,legacy_sha3_matches
 FROM file_migration.name_map ORDER BY legacy_key COLLATE "C") TO STDOUT WITH (FORMAT text)`

const copyNull = `\N`

// captureLabel is the name assigned to a legacy database capture.
type captureLabel string

type preparedConfig struct {
	ManifestFile   string       `json:"manifest_file"`
	MappingDSNFile string       `json:"mapping_dsn_file"`
	CaptureLabel   captureLabel `json:"capture_id"`
	LegacyOrigins  []string     `json:"legacy_origins"`
}

type preparedManifest struct {
	Version       int                     `json:"version"`
	CaptureLabel  captureLabel            `json:"capture_id"`
	MappingSHA256 string                  `json:"mapping_sha256"`
	Targets       []app.FileStorageTarget `json:"targets"`
	Ready         *int64                  `json:"ready"`
	Missing       *int64                  `json:"missing"`
}

func (m preparedManifest) validate(expected captureLabel) error {
	if m.Version != 1 || m.CaptureLabel != expected {
		return errors.New("unsupported pre-migrated storage manifest version or capture mismatch")
	}
	if storage.ValidateBlobName(m.MappingSHA256) != nil || m.Ready == nil || m.Missing == nil || *m.Ready < 0 || *m.Missing < 0 {
		return errors.New("invalid pre-migrated storage manifest digest or counts")
	}
	return nil
}

type PreparedStorage struct {
	config   preparedConfig
	manifest preparedManifest
	targets  []app.FileStorageTarget
}

func readStorageTargets(path string) ([]app.FileStorageTarget, error) {
	var targets []app.FileStorageTarget
	err := readStorageJSON(path, &targets)
	return targets, err
}

func readStorageJSON(path string, value any) error {
	raw, err := os.ReadFile(path) //nolint:gosec // offline operator configuration
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, value)
}

func ReadPreparedStorage(path, storagePath string) (*PreparedStorage, error) {
	p := &PreparedStorage{}
	if err := readStorageJSON(path, &p.config); err != nil {
		return nil, fmt.Errorf("pre-migrated storage config: %w", err)
	}
	if p.config.ManifestFile == "" || p.config.MappingDSNFile == "" || p.config.CaptureLabel == "" {
		return nil, errors.New("pre-migrated storage requires manifest_file, mapping_dsn_file and capture_id")
	}
	if err := readStorageJSON(configFile(path, p.config.ManifestFile), &p.manifest); err != nil {
		return nil, fmt.Errorf("pre-migrated storage manifest: %w", err)
	}
	p.config.MappingDSNFile = configFile(path, p.config.MappingDSNFile)
	if err := p.manifest.validate(p.config.CaptureLabel); err != nil {
		return nil, err
	}
	targets, err := readStorageTargets(storagePath)
	if err != nil {
		return nil, err
	}
	ordered := slices.Clone(targets)
	byName := func(a, b app.FileStorageTarget) int { return strings.Compare(a.Name, b.Name) }
	slices.SortFunc(ordered, byName)
	slices.SortFunc(p.manifest.Targets, byName)
	if len(ordered) == 0 || !slices.Equal(ordered, p.manifest.Targets) {
		return nil, errors.New("pre-migrated storage manifest targets differ from the configured targets")
	}
	p.targets = targets
	return p, nil
}

func configFile(configPath, value string) string {
	if filepath.IsAbs(value) {
		return value
	}
	return filepath.Join(filepath.Dir(configPath), value)
}

// A ready row carries optional observations about the legacy name. A missing row has no blob.
type preparedEntry struct {
	legacyName string
	cid        bool
	mismatch   bool
	blob       storedBlob
}

func parsePreparedEntry(line string) (preparedEntry, error) {
	fields := strings.Split(line, "\t")
	if len(fields) != 6 {
		return preparedEntry{}, errors.New("invalid pre-migrated mapping row")
	}
	entry := preparedEntry{legacyName: fields[0], cid: legacyCID.MatchString(fields[0])}
	if !entry.cid && storage.ValidateBlobName(entry.legacyName) != nil {
		return preparedEntry{}, errors.New("invalid legacy name in the pre-migrated mapping")
	}
	if fields[1] == "missing" && slices.Equal(fields[2:], []string{copyNull, copyNull, copyNull, copyNull}) {
		return entry, nil
	}
	size, err := strconv.ParseInt(fields[3], 10, 64)
	if fields[1] != "ready" || storage.ValidateBlobName(fields[2]) != nil || err != nil || size < 0 ||
		!slices.Contains([]string{"t", "f"}, fields[4]) {
		return preparedEntry{}, fmt.Errorf("invalid pre-migrated mapping for %s", entry.legacyName)
	}
	if !validPreparedVerification(entry.cid, fields[5]) {
		return preparedEntry{}, fmt.Errorf("invalid legacy SHA3 verification in the mapping for %s", entry.legacyName)
	}
	entry.mismatch = fields[5] == "f"
	entry.blob = storedBlob{Hash: fields[2], Name: fields[2], Size: size, svg: fields[4] == "t"}
	return entry, nil
}

func validPreparedVerification(cid bool, matches string) bool {
	if cid {
		return matches == copyNull
	}
	return matches == "t" || matches == "f"
}

func isLegacyStorageKey(key string) bool {
	return storage.ValidateBlobName(key) == nil || legacyCID.MatchString(key)
}

func openReadOnlyStorageDB(ctx context.Context, dsnFile string) (*pgx.Conn, error) {
	dsn, err := os.ReadFile(dsnFile) //nolint:gosec // offline operator supplies the DSN file
	if err != nil {
		return nil, err
	}
	config, err := pgx.ParseConfig(strings.TrimSpace(string(dsn)))
	if err != nil {
		return nil, errors.New("invalid database DSN file")
	}
	config.RuntimeParams["default_transaction_read_only"] = "on"
	return pgx.ConnectConfig(ctx, config)
}

// forEach verifies the manifest against the rows actually read in one PostgreSQL COPY snapshot.
func (p *PreparedStorage) forEach(ctx context.Context, visit func(preparedEntry) error) error {
	conn, err := openReadOnlyStorageDB(ctx, p.config.MappingDSNFile)
	if err != nil {
		return fmt.Errorf("connect to pre-migrated mapping database: %w", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := conn.PgConn().CopyTo(ctx, writer, preparedMappingSQL)
		_ = writer.CloseWithError(err)
	}()
	defer func() { _ = reader.Close(); <-done }()

	digest := sha256.New()
	scanner := bufio.NewScanner(io.TeeReader(reader, digest))
	var ready, missing int64
	var previous string
	for scanner.Scan() {
		entry, err := parsePreparedEntry(scanner.Text())
		if err != nil {
			return err
		}
		if entry.legacyName <= previous {
			return fmt.Errorf("duplicate or unordered pre-migrated source key %s", entry.legacyName)
		}
		previous = entry.legacyName
		if entry.blob.Name == "" {
			missing++
		} else {
			ready++
		}
		if err := visit(entry); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read pre-migrated mapping: %w", err)
	}
	if hex.EncodeToString(digest.Sum(nil)) != p.manifest.MappingSHA256 || ready != *p.manifest.Ready || missing != *p.manifest.Missing {
		return errors.New("pre-migrated mapping digest or counts differ from the manifest")
	}
	return nil
}

func (s *importStorage) adoptPrepared(ctx context.Context, prepared *PreparedStorage, recordKeys map[string]bool, counts receipt.Report) error {
	var missing, mismatched []string
	var written, withoutFile, namedCIDs, ignoredCIDs int64
	err := prepared.forEach(ctx, func(entry preparedEntry) error {
		key := entry.legacyName
		if entry.cid && entry.blob.Name != "" && !recordKeys[key] {
			ignoredCIDs++
			return nil
		}
		if entry.blob.Name == "" {
			missing = append(missing, key)
			delete(recordKeys, key)
			return nil
		}
		if entry.mismatch {
			mismatched = append(mismatched, key)
		}
		written++
		if entry.cid {
			namedCIDs++
			withoutFile++
		} else if !recordKeys[key] {
			withoutFile++
		}
		if previous, exists := s.blobs[entry.blob.Hash]; exists && previous != entry.blob {
			return fmt.Errorf("inconsistent pre-migrated metadata for blob %s", entry.blob.Name)
		}
		s.blobs[entry.blob.Hash], s.legacy[key] = entry.blob, entry.blob.Hash
		delete(recordKeys, key)
		return nil
	})
	if err != nil {
		return err
	}
	var uncovered int
	for key := range recordKeys {
		if isLegacyStorageKey(key) {
			uncovered++
		}
	}
	if uncovered > 0 {
		return fmt.Errorf("pre-migrated mapping is missing %d legacy file keys", uncovered)
	}
	counts["EXT02/legacy_blobs"] = receipt.Count{Read: written + int64(len(missing)), Written: written}
	counts["EXT02/legacy_blobs_without_file_record"] = receipt.Count{Written: withoutFile}
	counts["EXT02/legacy_missing"] = receipt.Count{Read: int64(len(missing)), Skipped: int64(len(missing)), SourceObjectKeys: missing}
	counts["EXT02/legacy_volume_name_mismatch"] = receipt.Count{Read: int64(len(mismatched)), Written: int64(len(mismatched)), SourceObjectKeys: mismatched}
	counts["EXT02/legacy_cid_named"] = receipt.Count{Read: namedCIDs, Written: namedCIDs}
	counts["EXT02/legacy_cid_ignored"] = receipt.Count{Read: ignoredCIDs, Skipped: ignoredCIDs}
	counts["EXT02/pre_migrated_unique_blobs"] = receipt.Count{Written: int64(len(s.blobs))}
	return nil
}
