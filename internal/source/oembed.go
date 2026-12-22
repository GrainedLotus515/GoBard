package source

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/GrainedLotus515/gobard/internal/failure"
	"github.com/GrainedLotus515/gobard/internal/sourceurl"
)

const (
	oembedEndpoint = "https://www.youtube.com/oembed"
	oembedTimeout  = 5 * time.Second
	// A real response is about 1 KiB; the bound leaves room for escaped titles.
	maxOEmbedBytes = 8 << 10
)

var (
	errOEmbedStatus = errors.New("oEmbed lookup returned an unexpected status")
	errOEmbedBody   = errors.New("oEmbed response is oversized or has no title")
)

// OEmbed reads the public title and author of one YouTube video from the
// provider's keyless oEmbed endpoint. It is a metadata capability only: it
// neither resolves a playable track nor proves that audio can be acquired.
// Safe for concurrent use; it owns no goroutines beyond its HTTP transport.
type OEmbed struct {
	client   *http.Client
	endpoint string
}

func NewOEmbed() *OEmbed {
	return &OEmbed{client: newOEmbedClient(false), endpoint: oembedEndpoint}
}

// newOEmbedClient reuses the media dialer, so every resolved address must be
// public, and never follows a redirect: the endpoint answers directly, and any
// 3xx is reported as an unexpected status instead of reaching another host.
func newOEmbedClient(allowPrivateForTest bool) *http.Client {
	dialer := &net.Dialer{Timeout: oembedTimeout}
	return &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:          2,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   oembedTimeout,
			ResponseHeaderTimeout: oembedTimeout,
			DisableCompression:    true,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialCheckedMediaConn(ctx, dialer, network, addr, allowPrivateForTest)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Describe returns the title and author of canonicalURL, which must be the
// canonical video form produced by sourceurl. The whole lookup is bounded by
// oembedTimeout under parent. Returned strings are untrusted provider text:
// valid UTF-8, at most 512 and 256 bytes, with a nonempty title. Errors are
// classified failures at stage "oembed" and carry no response payload.
func (o *OEmbed) Describe(parent context.Context, canonicalURL string) (title, author string, err error) {
	if _, err := sourceurl.ValidateCanonicalYouTubeVideoURL(canonicalURL); err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(parent, oembedTimeout)
	defer cancel()
	target := o.endpoint + "?" + url.Values{"url": {canonicalURL}, "format": {"json"}}.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", "", failure.Wrap("oembed", failure.Source, err)
	}
	response, err := o.client.Do(request)
	if err != nil {
		return "", "", failure.Wrap("oembed", failure.Source, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		category := failure.Source
		switch response.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			category = failure.Unavailable // Private, removed or embedding disabled.
		case http.StatusTooManyRequests:
			category = failure.Throttled
		}
		return "", "", failure.Wrap("oembed", category, errOEmbedStatus)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxOEmbedBytes+1))
	if err != nil {
		return "", "", failure.Wrap("oembed", failure.Source, err)
	}
	if len(body) > maxOEmbedBytes {
		return "", "", failure.Wrap("oembed", failure.Source, errOEmbedBody)
	}
	var decoded struct {
		Title  string `json:"title"`
		Author string `json:"author_name"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return "", "", failure.Wrap("oembed_decode", failure.Source, err)
	}
	title, author = boundedText(decoded.Title, 512), boundedText(decoded.Author, 256)
	if title == "" {
		return "", "", failure.Wrap("oembed_decode", failure.Source, errOEmbedBody)
	}
	return title, author, nil
}
