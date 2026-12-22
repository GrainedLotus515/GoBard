// Package app composes the runtime and owns shutdown order. SDK types never
// leave the Discord adapter; sources and sessions depend on consumed contracts.
package app

import (
	"context"
	"errors"
	"os/exec"

	"github.com/charmbracelet/log"

	"github.com/GrainedLotus515/gobard/internal/bot"
	"github.com/GrainedLotus515/gobard/internal/cache"
	"github.com/GrainedLotus515/gobard/internal/config"
	"github.com/GrainedLotus515/gobard/internal/health"
	"github.com/GrainedLotus515/gobard/internal/playback"
	"github.com/GrainedLotus515/gobard/internal/processlimit"
	"github.com/GrainedLotus515/gobard/internal/session"
	"github.com/GrainedLotus515/gobard/internal/source"
)

type App struct {
	discord *bot.Runtime
	workers *source.WorkerPool
}

func New(ctx context.Context, cfg *config.Config, logger *log.Logger) (*App, error) {
	if ctx == nil || cfg == nil || logger == nil {
		return nil, errors.New("application dependencies required")
	}
	for _, name := range []string{"ffmpeg", "yt-dlp", "deno"} {
		if _, err := exec.LookPath(name); err != nil {
			return nil, errors.New("required runtime tool unavailable: " + name)
		}
	}
	store, err := cache.NewCache(cfg.CacheDir, cfg.CacheLimit)
	if err != nil {
		return nil, err
	}
	limiter := processlimit.New(cfg.YTDLPMaxConcurrency)
	workers := source.NewWorkerPool(limiter)
	streams := source.NewStreamCache()
	resolver, err := source.NewResolver(limiter, cfg.MaxPlaylistTracks)
	if err != nil {
		workers.Close()
		return nil, err
	}
	resolver.ConfigureAcceleration(workers, streams)
	opener, err := source.NewYouTubeOpener(limiter, store, logger)
	if err != nil {
		workers.Close()
		return nil, err
	}
	opener.ConfigureAcceleration(workers, streams)
	engine, err := playback.New(opener, logger)
	if err != nil {
		workers.Close()
		return nil, err
	}
	logger.Info("Runtime capacity", "event", "capacity.configured", "memory_bytes", cfg.Capacity.Memory.Bytes, "memory_source", cfg.Capacity.Memory.Source, "reserved_bytes", cfg.Capacity.Reserved, "active_streams", cfg.Capacity.Streams, "retained_sessions", cfg.MaxGuildSessions)
	sessions, err := session.NewManager(ctx, engine, cfg.MaxGuildSessions, cfg.Capacity.Streams, cfg.QueueLimit, session.Defaults{Volume: cfg.DefaultVolume, Ducking: cfg.ReduceVolumeOnVoice, DuckTarget: cfg.ReduceVolumeOnVoiceTarget, Idle: session.IdleTimeouts{Paused: cfg.PauseTimeout, Alone: cfg.AloneTimeout}})
	if err != nil {
		workers.Close()
		return nil, err
	}
	discord, err := bot.NewRuntime(ctx, cfg, sessions, resolver, source.NewOEmbed(), logger)
	if err != nil {
		sessions.Close()
		workers.Close()
		return nil, err
	}
	return &App{discord: discord, workers: workers}, nil
}

func (a *App) Start() error { return a.discord.Start() }
func (a *App) Close() {
	a.discord.Close()
	if a.workers != nil {
		a.workers.Close()
	}
}
func (a *App) Live() error                     { return a.discord.Live() }
func (a *App) Ready(ctx context.Context) error { return a.discord.Ready(ctx) }
func (a *App) Dimensions() health.Dimensions   { return a.discord.Dimensions() }
