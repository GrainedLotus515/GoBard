package bot

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/GrainedLotus515/gobard/internal/botui"
	"github.com/GrainedLotus515/gobard/internal/session"
)

var errStalePlayer = errors.New("player view superseded")

// One panel per admitted guild. gate serializes edits and guards every field;
// observers skip a busy gate, handlers wait with their owned context. No token,
// payload history or background worker is retained here.
type playerPanel struct {
	gate             chan struct{}
	channel, message string
	view             MappedInteraction
	digest           [32]byte
	next             time.Time
	failures         int
	dismissedAttempt string
	anchor           string
	suspended        bool
}

func (p *playerPanel) acquire(ctx context.Context) error {
	select {
	case p.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (p *playerPanel) release() { <-p.gate }

func (r *Runtime) panel(guild string) *playerPanel {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopping {
		return nil
	}
	// Check membership while holding the same brief lock as panel removal;
	// an older lookup must not recreate a panel after guild cleanup.
	if _, ok := r.sessions.Get(guild); !ok {
		return nil
	}
	if p := r.panels[guild]; p != nil {
		return p
	}
	if len(r.panels) >= max(1, r.cfg.MaxGuildSessions) {
		return nil
	}
	p := &playerPanel{gate: make(chan struct{}, 1)}
	r.panels[guild] = p
	return p
}

func (r *Runtime) checkPlayer(ctx context.Context, m MappedInteraction) error {
	if !m.Component {
		return nil
	}
	p := r.panel(m.Guild)
	if p == nil {
		return errStalePlayer
	}
	if err := p.acquire(ctx); err != nil {
		return err
	}
	defer p.release()
	if p.message == "" || m.Message != p.message || m.Channel != p.channel {
		return errStalePlayer
	}
	return nil
}

func panelView(m MappedInteraction) MappedInteraction {
	if m.Name == "queue" {
		return MappedInteraction{Name: "queue", Page: m.Page}
	}
	return MappedInteraction{Name: "now-playing"}
}

func panelEdit(m MappedInteraction, s session.Snapshot, accepted int) *discordgo.WebhookEdit {
	s.Position = s.Position.Truncate(15 * time.Second)
	embed, components := runtimeCard(m, s, accepted)
	if notice := playbackFeedback(s); notice != nil && m.Name != "stop" && m.Name != "disconnect" {
		if s.Current < 0 && m.Name != "queue" {
			embed.Title, embed.Description = notice.Name, notice.Value
		} else {
			embed.Fields = append(embed.Fields, notice)
		}
		embed.Color = botui.ColorWarning
	}
	if components == nil {
		components = []discordgo.MessageComponent{}
	}
	return &discordgo.WebhookEdit{Embeds: &[]*discordgo.MessageEmbed{embed}, Components: &components, AllowedMentions: noAllowedMentions()}
}

// refreshPanelSnapshot reads state that another command may have advanced
// while this response waited, then hides a failure the user already dismissed
// with stop or disconnect. The caller must hold p.
func (r *Runtime) refreshPanelSnapshot(ctx context.Context, p *playerPanel, m MappedInteraction, s session.Snapshot) session.Snapshot {
	if target, ok := r.sessions.Get(m.Guild); ok {
		if fresh, err := target.Apply(ctx, session.Operation{Action: session.Inspect}); err == nil {
			s = fresh
		}
	}
	if m.Name == "stop" || m.Name == "disconnect" {
		p.dismissedAttempt = s.Last.Request.AttemptID
	}
	if m.Name == "play" {
		p.dismissedAttempt = ""
	}
	if p.dismissedAttempt != "" && s.Last.Request.AttemptID == p.dismissedAttempt {
		s.Last.Failure = nil
		s.Recovery = ""
	}
	return s
}

func (r *Runtime) renderInteraction(ctx context.Context, ref interactionRef, m MappedInteraction, s session.Snapshot, accepted int, operationErr error) error {
	p := r.panel(m.Guild)
	if m.Name == "config" || operationErr != nil {
		p = nil
	}
	if p != nil {
		if err := p.acquire(ctx); err != nil {
			return err
		}
		defer p.release()
		if m.Component && (p.message != m.Message || p.channel != m.Channel) {
			return r.rest.send(ctx, http.MethodPost, "webhooks/"+ref.app+"/"+ref.token, &discordgo.WebhookParams{Embeds: []*discordgo.MessageEmbed{commandFailure(errStalePlayer)}, Flags: discordgo.MessageFlagsEphemeral, AllowedMentions: noAllowedMentions()}, false)
		}
		s = r.refreshPanelSnapshot(ctx, p, m, s)
	}
	if !m.Component {
		return r.renderCommand(ctx, ref, m, s, accepted, operationErr, p)
	}
	edit := panelEdit(m, s, accepted)
	if operationErr != nil {
		embed := commandFailure(operationErr)
		edit.Embeds = &[]*discordgo.MessageEmbed{embed}
	}
	message, err := r.rest.request(ctx, http.MethodPatch, "webhooks/"+ref.app+"/"+ref.token+"/messages/@original", edit, false, p != nil)
	if err != nil || p == nil {
		return err
	}
	if !validPathPart(m.Channel, 32) {
		return nil
	}
	// An already-admitted control on a superseded view may finish, but must
	// never replace the newer tracked view. Its old response remains a snapshot.
	if m.Component && p.message != "" && p.message != message {
		return nil
	}
	p.channel, p.message, p.view = m.Channel, message, panelView(m)
	p.digest = panelDigest(edit)
	p.suspended = false
	p.next, p.failures = time.Now().Add(3*time.Second), 0
	return nil
}

// Called with p's gate held. Slash receipts stay private; the shared card is
// bot-owned, so updates do not retain short-lived interaction credentials.
func (r *Runtime) renderCommand(ctx context.Context, ref interactionRef, m MappedInteraction, s session.Snapshot, accepted int, operationErr error, p *playerPanel) error {
	card := commandReceipt(m, s, accepted)
	switch {
	case operationErr != nil:
		card = commandFailure(operationErr)
	case p != nil:
		editErr := r.showPanel(ctx, m, s, p)
		r.panelResult(m.Guild, p, time.Now(), editErr)
		if editErr != nil {
			card.Color = botui.ColorWarning
			card.Description += "\n\nThe command was applied, but the shared card couldn't update. Use `/now-playing` to refresh it."
		}
		if p.message != "" && validPathPart(m.Guild, 32) {
			card.Description += "\n[Open player](https://discord.com/channels/" + m.Guild + "/" + p.channel + "/" + p.message + ")"
		}
	case m.Name == "queue" || m.Name == "now-playing":
		card, _ = runtimeCard(m, s, accepted)
	}
	if m.Name == "config" && operationErr == nil {
		location := "Follow play requests"
		if settings := r.panel(m.Guild); settings != nil {
			if err := settings.acquire(ctx); err != nil {
				return err
			}
			if settings.anchor != "" {
				location = "<#" + settings.anchor + ">"
			}
			settings.release()
		}
		card.Description += "\nPlayer channel: **" + location + "**"
		if m.PlayerChannelSetting {
			card.Description += "\nThe next `/play` uses this setting."
		}
	}
	return r.rest.send(ctx, http.MethodPatch, "webhooks/"+ref.app+"/"+ref.token+"/messages/@original", &discordgo.WebhookEdit{Embeds: &[]*discordgo.MessageEmbed{card}, Components: &[]discordgo.MessageComponent{}, AllowedMentions: noAllowedMentions()}, false)
}

// showPanel keeps one bot-owned message through voice disconnects. Only play
// follows a different channel; read-only views never relocate an existing card.
// The caller owns the panel gate across retirement and creation.
func (r *Runtime) showPanel(ctx context.Context, m MappedInteraction, s session.Snapshot, p *playerPanel) error {
	viewRequest := m.Name == "play" || m.Name == "queue" || m.Name == "now-playing"
	view := p.view
	if viewRequest {
		view = panelView(m)
	}
	channel := p.channel
	if channel == "" || m.Name == "play" {
		channel = m.Channel
	}
	if p.anchor != "" && (m.Name == "play" || p.message == "") {
		channel = p.anchor
	}
	if !validPathPart(channel, 32) {
		return errors.New("player channel unavailable")
	}
	edit := panelEdit(view, s, 0)
	if p.message != "" && channel != p.channel {
		retired := panelEdit(MappedInteraction{}, session.Snapshot{Current: -1}, 0)
		retired.Embeds = &[]*discordgo.MessageEmbed{botui.BuildStatusCard(botui.StatusCardSpec{Title: "Player moved", Description: "Playback requested in <#" + channel + ">. Use `/now-playing` to find the active player.", Color: botui.ColorInfo})}
		err := r.rest.send(ctx, http.MethodPatch, "channels/"+p.channel+"/messages/"+p.message, retired, true)
		var status *discordStatus
		if err != nil && (!errors.As(err, &status) || status.code != http.StatusNotFound) {
			return err
		}
		p.channel, p.message = channel, ""
	}
	if p.message != "" {
		digest := panelDigest(edit)
		if m.Name != "now-playing" && !p.suspended && digest == p.digest {
			p.view = view
			return nil
		}
		err := r.rest.send(ctx, http.MethodPatch, "channels/"+p.channel+"/messages/"+p.message, edit, true)
		var status *discordStatus
		if !viewRequest || !errors.As(err, &status) || status.code != http.StatusNotFound {
			if err == nil {
				p.view, p.digest, p.suspended = view, digest, false
			}
			return err
		}
		p.message = ""
	}
	if !viewRequest {
		return nil
	}
	// Suppress notifications even when a new card is necessary.
	payload := &discordgo.MessageSend{Embeds: *edit.Embeds, Components: *edit.Components, AllowedMentions: noAllowedMentions(), Flags: discordgo.MessageFlagsSuppressNotifications}
	message, err := r.rest.request(ctx, http.MethodPost, "channels/"+channel+"/messages", payload, true, true)
	if err == nil {
		p.channel, p.message, p.view, p.digest, p.suspended = channel, message, view, panelDigest(edit), false
	}
	return err
}

func panelDigest(edit *discordgo.WebhookEdit) [32]byte {
	// Cards built here hold only strings, integers, embeds, and components and
	// never set attachments, so encoding cannot fail.
	data, _ := json.Marshal(edit) //nolint:errcheck // See above.
	return sha256.Sum256(data)
}

// panelUpdateDelay checks whether a guild has an active, cooldown-eligible
// player panel without holding the panel gate across session Inspect calls.
// When an update is temporarily deferred by cooldown, backoff, or an in-flight
// edit, it returns (false, delay > 0) so the observer can arm a one-shot retry.
func (r *Runtime) panelUpdateDelay(guild string, now time.Time) (bool, time.Duration) {
	p := r.panel(guild)
	if p == nil {
		return false, 0
	}
	select {
	case p.gate <- struct{}{}:
	default:
		return false, 100 * time.Millisecond
	}
	defer p.release()
	if p.message == "" || p.suspended {
		return false, 0
	}
	if now.Before(p.next) {
		return false, p.next.Sub(now)
	}
	return true, 0
}

// updatePanel attempts an automatic player card edit and returns a positive
// retry delay whenever the attempt is deferred by a busy gate, active cooldown,
// or transient error backoff so an idle observer never drops a final update.
func (r *Runtime) updatePanel(parent context.Context, guild string, s session.Snapshot, now time.Time) time.Duration {
	p := r.panel(guild)
	if p == nil {
		return 0
	}
	select {
	case p.gate <- struct{}{}:
	default:
		return 100 * time.Millisecond
	}
	defer p.release()
	if p.message == "" || p.suspended {
		return 0
	}
	if now.Before(p.next) {
		return p.next.Sub(now)
	}
	if p.dismissedAttempt != "" && s.Last.Request.AttemptID == p.dismissedAttempt {
		s.Last.Failure = nil
		s.Recovery = ""
	}
	edit := panelEdit(p.view, s, 0)
	digest := panelDigest(edit)
	if digest == p.digest {
		return 0
	}
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	err := r.rest.send(ctx, http.MethodPatch, "channels/"+p.channel+"/messages/"+p.message, edit, true)
	cancel()
	if err == nil {
		p.digest = digest
	}
	r.panelResult(guild, p, now, err)
	if err != nil && !p.suspended && now.Before(p.next) {
		return p.next.Sub(now)
	}
	return 0
}

// Shared edit policy for observer updates and explicit commands. Caller owns
// the panel gate. A failed command-side edit must not restart automatic retries.
func (r *Runtime) panelResult(guild string, p *playerPanel, now time.Time, err error) {
	p.next = now.Add(3 * time.Second)
	if err == nil {
		p.failures = 0
		return
	}
	p.failures++
	p.next = now.Add(time.Duration(p.failures) * 30 * time.Second)
	var status *discordStatus
	if errors.As(err, &status) {
		if status.code == http.StatusTooManyRequests {
			p.next = now.Add(max(status.retryAfter, 30*time.Second))
			if status.retryAfter >= time.Hour {
				p.suspended = true
			}
		}
		if status.code == http.StatusNotFound || status.code == http.StatusForbidden {
			p.suspended = true
		}
	}
	if p.failures >= 3 {
		p.suspended = true
	}
	if r.ctx.Err() == nil {
		code := 0
		if status != nil {
			code = status.code
		}
		r.logger.Warn("Player update unavailable", "event", "discord.panel", "guild_id", guild, "failures", p.failures, "automatic_updates", p.message != "" && !p.suspended, "http_status", code, "retry_after_seconds", p.next.Sub(now).Seconds(), "error", err)
	}
}

// Presentation settings stay in the Discord adapter, alongside the message
// identity. Like the existing playback settings, they last until restart.
func (r *Runtime) setPlayerChannel(ctx context.Context, m MappedInteraction) (session.Snapshot, int, error) {
	if !m.ManageGuild {
		return session.Snapshot{}, 0, session.ErrManageGuild
	}
	if !validPathPart(m.Channel, 32) {
		return session.Snapshot{}, 0, errors.New("player channel unavailable")
	}
	target, err := r.guild(m.Guild)
	if err != nil {
		return session.Snapshot{}, 0, err
	}
	s, err := target.Apply(ctx, session.Operation{Action: session.Inspect})
	if err != nil {
		return s, 0, err
	}
	p := r.panel(m.Guild)
	if p == nil {
		return s, 0, session.ErrClosed
	}
	if err := p.acquire(ctx); err != nil {
		return s, 0, err
	}
	defer p.release()
	p.anchor = ""
	if m.AnchorPlayer {
		p.anchor = m.Channel
	}
	return s, 0, nil
}
