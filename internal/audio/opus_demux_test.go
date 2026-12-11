package audio

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hraban/opus"

	"github.com/GrainedLotus515/gobard/internal/playback"
)

func generateOpusFixture(t testing.TB, ext string, durationSec float64) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	path := filepath.Join(t.TempDir(), "fixture."+ext)
	args := []string{
		"-nostdin", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", strconv.FormatFloat(durationSec, 'f', 3, 64),
		"-ac", "2", "-c:a", "libopus", "-b:a", "128k", "-y", path,
	}
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("generate %s fixture: %v: %s", ext, err, out)
	}
	return path
}

func decodeAllFrames(t testing.TB, stream playback.Stream) (frames int, avgEnergy float64) {
	t.Helper()
	dec, err := opus.NewDecoder(48000, 2)
	if err != nil {
		t.Fatal(err)
	}
	var pkt [playback.MaxPacketBytes]byte
	var pcm [960 * 2]int16
	var totalEnergy float64
	for {
		n, err := stream.Next(context.Background(), pkt[:])
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next after %d frames: %v", frames, err)
		}
		if n <= 0 || n > maxDiscordOpus {
			t.Fatalf("unexpected Opus packet length %d", n)
		}
		samples, err := dec.Decode(pkt[:n], pcm[:])
		if err != nil {
			t.Fatalf("opus.Decode frame %d: %v", frames, err)
		}
		if samples != 960 {
			t.Fatalf("frame %d samples = %d, want 960", frames, samples)
		}
		var frameEnergy float64
		for _, s := range pcm {
			frameEnergy += float64(s) * float64(s)
		}
		totalEnergy += frameEnergy / float64(len(pcm))
		frames++
	}
	if frames > 0 {
		avgEnergy = totalEnergy / float64(frames)
	}
	return frames, avgEnergy
}

func TestWebMAndOggOpusPassthroughWithoutFFmpeg(t *testing.T) {
	for _, ext := range []string{"webm", "opus"} {
		t.Run(ext, func(t *testing.T) {
			path := generateOpusFixture(t, ext, 1.0) // 50 frames
			// Clear PATH to prove FFmpeg is never spawned for WebM/Ogg Opus.
			t.Setenv("PATH", "")

			controls, err := playback.NewControls(100)
			if err != nil {
				t.Fatal(err)
			}
			stream, err := OpenFile(context.Background(), path, 0, controls)
			if err != nil {
				t.Fatalf("OpenFile(%s): %v", ext, err)
			}
			defer stream.Close()
			if _, ok := stream.(*opusStream); !ok {
				t.Fatalf("expected *opusStream, got %T", stream)
			}
			frames, energy := decodeAllFrames(t, stream)
			if frames < 48 || frames > 52 {
				t.Fatalf("%s frames = %d, want ~50", ext, frames)
			}
			if energy < 1e6 {
				t.Fatalf("%s decoded audio energy too low: %v", ext, energy)
			}
		})
	}
}

func mustControls(t testing.TB, volume int) *playback.Controls {
	t.Helper()
	c, err := playback.NewControls(volume)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestOpusInProcessVolumeScalingAndMidStreamSwitch(t *testing.T) {
	for _, ext := range []string{"webm", "opus"} {
		t.Run(ext, func(t *testing.T) {
			path := generateOpusFixture(t, ext, 1.0)
			t.Setenv("PATH", "")

			// Full volume (passthrough).
			c100 := mustControls(t, 100)
			s100, err := OpenFile(context.Background(), path, 0, c100)
			if err != nil {
				t.Fatal(err)
			}
			_, e100 := decodeAllFrames(t, s100)
			_ = s100.Close()

			// 50% volume (in-process libopus transcode -> ~25% energy).
			c50 := mustControls(t, 50)
			s50, err := OpenFile(context.Background(), path, 0, c50)
			if err != nil {
				t.Fatal(err)
			}
			frames50, e50 := decodeAllFrames(t, s50)
			_ = s50.Close()
			if frames50 < 48 {
				t.Fatalf("frames50 = %d", frames50)
			}
			ratio := math.Sqrt(e50 / e100)
			if ratio < 0.35 || ratio > 0.65 {
				t.Fatalf("%s volume=50 amplitude ratio = %.3f, want ~0.50", ext, ratio)
			}

			// 0% volume (muted).
			c0 := mustControls(t, 0)
			s0, err := OpenFile(context.Background(), path, 0, c0)
			if err != nil {
				t.Fatal(err)
			}
			_, e0 := decodeAllFrames(t, s0)
			_ = s0.Close()
			if e0 > 100 {
				t.Fatalf("%s muted energy = %v, want ~0", ext, e0)
			}

			// Mid-stream switch: 100 -> 40 -> 100.
			cDyn := mustControls(t, 100)
			sDyn, err := OpenFile(context.Background(), path, 0, cDyn)
			if err != nil {
				t.Fatal(err)
			}
			defer sDyn.Close()
			dec, err := opus.NewDecoder(48000, 2)
			if err != nil {
				t.Fatal(err)
			}
			var pkt [playback.MaxPacketBytes]byte
			var pcm [960 * 2]int16
			count := 0
			for {
				switch count {
				case 10:
					if err := cDyn.SetVolume(40); err != nil {
						t.Fatal(err)
					}
				case 25:
					if err := cDyn.SetVolume(100); err != nil {
						t.Fatal(err)
					}
				}
				n, err := sDyn.Next(context.Background(), pkt[:])
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("mid-stream switch frame %d: %v", count, err)
				}
				if samples, decErr := dec.Decode(pkt[:n], pcm[:]); decErr != nil || samples != 960 {
					t.Fatalf("mid-stream decode frame %d: samples=%d err=%v", count, samples, decErr)
				}
				count++
			}
			if count < 48 {
				t.Fatalf("mid-stream switch count = %d", count)
			}
		})
	}
}

func TestFastSeekWebMAndOgg(t *testing.T) {
	for _, ext := range []string{"webm", "opus"} {
		t.Run(ext, func(t *testing.T) {
			path := generateOpusFixture(t, ext, 10.0) // 500 frames
			t.Setenv("PATH", "")

			controls := mustControls(t, 100)
			start := time.Now()
			stream, err := OpenFile(context.Background(), path, 8*time.Second, controls)
			if err != nil {
				t.Fatalf("seek OpenFile(%s): %v", ext, err)
			}
			defer stream.Close()
			var first [playback.MaxPacketBytes]byte
			n, err := stream.Next(context.Background(), first[:])
			if err != nil || n <= 0 {
				t.Fatalf("first sought packet: n=%d err=%v", n, err)
			}
			seekElapsed := time.Since(start)
			if seekElapsed > 100*time.Millisecond {
				t.Fatalf("%s seek took %v, expected fast container seek", ext, seekElapsed)
			}
			rest, energy := decodeAllFrames(t, stream)
			total := rest + 1
			// 2 seconds remaining = ~100 frames (allow small container/pre-skip margin).
			if total < 92 || total > 108 {
				t.Fatalf("%s sought frames = %d, want ~100", ext, total)
			}
			if energy < 1e6 {
				t.Fatalf("%s sought audio energy too low: %v", ext, energy)
			}
		})
	}
}

type countingReadSeeker struct {
	rs        io.ReadSeeker
	bytesRead int64
}

func (c *countingReadSeeker) Read(p []byte) (int, error) {
	n, err := c.rs.Read(p)
	c.bytesRead += int64(n)
	return n, err
}

func (c *countingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	return c.rs.Seek(offset, whence)
}

func TestWebMLateSeekReadsSmallByteFraction(t *testing.T) {
	path := generateOpusFixture(t, "webm", 180.0)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stripCues := range []bool{false, true} {
		name := "with_cues"
		if stripCues {
			name = "cluster_skip_without_cues"
		}
		t.Run(name, func(t *testing.T) {
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()

			crs := &countingReadSeeker{rs: f}
			br := bufio.NewReaderSize(crs, 8<<10)
			w := &webmSource{
				br:              br,
				seeker:          crs,
				closer:          f,
				segEnd:          -1,
				cuesPos:         -1,
				firstClusterPos: -1,
				timestampScale:  1_000_000,
			}
			if err := w.parseHeaders(); err != nil {
				t.Fatal(err)
			}
			if stripCues {
				w.cuesPos = -1
			}
			if err := w.seekTo(150 * time.Second); err != nil {
				t.Fatalf("seekTo(150s): %v", err)
			}
			s := newOpusStream(context.Background(), w, 150*time.Second, mustControls(t, 100))
			var pkt [playback.MaxPacketBytes]byte
			if n, err := s.Next(context.Background(), pkt[:]); err != nil || n <= 0 {
				t.Fatalf("first sought packet: n=%d err=%v", n, err)
			}
			// Seeking 150s into a 180s (~2.8 MiB) file must read only a tiny
			// header/index fraction (< 5% of file bytes), never preceding packets.
			if crs.bytesRead*20 >= info.Size() {
				t.Fatalf("late seek (%s) read %d of %d bytes (%.1f%%), expected <5%%",
					name, crs.bytesRead, info.Size(), float64(crs.bytesRead)*100/float64(info.Size()))
			}
		})
	}
}

func TestOggSeekSupportsNon20msOpusFrames(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	for _, frameDurMS := range []int{10, 60} {
		t.Run(strconv.Itoa(frameDurMS)+"ms", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fixture.opus")
			args := []string{
				"-nostdin", "-hide_banner", "-loglevel", "error",
				"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
				"-t", "10.000", "-ac", "2", "-c:a", "libopus",
				"-frame_duration", strconv.Itoa(frameDurMS), "-b:a", "128k", "-y", path,
			}
			if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
				t.Fatalf("generate %dms ogg fixture: %v: %s", frameDurMS, err, out)
			}
			t.Setenv("PATH", "")

			stream, err := OpenFile(context.Background(), path, 7*time.Second, mustControls(t, 100))
			if err != nil {
				t.Fatalf("OpenFile(%dms): %v", frameDurMS, err)
			}
			defer stream.Close()
			frames, energy := decodeAllFrames(t, stream)
			// 3 seconds remaining -> 150 normalized 20ms Discord Opus frames.
			if frames < 140 || frames > 160 {
				t.Fatalf("ogg %dms seek to 7s/10s yielded %d 20ms frames, want ~150", frameDurMS, frames)
			}
			if energy < 1e6 {
				t.Fatalf("ogg %dms seek audio energy too low: %v", frameDurMS, energy)
			}
		})
	}
}

func TestFFmpegSupportsLocalHLSAndMPEGTSFallback(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	// Verify yt-dlp live HLS requirements: https/tls/crypto protocols + hls demuxer + mpegts muxer.
	for _, check := range []struct {
		flag, token string
	}{
		{"-protocols", "https"},
		{"-protocols", "tls"},
		{"-protocols", "crypto"},
		{"-demuxers", "hls"},
		{"-muxers", "mpegts"},
	} {
		// #nosec G204 -- constant ffmpeg capability inspection flags in test.
		out, err := exec.Command("ffmpeg", "-hide_banner", check.flag).CombinedOutput()
		if err != nil || !strings.Contains(string(out), check.token) {
			t.Fatalf("ffmpeg %s missing %q: err=%v", check.flag, check.token, err)
		}
	}

	// Build an offline local MPEG-TS segment + HLS playlist and remux it to
	// pipe:1 as MPEG-TS, mirroring yt-dlp's live HLS invocation.
	dir := t.TempDir()
	seg := filepath.Join(dir, "seg0.ts")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.4",
		"-c:a", "libopus", "-f", "mpegts", "-y", seg).CombinedOutput(); err != nil {
		t.Fatalf("create local ts segment: %v: %s", err, out)
	}
	playlist := filepath.Join(dir, "live.m3u8")
	m3u8 := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXTINF:0.4,\nseg0.ts\n#EXT-X-ENDLIST\n"
	if err := os.WriteFile(playlist, []byte(m3u8), 0600); err != nil {
		t.Fatal(err)
	}
	tsOut, err := exec.Command("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
		"-protocol_whitelist", "file,crypto,data",
		"-i", playlist, "-c", "copy", "-f", "mpegts", "pipe:1").Output()
	if err != nil || len(tsOut) < 188 || tsOut[0] != 0x47 {
		t.Fatalf("local HLS->mpegts pipe failed: len=%d err=%v", len(tsOut), err)
	}
	// And prove GoBard's decoder cleanly decodes that MPEG-TS stream to Opus!
	tsPath := filepath.Join(dir, "out.ts")
	if err := os.WriteFile(tsPath, tsOut, 0600); err != nil {
		t.Fatal(err)
	}
	stream, err := OpenFile(context.Background(), tsPath, 0, mustControls(t, 100))
	if err != nil {
		t.Fatalf("OpenFile HLS mpegts output: %v", err)
	}
	defer stream.Close()
	frames, _ := decodeAllFrames(t, stream)
	if frames < 15 {
		t.Fatalf("decoded HLS frames = %d, want >= 15", frames)
	}
}

func TestTryOpenReaderHandlesOpusAndReplaysNonOpus(t *testing.T) {
	webmPath := generateOpusFixture(t, "webm", 0.5)
	webmBytes, err := os.ReadFile(webmPath)
	if err != nil {
		t.Fatal(err)
	}
	oggPath := generateOpusFixture(t, "opus", 0.5)
	oggBytes, err := os.ReadFile(oggPath)
	if err != nil {
		t.Fatal(err)
	}

	// Non-Opus EBML/Matroska (PCM) shares the exact WebM magic bytes and must
	// replay byte-for-byte for FFmpeg fallback.
	nonOpusPath := filepath.Join(t.TempDir(), "nonopus.mkv")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.2", "-c:a", "pcm_s16le", "-f", "matroska", "-y", nonOpusPath).CombinedOutput(); err != nil {
		t.Fatalf("generate non-opus matroska: %v: %s", err, out)
	}
	vorbisBytes, err := os.ReadFile(nonOpusPath)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", "")

	// 1. WebM Opus handled in-process.
	controls := mustControls(t, 100)
	stream, replay, err := TryOpenReader(context.Background(), bytes.NewReader(webmBytes), 0, controls)
	if err != nil || stream == nil || replay != nil {
		t.Fatalf("WebM TryOpenReader: stream=%T replay=%v err=%v", stream, replay, err)
	}
	frames, _ := decodeAllFrames(t, stream)
	_ = stream.Close()
	if frames < 23 || frames > 27 {
		t.Fatalf("WebM reader frames = %d, want ~25", frames)
	}

	// 2. Ogg Opus handled in-process.
	stream, replay, err = TryOpenReader(context.Background(), bytes.NewReader(oggBytes), 0, controls)
	if err != nil || stream == nil || replay != nil {
		t.Fatalf("Ogg TryOpenReader: stream=%T replay=%v err=%v", stream, replay, err)
	}
	frames, _ = decodeAllFrames(t, stream)
	_ = stream.Close()
	if frames < 23 || frames > 27 {
		t.Fatalf("Ogg reader frames = %d, want ~25", frames)
	}

	// 3. WebM Vorbis falls back cleanly without losing a single byte.
	stream, replay, err = TryOpenReader(context.Background(), bytes.NewReader(vorbisBytes), 0, controls)
	if err != nil || stream != nil || replay == nil {
		t.Fatalf("Vorbis TryOpenReader: stream=%T replay=%v err=%v", stream, replay, err)
	}
	got, err := io.ReadAll(replay)
	if err != nil || !bytes.Equal(got, vorbisBytes) {
		t.Fatalf("Vorbis replay mismatch: got %d bytes, want %d bytes, err=%v", len(got), len(vorbisBytes), err)
	}

	// 4. WAV / unknown magic falls back immediately without losing a byte.
	wavStub := []byte("RIFF\x24\x00\x00\x00WAVEfmt payload")
	stream, replay, err = TryOpenReader(context.Background(), bytes.NewReader(wavStub), 0, controls)
	if err != nil || stream != nil || replay == nil {
		t.Fatalf("WAV TryOpenReader: stream=%T replay=%v err=%v", stream, replay, err)
	}
	got, err = io.ReadAll(replay)
	if err != nil || !bytes.Equal(got, wavStub) {
		t.Fatalf("WAV replay mismatch: %q vs %q", got, wavStub)
	}
}

func BenchmarkWebMOpusPassthrough(b *testing.B) {
	path := generateOpusFixture(b, "webm", 20.0) // 1000 frames
	controls := mustControls(b, 100)
	var pkt [playback.MaxPacketBytes]byte
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s, err := OpenFile(context.Background(), path, 0, controls)
		if err != nil {
			b.Fatal(err)
		}
		frames := 0
		for {
			_, err := s.Next(context.Background(), pkt[:])
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
			frames++
		}
		_ = s.Close()
		if frames < 990 {
			b.Fatalf("frames = %d", frames)
		}
	}
}

func BenchmarkWebMOpusInProcessTranscode(b *testing.B) {
	path := generateOpusFixture(b, "webm", 20.0) // 1000 frames
	controls := mustControls(b, 85)
	var pkt [playback.MaxPacketBytes]byte
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s, err := OpenFile(context.Background(), path, 0, controls)
		if err != nil {
			b.Fatal(err)
		}
		frames := 0
		for {
			_, err := s.Next(context.Background(), pkt[:])
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
			frames++
		}
		_ = s.Close()
		if frames < 990 {
			b.Fatalf("frames = %d", frames)
		}
	}
}

func BenchmarkWebMOpusFFmpegPath(b *testing.B) {
	path := generateOpusFixture(b, "webm", 20.0) // 1000 frames
	controls := mustControls(b, 85)
	var pkt [playback.MaxPacketBytes]byte
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		f, err := os.Open(path)
		if err != nil {
			b.Fatal(err)
		}
		s, err := Decode(context.Background(), f, 0, controls)
		_ = f.Close()
		if err != nil {
			b.Fatal(err)
		}
		frames := 0
		for {
			_, err := s.Next(context.Background(), pkt[:])
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
			frames++
		}
		_ = s.Close()
		if frames < 990 {
			b.Fatalf("frames = %d", frames)
		}
	}
}

func BenchmarkWebMSeek150sInProcess(b *testing.B) {
	path := generateOpusFixture(b, "webm", 180.0)
	controls := mustControls(b, 100)
	var pkt [playback.MaxPacketBytes]byte
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s, err := OpenFile(context.Background(), path, 150*time.Second, controls)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := s.Next(context.Background(), pkt[:]); err != nil {
			b.Fatal(err)
		}
		_ = s.Close()
	}
}

func BenchmarkWebMSeek150sFFmpegPipe(b *testing.B) {
	path := generateOpusFixture(b, "webm", 180.0)
	controls := mustControls(b, 100)
	var pkt [playback.MaxPacketBytes]byte
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		f, err := os.Open(path)
		if err != nil {
			b.Fatal(err)
		}
		s, err := Decode(context.Background(), f, 150*time.Second, controls)
		_ = f.Close()
		if err != nil {
			b.Fatal(err)
		}
		if _, err := s.Next(context.Background(), pkt[:]); err != nil {
			b.Fatal(err)
		}
		_ = s.Close()
	}
}
