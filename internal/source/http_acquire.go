package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/GrainedLotus515/gobard/internal/failure"
	"github.com/GrainedLotus515/gobard/internal/sourceurl"
)

const (
	httpChunkBytes      = 512 << 10 // 512 KiB per HTTP Range chunk
	httpMaxRedirects    = 5
	httpChunkRetries    = 2
	httpMaxHeaderLen    = 512
	httpMaxStreamSize   = 1 << 30 // 1 GiB sanity ceiling
	httpReadIdleTimeout = 30 * time.Second
)

var (
	errUnsafeDirectURL = errors.New("unsafe direct media URL")
	errDirectHTTP      = errors.New("direct HTTP media fetch failed")
)

// readTimeoutConn bounds each individual network Read so a stalled CDN cannot
// pin an active attempt indefinitely, while clearing the deadline immediately
// on return so time spent blocked on a full playback ring never triggers a
// false network timeout.
type readTimeoutConn struct {
	net.Conn
	timeout time.Duration
}

func (c *readTimeoutConn) Read(p []byte) (int, error) {
	if c.timeout > 0 {
		if err := c.SetReadDeadline(time.Now().Add(c.timeout)); err != nil {
			return 0, err
		}
		defer func() {
			// Clear the deadline once bytes arrive or Read returns; best-effort
			// on already-closed sockets.
			if err := c.SetReadDeadline(time.Time{}); err != nil {
				return
			}
		}()
	}
	return c.Conn.Read(p)
}

// sanitizeDirectHeaders keeps only safe, bounded, non-credential HTTP headers
// needed for public media CDN requests. Cookies and Authorization are always
// dropped so no personal session state can cross this boundary.
func sanitizeDirectHeaders(raw map[string]string) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]string, 4)
	for k, v := range raw {
		v = strings.TrimSpace(v)
		if v == "" || len(v) > httpMaxHeaderLen || strings.ContainsAny(v, "\r\n") {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "user-agent":
			out["User-Agent"] = strings.Clone(v)
		case "accept":
			out["Accept"] = strings.Clone(v)
		case "accept-language":
			out["Accept-Language"] = strings.Clone(v)
		case "referer":
			if strings.HasPrefix(v, "https://") && sourceurl.IsPublicHTTPURL(v) {
				out["Referer"] = strings.Clone(v)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// isSafeDirectHTTPSURL enforces GoBard's provider-specific destination boundary
// for YouTube direct media streams: HTTPS on the default port (443), no
// userinfo, and a YouTube media CDN origin (*.googlevideo.com). Non-matching
// URLs fall back cleanly to the yt-dlp extractor path.
func isSafeDirectHTTPSURL(raw string) bool {
	if len(raw) == 0 || len(raw) > 8192 {
		return false
	}
	parsed, err := url.ParseRequestURI(raw)
	if err != nil || parsed == nil || !strings.EqualFold(parsed.Scheme, "https") {
		return false
	}
	if parsed.User != nil {
		return false
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" || (host != "googlevideo.com" && !strings.HasSuffix(host, ".googlevideo.com")) {
		return false
	}
	return sourceurl.IsPublicHTTPURL(raw)
}

// newSafeMediaClient constructs an HTTP client that resolves DNS and verifies
// every destination IP against sourceurl.IsPublicIP before opening a TCP
// socket, enforces the YouTube media origin boundary on redirects, and bounds
// per-read network stalls without penalizing playback backpressure.
func newSafeMediaClient(allowPrivateForTest bool) *http.Client {
	return newSafeMediaClientWithTimeout(httpReadIdleTimeout, allowPrivateForTest)
}

func newSafeMediaClientWithTimeout(readTimeout time.Duration, allowPrivateForTest bool) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	idleTimeout := 25 * time.Second
	if readTimeout > 0 && readTimeout <= idleTimeout {
		idleTimeout = max(time.Millisecond, readTimeout/2)
	}
	transport := &http.Transport{
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       idleTimeout,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		DisableCompression:    true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialCheckedMediaConn(ctx, dialer, network, addr, allowPrivateForTest)
			if err != nil {
				return nil, err
			}
			return &readTimeoutConn{Conn: conn, timeout: readTimeout}, nil
		},
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= httpMaxRedirects {
				return errors.New("too many media redirects")
			}
			if !allowPrivateForTest && !isSafeDirectHTTPSURL(req.URL.String()) {
				return errUnsafeDirectURL
			}
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				req.Header.Del("Referer")
			}
			return nil
		},
	}
}

func dialCheckedMediaConn(ctx context.Context, dialer *net.Dialer, network, addr string, allowPrivateForTest bool) (net.Conn, error) {
	if allowPrivateForTest {
		return dialer.DialContext(ctx, network, addr)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, errUnsafeDirectURL
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errUnsafeDirectURL
	}
	var chosen []netip.Addr
	for _, ip := range ips {
		if !sourceurl.IsPublicIP(ip) {
			return nil, errUnsafeDirectURL
		}
		chosen = append(chosen, ip)
	}
	var lastErr error
	for _, ip := range chosen {
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

// downloadHTTP streams a resolved direct media URL into dst using bounded HTTP
// Range chunks so long tracks never park an external yt-dlp process or pin a
// processlimit slot. Transient network interruptions mid-stream retry the
// current chunk transparently while rejecting mismatched ranges or truncated
// bodies so incomplete media can never reach cache commit.
func downloadHTTP(ctx context.Context, client *http.Client, entry resolvedStream, onChunk func([]byte) error) error {
	var offset int64
	total := entry.contentLength // 0 if unknown; exact filesize only (never filesize_approx)
	var block [acquisitionBlockBytes]byte

	for {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		if total > 0 && offset >= total {
			return nil
		}

		chunkEnd := offset + httpChunkBytes - 1
		if total > 0 && chunkEnd >= total {
			chunkEnd = total - 1
		}

		resp, err := fetchHTTPChunk(ctx, client, entry, offset, chunkEnd)
		if err != nil {
			return err
		}

		meta, done, err := validateChunkResponse(resp, offset, total)
		if err != nil {
			_ = resp.Body.Close()
			return err
		}
		if done {
			_ = resp.Body.Close()
			return nil
		}
		total = meta.total

		bytesRead, readErr := readBoundedChunk(ctx, resp.Body, block[:], offset, total, meta.expectedLen, onChunk)
		offset += bytesRead
		_ = resp.Body.Close()

		if readErr != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			if errors.Is(readErr, errDirectHTTP) {
				return failure.Wrap(failure.StageAcquireHTTP, failure.Source, errDirectHTTP)
			}
			// Retry only after a strict partial transfer on a Range-capable stream.
			if meta.status == http.StatusPartialContent && bytesRead > 0 && bytesRead < meta.expectedLen {
				continue
			}
			return classifyHTTPError(readErr)
		}

		if meta.status == http.StatusOK {
			if (meta.expectedLen >= 0 && bytesRead != meta.expectedLen) || (total > 0 && bytesRead != total) {
				return failure.Wrap(failure.StageAcquireHTTP, failure.Source, errDirectHTTP)
			}
			return nil
		}

		// 206 Partial Content must deliver the exact Content-Range byte span.
		if bytesRead < meta.expectedLen {
			if bytesRead > 0 {
				continue
			}
			return failure.Wrap(failure.StageAcquireHTTP, failure.Source, errDirectHTTP)
		}
		if total > 0 && offset >= total {
			return nil
		}
	}
}

func readBoundedChunk(ctx context.Context, body io.Reader, block []byte, offset, total, expectedLen int64, onChunk func([]byte) error) (int64, error) {
	var written int64
	err := copyResponseChunks(ctx, body, block, func(p []byte) error {
		nextWritten := written + int64(len(p))
		if (expectedLen >= 0 && nextWritten > expectedLen) || (total > 0 && offset+nextWritten > total) {
			return errDirectHTTP
		}
		written = nextWritten
		return onChunk(p)
	})
	return written, err
}

type chunkResponseMeta struct {
	status      int
	total       int64
	expectedLen int64
}

func fetchHTTPChunk(ctx context.Context, client *http.Client, entry resolvedStream, offset, chunkEnd int64) (*http.Response, error) {
	var reqErr error
	for attempt := 0; attempt <= httpChunkRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, context.Cause(ctx)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, entry.url, nil)
		if err != nil {
			return nil, failure.Wrap(failure.StageAcquireHTTP, failure.Source, errDirectHTTP)
		}
		for k, v := range entry.headers {
			req.Header.Set(k, v)
		}
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, chunkEnd))
		resp, err := client.Do(req)
		if err == nil {
			return resp, nil
		}
		reqErr = err
		if attempt < httpChunkRetries && ctx.Err() == nil {
			if !sleepContext(ctx, time.Duration(attempt+1)*150*time.Millisecond) {
				return nil, context.Cause(ctx)
			}
		}
	}
	return nil, classifyHTTPError(reqErr)
}

func validateChunkResponse(resp *http.Response, offset, total int64) (chunkResponseMeta, bool, error) {
	status := resp.StatusCode
	if status == http.StatusRequestedRangeNotSatisfiable && offset > 0 && total == 0 {
		if unsatisfiedTotal, ok := parseUnsatisfiedContentRange(resp.Header.Get("Content-Range")); ok && unsatisfiedTotal == offset {
			return chunkResponseMeta{status: status, total: unsatisfiedTotal}, true, nil
		}
	}
	if status != http.StatusPartialContent && status != http.StatusOK {
		return chunkResponseMeta{}, false, classifyHTTPStatus(status)
	}
	if status == http.StatusPartialContent {
		start, end, crTotal, hasTotal, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || start != offset {
			return chunkResponseMeta{}, false, failure.Wrap(failure.StageAcquireHTTP, failure.Source, errDirectHTTP)
		}
		expectedLen := end - start + 1
		if expectedLen <= 0 || expectedLen > httpChunkBytes {
			return chunkResponseMeta{}, false, failure.Wrap(failure.StageAcquireHTTP, failure.Source, errDirectHTTP)
		}
		if resp.ContentLength >= 0 && resp.ContentLength != expectedLen {
			return chunkResponseMeta{}, false, failure.Wrap(failure.StageAcquireHTTP, failure.Source, errDirectHTTP)
		}
		if hasTotal {
			if total > 0 && crTotal != total {
				return chunkResponseMeta{}, false, failure.Wrap(failure.StageAcquireHTTP, failure.Source, errDirectHTTP)
			}
			total = crTotal
		} else if total > 0 && end >= total {
			return chunkResponseMeta{}, false, failure.Wrap(failure.StageAcquireHTTP, failure.Source, errDirectHTTP)
		}
		return chunkResponseMeta{status: status, total: total, expectedLen: expectedLen}, false, nil
	}
	if offset > 0 || resp.ContentLength > httpMaxStreamSize || (total > 0 && resp.ContentLength >= 0 && resp.ContentLength != total) {
		// Server ignored Range mid-stream, exceeded sanity bound, or disagreed
		// with the exact extractor filesize.
		return chunkResponseMeta{}, false, failure.Wrap(failure.StageAcquireHTTP, failure.Source, errDirectHTTP)
	}
	return chunkResponseMeta{status: status, total: total, expectedLen: resp.ContentLength}, false, nil
}

func copyResponseChunks(ctx context.Context, body io.Reader, block []byte, onChunk func([]byte) error) error {
	for {
		n, err := body.Read(block)
		if n > 0 {
			if cbErr := onChunk(block[:n]); cbErr != nil {
				return cbErr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			return err
		}
	}
}

func parseContentRange(header string) (start, end, total int64, hasTotal, ok bool) {
	// Format: "bytes 0-524287/3456789" or "bytes 0-524287/*"
	trimmed := strings.TrimSpace(header)
	if !strings.HasPrefix(trimmed, "bytes ") {
		return 0, 0, 0, false, false
	}
	rest := strings.TrimSpace(trimmed[len("bytes "):])
	rangePart, totalPart, found := strings.Cut(rest, "/")
	if !found {
		return 0, 0, 0, false, false
	}
	startStr, endStr, found := strings.Cut(rangePart, "-")
	if !found {
		return 0, 0, 0, false, false
	}
	var err error
	start, err = strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 {
		return 0, 0, 0, false, false
	}
	end, err = strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < start {
		return 0, 0, 0, false, false
	}
	if totalPart == "*" {
		return start, end, 0, false, true
	}
	total, err = strconv.ParseInt(totalPart, 10, 64)
	if err != nil || total <= end || total > httpMaxStreamSize {
		return 0, 0, 0, false, false
	}
	return start, end, total, true, true
}

func parseUnsatisfiedContentRange(header string) (int64, bool) {
	// Format: "bytes */3456789"
	trimmed := strings.TrimSpace(header)
	if !strings.HasPrefix(trimmed, "bytes */") {
		return 0, false
	}
	total, err := strconv.ParseInt(strings.TrimSpace(trimmed[len("bytes */"):]), 10, 64)
	if err != nil || total <= 0 || total > httpMaxStreamSize {
		return 0, false
	}
	return total, true
}

func classifyHTTPStatus(code int) *failure.Error {
	switch code {
	case http.StatusTooManyRequests:
		return failure.Wrap(failure.StageAcquireHTTP, failure.Throttled, errDirectHTTP)
	case http.StatusUnauthorized:
		return failure.Wrap(failure.StageAcquireHTTP, failure.Authentication, errDirectHTTP)
	case http.StatusForbidden:
		f := failure.Wrap(failure.StageAcquireHTTP, failure.Source, errDirectHTTP)
		f.Reason = failure.HTTPForbidden
		return f
	case http.StatusNotFound, http.StatusGone:
		return failure.Wrap(failure.StageAcquireHTTP, failure.Unavailable, errDirectHTTP)
	default:
		return failure.Wrap(failure.StageAcquireHTTP, failure.Source, errDirectHTTP)
	}
}

func classifyHTTPError(err error) *failure.Error {
	// Strip URLs from *url.Error before wrapping so signed query strings never
	// influence error strings or diagnostic fingerprints.
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}
	return failure.Wrap(failure.StageAcquireHTTP, failure.Source, err)
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
