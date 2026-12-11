package audio

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"sync"
	"time"

	"github.com/hraban/opus"

	"github.com/GrainedLotus515/gobard/internal/failure"
	"github.com/GrainedLotus515/gobard/internal/playback"
)

const (
	// opusComplexity balances music quality and CPU cost at 128 kbit/s stereo.
	// libopus defaults to complexity 9 (~95-102 us/frame); complexity 5 runs in
	// ~50 us/frame while remaining transparent for 128 kbit/s stereo CELT music.
	opusComplexity = 5

	opusSampleRate  = 48000
	opusFrameSize   = 960
	maxDiscordOpus  = 1400
	maxDemuxHeader  = 4 << 20
	maxDemuxPacket  = 64 << 10
	seekPrerollTime = 80 * time.Millisecond
)

// errUnsupportedContainer signals that the input is not a supported Opus-in-
// WebM or Opus-in-Ogg stream and callers should fall back to FFmpeg.
var errUnsupportedContainer = errors.New("unsupported in-process Opus container")

// opusHead captures validated RFC 7845 OpusHead metadata from WebM CodecPrivate
// or an Ogg BOS page.
type opusHead struct {
	channels   int
	preSkip    int
	outputGain int16
}

func parseOpusHead(data []byte) (opusHead, error) {
	if len(data) < 19 || string(data[:8]) != "OpusHead" {
		return opusHead{}, errUnsupportedContainer
	}
	version := data[8]
	// RFC 7845 §5.1: major version (upper 4 bits) must be 0.
	if version&0xF0 != 0 {
		return opusHead{}, errUnsupportedContainer
	}
	channels := int(data[9])
	if channels < 1 || channels > 2 {
		return opusHead{}, errUnsupportedContainer
	}
	// Channel mapping family 0 is standard mono/stereo RTP-compatible Opus.
	if data[18] != 0 {
		return opusHead{}, errUnsupportedContainer
	}
	return opusHead{
		channels: channels,
		preSkip:  int(binary.LittleEndian.Uint16(data[10:12])),
		// #nosec G115 -- RFC 7845 output gain is a signed 16-bit Q7.8 dB value.
		outputGain: int16(binary.LittleEndian.Uint16(data[16:18])),
	}, nil
}

// opusPacketSamples parses RFC 6716 §3.1/§3.2 TOC bytes and returns the total
// decoded 48 kHz sample count per channel for packet.
func opusPacketSamples(packet []byte) (int, bool) {
	if len(packet) == 0 {
		return 0, false
	}
	toc := packet[0]
	config := (toc >> 3) & 0x1F
	var frameSamples int
	switch {
	case config < 12:
		frameSamples = [...]int{480, 960, 1920, 2880}[config&3]
	case config < 16:
		frameSamples = [...]int{480, 960}[config&1]
	default:
		frameSamples = [...]int{120, 240, 480, 960}[config&3]
	}
	var frames int
	switch toc & 0x03 {
	case 0:
		frames = 1
	case 1, 2:
		frames = 2
	case 3:
		if len(packet) < 2 {
			return 0, false
		}
		frames = int(packet[1] & 0x3F)
		if frames < 1 || frames > 48 {
			return 0, false
		}
	}
	total := frameSamples * frames
	// RFC 6716 §3.2.5: total packet duration cannot exceed 120 ms (5760 samples).
	if total <= 0 || total > 5760 {
		return 0, false
	}
	return total, true
}

// packetSource yields raw Opus packets from a container demuxer.
// NextPacket writes packet bytes into dst and returns byte length and packet
// start timestamp (if known, or -1 if unindexed).
type packetSource interface {
	Head() opusHead
	NextPacket(ctx context.Context, dst []byte) (n int, pts time.Duration, err error)
	Close() error
}

// transcodeState holds lazily-allocated libopus codec and PCM staging buffers.
// Pure zero-transcode passthrough streams (the default volume=100 WebM/Ogg
// path) never allocate this struct.
type transcodeState struct {
	decoder  *opus.Decoder
	encoder  *opus.Encoder
	decoded  [5760 * 2]int16
	pcmRing  [5760 * 2 * 2]int16
	pcmStart int
	pcmCount int
	skipPCM  int // stereo sample pairs remaining to discard at seek boundary
}

// opusStream implements playback.Stream directly over a WebM or Ogg Opus
// demuxer. At default volume (100) with standard 20 ms packets and zero header
// gain, packets pass straight through with zero decoding, encoding, or FFmpeg
// subprocesses. When volume scaling, output gain, or non-20 ms repacketization
// is required, it decodes and re-encodes in-process using libopus.
type opusStream struct {
	parent   context.Context
	src      packetSource
	head     opusHead
	controls *playback.Controls
	offset   time.Duration

	tc         *transcodeState
	transcode  bool
	gainScale  float64 // linear multiplier from OpusHead output_gain
	rawBuf     []byte  // lazily allocated only when needed (seek/transcode)
	emitted    bool
	skipping   bool
	skipTarget time.Duration
	ended      bool

	closeOnce sync.Once
	closeErr  error
}

func newOpusStream(parent context.Context, src packetSource, offset time.Duration, controls *playback.Controls) *opusStream {
	head := src.Head()
	gainScale := 1.0
	if head.outputGain != 0 {
		gainScale = math.Pow(10, float64(head.outputGain)/(20.0*256.0))
	}
	return &opusStream{
		parent:     parent,
		src:        src,
		head:       head,
		controls:   controls,
		offset:     offset,
		gainScale:  gainScale,
		skipping:   offset > 0,
		skipTarget: offset,
	}
}

func (s *opusStream) ensureRawBuf() []byte {
	if s.rawBuf == nil {
		s.rawBuf = make([]byte, maxDemuxPacket)
	}
	return s.rawBuf
}

func (s *opusStream) ensureCodec() error {
	if s.tc == nil {
		s.tc = &transcodeState{}
	}
	if s.tc.decoder == nil {
		dec, err := opus.NewDecoder(opusSampleRate, 2)
		if err != nil {
			return failure.Wrap("decode", failure.Codec, err)
		}
		s.tc.decoder = dec
	}
	if s.tc.encoder == nil {
		enc, err := newOpusEncoder()
		if err != nil {
			return err
		}
		s.tc.encoder = enc
	}
	return nil
}

func newOpusEncoder() (*opus.Encoder, error) {
	encoder, err := opus.NewEncoder(opusSampleRate, 2, opus.AppAudio)
	if err != nil {
		return nil, failure.Wrap("encode", failure.Codec, err)
	}
	if err := encoder.SetBitrate(128000); err != nil {
		return nil, failure.Wrap("encode", failure.Codec, err)
	}
	if err := encoder.SetComplexity(opusComplexity); err != nil {
		return nil, failure.Wrap("encode", failure.Codec, err)
	}
	return encoder, nil
}

func (s *opusStream) Next(ctx context.Context, packet []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.ended {
		return 0, io.EOF
	}
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		// If we already have a complete 20 ms stereo PCM frame buffered from
		// in-process decoding, encode and emit it now.
		if s.tc != nil && s.tc.pcmCount >= samplesPerFrame {
			return s.encodeBufferedFrame(packet)
		}

		needTranscode := s.controls.Volume() != 100 || s.head.outputGain != 0 || (s.tc != nil && s.tc.pcmCount > 0)
		raw, pts, err := s.readNextRaw(ctx, packet, needTranscode)
		if err != nil {
			return s.handleReadError(ctx, err, packet)
		}

		samples, ok := opusPacketSamples(raw)
		if !ok {
			return 0, failure.Wrap("decode", failure.InvalidFrame, errors.New("invalid Opus packet TOC"))
		}
		pktDur := time.Duration(samples) * time.Second / opusSampleRate

		if s.skipping {
			skipped, skipErr := s.advanceSeek(raw, pts, pktDur, needTranscode)
			if skipErr != nil {
				return 0, skipErr
			}
			if skipped {
				continue
			}
		}

		// Zero-transcode passthrough fast path!
		if !needTranscode && samples == opusFrameSize && len(raw) <= maxDiscordOpus {
			return s.emitPassthrough(raw, packet)
		}

		// In-process libopus transcode path (no FFmpeg subprocess!).
		if err := s.decodePacketToPCM(raw); err != nil {
			return 0, err
		}
	}
}

func (s *opusStream) readNextRaw(ctx context.Context, packet []byte, needTranscode bool) ([]byte, time.Duration, error) {
	// Fast path: read directly into caller's packet buffer when passthrough
	// is eligible and we're not seeking.
	dst := packet
	if needTranscode || s.skipping || len(packet) < maxDiscordOpus {
		dst = s.ensureRawBuf()
	}
	n, pts, err := s.src.NextPacket(ctx, dst)
	if err != nil {
		return nil, 0, err
	}
	return dst[:n], pts, nil
}

// advanceSeek skips packets prior to seek offset and warms the Opus decoder on
// up to 80 ms of pre-roll when transcoding so filter state converges cleanly.
func (s *opusStream) advanceSeek(raw []byte, pts, pktDur time.Duration, needTranscode bool) (bool, error) {
	if pts >= 0 && pts+pktDur <= s.skipTarget {
		if needTranscode && pts+pktDur > s.skipTarget-seekPrerollTime {
			if err := s.ensureCodec(); err != nil {
				return false, err
			}
			if _, decErr := s.tc.decoder.Decode(raw, s.tc.decoded[:]); decErr != nil {
				return false, failure.Wrap("decode", failure.Codec, decErr)
			}
		}
		return true, nil
	}
	s.skipping = false
	// If a seek lands partway inside a packet (pts < skipTarget), trim the
	// excess leading samples when transcoding; passthrough aligns at 20 ms.
	if needTranscode && pts >= 0 && pts < s.skipTarget {
		if err := s.ensureCodec(); err != nil {
			return false, err
		}
		delta := s.skipTarget - pts
		s.tc.skipPCM = int(delta * opusSampleRate / time.Second)
	}
	return false, nil
}

func (s *opusStream) emitPassthrough(raw, packet []byte) (int, error) {
	if s.transcode {
		// Returning from transcode to passthrough: mark codec stale so a future
		// transcode re-entry resets state cleanly.
		s.transcode = false
	}
	if len(packet) < len(raw) {
		return 0, failure.Wrap("read", failure.InvalidFrame, io.ErrShortBuffer)
	}
	if len(raw) > 0 && &raw[0] != &packet[0] {
		copy(packet, raw)
	}
	s.emitted = true
	return len(raw), nil
}

func (s *opusStream) decodePacketToPCM(raw []byte) error {
	if err := s.ensureCodec(); err != nil {
		return err
	}
	if !s.transcode {
		if err := s.tc.encoder.Reset(); err != nil {
			return failure.Wrap("encode", failure.Codec, err)
		}
		s.transcode = true
	}
	decodedPerCh, decErr := s.tc.decoder.Decode(raw, s.tc.decoded[:])
	if decErr != nil {
		return failure.Wrap("decode", failure.Codec, decErr)
	}
	startSample := 0
	if s.tc.skipPCM > 0 {
		drop := min(s.tc.skipPCM, decodedPerCh)
		startSample = drop
		s.tc.skipPCM -= drop
	}
	if startSample < decodedPerCh {
		s.appendPCM(s.tc.decoded[startSample*2 : decodedPerCh*2])
	}
	return nil
}

func (s *opusStream) appendPCM(samples []int16) {
	tc := s.tc
	if tc.pcmStart > 0 && tc.pcmStart+tc.pcmCount+len(samples) > len(tc.pcmRing) {
		copy(tc.pcmRing[:tc.pcmCount], tc.pcmRing[tc.pcmStart:tc.pcmStart+tc.pcmCount])
		tc.pcmStart = 0
	}
	copy(tc.pcmRing[tc.pcmStart+tc.pcmCount:], samples)
	tc.pcmCount += len(samples)
}

func (s *opusStream) encodeBufferedFrame(packet []byte) (int, error) {
	tc := s.tc
	frame := tc.pcmRing[tc.pcmStart : tc.pcmStart+samplesPerFrame]
	tc.pcmStart += samplesPerFrame
	tc.pcmCount -= samplesPerFrame
	if tc.pcmCount == 0 {
		tc.pcmStart = 0
	}
	s.applyGain(frame)
	n, err := tc.encoder.Encode(frame, packet)
	if err != nil {
		return 0, failure.Wrap("encode", failure.Codec, err)
	}
	s.emitted = true
	return n, nil
}

func (s *opusStream) applyGain(frame []int16) {
	volume := s.controls.Volume()
	if s.head.outputGain == 0 {
		if volume == 100 {
			return
		}
		if volume == 0 {
			clear(frame)
			return
		}
		for i, sample := range frame {
			// #nosec G115 -- gain is validated 0..100, so scaled PCM remains int16.
			frame[i] = int16(int32(sample) * volume / 100)
		}
		return
	}
	scale := s.gainScale * (float64(volume) / 100.0)
	for i, sample := range frame {
		v := math.Round(float64(sample) * scale)
		if v > math.MaxInt16 {
			v = math.MaxInt16
		} else if v < math.MinInt16 {
			v = math.MinInt16
		}
		frame[i] = int16(v)
	}
}

func (s *opusStream) handleReadError(ctx context.Context, err error, packet []byte) (int, error) {
	if s.parent.Err() != nil {
		s.ended = true
		return 0, context.Cause(s.parent)
	}
	if ctx.Err() != nil {
		s.ended = true
		return 0, context.Cause(ctx)
	}
	if errors.Is(err, io.EOF) {
		s.ended = true
		// Pad any trailing partial PCM frame cleanly with silence (matching pcmStream).
		if s.tc != nil && s.tc.pcmCount > 0 {
			var tail [samplesPerFrame]int16
			copy(tail[:], s.tc.pcmRing[s.tc.pcmStart:s.tc.pcmStart+s.tc.pcmCount])
			s.tc.pcmStart, s.tc.pcmCount = 0, 0
			s.applyGain(tail[:])
			if ensureErr := s.ensureCodec(); ensureErr != nil {
				return 0, ensureErr
			}
			n, encErr := s.tc.encoder.Encode(tail[:], packet)
			if encErr != nil {
				return 0, failure.Wrap("encode", failure.Codec, encErr)
			}
			s.emitted = true
			return n, nil
		}
		return 0, io.EOF
	}
	s.ended = true
	return 0, failure.Wrap("decode", failure.Codec, err)
}

func (s *opusStream) Close() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.src.Close()
	})
	return s.closeErr
}
