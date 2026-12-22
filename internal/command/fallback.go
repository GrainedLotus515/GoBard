package command

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/GrainedLotus515/gobard/internal/failure"
	"github.com/GrainedLotus515/gobard/internal/media"
	"github.com/GrainedLotus515/gobard/internal/sourceurl"
)

// maxQueryBytes is the resolver's query bound, shared by user input and the
// fallback search built from provider text.
const maxQueryBytes = 512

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
}

// searchFallback is the play command's only recovery policy. It applies when
// input is a single-video URL whose metadata failed as Unavailable: the public
// title and author are looked up once and searched once. The result is used
// only if it is a different upload. It never chains, and it never applies to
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
