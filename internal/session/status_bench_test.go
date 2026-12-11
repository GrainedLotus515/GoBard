package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/charmbracelet/log"

	"github.com/GrainedLotus515/gobard/internal/playback"
)

func BenchmarkSessionInspectVsStatus500Tracks(b *testing.B) {
	engine, err := playback.New(&boundedSource{}, log.New(io.Discard))
	if err != nil {
		b.Fatal(err)
	}
	// Create a disconnected voice session so 500 queued tracks stay retained.
	s, err := NewVoice(context.Background(), "bench-guild", engine, &benchVoice{}, log.New(io.Discard), MaxQueue)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	tracks := make([]Track, MaxQueue)
	for i := range tracks {
		tracks[i] = Track{
			Provider: "youtube",
			MediaID:  fmt.Sprintf("https://www.youtube.com/watch?v=track%06d", i),
			TrackID:  fmt.Sprintf("track%06d", i),
			Title:    "Benchmark Track Title",
			Artist:   "Benchmark Artist",
		}
	}
	if _, err := s.Add(context.Background(), tracks); err != nil {
		b.Fatal(err)
	}

	b.Run("FullInspect", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			snap, err := s.Apply(context.Background(), Operation{Action: Inspect})
			if err != nil || len(snap.Tracks) != MaxQueue {
				b.Fatal(err, len(snap.Tracks))
			}
		}
	})
	b.Run("LightweightStatus", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			st, err := s.Status(context.Background())
			if err != nil || st.TrackCount != MaxQueue {
				b.Fatal(err, st.TrackCount)
			}
		}
	})
}

type benchVoice struct{}

func (*benchVoice) Connect(context.Context, string) (playback.Output, error) {
	return nil, errors.New("unused in benchmark")
}
func (*benchVoice) Disconnect(context.Context) error { return nil }
