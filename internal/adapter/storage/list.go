package storage

import (
	"context"
	"io/fs"
	"path"
	"path/filepath"
	"strings"

	"github.com/minio/minio-go/v7"
)

// Reserved legacy replica prefixes (file-replication-service e1f7f37 internal/fsutil manifestPrefix and preflightPrefix)
// and its in-progress temps hold no blob.
func reservedLegacyKey(key string) bool {
	return strings.HasPrefix(key, "_manifest/") || strings.HasPrefix(key, "_preflight/") || strings.HasSuffix(key, ".partial")
}

// blobNameAt is the name whose one path is key, or false for any other key.
func blobNameAt(key string) (string, bool) {
	name := path.Base(key)
	if ValidateBlobName(name) != nil || BlobPath(name) != key {
		return "", false
	}
	return name, true
}

// Names lists every blob name held at its one path under the target directory, for the importer's complete inventory.
// Stages and reserved legacy keys are skipped; every other object is counted as unexpected, never silently dropped.
func (s *Local) Names(ctx context.Context, visit func(string) error) (unexpected int, err error) {
	var files []string
	err = filepath.WalkDir(s.directory, func(file string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		files = append(files, file)
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return unexpected, err
		}
		key := filepath.ToSlash(strings.TrimPrefix(file, filepath.Clean(s.directory)+string(filepath.Separator)))
		if strings.HasPrefix(key, ".stage-") || reservedLegacyKey(key) {
			continue
		}
		name, ok := blobNameAt(key)
		if !ok {
			unexpected++
			continue
		}
		if err := visit(name); err != nil {
			return unexpected, err
		}
	}
	return unexpected, nil
}

// Names lists every blob name in the bucket; a denied or failed listing is an error, so an inventory is never partial.
func (s *S3) Names(ctx context.Context, visit func(string) error) (unexpected int, err error) {
	for object := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Recursive: true}) {
		if object.Err != nil {
			return unexpected, object.Err
		}
		if reservedLegacyKey(object.Key) {
			continue
		}
		name, ok := blobNameAt(object.Key)
		if !ok {
			unexpected++
			continue
		}
		if err := visit(name); err != nil {
			return unexpected, err
		}
	}
	return unexpected, ctx.Err()
}
