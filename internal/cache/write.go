package cache

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
)

const writeBufferBytes = 64 << 10

// Write is an optional, bounded cache transaction. One acquisition worker owns
// Write/Commit/Abort serially; it must finish with Commit or Abort. The cache
// admits up to maxConcurrentWriters concurrent transactions sharing a hard
// total scratch-byte budget (min(maxSize, 256 MiB)) and deduplicating active
// keys. No metadata mutex is held during filesystem I/O.
type Write struct {
	cache           *Cache
	file            *os.File
	buf             *bufio.Writer
	key, path       string
	remaining, size int64
	done            bool
	failed          error
}

// TryBegin never waits for another writer. Saturation or duplicate active key
// returns ErrBusy; callers may continue uncached. Only this transaction's newly
// created temporary file is removed on abort. Existing entries and unrelated
// files are never modified.
func (c *Cache) TryBegin(key string, maxBytes int64) (*Write, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	if maxBytes <= 0 {
		return nil, ErrEntryTooLarge
	}
	if c.writeFailed.Load() {
		return nil, errors.New("cache scratch cleanup previously failed")
	}

	c.writeMu.Lock()
	if len(c.activeWrites) >= maxConcurrentWriters || c.usedScratch >= c.scratchLimit {
		c.writeMu.Unlock()
		return nil, ErrBusy
	}
	if _, duplicate := c.activeWrites[key]; duplicate {
		c.writeMu.Unlock()
		return nil, ErrBusy
	}
	c.activeWrites[key] = struct{}{}
	c.writeMu.Unlock()

	releaseSlot := func() {
		c.writeMu.Lock()
		delete(c.activeWrites, key)
		c.writeMu.Unlock()
	}

	path, err := c.tempPath(key)
	if err != nil {
		releaseSlot()
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		releaseSlot()
		return nil, err
	}
	return &Write{
		cache:     c,
		file:      f,
		buf:       bufio.NewWriterSize(f, writeBufferBytes),
		key:       key,
		path:      path,
		remaining: min(maxBytes, c.maxSize),
	}, nil
}

func (w *Write) Write(p []byte) (int, error) {
	if w.done {
		return 0, os.ErrClosed
	}
	if w.failed != nil {
		return 0, w.failed
	}
	nReq := int64(len(p))
	if nReq > w.remaining {
		w.failed = ErrEntryTooLarge
		return 0, ErrEntryTooLarge
	}
	// Enforce the shared process-wide scratch budget across all active writers.
	w.cache.writeMu.Lock()
	if nReq > w.cache.scratchLimit-w.cache.usedScratch {
		w.cache.writeMu.Unlock()
		w.failed = ErrEntryTooLarge
		return 0, ErrEntryTooLarge
	}
	w.cache.usedScratch += nReq
	w.cache.writeMu.Unlock()

	n, err := w.buf.Write(p)
	written := int64(n)
	if written < nReq {
		w.cache.writeMu.Lock()
		w.cache.usedScratch -= (nReq - written)
		w.cache.writeMu.Unlock()
	}
	w.remaining -= written
	w.size += written
	w.failed = err
	return n, err
}

// Commit publishes only complete caller-verified acquisition. Empty writes are
// rejected. It always releases the transaction, including on publication error.
// As an ephemeral re-downloadable audio cache, Commit relies on Close + atomic
// Rename rather than blocking track transitions on per-file fsync.
func (w *Write) Commit(ctx context.Context) (result error) {
	if w.done {
		return os.ErrClosed
	}
	defer func() { result = errors.Join(result, w.Abort()) }()
	if w.failed != nil {
		return w.failed
	}
	if w.size == 0 {
		return io.ErrUnexpectedEOF
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := w.buf.Flush(); err != nil {
		return err
	}
	if err := w.file.Close(); err != nil {
		w.file = nil
		return err
	}
	w.file = nil
	_, err := w.cache.commitTemp(ctx, w.key, w.path, w.size)
	return err
}

// Abort is idempotent. Failed scratch removal disables further transactions
// until restart, preventing abandoned temporary files from exceeding the bound.
func (w *Write) Abort() error {
	if w.done {
		return nil
	}
	w.done = true
	var closeErr error
	if w.file != nil {
		closeErr = w.file.Close()
		w.file = nil
	}
	err := os.Remove(w.path)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		w.cache.writeFailed.Store(true)
	}
	w.cache.writeMu.Lock()
	delete(w.cache.activeWrites, w.key)
	w.cache.usedScratch -= w.size
	if w.cache.usedScratch < 0 {
		w.cache.usedScratch = 0
	}
	w.cache.writeMu.Unlock()
	return errors.Join(closeErr, err)
}
