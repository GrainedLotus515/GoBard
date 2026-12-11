package source

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

func TestReadAheadPreservesBytesAcrossWraparound(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b := newByteBuffer(257)
	want := bytes.Repeat([]byte("abcdefghijklmnopqrstuvwxyz0123456789"), 10000)
	done := make(chan error, 1)
	go func() { err := b.write(ctx, want); b.finish(err); done <- err }()
	var actual bytes.Buffer
	block := make([]byte, 101)
	for {
		n, err := b.read(ctx, block)
		actual.Write(block[:n])
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Error(err)
			}
			break
		}
	}
	if err := <-done; err != nil || !bytes.Equal(want, actual.Bytes()) {
		t.Fatal("bytes lost or reordered", err)
	}
	if got := b.allocatedBytes(); got != 0 {
		t.Fatalf("drained slabs not released: %d bytes retained", got)
	}
}

func TestReadAheadGrowsOnDemandAndShrinksOnDrain(t *testing.T) {
	b := newByteBuffer(readAheadBytes) // 4 MiB max cap
	if got := b.allocatedBytes(); got != 0 {
		t.Fatalf("empty buffer eagerly allocated %d bytes", got)
	}
	payload := bytes.Repeat([]byte("a"), 192<<10) // 192 KiB (3 slabs)
	if err := b.write(context.Background(), payload); err != nil {
		t.Fatal(err)
	}
	peak := b.allocatedBytes()
	if peak < 192<<10 || peak > 256<<10 {
		t.Fatalf("short payload allocated %d bytes, want 192-256 KiB (not 4 MiB)", peak)
	}
	// Drain half -> front slabs are freed immediately.
	buf := make([]byte, 128<<10)
	if _, err := io.ReadFull(bufferReader{ctx: context.Background(), buf: b}, buf); err != nil {
		t.Fatal(err)
	}
	mid := b.allocatedBytes()
	if mid >= peak {
		t.Fatalf("buffer did not shrink after drain: mid=%d peak=%d", mid, peak)
	}
	// Drain remaining -> drops to zero.
	rem := make([]byte, 64<<10)
	if _, err := io.ReadFull(bufferReader{ctx: context.Background(), buf: b}, rem); err != nil {
		t.Fatal(err)
	}
	if got := b.allocatedBytes(); got != 0 {
		t.Fatalf("drained buffer retained %d bytes", got)
	}
}

func TestReadAheadCancellationAtEmptyAndFullBoundaries(t *testing.T) {
	for _, full := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		b := newByteBuffer(32)
		if full {
			if err := b.write(ctx, make([]byte, 32)); err != nil {
				t.Fatal(err)
			}
		}
		done := make(chan error, 1)
		go func() {
			if full {
				done <- b.write(ctx, []byte{1})
				return
			}
			_, err := b.read(ctx, make([]byte, 1))
			done <- err
		}()
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("buffer did not cancel")
		}
	}
}

func TestPreparationWaitsForBytesAndPreservesFailure(t *testing.T) {
	b := newByteBuffer(32)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.prepare(ctx, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	cause := errors.New("source rejected")
	b.finish(cause)
	if err := b.prepare(context.Background(), time.Second); !errors.Is(err, cause) {
		t.Fatal(err)
	}
	b = newByteBuffer(32)
	if err := b.write(context.Background(), []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := b.prepare(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	packet := make([]byte, 1)
	if n, err := b.read(context.Background(), packet); n != 1 || err != nil || packet[0] != 1 {
		t.Fatal(n, err)
	}
}
