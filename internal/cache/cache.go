package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	// ErrEntryTooLarge means a single file cannot ever fit in this cache. It is
	// deliberately not followed by eviction: evicting useful entries for an
	// entry that still exceeds the limit violates the configured size bound.
	ErrEntryTooLarge = errors.New("cache entry exceeds configured size limit")
	ErrInvalidKey    = errors.New("invalid cache key")
	ErrEntryLeased   = errors.New("cache entry is in use")
	ErrBusy          = errors.New("cache writer busy")
	ErrIndexLimit    = errors.New("cache index entry limit exceeded")
)

const (
	maxEntries           = 65536
	maxConcurrentWriters = 4
	maxScratchBytes      = 256 << 20
)

// Cache manages cached audio files with an intrusive O(1) LRU list. All
// mutations of entries, LRU links, and currentSize are protected by mu; file
// I/O happens outside mu and is committed transactionally once complete.
type Cache struct {
	dir          string
	maxSize      int64
	mu           sync.RWMutex
	entries      map[string]*cacheEntry
	lruHead      *cacheEntry // most recently accessed
	lruTail      *cacheEntry // least recently accessed
	currentSize  int64
	tempSequence atomic.Uint64
	mutation     chan struct{}

	writeMu      sync.Mutex
	activeWrites map[string]struct{}
	usedScratch  int64
	scratchLimit int64
	writeFailed  atomic.Bool
}

// cacheEntry represents one indexed file incarnation in the map and intrusive
// doubly-linked LRU list.
type cacheEntry struct {
	key          string
	Path         string
	Size         int64
	LastAccessed time.Time
	persistedAt  time.Time

	prev, next *cacheEntry
	inLRU      bool

	leases   int
	evicting bool
}

// Lease pins a cache entry against eviction until Release is called. It is
// intended for playback code that passes a cached file to decoders.
type Lease struct {
	Path string

	cache *Cache
	key   string
	entry *cacheEntry
	once  sync.Once
}

// Release makes a previously acquired entry eligible for eviction again. It
// is safe to call more than once.
func (l *Lease) Release() {
	if l == nil || l.cache == nil {
		return
	}
	l.once.Do(func() {
		l.cache.release(l.key, l.entry)
	})
}

// NewCache creates a new cache manager.
func NewCache(dir string, maxSize int64) (*Cache, error) {
	if maxSize <= 0 {
		return nil, fmt.Errorf("cache size must be positive")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create cache directory: %w", err)
	}

	cache := &Cache{
		dir:          dir,
		maxSize:      maxSize,
		entries:      make(map[string]*cacheEntry),
		mutation:     make(chan struct{}, 1),
		activeWrites: make(map[string]struct{}, maxConcurrentWriters),
		scratchLimit: min(maxSize, maxScratchBytes),
	}

	if err := cache.loadEntries(); err != nil {
		return nil, err
	}
	return cache, nil
}

// MaxWriters returns the bounded concurrent cache-fill writer capacity.
func (c *Cache) MaxWriters() int { return maxConcurrentWriters }

func (c *Cache) lruPushFrontLocked(e *cacheEntry) {
	if e.inLRU {
		c.lruMoveToFrontLocked(e)
		return
	}
	e.prev = nil
	e.next = c.lruHead
	if c.lruHead != nil {
		c.lruHead.prev = e
	} else {
		c.lruTail = e
	}
	c.lruHead = e
	e.inLRU = true
}

func (c *Cache) lruMoveToFrontLocked(e *cacheEntry) {
	if !e.inLRU || c.lruHead == e {
		return
	}
	if e.prev != nil {
		e.prev.next = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		c.lruTail = e.prev
	}
	e.prev = nil
	e.next = c.lruHead
	if c.lruHead != nil {
		c.lruHead.prev = e
	} else {
		c.lruTail = e
	}
	c.lruHead = e
}

func (c *Cache) lruRemoveLocked(e *cacheEntry) {
	if !e.inLRU {
		return
	}
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		c.lruHead = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		c.lruTail = e.prev
	}
	e.prev = nil
	e.next = nil
	e.inLRU = false
}

// loadEntries scans in bounded batches and links entries into the LRU list
// ordered by persisted modification time. A too-large index fails closed
// without silently deleting completed media to meet the metadata budget.
func (c *Cache) loadEntries() error {
	dir, err := os.Open(c.dir)
	if err != nil {
		return fmt.Errorf("open cache directory: %w", err)
	}
	defer dir.Close()
	loaded := make([]*cacheEntry, 0, 64)
	for {
		files, readErr := dir.ReadDir(256)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("read cache directory: %w", readErr)
		}
		for _, file := range files {
			if file.IsDir() || file.Type()&os.ModeSymlink != 0 {
				continue
			}
			name := file.Name()
			path := filepath.Join(c.dir, name)
			if isPartialName(name) {
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					return fmt.Errorf("remove stale cache partial: %w", err)
				}
				continue
			}
			info, err := file.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			if len(c.entries) >= maxEntries {
				return ErrIndexLimit
			}
			if info.Size() > math.MaxInt64-c.currentSize {
				return errors.New("cache size accounting overflow")
			}
			entry := &cacheEntry{key: name, Path: path, Size: info.Size(), LastAccessed: info.ModTime(), persistedAt: info.ModTime()}
			c.entries[name] = entry
			loaded = append(loaded, entry)
			c.currentSize += info.Size()
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	// Link oldest -> newest so pushing each to front leaves newest at lruHead
	// and oldest at lruTail.
	sort.Slice(loaded, func(i, j int) bool { return loaded[i].LastAccessed.Before(loaded[j].LastAccessed) })
	for _, entry := range loaded {
		c.lruPushFrontLocked(entry)
	}
	if c.currentSize > c.maxSize {
		return c.evict(c.currentSize - c.maxSize)
	}
	return nil
}

// Get gets a cached file path if it exists. Call Acquire when the returned
// file will stay in use while concurrent cache writers may evict entries.
func (c *Cache) Get(key string) (string, bool) {
	lease, ok := c.Acquire(key)
	if !ok {
		return "", false
	}
	path := lease.Path
	lease.Release()
	return path, true
}

// Acquire gets and pins a cached file until the returned lease is released.
func (c *Cache) Acquire(key string) (*Lease, bool) {
	if err := validateKey(key); err != nil {
		return nil, false
	}
	c.mu.Lock()
	entry, ok := c.entries[key]
	if !ok || entry.evicting {
		c.mu.Unlock()
		return nil, false
	}
	entry.leases++
	now := time.Now()
	entry.LastAccessed = now
	c.lruMoveToFrontLocked(entry)
	persistTouch := now.Sub(entry.persistedAt) >= time.Minute
	if persistTouch {
		entry.persistedAt = now
	}
	path := entry.Path
	wantSize := entry.Size
	c.mu.Unlock()

	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		c.mu.Lock()
		if c.entries[key] == entry {
			c.removeEntryLocked(key)
		}
		c.mu.Unlock()
		return nil, false
	}
	if info.Size() != wantSize {
		c.mu.Lock()
		if c.entries[key] == entry {
			c.currentSize += info.Size() - entry.Size
			entry.Size = info.Size()
		}
		c.mu.Unlock()
	}
	if persistTouch {
		// Persisted LRU is deliberately coarse. In-process eviction uses the
		// intrusive LRU list updated above.
		if err := os.Chtimes(path, now, now); err != nil {
			c.mu.Lock()
			if c.entries[key] == entry && entry.persistedAt.Equal(now) {
				entry.persistedAt = time.Time{}
			}
			c.mu.Unlock()
		}
	}
	return &Lease{Path: path, cache: c, key: key, entry: entry}, true
}

func (c *Cache) release(key string, expected *cacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[key]; ok && entry == expected && entry.leases > 0 {
		entry.leases--
	}
}

// commitTemp serializes mutations with a bounded admission gate while leaving
// the metadata mutex available to leases and snapshots during filesystem I/O.
func (c *Cache) commitTemp(ctx context.Context, key, tmpPath string, size int64) (string, error) {
	select {
	case c.mutation <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-c.mutation }()
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok {
		entry.LastAccessed = time.Now()
		c.lruMoveToFrontLocked(entry)
		path := entry.Path
		c.mu.Unlock()
		return path, nil
	}
	if len(c.entries) >= maxEntries {
		c.mu.Unlock()
		return "", ErrIndexLimit
	}
	if size > c.maxSize {
		c.mu.Unlock()
		return "", ErrEntryTooLarge
	}
	required := c.currentSize - (c.maxSize - size)
	c.mu.Unlock()
	if required > 0 {
		if err := c.evict(required); err != nil {
			return "", err
		}
	}
	// External file resizing may have changed accounting during eviction.
	c.mu.RLock()
	fits := c.currentSize <= c.maxSize-size
	c.mu.RUnlock()
	if !fits {
		return "", errors.New("cache capacity changed during commit")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	path := filepath.Join(c.dir, key)
	if err := os.Rename(tmpPath, path); err != nil {
		return "", fmt.Errorf("publish cache entry: %w", err)
	}
	now := time.Now()
	entry := &cacheEntry{key: key, Path: path, Size: size, LastAccessed: now, persistedAt: now}
	c.mu.Lock()
	c.entries[key] = entry
	c.lruPushFrontLocked(entry)
	c.currentSize += size
	c.mu.Unlock()
	return path, nil
}

// unlink removes a previously reserved entry (e.evicting == true) outside mu,
// then reconciles metadata under mu.
func (c *Cache) unlinkReserved(entry *cacheEntry, path string, size int64) (int64, error) {
	err := os.Remove(path)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil && !os.IsNotExist(err) {
		entry.evicting = false
		return 0, fmt.Errorf("remove cache entry: %w", err)
	}
	if c.entries[entry.key] == entry {
		c.removeEntryLocked(entry.key)
	}
	return size, nil
}

// evict walks the intrusive LRU tail in O(k) time with zero snapshot/sort
// allocations. Requires mutation admission (or unpublished constructor ownership).
func (c *Cache) evict(target int64) error {
	var freed int64
	var firstErr error
	var failed map[*cacheEntry]struct{}
	for freed < target {
		c.mu.Lock()
		var victim *cacheEntry
		var sawLeased bool
		for cur := c.lruTail; cur != nil; cur = cur.prev {
			if cur.evicting {
				continue
			}
			if _, skip := failed[cur]; skip {
				continue
			}
			if cur.leases > 0 {
				sawLeased = true
				continue
			}
			victim = cur
			break
		}
		if victim == nil {
			c.mu.Unlock()
			if sawLeased && firstErr == nil {
				firstErr = ErrEntryLeased
			}
			break
		}
		victim.evicting = true
		path, size := victim.Path, victim.Size
		c.mu.Unlock()

		removed, err := c.unlinkReserved(victim, path, size)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if failed == nil {
				failed = make(map[*cacheEntry]struct{})
			}
			failed[victim] = struct{}{}
			continue
		}
		freed += removed
	}
	if freed < target {
		return errors.Join(firstErr, errors.New("cache capacity unavailable"))
	}
	return nil
}

func (c *Cache) removeEntryLocked(key string) {
	entry, ok := c.entries[key]
	if !ok {
		return
	}
	c.lruRemoveLocked(entry)
	c.currentSize -= entry.Size
	if c.currentSize < 0 {
		c.currentSize = 0
	}
	delete(c.entries, key)
}

// Clear removes unleased entries, preserving active decoder leases.
func (c *Cache) Clear() error {
	c.mutation <- struct{}{}
	defer func() { <-c.mutation }()
	var firstErr error
	var failed map[*cacheEntry]struct{}
	for {
		c.mu.Lock()
		var victim *cacheEntry
		var sawLeased bool
		for cur := c.lruTail; cur != nil; cur = cur.prev {
			if cur.evicting {
				continue
			}
			if _, skip := failed[cur]; skip {
				continue
			}
			if cur.leases > 0 {
				sawLeased = true
				continue
			}
			victim = cur
			break
		}
		if victim == nil {
			c.mu.Unlock()
			if sawLeased && firstErr == nil {
				firstErr = ErrEntryLeased
			}
			break
		}
		victim.evicting = true
		path, size := victim.Path, victim.Size
		c.mu.Unlock()
		if _, err := c.unlinkReserved(victim, path, size); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if failed == nil {
				failed = make(map[*cacheEntry]struct{})
			}
			failed[victim] = struct{}{}
		}
	}
	return firstErr
}

// GenerateKey generates a stable cache key from a URL. Keep the historical
// SHA-prefix and .webm extension so existing cache entries remain reusable.
func GenerateKey(url string) string {
	hash := sha256.Sum256([]byte(url))
	var buf [37]byte
	hex.Encode(buf[:32], hash[:16])
	copy(buf[32:], ".webm")
	return string(buf[:])
}

func (c *Cache) tempPath(key string) (string, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s.tmp-%d-%d", filepath.Join(c.dir, key), time.Now().UnixNano(), c.tempSequence.Add(1)), nil
}

func validateKey(key string) error {
	if len(key) > 255 || key == "" || key == "." || filepath.IsAbs(key) || filepath.Base(key) != key || strings.ContainsAny(key, `/\\`) {
		return fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	return nil
}

func isPartialName(name string) bool {
	return strings.Contains(name, ".tmp-") || strings.HasSuffix(name, ".part") || strings.Contains(name, ".part-")
}

// GetStats returns cache entry count, current size, and configured maximum.
func (c *Cache) GetStats() (int, int64, int64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries), c.currentSize, c.maxSize
}
