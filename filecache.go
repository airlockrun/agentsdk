package agentsdk

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"time"
)

// FileCacheConfig limits one Agent's private temporary files. Zero fields use
// the documented defaults. Negative values panic at Agent construction.
type FileCacheConfig struct {
	noUnkeyedLiterals

	MaxBytes   int64         // hard limit including incomplete files; default 2 GiB
	MaxEntries int           // hard limit including incomplete files; default 128
	TTL        time.Duration // idle lifetime; default 30 minutes
	MinBytes   int64         // minimum size for opportunistic fills; default 10 MiB
}

// ErrFileCacheCapacity means a seekable snapshot cannot fit within the limits.
var ErrFileCacheCapacity = errors.New("agentsdk: insufficient file cache capacity")

type fileCache struct {
	mu      sync.Mutex
	limits  FileCacheConfig
	dir     string
	closed  bool
	entries map[string]*cacheEntry
	total   int64
	timer   *time.Timer
}

// An entry reserves its entire size from creation until successful removal.
// Only the fill owner writes to tmp. All state transitions hold the cache lock.
type cacheEntry struct {
	id       string
	size     int64
	tmp      *os.File
	done     chan struct{} // non-nil during a fill
	seekable bool
	discard  bool
	pins     int
	used     time.Time
}

func newFileCache(cfg FileCacheConfig) *fileCache {
	if cfg.MaxBytes < 0 || cfg.MaxEntries < 0 || cfg.TTL < 0 || cfg.MinBytes < 0 {
		panic("agentsdk: file cache limits must be non-negative")
	}
	if cfg.MaxBytes == 0 {
		cfg.MaxBytes = 2 << 30
	}
	if cfg.MaxEntries == 0 {
		cfg.MaxEntries = 128
	}
	if cfg.TTL == 0 {
		cfg.TTL = 30 * time.Minute
	}
	if cfg.MinBytes == 0 {
		cfg.MinBytes = 10 << 20
	}
	return &fileCache{limits: cfg, entries: make(map[string]*cacheEntry)}
}

// Expose only read operations; SectionReader.Outer would let callers close
// the backing descriptor or read outside a requested range.
type snapshotReader interface {
	io.Reader
	io.ReaderAt
	io.Seeker
}

type cachedFile struct {
	snapshotReader
	close func() error
}

func (f *cachedFile) Close() error { return f.close() }

func (c *fileCache) pinLocked(e *cacheEntry, window *fileRange) (*cachedFile, error) {
	f, err := os.Open(e.tmp.Name())
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || info.Size() != e.size || !info.Mode().IsRegular() {
		f.Close()
		if err == nil {
			err = errors.New("agentsdk: invalid cached file")
		}
		return nil, err
	}
	e.pins++
	e.used = time.Now()
	offset, size := int64(0), e.size
	if window != nil {
		offset, size = window.start, window.end-window.start+1
	}
	return &cachedFile{io.NewSectionReader(f, offset, size), sync.OnceValue(func() error {
		err := f.Close()
		c.mu.Lock()
		defer c.mu.Unlock()
		e.pins--
		if e.pins == 0 {
			e.used = time.Now()
			if e.discard {
				err = errors.Join(err, c.removeLocked(e))
			}
		}
		return err
	})}, nil
}

func (c *fileCache) removeLocked(e *cacheEntry) error {
	e.discard = true
	if e.done != nil {
		e.tmp.Close()
		close(e.done)
		e.done = nil
	}
	if e.pins != 0 {
		return nil
	}
	if err := os.Remove(e.tmp.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	delete(c.entries, e.id)
	c.total -= e.size
	if c.closed && len(c.entries) == 0 {
		return c.removeDirLocked()
	}
	return nil
}

func (c *fileCache) removeDirLocked() error {
	if c.dir == "" {
		return nil
	}
	if err := os.Remove(c.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	c.dir = ""
	return nil
}

func (c *fileCache) close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.timer != nil {
		c.timer.Stop()
	}
	var err error
	for _, e := range c.entries {
		err = errors.Join(err, c.removeLocked(e))
	}
	if len(c.entries) == 0 {
		err = errors.Join(err, c.removeDirLocked())
	}
	return err
}

func (c *fileCache) pruneLocked() {
	for _, e := range c.entries {
		if e.done == nil && e.pins == 0 && (e.discard || time.Since(e.used) >= c.limits.TTL) {
			c.removeLocked(e)
		}
	}
}

func (c *fileCache) sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.pruneLocked()
	if len(c.entries) == 0 {
		c.timer = nil
		return
	}
	c.timer.Reset(c.limits.TTL)
}

// acquire returns a pin, a fill reservation, a seekable fill to wait for, or
// a miss. Ordinary streams never wait. A seekable request can take the space
// of a stalled tee without interrupting the caller's network reader.
func (c *fileCache) acquire(ref FileRef, window *fileRange, seek bool) (*cachedFile, *cacheEntry, <-chan struct{}, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, nil, nil, os.ErrClosed
	}
	c.pruneLocked()
	if e := c.entries[ref.ContentID]; e != nil {
		switch {
		case e.discard || e.size != ref.Size:
			return nil, nil, nil, ErrFileCacheCapacity
		case e.done == nil:
			f, err := c.pinLocked(e, window)
			if err == nil {
				return f, nil, nil, nil
			}
			c.removeLocked(e)
		case !seek:
			return nil, nil, nil, nil
		case e.seekable:
			return nil, nil, e.done, nil
		default:
			c.removeLocked(e)
		}
		if c.entries[ref.ContentID] != nil {
			return nil, nil, nil, ErrFileCacheCapacity
		}
	}
	if window != nil || (!seek && ref.Size < c.limits.MinBytes) {
		return nil, nil, nil, nil
	}
	if ref.Size > c.limits.MaxBytes {
		return nil, nil, nil, ErrFileCacheCapacity
	}
	for c.total > c.limits.MaxBytes-ref.Size || len(c.entries) >= c.limits.MaxEntries {
		var oldest *cacheEntry
		for _, e := range c.entries {
			if e.pins == 0 && e.done == nil && !e.discard && (oldest == nil || e.used.Before(oldest.used)) {
				oldest = e
			}
		}
		if oldest == nil {
			return nil, nil, nil, ErrFileCacheCapacity
		}
		c.removeLocked(oldest)
	}
	if c.dir == "" {
		dir, err := os.MkdirTemp("", "airlock-file-cache-")
		if err != nil {
			return nil, nil, nil, err
		}
		c.dir = dir
	}
	tmp, err := os.CreateTemp(c.dir, "snapshot-")
	if err != nil {
		return nil, nil, nil, err
	}
	e := &cacheEntry{id: ref.ContentID, size: ref.Size, tmp: tmp, done: make(chan struct{}), seekable: seek}
	c.entries[e.id] = e
	c.total += ref.Size
	if c.timer == nil {
		c.timer = time.AfterFunc(c.limits.TTL, c.sweep)
	}
	return nil, e, nil, nil
}

func (c *fileCache) abort(e *cacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.done != nil {
		c.removeLocked(e)
	}
}

// publish makes a completed file visible and pins the initiating seekable
// reader in the same critical section, before eviction or waiter wakeup.
func (c *fileCache) publish(ctx context.Context, e *cacheEntry) (*cachedFile, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.done == nil {
		return nil, os.ErrClosed
	}
	err := e.tmp.Close()
	close(e.done)
	e.done = nil
	if err == nil {
		err = ctx.Err()
	}
	var f *cachedFile
	if err == nil {
		e.used = time.Now()
		if e.seekable {
			f, err = c.pinLocked(e, nil)
		}
	}
	if err != nil {
		c.removeLocked(e)
	}
	return f, err
}
