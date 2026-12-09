package storage

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"path"
	"time"
)

// A blob name is storage identity and the content hash is content identity: every location (put, read, cache,
// replication, purge, cache erasure, migration) derives only from the name, and the content hash only verifies bytes, so
// either can be replaced alone.

const blobNameLength = 64

// ValidateBlobName is file-replication-service e1f7f37 internal/fsutil.ValidateContentHash: a name is exactly 64
// lowercase hex characters (the legacy SHA3-256 names and the native SHA-256 names), so no name becomes a traversing path.
func ValidateBlobName(name string) error {
	if len(name) != blobNameLength {
		return fmt.Errorf("invalid blob name: %d chars, want %d lowercase-hex", len(name), blobNameLength)
	}
	for i := 0; i < len(name); i++ {
		if c := name[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("invalid blob name: byte %d is not lowercase hex", i)
		}
	}
	return nil
}

// BlobPath is file-replication-service e1f7f37 internal/fsutil.ShardKey, the one path function: <name[0:2]>/<name[2:4]>/<name>
// on every target and in the cache. It is computed, never stored, and takes only a validated name.
func BlobPath(name string) string { return path.Join(name[0:2], name[2:4], name) }

// newBlobNamer is the naming function for bytes written natively: today the lowercase hex SHA-256 of the stored bytes,
// computed by its own hasher and never copied from the content hash.
func newBlobNamer() hash.Hash { return sha256.New() }

func blobName(namer hash.Hash) string { return hex.EncodeToString(namer.Sum(nil)) }

// preflightPrefix is file-replication-service e1f7f37 fsutil's reserved probe prefix: no blob name starts with it, so a
// probe can never collide with a blob.
const preflightPrefix = "_preflight"

// preflightKey is file-replication-service e1f7f37 fsutil.PreflightKey: unique per probe.
func preflightKey() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return path.Join(preflightPrefix, fmt.Sprintf("%d-%s", time.Now().UTC().UnixNano(), hex.EncodeToString(b[:])))
}
