package files

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha3"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// The legacy object codec, lifted from file-replication-service e1f7f37 internal/domain (restore.go decodeStream,
// decodeZstd, decodeRaw, copyVerify; transform.go decoder pool; hash.go): a legacy replica holds an object zstd-compressed
// or raw, the volume holds it raw, and either is the plaintext whose SHA3-256 is the legacy name. Both interpretations are
// bounded; only when both fail is the object corrupt.

// maxLegacyObjectBytes is the legacy restore cap: file-service's file.size is a 32-bit integer, so no legacy object
// exceeds ~2 GiB; 4 GiB keeps the decompression-bomb bound tight. A variable only so tests can lower it, as in legacy.
var maxLegacyObjectBytes int64 = 4 << 30

func maxLegacyCompressedBytes() int64 {
	return maxLegacyObjectBytes + maxLegacyObjectBytes>>6 + (1 << 20)
}

var (
	zstdMagic          = []byte{0x28, 0xB5, 0x2F, 0xFD}
	errTryRaw          = errors.New("not zstd after all")
	errLegacyMismatch  = errors.New("legacy object does not hash to its name")
	legacyDecoderPool  = sync.Pool{New: newLegacyDecoder}
	errLegacyOverLimit = errors.New("legacy object exceeds the restore cap")
)

func newLegacyDecoder() any {
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil { // a fixed valid option set: an error here is a build-time bug
		panic(fmt.Sprintf("zstd decoder: %v", err))
	}
	return decoder
}

// decodeLegacy writes the verified plaintext of the object named name to dst. A replica object may be zstd: a zstd-magic
// object that does not decode and verify is fetched again and read raw, after reset empties dst.
func decodeLegacy(ctx context.Context, fetch func() (io.ReadCloser, error), name string, dst io.Writer, reset func() error) error {
	body, err := fetch()
	if err != nil {
		return err
	}
	buffered := bufio.NewReaderSize(contextReader(ctx, body), 8<<10)
	magic, err := buffered.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) {
		_ = body.Close()
		return fmt.Errorf("peek magic: %w", err)
	}
	if !bytes.Equal(magic, zstdMagic) {
		defer func() { _ = body.Close() }()
		return decodeRaw(buffered, name, dst)
	}
	err = decodeZstd(buffered, name, dst)
	_ = body.Close()
	if !errors.Is(err, errTryRaw) {
		return err
	}
	if err := reset(); err != nil {
		return err
	}
	body, err = fetch()
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	return decodeRaw(contextReader(ctx, body), name, dst)
}

// copyLegacy copies a volume object as stored, bounded by the restore cap, and reports whether it hashes to its name.
func copyLegacy(ctx context.Context, fetch func() (io.ReadCloser, error), name string, dst io.Writer) (bool, error) {
	body, err := fetch()
	if err != nil {
		return false, err
	}
	defer func() { _ = body.Close() }()
	overLimit, err := copyVerify(dst, contextReader(ctx, body), name)
	switch {
	case overLimit:
		return false, errLegacyOverLimit
	case errors.Is(err, errLegacyMismatch):
		return false, nil
	}
	return err == nil, err
}

func decodeRaw(r io.Reader, name string, dst io.Writer) error {
	overLimit, err := copyVerify(dst, r, name)
	switch {
	case err != nil && !errors.Is(err, errLegacyMismatch):
		return fmt.Errorf("read: %w", err)
	case overLimit:
		return errLegacyOverLimit
	}
	return err
}

// decodeZstd answers errTryRaw for anything that is not a clean zstd stream of the named plaintext; a failed source read is
// a source error, never a reason to re-read the compressed bytes as raw.
func decodeZstd(r io.Reader, name string, dst io.Writer) error {
	tracked := &errTrackingReader{r: r}
	decoder := legacyDecoderPool.Get().(*zstd.Decoder)
	// A single-goroutine decoder reads nothing on Reset; header and source failures surface in the copy below.
	if err := decoder.Reset(io.LimitReader(tracked, maxLegacyCompressedBytes())); err != nil {
		return fmt.Errorf("zstd decoder: %w", err)
	}
	defer func() {
		_ = decoder.Reset(nil)
		legacyDecoderPool.Put(decoder)
	}()
	overLimit, err := copyVerify(dst, decoder, name)
	if tracked.err != nil && !errors.Is(tracked.err, io.EOF) {
		return fmt.Errorf("zstd source read: %w", tracked.err)
	}
	if overLimit || err != nil {
		return errTryRaw
	}
	return nil
}

func copyVerify(dst io.Writer, src io.Reader, name string) (overLimit bool, err error) {
	digest := sha3.New256()
	n, err := io.Copy(io.MultiWriter(dst, digest), io.LimitReader(src, maxLegacyObjectBytes+1))
	if err != nil {
		return false, err
	}
	if n > maxLegacyObjectBytes {
		return true, nil
	}
	if hex.EncodeToString(digest.Sum(nil)) != name {
		return false, errLegacyMismatch
	}
	return false, nil
}

type errTrackingReader struct {
	r   io.Reader
	err error
}

func (e *errTrackingReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil {
		e.err = err
	}
	return n, err
}

// contextReader makes a long read cancellable: a filesystem read ignores the context.
func contextReader(ctx context.Context, r io.Reader) io.Reader {
	return readerFunc(func(p []byte) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return r.Read(p)
	})
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
