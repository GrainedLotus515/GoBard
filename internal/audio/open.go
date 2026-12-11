package audio

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/GrainedLotus515/gobard/internal/failure"
	"github.com/GrainedLotus515/gobard/internal/playback"
)

const sniffBufferBytes = 64 << 10

type containerKind uint8

const (
	containerUnknown containerKind = iota
	containerWebM
	containerOgg
)

func sniffMagic(header []byte) containerKind {
	if len(header) >= 4 {
		if header[0] == 0x1A && header[1] == 0x45 && header[2] == 0xDF && header[3] == 0xA3 {
			return containerWebM
		}
		if header[0] == 'O' && header[1] == 'g' && header[2] == 'g' && header[3] == 'S' {
			return containerOgg
		}
	}
	return containerUnknown
}

// OpenFile opens a validated regular media file once (no double Stat), using
// in-process WebM/Ogg Opus demuxing when possible and falling back to FFmpeg
// for all other formats.
func OpenFile(ctx context.Context, path string, offset time.Duration, controls *playback.Controls) (playback.Stream, error) {
	if offset < 0 {
		return nil, errors.New("invalid decoder offset")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, failure.Wrap("open", failure.Source, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, failure.Wrap("open", failure.Source, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, failure.Wrap("open", failure.Source, errors.New("media path must be a regular file"))
	}

	stream, err := tryOpenFileOpus(ctx, f, info.Size(), offset, controls)
	if err == nil {
		return stream, nil
	}
	if !errors.Is(err, errUnsupportedContainer) {
		_ = f.Close()
		return nil, err
	}
	if _, seekErr := f.Seek(0, io.SeekStart); seekErr != nil {
		_ = f.Close()
		return nil, failure.Wrap("open", failure.Source, seekErr)
	}

	// Fallback to FFmpeg for non-Opus containers (WAV, MP3, M4A/AAC, etc.).
	stream, err = Decode(ctx, f, offset, controls)
	closeErr := f.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		_ = stream.Close()
		return nil, failure.Wrap("open", failure.Source, closeErr)
	}
	return stream, nil
}

func tryOpenFileOpus(ctx context.Context, f *os.File, size int64, offset time.Duration, controls *playback.Controls) (playback.Stream, error) {
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return nil, errUnsupportedContainer
	}
	kind := sniffMagic(magic[:])
	if kind != containerWebM && kind != containerOgg {
		return nil, errUnsupportedContainer
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, failure.Wrap("open", failure.Source, err)
	}
	br := bufio.NewReaderSize(f, 8<<10)
	var (
		src packetSource
		err error
	)
	if kind == containerWebM {
		src, err = openWebMSource(br, f, f, offset)
	} else {
		src, err = openOggSource(br, f, size, f, offset)
	}
	if err != nil {
		if errors.Is(err, errUnsupportedContainer) {
			return nil, errUnsupportedContainer
		}
		return nil, failure.Wrap("decode", failure.Codec, err)
	}
	return newOpusStream(ctx, src, offset, controls), nil
}

// TryOpenReader attempts in-process WebM/Ogg Opus demuxing directly on r
// without spawning FFmpeg or a feeder pipe. If r is not a supported Opus
// container, it returns (nil, replayReader, nil) where replayReader yields
// every byte starting from byte 0 so the caller can fall back cleanly to
// FFmpeg without losing data.
func TryOpenReader(ctx context.Context, r io.Reader, offset time.Duration, controls *playback.Controls) (playback.Stream, io.Reader, error) {
	if r == nil || offset < 0 {
		return nil, nil, errors.New("invalid decoder input or offset")
	}
	rec := &recordingReader{r: r, limit: sniffBufferBytes}
	br := bufio.NewReaderSize(rec, 8<<10)
	peek, err := br.Peek(4)
	if err != nil && len(peek) < 4 {
		// Short/EOF or read error: let caller handle via replay or error.
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, nil, err
		}
		return nil, rec.replay(), nil
	}
	kind := sniffMagic(peek)
	if kind == containerUnknown {
		return nil, rec.replay(), nil
	}

	var src packetSource
	if kind == containerWebM {
		src, err = openWebMSource(br, nil, nil, offset)
	} else {
		src, err = openOggSource(br, nil, 0, nil, offset)
	}
	if err == nil {
		// Commit to in-process demuxing: stop retaining header bytes.
		rec.stopRecording()
		return newOpusStream(ctx, src, offset, controls), nil, nil
	}
	if errors.Is(err, errUnsupportedContainer) && !rec.overflowed {
		return nil, rec.replay(), nil
	}
	if ctx.Err() != nil {
		return nil, nil, context.Cause(ctx)
	}
	return nil, nil, failure.Wrap("decode", failure.Codec, err)
}

// recordingReader captures the prefix of a non-seekable stream during container
// sniffing so an unsupported container (e.g., WebM/Vorbis or WAV) can replay
// byte-for-byte into the FFmpeg fallback.
type recordingReader struct {
	r          io.Reader
	buf        []byte
	limit      int
	recording  bool
	overflowed bool
}

func (rr *recordingReader) Read(p []byte) (int, error) {
	if !rr.recording && rr.buf == nil && rr.limit > 0 {
		// Lazy start on first read.
		rr.recording = true
	}
	n, err := rr.r.Read(p)
	if n > 0 && rr.recording {
		if len(rr.buf)+n > rr.limit {
			rr.overflowed = true
			rr.recording = false
			rr.buf = nil
		} else {
			rr.buf = append(rr.buf, p[:n]...)
		}
	}
	return n, err
}

func (rr *recordingReader) stopRecording() {
	rr.recording = false
	rr.limit = 0
	rr.buf = nil
}

func (rr *recordingReader) replay() io.Reader {
	rr.recording = false
	rr.limit = 0
	prefix := rr.buf
	rr.buf = nil
	if len(prefix) == 0 {
		return rr.r
	}
	return io.MultiReader(bytes.NewReader(prefix), rr.r)
}
