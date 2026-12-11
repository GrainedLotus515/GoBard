package source

import (
	"context"
	"io"
	"sync"
	"time"
)

const readAheadBytes = 4 << 20
const preparationBytes = 64 << 10
const acquisitionBlockBytes = 32 << 10
const bufferSlabBytes = 64 << 10

// slabPool recycles fixed 64 KiB compressed-audio slabs across attempts so
// short tracks never allocate 4 MiB upfront and drained buffers shrink back to
// zero instead of retaining peak memory for the entire playback duration.
var slabPool = sync.Pool{
	New: func() any {
		b := make([]byte, bufferSlabBytes)
		return &b
	},
}

type bufferSlab struct {
	buf  *[]byte // non-nil when backed by slabPool
	data []byte
	r, w int
}

func allocSlab(maxSize int) bufferSlab {
	if maxSize >= bufferSlabBytes {
		if p, ok := slabPool.Get().(*[]byte); ok && p != nil {
			return bufferSlab{buf: p, data: (*p)[:bufferSlabBytes]}
		}
		b := make([]byte, bufferSlabBytes)
		return bufferSlab{buf: &b, data: b}
	}
	return bufferSlab{data: make([]byte, maxSize)}
}

func (s *bufferSlab) release() {
	if s.buf != nil {
		slabPool.Put(s.buf)
		s.buf = nil
	}
	s.data = nil
	s.r, s.w = 0, 0
}

// byteBuffer has one producer and one consumer. Compressed-byte storage grows
// on demand in bounded slabs up to capacity and releases each slab as soon as
// the consumer drains it. Only memory copies hold mu; external I/O and
// cancellation-aware saturation waits happen outside it.
type byteBuffer struct {
	mu                 sync.Mutex
	capacity           int
	slabSize           int
	slabs              []bufferSlab
	size               int
	first              time.Time
	ended              bool
	err                error
	readable, writable chan struct{}
}

func newByteBuffer(capacity int) *byteBuffer {
	slabSize := min(capacity, bufferSlabBytes)
	if slabSize < 1 {
		slabSize = 1
	}
	return &byteBuffer{
		capacity: capacity,
		slabSize: slabSize,
		readable: make(chan struct{}, 1),
		writable: make(chan struct{}, 1),
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (b *byteBuffer) full() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.size >= b.capacity
}

func (b *byteBuffer) allocatedBytes() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	total := 0
	for i := range b.slabs {
		total += len(b.slabs[i].data)
	}
	return total
}

func (b *byteBuffer) write(ctx context.Context, p []byte) error {
	for len(p) > 0 {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		b.mu.Lock()
		avail := b.capacity - b.size
		n := min(len(p), avail)
		written := 0
		for written < n {
			if len(b.slabs) == 0 || b.slabs[len(b.slabs)-1].w == len(b.slabs[len(b.slabs)-1].data) {
				// Bound slab size so total allocated backing bytes never exceed
				// b.capacity + at most one partially-read front slab (which is
				// freed as soon as its remaining bytes are read).
				remCap := b.capacity - b.size
				allocSize := min(b.slabSize, max(remCap, n-written))
				if allocSize > b.slabSize {
					allocSize = b.slabSize
				}
				b.slabs = append(b.slabs, allocSlab(allocSize))
			}
			tail := &b.slabs[len(b.slabs)-1]
			copied := copy(tail.data[tail.w:], p[written:n])
			tail.w += copied
			written += copied
			b.size += copied
		}
		if written > 0 && b.first.IsZero() {
			b.first = time.Now()
		}
		b.mu.Unlock()
		if written > 0 {
			p = p[written:]
			signal(b.readable)
			continue
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-b.writable:
		}
	}
	return nil
}

func (b *byteBuffer) read(ctx context.Context, p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return 0, context.Cause(ctx)
		}
		b.mu.Lock()
		n := 0
		for n < len(p) && len(b.slabs) > 0 {
			head := &b.slabs[0]
			copied := copy(p[n:], head.data[head.r:head.w])
			head.r += copied
			n += copied
			b.size -= copied
			if head.r == head.w {
				head.release()
				copy(b.slabs, b.slabs[1:])
				b.slabs[len(b.slabs)-1] = bufferSlab{}
				b.slabs = b.slabs[:len(b.slabs)-1]
			}
		}
		ended, err := b.ended, b.err
		b.mu.Unlock()
		if n > 0 {
			signal(b.writable)
			return n, nil
		}
		if ended {
			if err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		select {
		case <-ctx.Done():
			return 0, context.Cause(ctx)
		case <-b.readable:
		}
	}
}

func (b *byteBuffer) finish(err error) {
	b.mu.Lock()
	b.ended, b.err = true, err
	b.mu.Unlock()
	signal(b.readable)
}

// release drops any unread slabs on stream close so pooled buffers are returned
// immediately without waiting for GC. Call only after producer and consumer join.
func (b *byteBuffer) release() {
	b.mu.Lock()
	for i := range b.slabs {
		b.slabs[i].release()
	}
	b.slabs = nil
	b.size = 0
	b.mu.Unlock()
}

// prepare runs before the consumer starts reading.
func (b *byteBuffer) prepare(ctx context.Context, delay time.Duration) error {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	var deadline <-chan time.Time
	for {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		b.mu.Lock()
		size, first, ended, err := b.size, b.first, b.ended, b.err
		b.mu.Unlock()
		if ended {
			return err
		}
		if size >= min(preparationBytes, b.capacity) {
			return nil
		}
		if timer == nil && !first.IsZero() {
			timer = time.NewTimer(max(0, time.Until(first.Add(delay))))
			deadline = timer.C
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-deadline:
			return nil
		case <-b.readable:
		}
	}
}

// bufferReader adapts byteBuffer to io.Reader bound to an attempt context so
// in-process demuxers read directly from compressed slabs with no feeder pipe.
type bufferReader struct {
	ctx context.Context
	buf *byteBuffer
}

func (r bufferReader) Read(p []byte) (int, error) {
	return r.buf.read(r.ctx, p)
}
