package storage

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/alkem-io/server-go/internal/app"
)

// CacheLedger answers, for cached blob names, each blob's content hash (to verify a restored entry).
type CacheLedger interface {
	CachedFileBlobs(context.Context, []string) ([]app.CachedFileBlob, error)
}

type Cache struct {
	store   *Local
	limit   int64
	used    int64
	mu      sync.Mutex
	order   *list.List
	entries map[string]*list.Element
	fills   singleflight.Group
	policy  app.FileCachePolicy
	ledger  CacheLedger
}

// A cache entry is keyed by blob name for originals, or by level and blob name for variants.
type cacheEntry struct {
	name        string
	size        int64
	createdAt   time.Time
	unchangedAt []string // levels known to leave these original bytes unchanged
}

func NewCache(ctx context.Context, directory string, limit int64, policy app.FileCachePolicy, ledger CacheLedger) (*Cache, error) {
	store, err := NewLocal(ctx, directory)
	if err != nil {
		return nil, err
	}
	c := &Cache{policy: policy, ledger: ledger, store: store, limit: limit, order: list.New(), entries: make(map[string]*list.Element)}
	if err := c.restore(ctx, directory); err != nil {
		return nil, err
	}
	if err := c.Reconcile(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Cache) Open(ctx context.Context, blob app.Blob, sources []app.BlobStorage) (app.BlobReader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateBlobName(blob.Name); err != nil {
		return nil, err
	}
	if blob.Size > c.limit {
		return c.openStaged(ctx, blob, sources)
	}
	reader, err := c.cachedFill(ctx, blob.Name, func(ctx context.Context) error { return c.fill(ctx, blob, sources) })
	if err != nil || reader != nil {
		return reader, err
	}
	return c.openStaged(ctx, blob, sources)
}

func (c *Cache) cachedFill(ctx context.Context, key string, fill func(context.Context) error) (app.BlobReader, error) {
	if r, ok := c.cached(ctx, key); ok {
		return r, nil
	}
	result := c.fills.DoChan(key, func() (any, error) {
		fillContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), app.BlobObjectTimeout)
		defer cancel()
		if r, ok := c.cached(fillContext, key); ok {
			_ = r.Close()
			return nil, nil
		}
		return nil, fill(fillContext)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case completion := <-result:
		if completion.Err != nil {
			return nil, completion.Err
		}
	}
	reader, _ := c.cached(ctx, key)
	return reader, nil
}

func (c *Cache) location(key string) (*Local, string) {
	if level, name, variant := strings.Cut(key, "/"); variant {
		return &Local{directory: filepath.Join(c.store.directory, level)}, name
	}
	return c.store, key
}

func (c *Cache) OpenVariant(ctx context.Context, level string, blob app.Blob, sources []app.BlobStorage,
	downscale func(context.Context, io.Reader, io.Writer, app.ImageLevel) (bool, error),
) (app.BlobReader, bool, error) {
	if err := ValidateBlobName(blob.Name); err != nil {
		return nil, false, err
	}
	size, known := app.ImageSizeLevel(level)
	if !known || c.limit <= 0 {
		reader, err := c.Open(ctx, blob, sources)
		return reader, false, err
	}
	key := level + "/" + blob.Name
	reader, err := c.cachedFill(ctx, key, func(ctx context.Context) error {
		if c.originalFits(blob.Name, level) {
			return nil
		}
		source, err := c.Open(ctx, blob, sources)
		if err != nil {
			return err
		}
		defer func() { _ = source.Close() }()
		// a warm original is opened unchecked; the copy that is kept is made only from the stored hash and size
		unchanged, err := c.saveVariant(ctx, key, app.NewVerifiedFileReader(source, blob.Hash, blob.Size), size, downscale)
		if unchanged {
			c.keepOriginalFits(blob.Name, level)
		}
		return err
	})
	if err != nil || reader != nil {
		return reader, reader != nil, err
	}
	reader, err = c.Open(ctx, blob, sources)
	return reader, false, err
}

func (c *Cache) originalFits(name, level string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[name]
	return entry != nil && slices.Contains(entry.Value.(cacheEntry).unchangedAt, level)
}

func (c *Cache) keepOriginalFits(name, level string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry := c.entries[name]; entry != nil {
		original := entry.Value.(cacheEntry)
		if !slices.Contains(original.unchangedAt, level) {
			original.unchangedAt = append(original.unchangedAt, level)
			entry.Value = original
		}
	}
}

// saveVariant reports an unchanged original so a warm request can reuse that outcome. A source that is not the stored
// original (its rest is read after the downscale, which may stop early) keeps no copy and fails the read.
func (c *Cache) saveVariant(ctx context.Context, key string, source io.Reader, size app.ImageLevel,
	downscale func(context.Context, io.Reader, io.Writer, app.ImageLevel) (bool, error),
) (bool, error) {
	target, name := c.location(key)
	path := target.blobPath(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return false, nil
	}
	temp, err := os.CreateTemp(c.store.directory, stagePrefix+"*")
	if err != nil {
		return false, nil
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	scaled, err := downscale(ctx, source, temp, size)
	if _, verify := io.Copy(io.Discard, source); verify != nil {
		_ = temp.Close()
		return false, verify
	}
	info, statErr := temp.Stat()
	if closeErr := temp.Close(); err != nil || statErr != nil || closeErr != nil || info.Size() > c.limit {
		return false, nil
	}
	if !scaled {
		return true, nil
	}
	if err := os.Rename(temp.Name(), path); err == nil {
		_ = c.remember(ctx, key, info.Size())
	}
	return false, nil
}

func (c *Cache) cached(ctx context.Context, name string) (app.BlobReader, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[name]
	if !ok {
		return nil, false
	}
	if time.Since(entry.Value.(cacheEntry).createdAt) >= c.policy.MaxResidence {
		_ = c.evictLocked(ctx, name)
		return nil, false
	}
	target, blob := c.location(name)
	r, err := target.Open(ctx, blob)
	if err != nil {
		return nil, false
	}
	c.order.MoveToFront(entry)
	return r, true
}

func (c *Cache) fill(ctx context.Context, blob app.Blob, sources []app.BlobStorage) error {
	var failures []error
	for _, source := range sources {
		if err := c.fillFrom(ctx, source, blob); err != nil {
			failures = append(failures, err)
			continue
		}
		return c.remember(ctx, blob.Name, blob.Size)
	}
	return fmt.Errorf("populate file cache: %w", blobUnavailable(failures))
}

func (c *Cache) fillFrom(ctx context.Context, source app.BlobStorage, blob app.Blob) error {
	r, err := openSource(ctx, source, blob.Name)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	stage, err := c.store.Stage(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = stage.Discard() }()
	if _, err = io.Copy(stage, app.NewVerifiedFileReader(r, blob.Hash, blob.Size)); err != nil {
		return err
	}
	return c.store.Put(ctx, blob.Name, stage)
}

func (c *Cache) remember(ctx context.Context, name string, size int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[name]; ok {
		c.order.MoveToFront(entry)
		return nil
	}
	target, blob := c.location(name)
	info, err := os.Stat(target.blobPath(blob))
	if err != nil {
		return err
	}
	c.entries[name] = c.order.PushFront(cacheEntry{name: name, size: size, createdAt: info.ModTime()})
	c.used += size
	for c.used > c.limit {
		oldest := c.order.Back()
		entry := oldest.Value.(cacheEntry)
		if err := c.evictLocked(ctx, entry.name); err != nil {
			return err
		}
	}
	return nil
}

// openStaged serves a blob the cache does not keep: one source is streamed into a stage while its size and content hash
// are verified, and the reader serves that stage, removed on close. The source is never read twice.
func (c *Cache) openStaged(ctx context.Context, blob app.Blob, sources []app.BlobStorage) (app.BlobReader, error) {
	var failures []error
	for _, source := range sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r, err := c.stageFrom(ctx, source, blob)
		if err == nil {
			return r, nil
		}
		failures = append(failures, err)
	}
	return nil, blobUnavailable(failures)
}

func (c *Cache) stageFrom(ctx context.Context, source app.BlobStorage, blob app.Blob) (app.BlobReader, error) {
	r, err := openSource(ctx, source, blob.Name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	stage, err := c.store.Stage(ctx)
	if err != nil {
		return nil, err
	}
	if _, err = io.Copy(stage, app.NewVerifiedFileReader(r, blob.Hash, blob.Size)); err == nil {
		var staged app.BlobReader
		if staged, err = stage.Open(ctx); err == nil {
			return stagedReader{BlobReader: staged, stage: stage}, nil
		}
	}
	return nil, errors.Join(err, stage.Discard())
}

type stagedReader struct {
	app.BlobReader
	stage app.StagedBlob
}

func (r stagedReader) Close() error { return errors.Join(r.BlobReader.Close(), r.stage.Discard()) }

// absentSource is a source whose own Open reported the object absent; a local stage or cache error that merely wraps
// fs.ErrNotExist is not one.
type absentSource struct{ err error }

func (e absentSource) Error() string { return e.err.Error() }
func (e absentSource) Unwrap() error { return e.err }

func openSource(ctx context.Context, source app.BlobStorage, name string) (app.BlobReader, error) {
	r, err := source.Open(ctx, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, absentSource{err: err}
	}
	return r, err
}

// blobUnavailable is ErrBlobMissing only when sources were read and every one reported the object absent. A corrupt,
// unreachable or failing source, a local stage failure, or no present replica to read at all, is a storage failure:
// nothing proved absence.
func blobUnavailable(failures []error) error {
	if len(failures) == 0 {
		return errors.New("no present replica on an enabled storage target")
	}
	for _, err := range failures {
		var absent absentSource
		if !errors.As(err, &absent) {
			return errors.Join(failures...)
		}
	}
	return errors.Join(append(failures, app.ErrBlobMissing)...)
}

func (c *Cache) evictLocked(ctx context.Context, name string) error {
	entry, ok := c.entries[name]
	if !ok {
		return nil
	}
	target, blob := c.location(name)
	if err := target.Delete(ctx, blob); err != nil {
		return err
	}
	c.used -= entry.Value.(cacheEntry).size
	delete(c.entries, name)
	c.order.Remove(entry)
	return nil
}

// cacheReconcileBatch is the names one ledger lookup asks about (parity-targets E9), the ledger's batch size elsewhere
// (file.sql, file_staging.sql).
const cacheReconcileBatch = 1000

// cachedBlobs asks the ledger about the entries' names in batches; a pass with no names still asks once, so a ledger outage
// is reported on every pass.
func (c *Cache) cachedBlobs(ctx context.Context, names []string) ([]app.CachedFileBlob, error) {
	var blobs []app.CachedFileBlob
	for start := 0; ; start += cacheReconcileBatch {
		end := min(start+cacheReconcileBatch, len(names))
		found, err := c.ledger.CachedFileBlobs(ctx, names[start:end])
		if err != nil {
			return nil, err
		}
		blobs = append(blobs, found...)
		if end == len(names) {
			return blobs, nil
		}
	}
}

// Reconcile evicts entries past their residence, then every entry with no matching ledger row.
func (c *Cache) Reconcile(ctx context.Context) error {
	c.mu.Lock()
	names := make([]string, 0, len(c.entries))
	for name, entry := range c.entries {
		if time.Since(entry.Value.(cacheEntry).createdAt) >= c.policy.MaxResidence {
			if err := c.evictLocked(ctx, name); err != nil {
				c.mu.Unlock()
				return err
			}
		} else {
			names = append(names, name)
		}
	}
	c.mu.Unlock()
	objects := make([]string, 0, len(names))
	for _, key := range names {
		_, name := c.location(key)
		objects = append(objects, name)
	}
	blobs, err := c.cachedBlobs(ctx, objects)
	if err != nil {
		return err
	}
	live := make(map[string]bool, len(blobs))
	for _, blob := range blobs {
		live[blob.Name] = true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, name := range names {
		_, blob := c.location(name)
		if !live[blob] {
			if err := c.evictLocked(ctx, name); err != nil {
				return err
			}
		}
	}
	return nil
}

type restoredEntry struct {
	name string
	info os.FileInfo
}

// restore readmits entries left at their blob paths: each is verified against the content hash the ledger holds for its
// name. Aged, unknown and corrupt entries are evicted. Stages at the root are another writer's.
func (c *Cache) restore(ctx context.Context, directory string) error {
	found, err := c.restorable(ctx, directory)
	if err != nil || len(found) == 0 {
		return err
	}
	names := make([]string, 0, len(found))
	for _, entry := range found {
		_, name := c.location(entry.name)
		names = append(names, name)
	}
	blobs, err := c.cachedBlobs(ctx, names)
	if err != nil {
		return err
	}
	hashes := make(map[string][32]byte, len(blobs))
	for _, blob := range blobs {
		hashes[blob.Name] = blob.Hash
	}
	for _, entry := range found {
		target, name := c.location(entry.name)
		hash, known := hashes[name]
		if !known || target == c.store && target.verify(ctx, name, hash, entry.info.Size()) != nil {
			if err := target.Delete(ctx, name); err != nil {
				return err
			}
			continue
		}
		if err := c.remember(ctx, entry.name, entry.info.Size()); err != nil {
			return err
		}
	}
	return nil
}

// restorable lists the entries at their blob paths, removing those past their residence.
func (c *Cache) restorable(ctx context.Context, directory string) ([]restoredEntry, error) {
	var held []restoredEntry
	err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name := entry.Name()
		key := name
		relative, _ := filepath.Rel(directory, path)
		level, _, _ := strings.Cut(relative, string(filepath.Separator))
		if _, known := app.ImageSizeLevel(level); known {
			key = level + "/" + name
		}
		target, blob := c.location(key)
		if ValidateBlobName(blob) != nil || path != target.blobPath(blob) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		held = append(held, restoredEntry{name: key, info: info})
		return nil
	})
	if err != nil {
		return nil, err
	}
	found := held[:0]
	for _, entry := range held {
		if time.Since(entry.info.ModTime()) < c.policy.MaxResidence {
			found = append(found, entry)
		} else {
			target, name := c.location(entry.name)
			if err := target.Delete(ctx, name); err != nil {
				return nil, err
			}
		}
	}
	return found, nil
}
