package source

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/GrainedLotus515/gobard/internal/failure"
	"github.com/GrainedLotus515/gobard/internal/sourceurl"
)

const oembedVideo = "https://www.youtube.com/watch?v=-h5eRW0oBqw"

func oembedFixture(t *testing.T, handler http.HandlerFunc) *OEmbed {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &OEmbed{client: newOEmbedClient(true), endpoint: srv.URL + "/oembed"}
}

func TestOEmbedDescribeReturnsBoundedTitleAndAuthor(t *testing.T) {
	o := oembedFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/oembed" || r.URL.Query().Get("url") != oembedVideo || r.URL.Query().Get("format") != "json" || len(r.URL.Query()) != 2 {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("credentials sent")
		}
		writeBody(w, `{"title":"Mansion","author_name":"NF - Topic","html":"<iframe>","width":200}`)
	})
	title, author, err := o.Describe(context.Background(), oembedVideo)
	if err != nil || title != "Mansion" || author != "NF - Topic" {
		t.Fatalf("describe = %q, %q, %v", title, author, err)
	}

	o = oembedFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		writeBody(w, `{"title":"`+strings.Repeat("é", 300)+"\xff"+`","author_name":"`+strings.Repeat("a", 300)+`"}`)
	})
	title, author, err = o.Describe(context.Background(), oembedVideo)
	if err != nil || len(title) > 512 || len(title) < 511 || !utf8.ValidString(title) || len(author) != 256 {
		t.Fatalf("bounds = %d, %d, %v", len(title), len(author), err)
	}
}

func TestOEmbedDescribeRejectsUnusableResponses(t *testing.T) {
	tests := []struct {
		name     string
		handler  http.HandlerFunc
		category failure.Category
	}{
		{"not found", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "secret-body", http.StatusNotFound) }, failure.Unavailable},
		{"embedding disabled", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }, failure.Unavailable},
		{"throttled", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }, failure.Throttled},
		{"server error", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }, failure.Source},
		{"oversized", func(w http.ResponseWriter, _ *http.Request) {
			writeBody(w, `{"title":"Mansion","html":"`+strings.Repeat("a", maxOEmbedBytes)+`"}`)
		}, failure.Source},
		{"invalid JSON", func(w http.ResponseWriter, _ *http.Request) { writeBody(w, `<html>secret-body`) }, failure.Source},
		{"wrong shape", func(w http.ResponseWriter, _ *http.Request) { writeBody(w, `{"title":["Mansion"]}`) }, failure.Source},
		{"no title", func(w http.ResponseWriter, _ *http.Request) { writeBody(w, `{"author_name":"NF - Topic"}`) }, failure.Source},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			title, author, err := oembedFixture(t, tt.handler).Describe(context.Background(), oembedVideo)
			classified := failure.From(err)
			if classified == nil || classified.Category != tt.category || title != "" || author != "" {
				t.Fatalf("describe = %q, %q, %v", title, author, err)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "http") {
				t.Fatalf("payload or URL in error text: %v", err)
			}
		})
	}
}

func TestOEmbedDescribeNeverFollowsRedirects(t *testing.T) {
	var followed atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed.Store(true)
		writeBody(w, `{"title":"Redirected"}`)
	}))
	defer other.Close()
	o := oembedFixture(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/oembed", http.StatusFound)
	})
	if _, _, err := o.Describe(context.Background(), oembedVideo); !errors.Is(err, errOEmbedStatus) {
		t.Fatalf("redirect = %v", err)
	}
	if followed.Load() {
		t.Fatal("redirect followed")
	}
}

func TestOEmbedDescribeBoundaries(t *testing.T) {
	var requests atomic.Int32
	handler := func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writeBody(w, `{"title":"Mansion"}`)
	}
	o := oembedFixture(t, handler)
	for _, raw := range []string{"https://music.youtube.com/watch?v=-h5eRW0oBqw", "https://www.youtube.com/playlist?list=x", "https://attacker.invalid/watch?v=x", oembedVideo + "&t=1"} {
		if _, _, err := o.Describe(context.Background(), raw); !errors.Is(err, sourceurl.ErrUnsafeSourceURL) {
			t.Fatalf("%s: %v", raw, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := o.Describe(ctx, oembedVideo); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled = %v", err)
	}
	// The production client refuses the fixture's loopback address before
	// connecting, as it would a private DNS answer for the real host.
	guarded := NewOEmbed()
	guarded.endpoint = o.endpoint
	if _, _, err := guarded.Describe(context.Background(), oembedVideo); !errors.Is(err, errUnsafeDirectURL) {
		t.Fatalf("private address = %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("%d unexpected requests", requests.Load())
	}
	if NewOEmbed().endpoint != "https://www.youtube.com/oembed" {
		t.Fatal("production endpoint is not the fixed HTTPS host")
	}
}

// writeBody sends a fixture response. A write error means the client stopped
// reading early (the oversized-body case does so deliberately); the assertions
// on the lookup result cover that, so the handler just stops.
func writeBody(w http.ResponseWriter, body string) {
	if _, err := io.WriteString(w, body); err != nil {
		return
	}
}
