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
// process. Entries are bounded in count and TTL.
type StreamCache struct {
	mu      sync.Mutex
	entries map[string]resolvedStream
	order   []string
}

func NewStreamCache() *StreamCache {
	return &StreamCache{entries: make(map[string]resolvedStream)}
}

func (c *StreamCache) put(canonicalURL string, entry resolvedStream) {
	if c == nil || canonicalURL == "" || entry.url == "" {
		return
	}
	now := time.Now()
	if entry.expiresAt.IsZero() {
		entry.expiresAt = now.Add(streamCacheTTL)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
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
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[canonicalURL]
	if !ok {
		return resolvedStream{}, false
	}
	if now.After(entry.expiresAt) {
		delete(c.entries, canonicalURL)
		return resolvedStream{}, false
	}
	return entry, true
}

func (c *StreamCache) delete(canonicalURL string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.entries, canonicalURL)
	c.mu.Unlock()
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
