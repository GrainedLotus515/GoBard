package bot

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

const (
	registrationInitialBackoff = 5 * time.Second
	registrationMaximumBackoff = 5 * time.Minute
)

var (
	commandDefsOnce sync.Once
	commandDefsJSON json.RawMessage
)

func marshaledCommandDefinitions() json.RawMessage {
	commandDefsOnce.Do(func() {
		data, _ := json.Marshal(commandDefinitions()) //nolint:errcheck // Static command slice never fails to marshal.
		commandDefsJSON = json.RawMessage(data)
	})
	return commandDefsJSON
}

func (r *Runtime) invalidateGuildRegistration(guild string) {
	if guild == "" {
		return
	}
	r.mu.Lock()
	r.regInvalidated[guild] = struct{}{}
	r.mu.Unlock()
}

func (r *Runtime) drainInvalidatedRegistrations() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.regInvalidated) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.regInvalidated))
	for g := range r.regInvalidated {
		out = append(out, g)
	}
	clear(r.regInvalidated)
	return out
}

func (r *Runtime) registrationLoop() {
	var retry <-chan time.Time
	var stopRetry func()
	defer func() {
		if stopRetry != nil {
			stopRetry()
		}
	}()
	failures := 0
	seenGen := r.regGeneration.Load()
	reconciled := make(map[string]struct{})
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-r.register:
			if retry != nil {
				continue
			}
		case <-retry:
			retry = nil
			stopRetry = nil
		}
		if !r.connected.Load() {
			r.registered.Store(false)
			failures = 0
			continue
		}
		// Coalesce the initial burst of GuildCreate events without retaining
		// another guild registry. IDs are copied from the gateway state.
		if !waitContext(r.ctx, 250*time.Millisecond) {
			return
		}
		select {
		case <-r.register:
		default:
		}
		// Fresh READY starts a new Gateway session generation and invalidates
		// cached guilds; RESUMED preserves seenGen and avoids redundant PUTs.
		if gen := r.regGeneration.Load(); gen != seenGen {
			clear(reconciled)
			seenGen = gen
		}
		for _, removed := range r.drainInvalidatedRegistrations() {
			delete(reconciled, removed)
		}
		r.discord.State.RLock()
		app := ""
		if r.discord.State.User != nil {
			app = r.discord.State.User.ID
		}
		r.discord.State.RUnlock()
		guilds := r.state.guildIDs()
		if !validPathPart(app, 32) {
			guilds = nil
		} else if r.cfg.RegisterGlobally {
			guilds = []string{""}
		}

		// Prune departed guilds and register only guilds not yet reconciled in
		// this session, avoiding O(N^2) REST PUT bursts and readiness flaps
		// whenever a new guild joins.
		currentSet := make(map[string]struct{}, len(guilds))
		pending := make([]string, 0, len(guilds))
		for _, g := range guilds {
			currentSet[g] = struct{}{}
			if _, done := reconciled[g]; !done {
				pending = append(pending, g)
			}
		}
		for g := range reconciled {
			if _, still := currentSet[g]; !still {
				delete(reconciled, g)
			}
		}

		if len(pending) == 0 && validPathPart(app, 32) {
			r.registered.Store(true)
			r.presence()
			continue
		}

		r.registered.Store(false)
		ok := validPathPart(app, 32)
		var providerDelay time.Duration
		for _, guild := range pending {
			retryAfter, success := r.registerGuild(app, guild)
			if success {
				reconciled[guild] = struct{}{}
			} else {
				ok = false
			}
			providerDelay = max(providerDelay, retryAfter)
			if r.ctx.Err() != nil {
				return
			}
		}
		r.registered.Store(ok)
		if ok {
			failures = 0
			r.logger.Info("Commands reconciled", "event", "discord.commands", "guilds", len(pending), "total_guilds", len(guilds))
		} else {
			failures++
			delay := max(registrationBackoff(failures), providerDelay)
			retry, stopRetry = r.registrationTimer(delay)
			r.logger.Warn("Command reconciliation retry scheduled", "event", "discord.commands", "recovery", "retry", "pass", failures, "retry_after_seconds", delay.Seconds())
		}
		r.presence()
	}
}

func registrationBackoff(failures int) time.Duration {
	delay := registrationInitialBackoff
	for pass := 1; pass < failures && delay < registrationMaximumBackoff; pass++ {
		delay = min(delay*2, registrationMaximumBackoff)
	}
	return delay
}

func (r *Runtime) registerGuild(app, guild string) (time.Duration, bool) {
	path := "applications/" + app + "/commands"
	if guild != "" {
		if !validPathPart(guild, 32) {
			return 0, false
		}
		path = "applications/" + app + "/guilds/" + guild + "/commands"
	}
	ctx, cancel := context.WithTimeout(r.ctx, 8*time.Second)
	err := r.rest.send(ctx, http.MethodPut, path, marshaledCommandDefinitions(), true)
	cancel()
	if err == nil {
		return 0, true
	}
	var retryAfter time.Duration
	var status *discordStatus
	if errors.As(err, &status) && status.code == http.StatusTooManyRequests {
		retryAfter = status.retryAfter
	}
	r.logger.Warn("Command registration failed", "event", "discord.commands", "guild_id", guild, "recovery", "scheduled", "retry_after_seconds", retryAfter.Seconds(), "error", err)
	return retryAfter, false
}

var activityTypeMap = map[string]discordgo.ActivityType{
	"PLAYING":   discordgo.ActivityTypeGame,
	"STREAMING": discordgo.ActivityTypeStreaming,
	"LISTENING": discordgo.ActivityTypeListening,
	"WATCHING":  discordgo.ActivityTypeWatching,
	"COMPETING": discordgo.ActivityTypeCompeting,
}

func (r *Runtime) presence() {
	// GatewayWriteStruct is the SDK's nil-safe, serialized capability.
	err := r.discord.GatewayWriteStruct(struct {
		Op   int                        `json:"op"`
		Data discordgo.UpdateStatusData `json:"d"`
	}{3, discordgo.UpdateStatusData{Status: r.cfg.BotStatus, Activities: []*discordgo.Activity{{Name: r.cfg.BotActivity, Type: activityTypeMap[r.cfg.BotActivityType], URL: r.cfg.BotActivityURL}}}})
	if err != nil && r.ctx.Err() == nil {
		r.logger.Warn("Presence update failed", "event", "discord.presence", "category", "transport")
	}
}
