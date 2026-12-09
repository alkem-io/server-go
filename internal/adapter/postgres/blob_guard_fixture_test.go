package postgres

import (
	"crypto/sha256"
	"encoding/hex"
)

// BlobNameForTest is a valid blob name that is never the hex content hash of fixture bytes, so no fixture relies on
// name == hex(content hash).
func BlobNameForTest(label string) string {
	sum := sha256.Sum256([]byte("blob-name:" + label))
	return hex.EncodeToString(sum[:])
}
