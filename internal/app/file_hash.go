package app

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
)

func NewFileHash() hash.Hash { return sha256.New() }

// VerifiedFileReader reworks file-replication-service e1f7f37 domain.VerifyReader.
// A source must reach a verified end before any downstream publication.
type VerifiedFileReader struct {
	reader   io.Reader
	digest   hash.Hash
	expected [32]byte
	size     int64
	total    int64
}

func NewVerifiedFileReader(reader io.Reader, expected [32]byte, size int64) *VerifiedFileReader {
	return &VerifiedFileReader{reader: reader, digest: NewFileHash(), expected: expected, size: size}
}

func (r *VerifiedFileReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		_, _ = r.digest.Write(p[:n])
		r.total += int64(n)
	}
	if r.total > r.size {
		return n, fmt.Errorf("file source exceeds declared size %d", r.size)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		var actual [32]byte
		copy(actual[:], r.digest.Sum(nil))
		if r.total != r.size || actual != r.expected {
			return n, errors.New("file source hash or size mismatch")
		}
	}
	return n, err
}
