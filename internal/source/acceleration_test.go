package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/log"

	"github.com/GrainedLotus515/gobard/internal/cache"
	"github.com/GrainedLotus515/gobard/internal/playback"
	"github.com/GrainedLotus515/gobard/internal/processlimit"
)

func generateWebMBytes(t testing.TB, duration string) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	path := filepath.Join(t.TempDir(), "sample.webm")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", duration,
		"-ac", "2", "-c:a", "libopus", "-b:a", "128k", "-y", path).CombinedOutput(); err != nil {
		t.Fatalf("generate webm: %v: %s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestDirectHTTPDownloadRangeAndMidStreamRetry(t *testing.T) {
	payload := generateWebMBytes(t, "1.0")
	var rangeReqs atomic.Int32
	var failedOnce atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected credential header leaked: %v", r.Header)
		}
		rangeReqs.Add(1)
		rng := r.Header.Get("Range")
		var start, end int64
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write(payload); err != nil {
				t.Errorf("write full payload: %v", err)
			}
			return
		}
		if end >= int64(len(payload)) {
			end = int64(len(payload)) - 1
		}
		// Inject a mid-stream truncation once to verify Range resumption.
		if start == 0 && !failedOnce.Swap(true) {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
			w.Header().Set("Content-Length", fmt.Sprintf("%d", end-start+1))
			w.WriteHeader(http.StatusPartialContent)
			cut := min(len(payload), 2048)
			if _, err := w.Write(payload[:cut]); err != nil {
				t.Errorf("write partial chunk: %v", err)
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Hijack and hard-close socket to trigger unexpected EOF mid-chunk.
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		if _, err := w.Write(payload[start : end+1]); err != nil {
			t.Errorf("write range chunk: %v", err)
		}
	}))
	defer srv.Close()

	store, err := cache.NewCache(t.TempDir(), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	limiter := processlimit.New(1)
	opener, err := NewYouTubeOpener(limiter, store, log.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	// Point executable to nonexistent path to prove neither yt-dlp nor FFmpeg runs!
	opener.executable = "/nonexistent-ytdlp"
	opener.httpClient = newSafeMediaClient(nil, true)
	streams := NewStreamCache()
	streams.put(testMediaURL, resolvedStream{
		url:     srv.URL + "/audio.webm",
		headers: sanitizeDirectHeaders(map[string]string{"User-Agent": "GoBardTest/1", "Cookie": "secret=1", "Authorization": "Bearer secret"}),
	})
	opener.ConfigureAcceleration(nil, streams)

	// Also prove FFmpeg is never spawned during direct-HTTP WebM Opus playback.
	t.Setenv("PATH", "")

	// Pin the single limiter slot beforehand to prove direct HTTP does NOT hold
	// or wait on a yt-dlp process slot!
	release, err := limiter.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	result := runSource(t, opener, playback.Request{MediaID: testMediaURL})
	if result.Outcome != playback.Completed || result.Frames < 48 {
		t.Fatalf("direct HTTP WebM result = %+v, failure = %+v", result, result.Failure)
	}
	if rangeReqs.Load() < 2 {
		t.Fatalf("expected Range retry, got %d requests", rangeReqs.Load())
	}
	// Verify it also cached to disk cleanly.
	if lease, ok := store.Acquire(cache.GenerateKey(testMediaURL)); !ok {
		t.Fatal("direct HTTP download did not commit to disk cache")
	} else {
		lease.Release()
	}
}

func TestSafeMediaClientBlocksLoopbackAndPrivateIPs(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := newSafeMediaClient(nil, false)
	for _, raw := range []string{
		srv.URL, // 127.0.0.1 loopback
		"https://127.0.0.1/audio",
		"https://localhost/audio",
		"https://169.254.169.254/latest/meta-data",
	} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			t.Fatalf("safe media client allowed unsafe address %s", raw)
		}
	}
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"https://rr1---sn-abc123.googlevideo.com/videoplayback?id=1", true},
		{"https://rr1---sn-abc123.googlevideo.com:443/videoplayback?id=1", true},
		{"https://googlevideo.com/videoplayback", true},
		{"https://rr1---sn-abc123.googlevideo.com:8443/videoplayback", false},
		{"https://user:pass@rr1---sn-abc123.googlevideo.com/videoplayback", false},
		{"https://evil.example.com/audio.webm", false},
		{"https://googlevideo.com.evil.com/audio.webm", false},
		{"http://rr1---sn-abc123.googlevideo.com/videoplayback", false},
	} {
		if got := isSafeDirectHTTPSURL(tc.raw); got != tc.want {
			t.Fatalf("isSafeDirectHTTPSURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	// Verify CheckRedirect enforces the YouTube media origin policy on redirects.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://evil.example.com/audio.webm", nil)
	if err != nil {
		t.Fatal(err)
	}
	origReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://rr1---sn-abc.googlevideo.com/videoplayback", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.CheckRedirect(req, []*http.Request{origReq}); !errors.Is(err, errUnsafeDirectURL) {
		t.Fatalf("cross-origin redirect err = %v, want errUnsafeDirectURL", err)
	}
}

func TestDirectHTTPRejectsMismatchedOrTruncatedResponses(t *testing.T) {
	cases := []struct {
		name          string
		contentLength int64
		handler       http.HandlerFunc
	}{
		{
			name: "mismatched_content_range_start",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Range", "bytes 10-19/100")
				w.WriteHeader(http.StatusPartialContent)
				if _, err := w.Write([]byte("0123456789")); err != nil {
					t.Errorf("write: %v", err)
				}
			},
		},
		{
			name: "empty_partial_content",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Range", "bytes 0-9/10")
				w.WriteHeader(http.StatusPartialContent)
			},
		},
		{
			name: "missing_content_range_on_206",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusPartialContent)
				if _, err := w.Write([]byte("0123456789")); err != nil {
					t.Errorf("write: %v", err)
				}
			},
		},
		{
			name: "truncated_200_body",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(http.StatusOK)
				if _, err := w.Write([]byte("short")); err != nil {
					t.Errorf("write: %v", err)
				}
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
					}
				}
			},
		},
		{
			name:          "short_200_below_known_filesize",
			contentLength: 100,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "5")
				w.WriteHeader(http.StatusOK)
				if _, err := w.Write([]byte("12345")); err != nil {
					t.Errorf("write: %v", err)
				}
			},
		},
		{
			name:          "wildcard_206_past_known_total",
			contentLength: 10,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Range", "bytes 0-19/*")
				w.Header().Set("Content-Length", "20")
				w.WriteHeader(http.StatusPartialContent)
				if _, err := w.Write([]byte("01234567890123456789")); err != nil {
					t.Errorf("write: %v", err)
				}
			},
		},
		{
			name:          "oversized_chunked_206_with_read_error",
			contentLength: 10,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Range", "bytes 0-9/10")
				w.WriteHeader(http.StatusPartialContent)
				if _, err := w.Write([]byte("0123456789EXTRA")); err != nil {
					t.Errorf("write: %v", err)
				}
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
					}
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			client := newSafeMediaClientWithTimeout(nil, 2*time.Second, true)
			var forwarded int64
			err := downloadHTTP(context.Background(), client, resolvedStream{
				url:           srv.URL + "/audio",
				contentLength: tc.contentLength,
			}, func(p []byte) error {
				forwarded += int64(len(p))
				return nil
			})
			if err == nil {
				t.Fatalf("%s unexpectedly succeeded", tc.name)
			}
			if tc.contentLength > 0 && forwarded > tc.contentLength {
				t.Fatalf("%s forwarded %d bytes exceeding known total %d", tc.name, forwarded, tc.contentLength)
			}
		})
	}
}

func TestDirectHTTPStallTimeoutIgnoresBufferBackpressure(t *testing.T) {
	// 1. Mid-body stall from CDN must fail within read timeout instead of hanging.
	stallRelease := make(chan struct{})
	stallSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-1023/1024")
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusPartialContent)
		if _, err := w.Write([]byte("partial")); err != nil {
			return
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-stallRelease
	}))
	defer func() {
		close(stallRelease)
		stallSrv.Close()
	}()

	fastTimeoutClient := newSafeMediaClientWithTimeout(nil, 100*time.Millisecond, true)
	start := time.Now()
	err := downloadHTTP(context.Background(), fastTimeoutClient, resolvedStream{url: stallSrv.URL + "/stall"}, func([]byte) error {
		return nil
	})
	if err == nil {
		t.Fatal("stalled CDN unexpectedly succeeded")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("stalled CDN took %v, expected prompt read idle timeout", time.Since(start))
	}

	// 2. Slow consumer backpressure longer than readTimeout must NOT cause a false timeout.
	payload := make([]byte, 96<<10) // 3 blocks so onChunk runs multiple times
	fastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		if _, err := w.Write(payload); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer fastSrv.Close()

	var received int
	err = downloadHTTP(context.Background(), fastTimeoutClient, resolvedStream{url: fastSrv.URL + "/fast"}, func(p []byte) error {
		if received == 0 {
			time.Sleep(180 * time.Millisecond) // > 100ms readTimeout while buffer is full
		}
		received += len(p)
		return nil
	})
	if err != nil {
		t.Fatalf("slow consumer triggered false read timeout: %v", err)
	}
	if received != len(payload) {
		t.Fatalf("received %d bytes, want %d", received, len(payload))
	}
}

func TestWarmWorkerStderrExitRaceAndDiagnostic(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	limiter := processlimit.New(1)
	pool := NewWorkerPool(limiter)
	defer pool.Close()

	// Worker prints READY, then on first request writes a diagnostic to stderr
	// and exits without writing stdout — must join stderr cleanly under -race.
	pool.script = `
import sys
sys.stdout.write("READY\n")
sys.stdout.flush()
sys.stdin.readline()
sys.stderr.write("ERROR: Video unavailable\n")
sys.stderr.flush()
sys.exit(1)
`
	_, err := pool.Extract(context.Background(), workerRequest{Arg: "x", MaxTracks: 1})
	if err == nil {
		t.Fatal("expected error when worker exits with stderr")
	}
}

func TestWarmWorkerPoolAccountsIdleWorkersInSharedProcessBudget(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	// Single-slot shared budget (YTDLP_MAX_CONCURRENCY=1).
	limiter := processlimit.New(1)
	pool := NewWorkerPool(limiter)
	defer pool.Close()

	pool.script = `
import json, os, sys
sys.stdout.write("READY\n")
sys.stdout.flush()
for line in sys.stdin:
    resp = {"data": {"id": "abc12345678", "title": f"pid-{os.getpid()}", "uploader": "Artist", "duration": 60}}
    sys.stdout.write(json.dumps(resp) + "\n")
    sys.stdout.flush()
`
	// 1. First extract leaves 1 warm worker idle holding the 1 shared slot.
	raw1, err := pool.Extract(context.Background(), workerRequest{Arg: "a", MaxTracks: 1})
	if err != nil {
		t.Fatal(err)
	}
	// 2. Second extract reuses the exact same idle worker without reclaiming it.
	raw2, err := pool.Extract(context.Background(), workerRequest{Arg: "b", MaxTracks: 1})
	if err != nil {
		t.Fatal(err)
	}
	if string(raw1) != string(raw2) {
		t.Fatalf("expected warm worker reuse: %s vs %s", raw1, raw2)
	}

	// 3. Another caller (e.g., live HLS openSubprocess) acquiring from the same
	// limiter must immediately reclaim & terminate the idle worker rather than
	// deadlocking or exceeding the 1-process cap.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	release, err := limiter.Acquire(ctx)
	if err != nil {
		t.Fatalf("shared limiter could not reclaim idle warm worker: %v", err)
	}
	pool.mu.Lock()
	idleAfterReclaim := len(pool.idle)
	pool.mu.Unlock()
	if idleAfterReclaim != 0 {
		t.Fatalf("idle workers after reclaim = %d, want 0 (process cap exceeded)", idleAfterReclaim)
	}
	release()

	// 4. Subsequent extract spawns a new worker cleanly after the slot returns.
	raw3, err := pool.Extract(context.Background(), workerRequest{Arg: "c", MaxTracks: 1})
	if err != nil {
		t.Fatal(err)
	}
	if string(raw3) == string(raw1) {
		t.Fatalf("reclaimed worker PID unexpectedly matched new worker: %s", raw3)
	}
}

func TestWarmWorkerPoolReusesProcessAndClosesCleanly(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	limiter := processlimit.New(2)
	pool := NewWorkerPool(limiter)
	defer pool.Close()

	// Lightweight mock worker script speaking the exact same JSON-line protocol
	// (prints PID in title so we prove process reuse across multiple requests!).
	pool.script = `
import json, os, sys
sys.stdout.write("READY\n")
sys.stdout.flush()
for line in sys.stdin:
    req = json.loads(line)
    resp = {"data": {
        "id": "abc12345678",
        "title": f"pid-{os.getpid()}",
        "uploader": "Artist",
        "duration": 60,
        "direct": {"url": "https://rr1---sn-test.googlevideo.com/videoplayback?id=1", "headers": {"User-Agent": "UA", "Cookie": "drop"}, "filesize": 12345}
    }}
    sys.stdout.write(json.dumps(resp) + "\n")
    sys.stdout.flush()
`
	resolver, err := NewResolver(limiter, 50)
	if err != nil {
		t.Fatal(err)
	}
	streams := NewStreamCache()
	resolver.ConfigureAcceleration(pool, streams)

	t1, err := resolver.Resolve(context.Background(), "https://www.youtube.com/watch?v=abc12345678")
	if err != nil || len(t1) != 1 {
		t.Fatalf("first resolve: %v %+v", err, t1)
	}
	t2, err := resolver.Resolve(context.Background(), "https://www.youtube.com/watch?v=abc12345678")
	if err != nil || len(t2) != 1 {
		t.Fatalf("second resolve: %v %+v", err, t2)
	}
	if t1[0].Title != t2[0].Title || !strings.HasPrefix(t1[0].Title, "pid-") {
		t.Fatalf("worker process was not reused: %q vs %q", t1[0].Title, t2[0].Title)
	}
	// Verify direct stream URL was stashed privately in StreamCache, NOT in Track!
	cached, ok := streams.get(t1[0].MediaID)
	if !ok || cached.url != "https://rr1---sn-test.googlevideo.com/videoplayback?id=1" {
		t.Fatalf("missing cached direct stream: %+v %v", cached, ok)
	}
	if _, hasCookie := cached.headers["Cookie"]; hasCookie {
		t.Fatal("cookie header survived sanitization")
	}
	if strings.Contains(fmt.Sprintf("%+v", t1[0]), "googlevideo.com") {
		t.Fatal("signed direct URL leaked into media.Track")
	}

	// Verify Close joins cleanly and rejects subsequent requests.
	pool.Close()
	if _, err := pool.Extract(context.Background(), workerRequest{Arg: "x", MaxTracks: 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("closed pool extract = %v, want context.Canceled", err)
	}
}

func BenchmarkWarmWorkerVsColdProcess(b *testing.B) {
	if _, err := exec.LookPath("python3"); err != nil {
		b.Skip("python3 unavailable")
	}
	// Compare real yt_dlp import warm-worker latency vs cold yt-dlp subprocess.
	if err := exec.Command("python3", "-c", "import yt_dlp").Run(); err != nil {
		b.Skip("yt_dlp python module unavailable")
	}
	b.Run("WarmWorkerIPC", func(b *testing.B) {
		limiter := processlimit.New(1)
		pool := NewWorkerPool(limiter)
		defer pool.Close()
		pool.script = `
import json, sys, yt_dlp
sys.stdout.write("READY\n")
sys.stdout.flush()
for line in sys.stdin:
    req = json.loads(line)
    sys.stdout.write(json.dumps({"data": {"id": "abc12345678", "title": yt_dlp.version.__version__}}) + "\n")
    sys.stdout.flush()
`
		// Warm up once (one-time import cost amortized across up to 64 requests).
		if _, err := pool.Extract(context.Background(), workerRequest{Arg: "warm", MaxTracks: 1}); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for b.Loop() {
			raw, err := pool.Extract(context.Background(), workerRequest{Arg: "warm", MaxTracks: 1})
			if err != nil {
				b.Fatal(err)
			}
			var entry metadataEntry
			if err := json.Unmarshal(raw, &entry); err != nil || entry.Title == "" {
				b.Fatal(err)
			}
		}
	})
	b.Run("ColdSubprocessImport", func(b *testing.B) {
		for b.Loop() {
			out, err := exec.Command("yt-dlp", "--ignore-config", "--version").Output()
			if err != nil || len(out) == 0 {
				b.Fatal(err)
			}
		}
	})
}
