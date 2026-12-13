package source

import (
	"sync"
	"time"
)

const (
	streamCacheMaxEntries = 64
	streamCacheTTL        = 5 * time.Minute
)

// resolvedStream holds a short-lived direct HTTPS media URL and allowlisted
// headers resolved alongside track metadata. It stays strictly private to
// internal/source and is never exposed in media.Track or logged.
type resolvedStream struct {
	url           string
	headers       map[string]string
	contentLength int64
	expiresAt     time.Time
}

// StreamCache shares short-lived resolved audio URLs between Resolver and
// YouTubeOpener so single-track /play requests skip launching a second yt-dlp
// process. It also tracks bounded direct-HTTP bypasses for tracks whose direct
// CDN fetches failed with HTTP 403 so immediate resumes and retries fall back
// cleanly to yt-dlp subprocess acquisition. Both maps are bounded in count and TTL.
type StreamCache struct {
	mu          sync.Mutex
	entries     map[string]resolvedStream
	order       []string
	bypass      map[string]time.Time
	bypassOrder []string
	now         func() time.Time
}

func NewStreamCache() *StreamCache {
	return &StreamCache{
		entries: make(map[string]resolvedStream),
		bypass:  make(map[string]time.Time),
		now:     time.Now,
	}
}

func (c *StreamCache) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *StreamCache) put(canonicalURL string, entry resolvedStream) {
	if c == nil || canonicalURL == "" || entry.url == "" {
		return
	}
	now := c.currentTime()
	if entry.expiresAt.IsZero() {
		entry.expiresAt = now.Add(streamCacheTTL)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isBypassedLocked(canonicalURL, now) {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]resolvedStream)
	}
	if _, exists := c.entries[canonicalURL]; !exists {
		c.pruneLocked(now)
		for len(c.entries) >= streamCacheMaxEntries && len(c.order) > 0 {
			oldest := c.order[0]
			c.order = c.order[1:]
			delete(c.entries, oldest)
		}
		c.order = append(c.order, canonicalURL)
	}
	c.entries[canonicalURL] = entry
}

func (c *StreamCache) get(canonicalURL string) (resolvedStream, bool) {
	if c == nil || canonicalURL == "" {
		return resolvedStream{}, false
	}
	now := c.currentTime()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isBypassedLocked(canonicalURL, now) {
		delete(c.entries, canonicalURL)
		return resolvedStream{}, false
	}
	entry, ok := c.entries[canonicalURL]
	if !ok {
		return resolvedStream{}, false
	}
	if !now.Before(entry.expiresAt) {
		delete(c.entries, canonicalURL)
		return resolvedStream{}, false
	}
	return entry, true
}

// deleteIfMatch evicts a cached direct URL only if it still points to mediaURL
// (or unconditionally when mediaURL is empty) so an older failed attempt cannot
// clobber a fresher resolution stored concurrently.
func (c *StreamCache) deleteIfMatch(canonicalURL, mediaURL string) {
	if c == nil || canonicalURL == "" {
		return
	}
	c.mu.Lock()
	if entry, ok := c.entries[canonicalURL]; ok && (mediaURL == "" || entry.url == mediaURL) {
		delete(c.entries, canonicalURL)
	}
	c.mu.Unlock()
}

// bypassDirect evicts any cached direct URL for canonicalURL and records a
// bounded cooldown so resumed or retried playback uses yt-dlp subprocess
// acquisition instead of repeatedly hitting direct-HTTP 403 failures.
func (c *StreamCache) bypassDirect(canonicalURL string) {
	if c == nil || canonicalURL == "" {
		return
	}
	now := c.currentTime()
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, canonicalURL)
	if c.bypass == nil {
		c.bypass = make(map[string]time.Time)
	}
	if _, exists := c.bypass[canonicalURL]; !exists {
		c.pruneBypassLocked(now)
		for len(c.bypass) >= streamCacheMaxEntries && len(c.bypassOrder) > 0 {
			oldest := c.bypassOrder[0]
			c.bypassOrder = c.bypassOrder[1:]
			delete(c.bypass, oldest)
		}
		c.bypassOrder = append(c.bypassOrder, canonicalURL)
	}
	c.bypass[canonicalURL] = now.Add(streamCacheTTL)
}

func (c *StreamCache) isDirectBypassed(canonicalURL string) bool {
	if c == nil || canonicalURL == "" {
		return false
	}
	now := c.currentTime()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.isBypassedLocked(canonicalURL, now)
}

func (c *StreamCache) isBypassedLocked(canonicalURL string, now time.Time) bool {
	expiry, ok := c.bypass[canonicalURL]
	if !ok {
		return false
	}
	if !now.Before(expiry) {
		delete(c.bypass, canonicalURL)
		return false
	}
	return true
}

func (c *StreamCache) pruneLocked(now time.Time) {
	kept := c.order[:0]
	for _, key := range c.order {
		if entry, ok := c.entries[key]; ok && now.Before(entry.expiresAt) {
			kept = append(kept, key)
		} else {
			delete(c.entries, key)
		}
	}
	c.order = kept
}

func (c *StreamCache) pruneBypassLocked(now time.Time) {
	kept := c.bypassOrder[:0]
	for _, key := range c.bypassOrder {
		if expiry, ok := c.bypass[key]; ok && now.Before(expiry) {
			kept = append(kept, key)
		} else {
			delete(c.bypass, key)
		}
	}
	c.bypassOrder = kept
}
