package command

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/log"

	"github.com/GrainedLotus515/gobard/internal/failure"
	"github.com/GrainedLotus515/gobard/internal/media"
)

const (
	blockedInput = "https://music.youtube.com/watch?v=-h5eRW0oBqw&si=share"
	blockedURL   = "https://www.youtube.com/watch?v=-h5eRW0oBqw"
)

var errBlocked = errors.New("video unavailable")

func unavailable() error { return failure.Wrap("metadata", failure.Unavailable, errBlocked) }

func upload(id string) []media.Track {
	return []media.Track{{Provider: "youtube", MediaID: "https://www.youtube.com/watch?v=" + id, TrackID: id, Title: "Mansion (Audio)"}}
}

// fallbackFixture scripts the resolver per call and records every query and
// lookup, so tests can prove how many external calls one command made.
type fallbackFixture struct {
	queries  []string
	lookups  []string
	search   func() ([]media.Track, error)
	describe func() (string, string, error)
	first    error
	out      bytes.Buffer
}

func (f *fallbackFixture) play(t *testing.T, input string) (Admission, error) {
	t.Helper()
	p, target, _, _ := newFixture(t, func(_ context.Context, query string) ([]media.Track, error) {
		f.queries = append(f.queries, query)
		if len(f.queries) == 1 {
			return nil, f.first
		}
		return f.search()
	}, 1)
	p.describer = describerFunc(func(_ context.Context, canonical string) (string, string, error) {
		f.lookups = append(f.lookups, canonical)
		return f.describe()
	})
	p.logger = log.New(&f.out)
	return p.Play(context.Background(), target, "guild", "user", input)
}

func TestSearchFallbackSubstitutesDifferentUpload(t *testing.T) {
	f := &fallbackFixture{
		first:    unavailable(),
		describe: func() (string, string, error) { return "Mansion", "NF - Topic", nil },
		search:   func() ([]media.Track, error) { return upload("publicUpload"), nil },
	}
	admission, err := f.play(t, blockedInput)
	if err != nil || len(admission.Tickets) != 1 {
		t.Fatalf("admission = %+v, %v", admission, err)
	}
	if s := admission.Substitution; s == nil || s.OriginalID != "-h5eRW0oBqw" || s.TrackID != "publicUpload" || s.Title != "Mansion (Audio)" {
		t.Fatalf("substitution = %+v", admission.Substitution)
	}
	if len(f.lookups) != 1 || f.lookups[0] != blockedURL {
		t.Fatalf("lookups = %q", f.lookups)
	}
	if len(f.queries) != 2 || f.queries[1] != "NF Mansion" {
		t.Fatalf("queries = %q", f.queries)
	}
	text := f.out.String()
	for _, want := range []string{"outcome=accepted", "recovery=search_fallback", "fallback=substituted", "original_track_id=-h5eRW0oBqw", "substituted_track_id=publicUpload"} {
		if !strings.Contains(text, want) {
			t.Fatalf("terminal log lacks %s: %s", want, text)
		}
	}
	if strings.Count(text, "command.terminal") != 1 {
		t.Fatalf("terminal count: %s", text)
	}
}

func TestPlayReusesOnlySearchForRepeatedUnavailableLink(t *testing.T) {
	var originals, searches, descriptions int
	p, target, _, _ := newFixture(t, func(_ context.Context, query string) ([]media.Track, error) {
		if query == "NF Mansion" {
			searches++
			return upload("publicUpload"), nil
		}
		originals++
		if originals == 3 {
			return upload("-h5eRW0oBqw"), nil
		}
		return nil, unavailable()
	}, 1)
	p.describer = describerFunc(func(context.Context, string) (string, string, error) {
		descriptions++
		return "Mansion", "NF - Topic", nil
	})
	var out bytes.Buffer
	p.logger = log.New(&out)
	for i, link := range []string{blockedInput, blockedURL, blockedInput} {
		a, err := p.Play(t.Context(), target, "guild", "user", link)
		if err != nil || len(a.Tickets) != 1 || (a.Substitution != nil) != (i < 2) {
			t.Fatalf("play %d = %+v, %v", i, a, err)
		}
	}
	if originals != 3 || descriptions != 2 || searches != 1 {
		t.Fatalf("originals=%d descriptions=%d searches=%d", originals, descriptions, searches)
	}
	if strings.Count(out.String(), "fallback_cached=true") != 1 || strings.Count(out.String(), "fallback_cached=false") != 1 {
		t.Fatalf("unexpected cache reporting: %s", out.String())
	}
}

func TestReplacementCacheEvictsOldest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p Player
		track := upload("publicUpload")[0]
		for i := 0; i <= maxReplacements; i++ {
			p.rememberReplacement(strconv.Itoa(i), "song", track)
			time.Sleep(time.Second)
		}
		if _, ok := p.recentReplacement("0", "song"); ok || len(p.replacements) != maxReplacements {
			t.Fatal("oldest result survived cache limit")
		}
		if _, ok := p.recentReplacement("1", "song"); !ok {
			t.Fatal("unrelated result evicted")
		}
	})
}

func TestFallbackSearchFreshness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		title := "Mansion"
		searches := 0
		p := &Player{
			describer: describerFunc(func(context.Context, string) (string, string, error) {
				return title, "NF - Topic", nil
			}),
			resolver: resolverFunc(func(context.Context, string) ([]media.Track, error) {
				searches++
				tracks := upload("publicUpload")
				tracks[0].Live = title == "Live"
				return tracks, nil
			}),
		}
		check := func(want int) {
			t.Helper()
			tracks, _ := p.searchFallback(t.Context(), blockedInput, failure.From(unavailable()))
			if len(tracks) != 1 || tracks[0].RequestedBy != "" || searches != want {
				t.Fatalf("tracks = %+v, searches = %d, want %d", tracks, searches, want)
			}
			tracks[0].RequestedBy = "requester"
		}
		check(1)
		time.Sleep(4 * time.Minute)
		check(1)
		time.Sleep(time.Minute)
		check(2)
		title = "Updated"
		check(3)
		title = "Live"
		check(4)
		check(5)
	})
}

func TestSearchFallbackDeclinedFailsWithOriginalError(t *testing.T) {
	describe := func() (string, string, error) { return "Mansion", "NF - Topic", nil }
	tests := []struct {
		name     string
		describe func() (string, string, error)
		search   func() ([]media.Track, error)
		queries  int
		logged   []string
	}{
		{name: "lookup failure", describe: func() (string, string, error) {
			return "", "", failure.Wrap("oembed", failure.Unavailable, errors.New("status"))
		}, queries: 1, logged: []string{"fallback_reason=lookup_failed", "fallback_stage=oembed"}},
		{name: "search failure", describe: describe, search: func() ([]media.Track, error) {
			return nil, failure.Wrap("metadata", failure.Throttled, errors.New("429"))
		}, queries: 2, logged: []string{"fallback_reason=search_failed", "fallback_category=throttled"}},
		// A search that is itself unavailable must not start another fallback.
		{name: "search unavailable", describe: describe, search: func() ([]media.Track, error) { return nil, unavailable() }, queries: 2, logged: []string{"fallback_reason=search_failed"}},
		{name: "same upload", describe: describe, search: func() ([]media.Track, error) { return upload("-h5eRW0oBqw"), nil }, queries: 2, logged: []string{"fallback_reason=same_track"}},
		{name: "several results", describe: describe, search: func() ([]media.Track, error) { return append(upload("one"), upload("two")...), nil }, queries: 2, logged: []string{"fallback_reason=no_single_result"}},
		{name: "URL-shaped title", describe: func() (string, string, error) { return "//attacker.invalid/x", "", nil }, queries: 1, logged: []string{"fallback_reason=unusable_metadata"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fallbackFixture{first: unavailable(), describe: tt.describe, search: tt.search}
			admission, err := f.play(t, blockedInput)
			classified := failure.From(err)
			if !errors.Is(err, errBlocked) || classified == nil || classified.Category != failure.Unavailable || classified.Stage != "metadata" {
				t.Fatalf("error = %v", err)
			}
			if admission.Substitution != nil || len(admission.Tickets) != 0 {
				t.Fatalf("admission = %+v", admission)
			}
			if len(f.lookups) != 1 || len(f.queries) != tt.queries {
				t.Fatalf("lookups = %q, queries = %q", f.lookups, f.queries)
			}
			text := f.out.String()
			for _, want := range append(tt.logged, "outcome=failed", "category=unavailable", "recovery=none", "fallback=declined", "original_track_id=-h5eRW0oBqw") {
				if !strings.Contains(text, want) {
					t.Fatalf("terminal log lacks %s: %s", want, text)
				}
			}
			if strings.Count(text, "command.terminal") != 1 || strings.Contains(text, "substituted_track_id") {
				t.Fatalf("terminal log: %s", text)
			}
		})
	}
}

func TestSearchFallbackNeverAppliesOutsidePolicy(t *testing.T) {
	tests := []struct {
		name, input string
		first       error
	}{
		{"playlist", "https://www.youtube.com/playlist?list=PLfixture", unavailable()},
		{"video in playlist", "https://www.youtube.com/watch?v=-h5eRW0oBqw&list=PLfixture", unavailable()},
		{"text search", "nf mansion", unavailable()},
		{"authentication", blockedInput, failure.Wrap("metadata", failure.Authentication, errBlocked)},
		{"throttled", blockedInput, failure.Wrap("metadata", failure.Throttled, errBlocked)},
		{"source", blockedInput, failure.Wrap("metadata", failure.Source, errBlocked)},
		{"unclassified", blockedInput, errBlocked},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fallbackFixture{first: tt.first}
			admission, err := f.play(t, tt.input)
			if !errors.Is(err, errBlocked) || admission.Substitution != nil {
				t.Fatalf("admission = %+v, %v", admission, err)
			}
			if len(f.lookups) != 0 || len(f.queries) != 1 {
				t.Fatalf("lookups = %q, queries = %q", f.lookups, f.queries)
			}
			if text := f.out.String(); !strings.Contains(text, "recovery=none") || strings.Contains(text, "fallback") {
				t.Fatalf("terminal log: %s", text)
			}
		})
	}
}

func TestSearchQueryBoundsUntrustedMetadata(t *testing.T) {
	for _, tt := range []struct{ title, author, want string }{
		{"Mansion", "NF - Topic", "NF Mansion"},
		{"  Song\r\n\x00Name\t ", " Artist ", "Artist Song Name"},
		{"Song", "", "Song"},
		{"Topic", "Artist - Topic - Topic", "Artist - Topic Topic"},
		{"", " - Topic", "- Topic"},
		{"", "  ", ""},
		{"https://www.youtube.com/watch?v=other", "", ""},
		{"-h5eRW0oBqw", "youtu.be/", ""},
	} {
		if got := searchQuery(tt.title, tt.author); got != tt.want {
			t.Errorf("searchQuery(%q, %q) = %q, want %q", tt.title, tt.author, got, tt.want)
		}
	}
	long := searchQuery(strings.Repeat("é", 400), "Artist\xff")
	if len(long) > maxQueryBytes || len(long) < maxQueryBytes-1 || !utf8.ValidString(long) || !strings.HasPrefix(long, "Artist é") {
		t.Fatalf("bounded query: %d bytes, valid=%t", len(long), utf8.ValidString(long))
	}
}
