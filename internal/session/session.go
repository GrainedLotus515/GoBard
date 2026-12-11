// Package session serializes guild queue policy and joins playback attempts.
package session

import (
	"context"
	"crypto/rand"
	"errors"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/charmbracelet/log"

	"github.com/GrainedLotus515/gobard/internal/playback"
)

var (
	ErrBusy        = errors.New("session command mailbox full")
	ErrFull        = errors.New("session queue full")
	ErrClosed      = errors.New("session closed")
	ErrSuperseded  = errors.New("command superseded by stop or disconnect")
	ErrVoiceAccess = errors.New("join the bot's active voice channel to control playback")
	ErrManageGuild = errors.New("manage server permission required")
)

const MailboxCapacity = 32
const MaxQueue = 500

// Ticket is a single-assignment request result. A canceled Wait does not roll
// back admission. Loop/seek/disconnect may create multiple attempts before the
// logical request ends; each attempt separately emits its terminal event.
type Ticket struct {
	done    chan struct{}
	request playback.Request
	result  playback.Result
}

func (t *Ticket) Wait(ctx context.Context) (playback.Result, error) {
	select {
	case <-t.done:
		return t.result, nil
	case <-ctx.Done():
		return playback.Result{}, ctx.Err()
	}
}

type command struct {
	ctx         context.Context
	tracks      []Track
	operation   Operation
	reply       chan response
	access      *Access
	generation  *uint64
	commandID   string
	joinChannel string
	reserve     string
	release     string
}
type response struct {
	tickets  []*Ticket
	snapshot Snapshot
	status   Status
	err      error
}

// Session owns one coordinator and at most one attempt goroutine. Dependencies
// must honor cancellation. Close cancels and joins the coordinator and attempt.
type Session struct {
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	commands  chan command
	closeOnce sync.Once
	changed   chan struct{}
	// Latest-value voice observations. Moves, disconnects and speaker state
	// must not be lost to a saturated mailbox; only the newest observation
	// per subject matters, so they coalesce here and wake the coordinator.
	observeMu     sync.Mutex
	observedVoice string
	voicePending  bool
	// Most recent overwritten bot channel that differed from its successor,
	// so A→B→A before a drain still reconciles the intervening move.
	priorVoice   string
	priorPending bool
	// The bot's voice transport was lost without leaving its channel.
	voiceLossPending bool
	// Set when a member observation overflowed the pending bound; the
	// coordinator then drops all speaker state rather than keep a stale one.
	speakersReset bool
	memberUpdates map[string]memberObservation
	// Latest bot channel occupancy: whether no non-bot member remains.
	audienceChannel string
	audienceAlone   bool
	audiencePending bool
	// A not-alone observation since the last drain; it restarts the alone
	// clock even if the latest value is alone again.
	audienceInterrupted bool
	observed            chan struct{}
}

// IdleTimeouts bound how long a voice connection is kept when nobody is
// using it. Zero disables a timeout. Expiry disconnects and keeps the queue.
type IdleTimeouts struct {
	Paused time.Duration // continuously paused while connected
	Alone  time.Duration // no non-bot member in the bot's channel
}

// maxPendingSpeakers bounds coalesced member observations awaiting the
// coordinator; it matches the coordinator's own speaker-set bound.
const maxPendingSpeakers = 256

func New(parent context.Context, id string, engine *playback.Engine, output playback.Output, capacity int) (*Session, error) {
	return newSession(parent, id, engine, output, nil, nil, nil, capacity)
}

func NewVoice(parent context.Context, id string, engine *playback.Engine, voice Voice, logger *log.Logger, capacity int) (*Session, error) {
	if voice == nil || logger == nil {
		return nil, errors.New("voice and logger required")
	}
	return newSession(parent, id, engine, nil, voice, logger, nil, capacity)
}

func newSession(parent context.Context, id string, engine *playback.Engine, output playback.Output, voice Voice, logger *log.Logger, slots chan struct{}, capacity int) (*Session, error) {
	return newIdleSession(parent, id, engine, output, voice, logger, slots, capacity, IdleTimeouts{})
}

func newIdleSession(parent context.Context, id string, engine *playback.Engine, output playback.Output, voice Voice, logger *log.Logger, slots chan struct{}, capacity int, idle IdleTimeouts) (*Session, error) {
	if idle.Paused < 0 || idle.Alone < 0 {
		return nil, errors.New("invalid idle timeouts")
	}
	if parent == nil || id == "" || len(id) > 64 || engine == nil || output == nil && voice == nil || capacity < 1 || capacity > MaxQueue {
		return nil, errors.New("invalid session dependencies or capacity")
	}
	// #nosec G118 -- Session.Close owns cancellation; parent also terminates run.
	ctx, cancel := context.WithCancel(parent)
	s := &Session{ctx: ctx, cancel: cancel, done: make(chan struct{}), commands: make(chan command, MailboxCapacity), changed: make(chan struct{}, 1), memberUpdates: make(map[string]memberObservation), observed: make(chan struct{}, 1)}
	c := &coordinator{session: s, id: id + "/" + rand.Text(), engine: engine, output: output, voice: voice, logger: logger, streamSlots: slots,
		queue:   queue{index: -1, capacity: capacity},
		results: make(chan playback.Result, 1), volume: 100, duckTarget: 70, speakers: make(map[string]bool), reservations: make(map[string]uint64), transportResults: make(chan transportResult, 1), idle: idle}
	c.link = voiceDisconnected{}
	if output != nil {
		c.link = voiceConnected{}
	}
	go c.run()
	return s, nil
}

// Changes coalesces state-change notifications into one slot. Consumers inspect
// a fresh snapshot; no payload or unbounded event history is retained.
func (s *Session) Changes() <-chan struct{} { return s.changed }
func (s *Session) Done() <-chan struct{}    { return s.done }

func (s *Session) Join(ctx context.Context, channel string) (Snapshot, error) {
	if channel == "" || len(channel) > 32 {
		return Snapshot{}, ErrVoiceAccess
	}
	r := s.submit(command{ctx: ctx, joinChannel: channel})
	return r.snapshot, r.err
}

func (s *Session) BeginResolution(ctx context.Context, access Access, id string) (Snapshot, error) {
	if id == "" || len(id) > 128 {
		return Snapshot{}, errors.New("invalid resolution identifier")
	}
	r := s.submit(command{ctx: ctx, access: &access, reserve: id})
	return r.snapshot, r.err
}
func (s *Session) EndResolution(id string) {
	// Release is cleanup for already-admitted work and cannot be dropped when
	// the ordinary command mailbox is saturated. At most 16 resolver owners
	// can wait here; session cancellation also releases every waiter.
	cmd := command{ctx: s.ctx, release: id, reply: make(chan response, 1)}
	select {
	case s.commands <- cmd:
	case <-s.ctx.Done():
		return
	}
	select {
	case <-cmd.reply:
	case <-s.done:
	}
}

// Enqueue is the metadata-free operation used by test-media integrations.
func (s *Session) Enqueue(ctx context.Context, request playback.Request) (*Ticket, error) {
	if request.Offset != 0 {
		return nil, errors.New("initial offset requires a seek operation")
	}
	tickets, err := s.Add(ctx, []Track{{Provider: request.Provider, MediaID: request.MediaID, TrackID: request.TrackID, Live: request.Live}})
	if err != nil {
		return nil, err
	}
	return tickets[0], nil
}

// Add admits all tracks atomically or rejects the entire batch. Caller strings
// are bounded and the slice is copied before crossing the ownership boundary.
func (s *Session) Add(ctx context.Context, tracks []Track) ([]*Ticket, error) {
	return s.add(command{ctx: ctx}, tracks)
}

// AddResolved admits results only into the same session generation that began
// resolution. Stop/disconnect supersede pending lookups even after reconnect.
func (s *Session) AddResolved(ctx context.Context, access Access, generation uint64, commandID string, tracks []Track) ([]*Ticket, error) {
	if len(commandID) == 0 || len(commandID) > 128 {
		return nil, errors.New("invalid command correlation identifier")
	}
	for _, c := range commandID {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '/':
		default:
			return nil, errors.New("invalid command correlation identifier")
		}
	}
	return s.add(command{ctx: ctx, access: &access, generation: &generation, commandID: commandID}, tracks)
}

func (s *Session) add(cmd command, tracks []Track) ([]*Ticket, error) {
	if len(tracks) == 0 || len(tracks) > MaxQueue {
		return nil, ErrFull
	}
	for _, track := range tracks {
		if err := track.Validate(); err != nil {
			return nil, err
		}
	}
	owned := make([]Track, len(tracks))
	for i, track := range tracks {
		owned[i] = track.Clone()
	}
	cmd.tracks = owned
	r := s.submit(cmd)
	return r.tickets, r.err
}

// ApplyAs is the untrusted interaction boundary. Apply remains for trusted
// lifecycle operations (connect, speaking events and shutdown composition).
func (s *Session) ApplyAs(ctx context.Context, access Access, operation Operation) (Snapshot, error) {
	r := s.submit(command{ctx: ctx, access: &access, operation: operation})
	return r.snapshot, r.err
}
func (s *Session) Apply(ctx context.Context, operation Operation) (Snapshot, error) {
	r := s.submit(command{ctx: ctx, operation: operation})
	return r.snapshot, r.err
}

// Status returns a lightweight session summary without allocating or copying
// the queue's Track slice.
func (s *Session) Status(ctx context.Context) (Status, error) {
	r := s.submit(command{ctx: ctx, operation: Operation{Action: InspectStatus}})
	return r.status, r.err
}
func (s *Session) Control(ctx context.Context, reason playback.Outcome) error {
	var action Action
	switch reason {
	case playback.Skipped:
		action = Skip
	case playback.Stopped:
		action = Stop
	default:
		return errors.New("invalid session control")
	}
	_, err := s.Apply(ctx, Operation{Action: action})
	return err
}
func (s *Session) submit(c command) response {
	if err := c.ctx.Err(); err != nil {
		return response{err: err}
	}
	if s.ctx.Err() != nil {
		return response{err: ErrClosed}
	}
	c.reply = make(chan response, 1)
	select {
	case s.commands <- c:
	default:
		return response{err: ErrBusy}
	}
	// The owner checks cancellation before admission. After acceptance, return
	// its definitive acknowledgement, never an ambiguous timeout/rollback claim.
	// Inspect changes nothing, so abandoning its reply is safe and lets
	// health probes honor their deadline during a slow shutdown.
	var abandon <-chan struct{}
	if (c.operation.Action == Inspect || c.operation.Action == InspectStatus) && len(c.tracks) == 0 && c.joinChannel == "" && c.reserve == "" && c.release == "" {
		abandon = c.ctx.Done()
	}
	select {
	case r := <-c.reply:
		return r
	case <-abandon:
		return response{err: c.ctx.Err()}
	case <-s.done:
		select {
		case r := <-c.reply:
			return r
		default:
			return response{err: ErrClosed}
		}
	}
}
func (s *Session) Close() { s.closeOnce.Do(s.cancel); <-s.done }

// ObserveVoice records the bot's own observed voice channel ("" when
// disconnected). It never blocks and never drops: a newer observation replaces
// an unprocessed older one, and the coordinator applies it as VoiceLost.
func (s *Session) ObserveVoice(channel string) error {
	if len(channel) > 32 {
		return errors.New("invalid observed voice channel")
	}
	s.observeMu.Lock()
	if s.voicePending && s.observedVoice != channel {
		s.priorVoice, s.priorPending = s.observedVoice, true
	}
	s.observedVoice, s.voicePending = channel, true
	s.observeMu.Unlock()
	s.notifyObserved()
	return nil
}

// ObserveVoiceLoss records that the bot's voice transport was lost while it
// was not removed from its channel (for example a voice socket network
// failure). It never blocks; repeated losses before the coordinator drains
// them coalesce into one. The coordinator applies a loss before any channel
// observation pending with it, so a later move or removal still decides.
func (s *Session) ObserveVoiceLoss() {
	s.observeMu.Lock()
	s.voiceLossPending = true
	s.observeMu.Unlock()
	s.notifyObserved()
}

// memberObservation coalesces one member's observations between coordinator
// drains: the latest speaking state, the latest voice channel, and the most
// recent overwritten channel when it differs (a leave that a quick rejoin
// replaced must still clear the speaker). Positions (0 = absent) record
// arrival order so replay preserves it: a departure after speaking wins, and
// a self-mute update never erases a pending speaking change.
type memberObservation struct {
	speaking, member, prior       Operation
	speakingAt, memberAt, priorAt uint32
	next                          uint32
}

// ObserveSpeaker records another member's speaking state. ObserveMember
// records another member's current voice channel ("" when they left). Both
// coalesce latest-wins per member and kind, never block, and preserve the
// relative order of the two kinds; ErrBusy means more than
// maxPendingSpeakers distinct members are awaiting the coordinator.
func (s *Session) ObserveSpeaker(user string, speaking bool) error {
	return s.observeMember(Operation{Action: Speaking, Speaker: user, Enabled: speaking})
}
func (s *Session) ObserveMember(user, channel string) error {
	if len(channel) > 32 {
		return errors.New("invalid observed voice channel")
	}
	return s.observeMember(Operation{Action: VoiceMember, Speaker: user, Channel: channel})
}

func (s *Session) observeMember(op Operation) error {
	if op.Speaker == "" || len(op.Speaker) > 32 {
		return errors.New("invalid speaker")
	}
	s.observeMu.Lock()
	observation, exists := s.memberUpdates[op.Speaker]
	if !exists && len(s.memberUpdates) >= maxPendingSpeakers {
		// Dropping this observation could strand a tracked speaker (and
		// keep music ducked); reset speaker state instead. Fresh speaking
		// events rebuild it.
		s.speakersReset = true
		s.observeMu.Unlock()
		s.notifyObserved()
		return ErrBusy
	}
	observation.next++
	if op.Action == VoiceMember {
		if observation.memberAt != 0 && observation.member.Channel != op.Channel {
			observation.prior, observation.priorAt = observation.member, observation.memberAt
		}
		observation.member, observation.memberAt = op, observation.next
	} else {
		observation.speaking, observation.speakingAt = op, observation.next
	}
	s.memberUpdates[op.Speaker] = observation
	s.observeMu.Unlock()
	s.notifyObserved()
	return nil
}

// replay appends the retained observations in arrival order.
func (o memberObservation) replay(dst []Operation) []Operation {
	type positioned struct {
		at uint32
		op Operation
	}
	var ops [3]positioned
	n := 0
	for _, p := range [3]positioned{{o.priorAt, o.prior}, {o.memberAt, o.member}, {o.speakingAt, o.speaking}} {
		if p.at == 0 {
			continue
		}
		i := n
		for ; i > 0 && ops[i-1].at > p.at; i-- {
			ops[i] = ops[i-1]
		}
		ops[i] = p
		n++
	}
	for _, p := range ops[:n] {
		dst = append(dst, p.op)
	}
	return dst
}

func (s *Session) notifyObserved() {
	select {
	case s.observed <- struct{}{}:
	default:
	}
}

type observations struct {
	prior, voice       string
	hasPrior, hasVoice bool
	voiceLoss          bool
	resetSpeakers      bool
	speakers           []Operation
	audienceChannel    string
	audienceAlone      bool
	hasAudience        bool
	audienceInterrupt  bool
}

// takeObserved moves pending observations into the coordinator-owned buffer.
func (s *Session) takeObserved(speakers []Operation) observations {
	s.observeMu.Lock()
	defer s.observeMu.Unlock()
	o := observations{prior: s.priorVoice, voice: s.observedVoice, hasPrior: s.priorPending, hasVoice: s.voicePending, voiceLoss: s.voiceLossPending, resetSpeakers: s.speakersReset}
	o.audienceChannel, o.audienceAlone, o.hasAudience, o.audienceInterrupt = s.audienceChannel, s.audienceAlone, s.audiencePending, s.audienceInterrupted
	s.audienceInterrupted = false
	s.voicePending, s.priorPending, s.voiceLossPending, s.speakersReset, s.audiencePending = false, false, false, false, false
	for _, m := range s.memberUpdates {
		speakers = m.replay(speakers)
	}
	clear(s.memberUpdates)
	o.speakers = speakers
	return o
}

type coordinator struct {
	session               *Session
	id                    string
	sequence              uint64
	generation            uint64
	channel               string
	engine                *playback.Engine
	output                playback.Output
	link                  voiceState
	queue                 queue
	results               chan playback.Result
	active                *Ticket
	cancel                context.CancelCauseFunc
	controls              *playback.Controls
	pending               playback.Outcome
	stopAfter             bool
	paused, loop, ducking bool
	volume, duckTarget    int
	speakers              map[string]bool
	last                  playback.Result
	voice                 Voice
	logger                *log.Logger
	reservations          map[string]uint64
	drained               bool
	transportResults      chan transportResult
	idle                  IdleTimeouts
	audienceChannel       string
	audienceAlone         bool
	pausedTimer           *time.Timer
	pausedIdle            <-chan time.Time
	aloneTimer            *time.Timer
	aloneIdle             <-chan time.Time
	recoveryAttempts      int
	dirty                 bool
	recovery              string
	streamSlots           chan struct{}
	streamHeld            bool
	observedScratch       []Operation
}

func (c *coordinator) run() {
	defer close(c.session.done)
	defer c.releaseStream()
	defer c.voiceEvent(voiceEvent{kind: voiceShutdown})
	c.dirty = true
	for {
		// Same order as handle: a published completion precedes observations,
		// so a voice event cannot reinterpret an attempt that already ended.
		select {
		case result := <-c.results:
			c.dirty = true
			c.complete(result)
		default:
		}
		c.drainObserved()
		c.driveTransport()
		// Keep the lease through attempt cleanup, pause, seek and recovery.
		// A retained disconnected queue is cheap state, not an active stream.
		if c.active == nil && (c.queue.current() == nil || !c.holdsChannel()) {
			c.releaseStream()
		}
		if c.active == nil && c.connected() && c.queue.current() != nil && c.session.ctx.Err() == nil {
			c.start()
			c.dirty = true
		}
		if c.dirty {
			select {
			case c.session.changed <- struct{}{}:
			default:
			}
			c.dirty = false
		}
		c.armIdle()
		select {
		case <-c.session.ctx.Done():
			if c.active != nil {
				c.cancel(playback.Cancellation{Outcome: playback.Shutdown})
				c.last = <-c.results
				c.settleAll(playback.Shutdown, &c.last)
			} else {
				c.settleAll(playback.Shutdown, nil)
			}
			return
		case result := <-c.results:
			c.dirty = true
			c.complete(result)
		case result := <-c.transportResults:
			c.dirty = true
			c.drainObserved()
			c.voiceEvent(voiceEvent{kind: voiceTransportDone, result: result})
		case <-c.retryTimer():
			c.dirty = true
			c.voiceEvent(voiceEvent{kind: voiceRetry})
		case <-c.pausedIdle:
			// Armed only while the condition holds (see armIdle).
			c.pausedIdle = nil
			c.dirty = true
			c.voiceEvent(voiceEvent{kind: voiceIdleTimeout, reason: "paused_timeout"})
		case <-c.aloneIdle:
			c.aloneExpired()
		case <-c.session.observed:
			c.applyObserved()
		case cmd := <-c.session.commands:
			c.handle(cmd)
		}
	}
}

// drainObserved applies observations already published before the caller's
// event. Observers publish before returning, so a control submitted after an
// observation is never authorized or applied against the older state.
func (c *coordinator) drainObserved() {
	select {
	case <-c.session.observed:
		c.applyObserved()
	default:
	}
}

func (c *coordinator) applyObserved() {
	// A published attempt result precedes observations on every path; the
	// run loop's select may otherwise pick the observation first.
	select {
	case result := <-c.results:
		c.dirty = true
		c.complete(result)
	default:
	}
	o := c.session.takeObserved(c.observedScratch[:0])
	if o.resetSpeakers {
		c.forgetSpeakers()
	}
	for _, op := range o.speakers {
		// Validated by observeMember; a full speaker set is a bounded drop.
		if err := c.apply(op); err != nil && c.logger != nil {
			c.logger.Debug("Speaker observation dropped", "event", "voice.member", "session_id", c.id, "reason", "speaker_limit")
		}
	}
	c.observedScratch = o.speakers[:0]
	if o.hasAudience {
		c.audienceChannel, c.audienceAlone = o.audienceChannel, o.audienceAlone
		if o.audienceInterrupt {
			// Disarm so armIdle restarts the full timeout.
			c.aloneIdle = armTimer(&c.aloneTimer, c.aloneIdle, 0, false)
		}
	}
	if o.hasVoice || o.voiceLoss {
		// Speaker state is not in snapshots; only a transport change is
		// worth waking observers for. ObserveVoice validated both channels.
		connected, current, generation := c.connected(), c.channel, c.generation
		if o.voiceLoss {
			c.voiceEvent(voiceEvent{kind: voiceTransportLost})
		}
		if o.hasPrior {
			c.voiceLost(o.prior)
		}
		if o.hasVoice {
			c.voiceLost(o.voice)
		}
		if c.connected() != connected || c.channel != current || c.generation != generation {
			c.dirty = true
		}
	}
}

func (c *coordinator) handle(cmd command) {
	if cmd.operation.Action != Inspect && cmd.operation.Action != InspectStatus {
		c.dirty = true
	}
	// Observe already-published completion and observations before applying
	// the next control.
	select {
	case result := <-c.results:
		c.dirty = true
		c.complete(result)
	default:
	}
	c.drainObserved()
	if err := cmd.ctx.Err(); err != nil {
		cmd.reply <- response{err: err}
		return
	}
	if c.session.ctx.Err() != nil {
		cmd.reply <- response{err: ErrClosed}
		return
	}
	if cmd.joinChannel != "" {
		c.voiceEvent(voiceEvent{kind: voiceJoin, channel: cmd.joinChannel, reply: cmd.reply})
		return
	}
	if cmd.reserve != "" || cmd.release != "" {
		c.resolution(cmd)
		return
	}
	if len(cmd.tracks) > 0 {
		if cmd.generation != nil && *cmd.generation != c.generation {
			cmd.reply <- response{err: ErrSuperseded}
		} else if cmd.access != nil && (!c.connected() || c.channel == "" || cmd.access.Channel != c.channel) {
			cmd.reply <- response{err: ErrVoiceAccess}
		} else {
			cmd.reply <- c.add(cmd.tracks, cmd.commandID)
		}
		return
	}
	if cmd.access != nil {
		if err := c.authorize(*cmd.access, cmd.operation.Action); err != nil {
			cmd.reply <- response{err: err}
			return
		}
	}
	if cmd.operation.Action == InspectStatus && cmd.access == nil {
		cmd.reply <- response{status: c.status()}
		return
	}
	err := c.apply(cmd.operation)
	cmd.reply <- response{snapshot: c.snapshot(), err: err}
}

func (c *coordinator) add(tracks []Track, commandID string) response {
	if c.stopAfter {
		return response{err: ErrBusy}
	}
	if len(c.queue.entries)+len(tracks) > c.queue.capacity {
		return response{err: ErrFull}
	}
	if dialing, _ := c.dialing(); (c.connected() || dialing) && !c.acquireStream() {
		return response{err: ErrStreamLimit}
	}
	tickets := make([]*Ticket, 0, len(tracks))
	for _, track := range tracks {
		c.sequence++
		request := playback.Request{ID: c.id + "/" + strconv.FormatUint(c.sequence, 10), CommandID: commandID, Provider: track.Provider, MediaID: track.MediaID, TrackID: track.TrackID, Live: track.Live}
		ticket := &Ticket{done: make(chan struct{}), request: request}
		c.queue.entries = append(c.queue.entries, entry{track: track, ticket: ticket})
		tickets = append(tickets, ticket)
	}
	if c.queue.index < 0 {
		c.queue.index = 0
	}
	c.drained = false
	return response{tickets: tickets}
}

func (c *coordinator) start() {
	e := c.queue.current()
	e.attempts++
	request := e.ticket.request
	request.AttemptID = request.ID + "/" + strconv.FormatUint(e.attempts, 10)
	// Values are validated by the owner before being stored.
	controls, err := playback.NewControls(c.effectiveVolume())
	if err != nil {
		// All settings enter through validated operations; failure is an
		// impossible internal state, not an external runtime failure.
		panic("session volume invariant violated")
	}
	controls.SetPaused(c.paused)
	request.Controls = controls
	c.controls = controls
	c.active = e.ticket
	ctx, cancel := context.WithCancelCause(c.session.ctx)
	c.cancel = cancel
	output := c.output
	go func() {
		defer cancel(nil)
		c.results <- c.engine.Run(ctx, request, output)
	}()
}

func (c *coordinator) complete(result playback.Result) {
	c.recovery = ""
	stopCompletion := c.stopAfter
	defer func() {
		if !stopCompletion && c.queue.current() == nil {
			c.drained = true
		}
	}()
	c.cancel(nil)
	c.active = nil
	c.controls = nil
	c.last = result
	// Resolves a voice loss that happened while this attempt ran; runs after
	// the queue decisions below so the recovery budget reflects them.
	defer c.voiceEvent(voiceEvent{kind: voiceAttemptJoined, cause: c.pending})
	if c.stopAfter {
		c.completeStop(result)
		return
	}
	e := c.queue.current()
	reason := result.Outcome
	if c.pending != "" {
		reason = c.pending
		c.pending = ""
	}
	if reason == playback.TransportFailure && endedOnItsOwn(result) {
		// The attempt completed or failed on its own before the voice loss
		// interrupted it; its outcome is authoritative. The connection is
		// still gone, so recover only if work remains (else the drain
		// releases it); voiceAttemptJoined decides.
		reason = result.Outcome
		c.generation++
	}
	switch reason {
	case playback.SourceFailure:
		if c.resumeSource(e, result) {
			return
		}
	case playback.Seeked:
		return
	case playback.Disconnected, playback.TransportFailure:
		if reason == playback.TransportFailure {
			c.generation++
			c.voiceEvent(voiceEvent{kind: voiceTransportFailed})
		}
		c.forgetSpeakers()
		// Both automatic recovery and a later explicit reconnect must resume
		// after accepted packets. Unknown-duration/live media cannot be safely
		// sought; finish that request instead of silently replaying its prefix.
		if e != nil && !e.track.Live && e.track.Duration > 0 {
			delivered := timeForFrames(result.Frames)
			remaining := e.track.Duration - result.Request.Offset
			if remaining > delivered {
				e.ticket.request.Offset = result.Request.Offset + delivered
				return
			}
		}
		// Reaching the declared end is not proof of source completion. Keep
		// the explicit interruption outcome and advance, even with loop on.
		result.Outcome = reason
	case playback.Stopped:
		c.settleAll(playback.Stopped, &result)
		c.queue.reset()
		c.paused = false
		return
	case playback.Removed:
		c.settle(e, result)
		c.queue.remove(c.queue.index)
		c.recoveryAttempts = 0
		c.paused = false
		if c.queue.current() == nil {
			c.queue.reset()
		}
		return
	case playback.Completed:
		if c.loop {
			e.ticket.request.Offset = 0
			return
		}
	}
	c.settle(e, result)
	c.queue.advance()
	c.recoveryAttempts = 0
	c.paused = false
}

func (c *coordinator) completeStop(result playback.Result) {
	c.stopAfter = false
	c.pending = ""
	if result.Outcome == playback.TransportFailure || c.owesDisconnect() {
		c.voiceEvent(voiceEvent{kind: voiceDisconnect})
	}
	c.settleAll(playback.Stopped, &result)
	c.queue.reset()
	c.paused = false
}

// endedOnItsOwn reports an attempt result that is not the consequence of a
// voice-loss cancellation: it completed, or failed for an independent cause.
func endedOnItsOwn(result playback.Result) bool {
	return result.Outcome != playback.TransportFailure && (result.Outcome == playback.Completed || result.Failure != nil)
}

func (c *coordinator) settle(e *entry, result playback.Result) {
	if e == nil || e.settled {
		return
	}
	e.settled = true
	e.ticket.result = result
	close(e.ticket.done)
}

// settleAll ends every unsettled request with reason. finished is the attempt
// that just joined, if any; its own terminal result is authoritative for its
// request. A result from an earlier attempt of a retained request (for example
// a disconnect awaiting resumption) is not, so stop/shutdown decide instead.
func (c *coordinator) settleAll(reason playback.Outcome, finished *playback.Result) {
	for i := range c.queue.entries {
		e := &c.queue.entries[i]
		result := playback.Result{Request: e.ticket.request, Outcome: reason}
		if finished != nil && finished.Request.ID == e.ticket.request.ID {
			result = *finished
			if result.Outcome == playback.Seeked {
				// A seek would have restarted the request; stop/shutdown ended it.
				result.Outcome = reason
			}
		}
		c.settle(e, result)
	}
}

func (c *coordinator) interrupt(reason playback.Outcome) {
	if c.active != nil {
		// The first accepted transition owns cancellation; do not overwrite its cause.
		if c.pending == "" {
			c.pending = reason
			c.cancel(playback.Cancellation{Outcome: reason})
		}
	}
}

func (c *coordinator) status() Status {
	s := Status{
		Generation: c.generation,
		Current:    c.queue.index,
		TrackCount: len(c.queue.entries),
		Active:     c.active != nil,
		Busy:       c.active != nil || c.queue.current() != nil || len(c.reservations) > 0 || c.voiceBusy() || c.stopAfter,
		Connected:  c.connected(),
		Paused:     c.paused,
		Position:   c.position(),
		Last:       c.last,
	}
	if current := c.queue.current(); current != nil {
		s.RequestID = current.ticket.request.ID
	}
	s.Last.Request.Controls = nil
	if c.controls != nil {
		s.Frames = c.controls.Frames()
	}
	return s
}

func (c *coordinator) snapshot() Snapshot {
	s := Snapshot{Generation: c.generation, Channel: c.channel, Current: c.queue.index, Active: c.active != nil, Connected: c.connected(), Paused: c.paused,
		Loop: c.loop, Volume: c.volume, Ducking: c.ducking, DuckTarget: c.duckTarget, Last: c.last, Recovery: c.recovery, Transition: c.pending}
	s.Busy = c.active != nil || c.queue.current() != nil || len(c.reservations) > 0 || c.voiceBusy() || c.stopAfter
	if current := c.queue.current(); current != nil {
		s.RequestID = current.ticket.request.ID
	}
	dialing, recovering := c.dialing()
	s.Connecting = dialing
	_, backoff := c.link.(voiceBackoff)
	if backoff || recovering {
		s.Recovery = "voice_reconnect"
	} else if c.recoveryAttempts >= 3 && !c.connected() {
		s.Recovery = "voice_exhausted"
	}
	if c.stopAfter {
		s.Transition = playback.Stopped
	}
	s.Last.Request.Controls = nil
	s.Tracks = make([]Track, len(c.queue.entries))
	for i, e := range c.queue.entries {
		s.Tracks[i] = e.track
	}
	s.Position = c.position()
	if c.controls != nil {
		s.Frames = c.controls.Frames()
	}
	return s
}

func (c *coordinator) position() time.Duration {
	var offset time.Duration
	if e := c.queue.current(); e != nil {
		offset = e.ticket.request.Offset
	}
	if c.controls != nil {
		elapsed := timeForFrames(c.controls.Frames())
		if elapsed > time.Duration(math.MaxInt64)-offset {
			return time.Duration(math.MaxInt64)
		}
		offset += elapsed
	}
	return offset
}

// ObserveAudience records whether the bot's own channel has no non-bot
// member. Only the latest observation matters; it never blocks.
func (s *Session) ObserveAudience(channel string, alone bool) error {
	if len(channel) > 32 {
		return errors.New("invalid observed voice channel")
	}
	s.observeMu.Lock()
	s.audienceChannel, s.audienceAlone, s.audiencePending = channel, alone, true
	s.audienceInterrupted = s.audienceInterrupted || !alone
	s.observeMu.Unlock()
	s.notifyObserved()
	return nil
}

// armIdle runs before each blocking wait, after all state changes of the
// previous event, so a timer is armed exactly while its condition holds and a
// fired timer means the condition held continuously for the whole timeout.
func (c *coordinator) armIdle() {
	managed := c.voice != nil && c.connected()
	c.pausedIdle = armTimer(&c.pausedTimer, c.pausedIdle, c.idle.Paused, managed && c.paused)
	c.aloneIdle = armTimer(&c.aloneTimer, c.aloneIdle, c.idle.Alone, managed && c.audienceAlone && c.audienceChannel == c.channel)
}

// aloneExpired leaves voice unless a listener's return was published but not
// yet applied; applying it disarms the timer or clears the condition.
func (c *coordinator) aloneExpired() {
	fired := c.aloneIdle
	c.drainObserved()
	stillAlone := c.aloneIdle == fired && c.audienceAlone && c.audienceChannel == c.channel && c.connected()
	c.aloneIdle = nil
	if stillAlone {
		c.dirty = true
		c.voiceEvent(voiceEvent{kind: voiceIdleTimeout, reason: "alone_timeout"})
	}
}

func armTimer(timer **time.Timer, armed <-chan time.Time, timeout time.Duration, want bool) <-chan time.Time {
	if !want || timeout <= 0 {
		if armed != nil {
			(*timer).Stop()
		}
		return nil
	}
	if armed != nil {
		return armed
	}
	if *timer == nil {
		*timer = time.NewTimer(timeout)
	} else {
		(*timer).Reset(timeout)
	}
	return (*timer).C
}
