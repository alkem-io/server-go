package files

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/app"
)

func StageSnapshotsCommand(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("stage-document-snapshots", flag.ContinueOnError)
	sourceFile := flags.String("source-dsn-file", "", "disposable legacy Core restore DSN file")
	fileStorage := flags.String("file-storage-config", "", "native file storage targets JSON")
	preparedFile := flags.String("pre-migrated-storage-config", "", "operator config for sealed native storage")
	output := flags.String("out-dir", "", "new private directory for the offline document preparer")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *sourceFile == "" || *fileStorage == "" || *preparedFile == "" || *output == "" || flags.NArg() != 0 {
		return errors.New("stage-document-snapshots requires source-dsn-file, file-storage-config, pre-migrated-storage-config and out-dir")
	}
	prepared, err := ReadPreparedStorage(*preparedFile, *fileStorage)
	if err != nil {
		return err
	}
	preparedCount, missingCount, _, err := prepared.stageSnapshots(ctx, *sourceFile, *output)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "document snapshots staged %d, confirmed missing %d\n", preparedCount, missingCount)
	return err
}

func readDocumentSnapshotKeys(ctx context.Context, sourceFile string) (map[string]bool, error) {
	source, err := openReadOnlyStorageDB(ctx, sourceFile)
	if err != nil {
		return nil, err
	}
	defer func() { _ = source.Close(context.WithoutCancel(ctx)) }()
	// Use the same content pointers the offline whiteboard and memo preparer reads.
	rows, err := source.Query(ctx, `SELECT DISTINCT f."externalID" FROM public.file f JOIN (
 SELECT "contentPointer" pointer FROM public.whiteboard UNION SELECT "contentPointer" FROM public.memo
 ) document ON f.id=CASE WHEN pg_input_is_valid(document.pointer,'uuid') THEN document.pointer::uuid END
 WHERE f."externalID" IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	needed := make(map[string]bool, len(keys))
	for _, key := range keys {
		if isLegacyStorageKey(key) {
			needed[key] = true
		}
	}
	return needed, nil
}

// stageSnapshots also returns the legacy keys the mapping confirms missing.
func (p *PreparedStorage) stageSnapshots(ctx context.Context, sourceFile, directory string) (int, int, map[string]bool, error) {
	needed, err := readDocumentSnapshotKeys(ctx, sourceFile)
	if err != nil {
		return 0, 0, nil, err
	}
	var snapshots []preparedEntry
	var missing int
	absent := map[string]bool{}
	if err := p.forEach(ctx, func(entry preparedEntry) error {
		if entry.blob.Name == "" {
			absent[entry.legacyName] = true
		}
		if needed[entry.legacyName] {
			delete(needed, entry.legacyName)
			if entry.blob.Name == "" {
				missing++
			} else {
				snapshots = append(snapshots, entry)
			}
		}
		return nil
	}); err != nil {
		return 0, 0, nil, err
	}
	if len(needed) != 0 {
		return 0, 0, nil, fmt.Errorf("pre-migrated mapping is missing %d document snapshot keys", len(needed))
	}
	store, err := openStorage(ctx, p.targets)
	if err != nil {
		return 0, 0, nil, err
	}
	if _, err := os.Lstat(directory); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			err = os.ErrExist
		}
		return 0, 0, nil, fmt.Errorf("stage document snapshots in %s: %w", directory, err)
	}
	temporary, err := os.MkdirTemp(filepath.Dir(directory), ".prepared-snapshots-")
	if err != nil {
		return 0, 0, nil, err
	}
	defer func() { _ = os.RemoveAll(temporary) }()
	for _, entry := range snapshots {
		if err := stageSnapshot(ctx, temporary, entry, store.stager); err != nil {
			return 0, 0, nil, err
		}
	}
	if err := os.Rename(temporary, directory); err != nil {
		return 0, 0, nil, err
	}
	return len(snapshots), missing, absent, nil
}

func stageSnapshot(ctx context.Context, directory string, entry preparedEntry, source app.BlobStorage) (err error) {
	reader, err := source.Open(ctx, entry.blob.Name)
	if err != nil {
		return fmt.Errorf("open prepared document snapshot %s: %w", entry.legacyName, err)
	}
	defer func() { err = errors.Join(err, reader.Close()) }()
	var digest [32]byte
	if _, err := hex.Decode(digest[:], []byte(entry.blob.Hash)); err != nil {
		return err
	}
	path := filepath.Join(directory, entry.legacyName)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // fresh private directory and validated legacy object name
	if err != nil {
		return err
	}
	_, err = io.Copy(file, app.NewVerifiedFileReader(contextReader(ctx, reader), digest, entry.blob.Size))
	if err = errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("verify prepared document snapshot %s: %w", entry.legacyName, err)
	}
	return nil
}
