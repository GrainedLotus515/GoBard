package source

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GrainedLotus515/gobard/internal/failure"
	"github.com/GrainedLotus515/gobard/internal/processlimit"
)

const (
	workerMaxIdle      = 2
	workerMaxRequests  = 64
	workerIdleTimeout  = 2 * time.Minute
	workerLineMaxBytes = maxMetadataBytes + 4096
)

var errWorkerUnavailable = errors.New("warm yt-dlp worker unavailable")

// embeddedWorkerScript imports yt_dlp once and serves bounded JSON-line
// metadata + direct-audio-URL extraction requests over stdin/stdout without
// writing bytecode or touching the read-only root filesystem.
const embeddedWorkerScript = `
import json, os, shutil, sys

def ensure_ytdlp():
    try:
        import yt_dlp
        return yt_dlp
    except ImportError:
        exe = shutil.which("yt-dlp")
        if exe and os.path.isfile(exe):
            sys.path.insert(0, exe)
            import yt_dlp
            return yt_dlp
        raise

yt_dlp = ensure_ytdlp()
sys.stdout.write("READY\n")
sys.stdout.flush()

class QuietLogger:
    def __init__(self):
        self.errors = []
    def debug(self, msg): pass
    def warning(self, msg): pass
    def error(self, msg):
        if len(self.errors) < 8:
            self.errors.append(str(msg)[:512])

def pick_direct_audio(info):
    if info.get("is_live"):
        return None
    req = info.get("requested_formats")
    cand = req[0] if isinstance(req, list) and req else info
    url = cand.get("url") or ""
    proto = (cand.get("protocol") or "").lower()
    if not url.startswith("https://"):
        return None
    if proto not in ("", "https", "http"):
        return None
    if cand.get("fragments"):
        return None
    headers = {}
    for k, v in (cand.get("http_headers") or {}).items():
        if isinstance(k, str) and isinstance(v, str):
            headers[k] = v
    return {
        "url": url,
        "headers": headers,
        "filesize": cand.get("filesize") or 0,
    }

def project_entry(item):
    if not isinstance(item, dict):
        return None
    out = {
        "id": item.get("id") or "",
        "title": item.get("title") or "",
        "uploader": item.get("uploader") or item.get("channel") or "",
        "duration": item.get("duration") or 0,
        "is_live": bool(item.get("is_live")),
        "thumbnail": item.get("thumbnail") or "",
    }
    direct = pick_direct_audio(item)
    if direct:
        out["direct"] = direct
    return out

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    logger = QuietLogger()
    try:
        req = json.loads(line)
        arg = req["arg"]
        max_tracks = int(req.get("max_tracks") or 1)
        is_playlist = bool(req.get("playlist"))
        opts = {
            "ignoreconfig": True,
            "quiet": True,
            "no_warnings": True,
            "skip_download": True,
            "retries": 0,
            "extractor_retries": 0,
            "socket_timeout": 15,
            "playlistend": max_tracks,
            "format": "bestaudio[ext=webm]/bestaudio",
            "logger": logger,
            "extract_flat": "in_playlist" if is_playlist else False,
            "noplaylist": not is_playlist,
        }
        with yt_dlp.YoutubeDL(opts) as ydl:
            info = ydl.extract_info(arg, download=False)
        if not isinstance(info, dict):
            resp = {"error": "; ".join(logger.errors) or "no metadata returned"}
        elif "entries" in info and info["entries"] is not None:
            entries = []
            for e in info["entries"]:
                if e is None:
                    continue
                if isinstance(e, dict) and e.get("entries"):
                    entries.append({"id": e.get("id") or "", "entries": [{}]})
                    break
                entries.append(project_entry(e))
                if len(entries) > max_tracks:
                    break
            resp = {"data": {"entries": entries}}
        else:
            resp = {"data": project_entry(info)}
    except Exception as exc:
        err_text = "; ".join(logger.errors) if logger.errors else str(exc)[:1024]
        resp = {"error": err_text}
    sys.stdout.write(json.dumps(resp, separators=(",", ":")) + "\n")
    sys.stdout.flush()
`

type workerRequest struct {
	Arg       string `json:"arg"`
	MaxTracks int    `json:"max_tracks"`
	Playlist  bool   `json:"playlist"`
}

type workerDirect struct {
	URL      string            `json:"url"`
	Headers  map[string]string `json:"headers"`
	Filesize int64             `json:"filesize"`
}

type workerResponse struct {
	Data  json.RawMessage `json:"data"`
	Error string          `json:"error"`
}

// WorkerPool maintains a small, bounded pool of warm Python yt-dlp worker
// processes so repeated /play commands avoid paying ~430 ms of Python zipapp
// import overhead on every request. All workers are bounded by limiter,
// recycled periodically, idle-reaped, and forcefully killed and joined on Close.
type WorkerPool struct {
	limiter     *processlimit.Limiter
	pythonBin   string
	script      string
	maxIdle     int
	idleTimeout time.Duration
	disabled    atomic.Bool

	mu       sync.Mutex
	closed   bool
	idle     []*ytWorker
	active   map[*ytWorker]struct{}
	inflight sync.WaitGroup
	reapStop chan struct{}
	reapDone chan struct{}
	once     sync.Once
}

type ytWorker struct {
	cmd         *exec.Cmd
	cancel      context.CancelFunc
	stdin       io.WriteCloser
	stdout      *bufio.Reader
	stderr      failure.Diagnostic
	releaseSlot func()
	requests    int
	lastUsed    time.Time
	killOnce    sync.Once
}

func NewWorkerPool(limiter *processlimit.Limiter) *WorkerPool {
	maxIdle := workerMaxIdle
	if limiter != nil && limiter.Capacity() < maxIdle {
		maxIdle = max(1, limiter.Capacity())
	}
	p := &WorkerPool{
		limiter:     limiter,
		pythonBin:   "python3",
		script:      embeddedWorkerScript,
		maxIdle:     maxIdle,
		idleTimeout: workerIdleTimeout,
		active:      make(map[*ytWorker]struct{}),
		reapStop:    make(chan struct{}),
		reapDone:    make(chan struct{}),
	}
	if limiter != nil {
		limiter.SetReclaimer(p.reclaimIdle)
	}
	go p.reapLoop()
	return p
}

// reclaimIdle terminates and joins the oldest idle resident worker so its
// processlimit slot returns immediately to another caller (e.g., live HLS
// extraction) without ever exceeding YTDLP_MAX_CONCURRENCY.
func (p *WorkerPool) reclaimIdle() bool {
	p.mu.Lock()
	if len(p.idle) == 0 {
		p.mu.Unlock()
		return false
	}
	w := p.idle[0]
	copy(p.idle, p.idle[1:])
	p.idle[len(p.idle)-1] = nil
	p.idle = p.idle[:len(p.idle)-1]
	p.mu.Unlock()
	w.killAndWait()
	return true
}

func (p *WorkerPool) reapLoop() {
	defer close(p.reapDone)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.reapStop:
			return
		case now := <-ticker.C:
			var expired []*ytWorker
			p.mu.Lock()
			kept := p.idle[:0]
			for _, w := range p.idle {
				if now.Sub(w.lastUsed) >= p.idleTimeout {
					expired = append(expired, w)
				} else {
					kept = append(kept, w)
				}
			}
			p.idle = kept
			p.mu.Unlock()
			for _, w := range expired {
				w.killAndWait()
			}
		}
	}
}

func (p *WorkerPool) Close() {
	p.once.Do(func() {
		if p.limiter != nil {
			p.limiter.SetReclaimer(nil)
		}
		close(p.reapStop)
		<-p.reapDone
		p.mu.Lock()
		p.closed = true
		idle := p.idle
		p.idle = nil
		active := make([]*ytWorker, 0, len(p.active))
		for w := range p.active {
			active = append(active, w)
		}
		p.mu.Unlock()
		for _, w := range active {
			w.cancel()
		}
		p.inflight.Wait()
		for _, w := range idle {
			w.killAndWait()
		}
	})
}

func (p *WorkerPool) Extract(ctx context.Context, req workerRequest) (json.RawMessage, error) {
	if p == nil || p.disabled.Load() {
		return nil, errWorkerUnavailable
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, context.Canceled
	}
	p.inflight.Add(1)
	p.mu.Unlock()
	defer p.inflight.Done()

	w, err := p.borrow(ctx)
	if err != nil {
		return nil, err
	}

	resp, err := w.call(ctx, req)
	if err != nil {
		p.discard(w)
		return nil, err
	}
	w.requests++
	w.lastUsed = time.Now()
	if ctx.Err() != nil || w.requests >= workerMaxRequests {
		p.discard(w)
	} else {
		p.releaseWorker(w)
	}
	// A complete extractor error is a reply from a healthy worker. Each
	// request creates its own YoutubeDL instance, so a fallback search can
	// reuse the Python imports even when the original video was unavailable.
	if resp.Error != "" {
		var diag failure.Diagnostic
		if _, err := diag.Write([]byte(resp.Error)); err != nil {
			return nil, failure.Wrap("metadata", failure.Source, err)
		}
		return nil, diag.Failure("metadata", failure.Source, errors.New("extractor error"))
	}
	return resp.Data, nil
}

func (p *WorkerPool) borrow(ctx context.Context) (*ytWorker, error) {
	if err := ctx.Err(); err != nil {
		return nil, failure.Wrap("metadata_admission", failure.Source, err)
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, context.Canceled
	}
	if n := len(p.idle); n > 0 {
		// Idle workers already retain their processlimit slot until killed.
		w := p.idle[n-1]
		p.idle[n-1] = nil
		p.idle = p.idle[:n-1]
		p.active[w] = struct{}{}
		p.mu.Unlock()
		return w, nil
	}
	p.mu.Unlock()

	release, err := p.limiter.Acquire(ctx)
	if err != nil {
		return nil, failure.Wrap("metadata_admission", failure.Source, err)
	}
	w, err := p.spawn(ctx, release)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		w.killAndWait()
		return nil, context.Canceled
	}
	p.active[w] = struct{}{}
	p.mu.Unlock()
	return w, nil
}

func (p *WorkerPool) releaseWorker(w *ytWorker) {
	p.mu.Lock()
	delete(p.active, w)
	if p.closed || len(p.idle) >= p.maxIdle {
		p.mu.Unlock()
		w.killAndWait()
		return
	}
	p.idle = append(p.idle, w)
	p.mu.Unlock()
}

func (p *WorkerPool) discard(w *ytWorker) {
	p.mu.Lock()
	delete(p.active, w)
	p.mu.Unlock()
	w.killAndWait()
}

func (p *WorkerPool) spawn(ctx context.Context, releaseSlot func()) (*ytWorker, error) {
	if _, err := exec.LookPath(p.pythonBin); err != nil {
		releaseSlot()
		p.disabled.Store(true)
		return nil, errWorkerUnavailable
	}
	// #nosec G118 -- worker lifetime is owned by WorkerPool and killed on discard/Close.
	wctx, cancel := context.WithCancel(context.Background())
	// #nosec G204 -- constructor-owned python binary and embedded static script.
	cmd := exec.CommandContext(wctx, p.pythonBin, "-B", "-u", "-c", p.script)
	configureProcess(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		releaseSlot()
		return nil, errWorkerUnavailable
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		_ = stdin.Close()
		releaseSlot()
		return nil, errWorkerUnavailable
	}
	w := &ytWorker{cmd: cmd, cancel: cancel, stdin: stdin, stdout: bufio.NewReaderSize(stdoutPipe, 64<<10), releaseSlot: releaseSlot, lastUsed: time.Now()}
	cmd.Stderr = &w.stderr
	if err := cmd.Start(); err != nil {
		cancel()
		_ = stdin.Close()
		releaseSlot()
		p.disabled.Store(true)
		return nil, errWorkerUnavailable
	}

	// Wait for READY banner bounded by ctx (so cancellation kills the worker).
	line, err := w.readLine(ctx)
	if err != nil || string(bytes.TrimSpace(line)) != "READY" {
		w.killAndWait()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// If python couldn't import yt_dlp (e.g. bench-extractor.sh shell stub),
		// disable the warm pool cleanly so callers use the direct subprocess path.
		p.disabled.Store(true)
		return nil, errWorkerUnavailable
	}
	return w, nil
}

func (w *ytWorker) call(ctx context.Context, req workerRequest) (workerResponse, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return workerResponse{}, failure.Wrap("metadata", failure.Source, err)
	}
	payload = append(payload, '\n')
	if _, err := w.stdin.Write(payload); err != nil {
		return workerResponse{}, failure.Wrap("metadata", failure.Source, err)
	}
	line, err := w.readLine(ctx)
	if err != nil {
		if errors.Is(err, errMetadataLimit) {
			w.killAndWait()
			return workerResponse{}, failure.Wrap("metadata", failure.Source, errMetadataLimit)
		}
		if ctx.Err() != nil {
			w.killAndWait()
			return workerResponse{}, failure.Wrap("metadata", failure.Source, ctx.Err())
		}
		// Kill and join the subprocess before reading w.stderr so exec.Cmd's
		// stderr copier has completely finished (no race and no lost diagnostics).
		w.killAndWait()
		return workerResponse{}, w.stderr.Failure("metadata", failure.Source, err)
	}
	var resp workerResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return workerResponse{}, failure.Wrap("metadata_decode", failure.Source, err)
	}
	hasData, hasError := len(resp.Data) > 0, resp.Error != ""
	if hasData == hasError {
		return workerResponse{}, failure.Wrap("metadata_decode", failure.Source, errors.New("invalid worker response"))
	}
	return resp, nil
}

func (w *ytWorker) readLine(ctx context.Context) ([]byte, error) {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		w.cancel()
		close(done)
	})
	defer func() {
		if !stop() {
			<-done
		}
	}()

	var buf bytes.Buffer
	for {
		frag, isPrefix, err := w.stdout.ReadLine()
		if len(frag) > 0 {
			if buf.Len()+len(frag) > workerLineMaxBytes {
				w.cancel()
				return nil, errMetadataLimit
			}
			buf.Write(frag)
		}
		if err != nil {
			return nil, err
		}
		if !isPrefix {
			return buf.Bytes(), nil
		}
	}
}

func (w *ytWorker) killAndWait() {
	w.killOnce.Do(func() {
		w.cancel()
		_ = w.stdin.Close()
		// Wait joins the terminated worker process; exit status after intentional
		// cancel/EOF is expected and ignored. Release the processlimit slot only
		// after the OS process has actually exited.
		_ = w.cmd.Wait() //nolint:errcheck // Process exit error is expected after cancel.
		if w.releaseSlot != nil {
			w.releaseSlot()
		}
	})
}
