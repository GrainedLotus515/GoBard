package command

import (
	"context"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GrainedLotus515/gobard/internal/failure"
	"github.com/GrainedLotus515/gobard/internal/media"
	"github.com/GrainedLotus515/gobard/internal/sourceurl"
)

// maxQueryBytes is the resolver's query bound, shared by user input and the
// fallback search built from provider text.
const maxQueryBytes = 512

const (
	maxReplacements = 64
	replacementTTL  = 5 * time.Minute
)

// Substitution reports that the linked upload was refused and the command
// queued a different upload found by search. Title is untrusted provider text;
// adapters must escape it before display.
type Substitution struct {
	OriginalID string // Public identifier of the refused upload.
	TrackID    string // Public identifier of the queued upload; may be empty.
	Title      string
}

// fallback is the command's single search-fallback decision, kept for the
// terminal log. The zero value means the policy did not apply.
type fallback struct {
	decision    string // "substituted" or "declined"
	reason      string // Why a fallback was declined.
	cause       *failure.Error
	originalID  string
	substituted string
	cached      bool
}

// Remember only bounded public metadata. Each command still checks the
// original upload and builds a fresh query before reusing a search result.
type replacement struct {
	query   string
	track   media.Track
	expires time.Time
}

func (p *Player) recentReplacement(id, query string) (media.Track, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.replacements[id]
	return entry.track, ok && entry.query == query && time.Now().Before(entry.expires)
}

func (p *Player) rememberReplacement(id, query string, track media.Track) {
	if track.Live || track.Validate() != nil {
		return
	}
	track.RequestedBy = ""
	entry := replacement{query: strings.Clone(query), track: track.Clone(), expires: time.Now().Add(replacementTTL)}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.replacements == nil {
		p.replacements = make(map[string]replacement)
	}
	if _, exists := p.replacements[id]; !exists && len(p.replacements) >= maxReplacements {
		var oldest string
		for key, value := range p.replacements {
			if oldest == "" || value.expires.Before(p.replacements[oldest].expires) {
				oldest = key
			}
		}
		delete(p.replacements, oldest)
	}
	p.replacements[id] = entry
}

// searchFallback is the play command's only recovery policy. It applies when
// input is a single-video URL whose metadata failed as Unavailable: the public
// title and author are looked up once and searched at most once. The result
// must be a different upload. It never chains, and it never applies to
// playlists, text searches or other failure categories. A nil track slice
// means the caller must fail with its original error.
func (p *Player) searchFallback(ctx context.Context, input string, original *failure.Error) ([]media.Track, fallback) {
	if original.Category != failure.Unavailable || !sourceurl.IsURLLike(input) {
		return nil, fallback{}
	}
	canonical, kind, err := sourceurl.ClassifyYouTubeURL(input)
	if err != nil || kind != sourceurl.URLKindVideo {
		return nil, fallback{}
	}
	id, err := sourceurl.VideoID(canonical)
	if err != nil {
		return nil, fallback{}
	}
	result := fallback{decision: "declined", originalID: id}
	title, author, err := p.describer.Describe(ctx, canonical)
	if err != nil {
		result.reason, result.cause = "lookup_failed", failure.From(err)
		return nil, result
	}
	query := searchQuery(title, author)
	if query == "" {
		result.reason = "unusable_metadata"
		return nil, result
	}
	if track, ok := p.recentReplacement(id, query); ok {
		result.decision, result.substituted, result.cached = "substituted", track.TrackID, true
		return []media.Track{track}, result
	}
	tracks, err := p.resolver.Resolve(ctx, query)
	if err != nil {
		result.reason, result.cause = "search_failed", failure.From(err)
		return nil, result
	}
	if len(tracks) != 1 {
		result.reason = "no_single_result"
		return nil, result
	}
	if tracks[0].MediaID == canonical || tracks[0].TrackID == id {
		result.reason = "same_track"
		return nil, result
	}
	p.rememberReplacement(id, query, tracks[0])
	result.decision, result.substituted = "substituted", tracks[0].TrackID
	return tracks, result
}

// searchQuery builds a plain-text search from untrusted provider metadata. It
// returns "" when nothing searchable remains or when the text is URL-shaped,
// which the resolver would treat as a link instead of a search.
func searchQuery(title, author string) string {
	author = strings.TrimSuffix(strings.TrimSpace(author), " - Topic")
	text := strings.Map(func(r rune) rune {
		if r == utf8.RuneError || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, author+" "+title)
	query := strings.Join(strings.Fields(text), " ")
	for len(query) > maxQueryBytes {
		_, size := utf8.DecodeLastRuneInString(query)
		query = query[:len(query)-size]
	}
	query = strings.TrimSpace(query)
	if sourceurl.IsURLLike(query) {
		return ""
	}
	return query
}

// fields appends the fallback decision to a terminal record. Only identifiers
// with the public track-ID grammar are emitted.
func (f fallback) fields(fields []any) []any {
	recovery := "none"
	if f.decision == "substituted" {
		recovery = "search_fallback"
	}
	fields = append(fields, "recovery", recovery)
	if f.decision == "" {
		return fields
	}
	fields = append(fields, "fallback", f.decision, "original_track_id", f.originalID)
	if f.decision == "substituted" {
		fields = append(fields, "fallback_cached", f.cached)
		if media.ValidTrackID(f.substituted) {
			fields = append(fields, "substituted_track_id", f.substituted)
		}
		return fields
	}
	fields = append(fields, "fallback_reason", f.reason)
	if f.cause != nil {
		fields = append(fields, "fallback_stage", f.cause.Stage, "fallback_category", f.cause.Category, "fallback_cause", f.cause.Reason)
	}
	return fields
}
