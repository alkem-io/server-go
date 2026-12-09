package files

import (
	"bytes"
	"context"
	"crypto/sha3"
	"encoding/hex"
	"errors"
	"io"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func legacyName(plain []byte) string {
	digest := sha3.Sum256(plain)
	return hex.EncodeToString(digest[:])
}

type legacyFetches struct {
	body  []byte
	count int
	fail  error
}

func (f *legacyFetches) fetch() (io.ReadCloser, error) {
	f.count++
	if f.fail != nil {
		return io.NopCloser(io.MultiReader(bytes.NewReader(f.body[:len(f.body)/2]), failingReader{f.fail})), nil
	}
	return io.NopCloser(bytes.NewReader(f.body)), nil
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

// TestDecodeLegacyReadsEveryLegacyReplicaCodec: a legacy replica copy is zstd or raw; either decodes only to the plaintext
// whose SHA3-256 is its name, a raw object that merely begins with the zstd magic is read again as raw, and a source read
// failure is never mistaken for corruption (file-replication-service e1f7f37 restore.go).
func TestDecodeLegacyReadsEveryLegacyReplicaCodec(t *testing.T) {
	ctx := context.Background()
	plain := bytes.Repeat([]byte("legacy replica plaintext "), 64)
	encoder, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	compressed := encoder.EncodeAll(plain, nil)
	magicPlain := append(append([]byte{}, zstdMagic...), []byte(" raw bytes that only look like zstd")...)
	for name, tc := range map[string]struct {
		stored, plain []byte
		fetches       int
	}{
		"raw":                 {plain, plain, 1},
		"zstd":                {compressed, plain, 1},
		"raw with zstd magic": {magicPlain, magicPlain, 2},
	} {
		t.Run(name, func(t *testing.T) {
			source := &legacyFetches{body: tc.stored}
			var out bytes.Buffer
			resets := 0
			require.NoError(t, decodeLegacy(ctx, source.fetch, legacyName(tc.plain), &out, func() error { resets++; out.Reset(); return nil }))
			require.Equal(t, tc.plain, out.Bytes())
			require.Equal(t, tc.fetches, source.count)
			require.Equal(t, tc.fetches-1, resets)
		})
	}

	var out bytes.Buffer
	reset := func() error { out.Reset(); return nil }
	err = decodeLegacy(ctx, (&legacyFetches{body: plain}).fetch, legacyName([]byte("other")), &out, reset)
	require.ErrorIs(t, err, errLegacyMismatch, "bytes that do not hash to the name are corrupt")
	err = decodeLegacy(ctx, (&legacyFetches{body: compressed}).fetch, legacyName([]byte("other")), &out, reset)
	require.ErrorIs(t, err, errLegacyMismatch, "neither the zstd nor the raw reading hashes to the name")

	broken := errors.New("connection reset")
	err = decodeLegacy(ctx, (&legacyFetches{body: compressed, fail: broken}).fetch, legacyName(plain), &out, reset)
	require.ErrorIs(t, err, broken)
	require.NotErrorIs(t, err, errLegacyMismatch, "a failed source read is not corruption")
}

// TestCopyLegacyCarriesVolumeBytesAsStored: the volume's bytes are copied as they are (legacy serves them); whether they
// hash to their legacy name is reported, not enforced.
func TestCopyLegacyCarriesVolumeBytesAsStored(t *testing.T) {
	ctx := context.Background()
	body := []byte("volume bytes")
	for name, tc := range map[string]struct {
		name    string
		matches bool
	}{"matching name": {legacyName(body), true}, "name of other bytes": {legacyName([]byte("other")), false}} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			matches, err := copyLegacy(ctx, (&legacyFetches{body: body}).fetch, tc.name, &out)
			require.NoError(t, err)
			require.Equal(t, tc.matches, matches)
			require.Equal(t, body, out.Bytes())
		})
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err := copyLegacy(canceled, (&legacyFetches{body: body}).fetch, legacyName(body), io.Discard)
	require.ErrorIs(t, err, context.Canceled)
}

// TestDecodeLegacyStopsOnEveryFailure: a source that cannot be opened, read, reset or re-read is a source error; bytes past
// the restore cap are refused on every path; a zstd header that does not parse falls back to the raw reading.
func TestDecodeLegacyStopsOnEveryFailure(t *testing.T) {
	ctx := context.Background()
	plain := []byte("plain legacy bytes")
	name := legacyName(plain)
	broken := errors.New("source unreachable")
	ignore := func() error { return nil }
	opened := func(body io.Reader) func() (io.ReadCloser, error) {
		return func() (io.ReadCloser, error) { return io.NopCloser(body), nil }
	}
	require.ErrorIs(t, decodeLegacy(ctx, func() (io.ReadCloser, error) { return nil, broken }, name, io.Discard, ignore), broken)
	require.ErrorIs(t, decodeLegacy(ctx, opened(failingReader{broken}), name, io.Discard, ignore), broken, "the codec peek")
	require.ErrorIs(t, decodeLegacy(ctx, opened(io.MultiReader(bytes.NewReader(plain[:8]), failingReader{broken})), name, io.Discard, ignore), broken,
		"a raw read")
	_, err := copyLegacy(ctx, func() (io.ReadCloser, error) { return nil, broken }, name, io.Discard)
	require.ErrorIs(t, err, broken)

	magicPlain := append(append([]byte{}, zstdMagic...), []byte(" not a frame")...)
	magicName := legacyName(magicPlain)
	require.ErrorIs(t, decodeLegacy(ctx, (&legacyFetches{body: magicPlain}).fetch, magicName, io.Discard, func() error { return broken }), broken,
		"the raw fallback cannot restart its stage")
	fetches := 0
	refetch := func() (io.ReadCloser, error) {
		if fetches++; fetches > 1 {
			return nil, broken
		}
		return io.NopCloser(bytes.NewReader(magicPlain)), nil
	}
	require.ErrorIs(t, decodeLegacy(ctx, refetch, magicName, io.Discard, ignore), broken, "the raw fallback cannot re-read")
	require.ErrorIs(t, decodeLegacy(ctx, opened(io.MultiReader(bytes.NewReader(zstdMagic), failingReader{broken})), name, io.Discard, ignore), broken,
		"a source failing inside the zstd header")

	previous := maxLegacyObjectBytes
	maxLegacyObjectBytes = int64(len(plain) - 1)
	t.Cleanup(func() { maxLegacyObjectBytes = previous })
	require.ErrorIs(t, decodeLegacy(ctx, (&legacyFetches{body: plain}).fetch, name, io.Discard, ignore), errLegacyOverLimit)
	_, err = copyLegacy(ctx, (&legacyFetches{body: plain}).fetch, name, io.Discard)
	require.ErrorIs(t, err, errLegacyOverLimit, "a volume object past the cap is not carried")
}
