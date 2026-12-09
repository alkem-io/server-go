package postgres

import (
	"context"

	"github.com/alkem-io/server-go/internal/app"
)

// CachedFileBlobs answers, for the blob names a file pod holds in its cache, each blob's content hash.
func (s *Store) CachedFileBlobs(ctx context.Context, names []string) ([]app.CachedFileBlob, error) {
	result := make([]app.CachedFileBlob, 0, len(names))
	const batchSize = 1000
	for offset := 0; offset < len(names); offset += batchSize {
		rows, err := unboundQueries(s.source).CachedFileBlobs(ctx, names[offset:min(offset+batchSize, len(names))])
		if err != nil {
			return nil, mapErr(err)
		}
		for _, row := range rows {
			blob := app.CachedFileBlob{Name: row.Name}
			copy(blob.Hash[:], row.ContentHash)
			result = append(result, blob)
		}
	}
	return result, nil
}
