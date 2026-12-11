package bot

import (
	"context"
	"time"

	"github.com/GrainedLotus515/gobard/internal/playback"
	"github.com/GrainedLotus515/gobard/internal/session"
)

// One observer per admitted guild samples health independently of HTTP. Its
// child owns automatic player edits; a capacity-one hint coalesces changes and
// stores no snapshot history. Idle/paused guilds stop ticking and block purely
// on target.Changes(). Closing the observer cancels and joins that child.
func (r *Runtime) observe(guild string, target *session.Session) {
	ctx, cancel := context.WithCancel(r.ctx)
	updates, joined := make(chan struct{}, 1), make(chan struct{})
	go r.runPanelUpdater(ctx, guild, target, updates, joined)
	defer func() { cancel(); <-joined }()

	state := observerState{prevBucket: -1}
	defer func() {
		state.setTicking(false)
		if state.delivering {
			r.delivering.Add(-1)
		}
	}()

	for {
		var fromChange bool
		select {
		case <-r.ctx.Done():
			return
		case <-target.Done():
			return
		case <-target.Changes():
			fromChange = true
		case <-state.tickCh:
		}
		status, err := target.Status(r.ctx)
		if err != nil {
			continue
		}
		if r.processObservation(&state, status, fromChange) {
			select {
			case updates <- struct{}{}:
			default: // The editor fetches current state when ready.
			}
		}
	}
}

func (r *Runtime) runPanelUpdater(ctx context.Context, guild string, target *session.Session, updates <-chan struct{}, joined chan<- struct{}) {
	defer close(joined)
	var retryTimer *time.Timer
	var retryCh <-chan time.Time
	armRetry := func(delay time.Duration) {
		if delay <= 0 {
			return
		}
		if retryTimer == nil {
			retryTimer = time.NewTimer(delay)
		} else {
			if !retryTimer.Stop() {
				select {
				case <-retryTimer.C:
				default:
				}
			}
			retryTimer.Reset(delay)
		}
		retryCh = retryTimer.C
	}
	stopRetry := func() {
		if retryTimer != nil {
			retryTimer.Stop()
		}
		retryCh = nil
	}
	defer stopRetry()

	for {
		select {
		case <-ctx.Done():
			return
		case <-updates:
		case <-retryCh:
			retryCh = nil
		}
		now := time.Now()
		ready, wait := r.panelUpdateDelay(guild, now)
		if !ready {
			if wait > 0 {
				armRetry(wait)
			} else {
				stopRetry()
			}
			continue
		}
		stopRetry()
		snapshot, err := target.Apply(ctx, session.Operation{Action: session.Inspect})
		if err != nil {
			continue
		}
		if retryAfter := r.updatePanel(ctx, guild, snapshot, time.Now()); retryAfter > 0 {
			armRetry(retryAfter)
		}
	}
}

type observerState struct {
	lastAttempt     string
	previousFrames  uint64
	previousRequest string
	prevBucket      time.Duration
	delivering      bool
	ticker          *time.Ticker
	tickCh          <-chan time.Time
}

func (s *observerState) setTicking(want bool) {
	if want && s.ticker == nil {
		s.ticker = time.NewTicker(time.Second)
		s.tickCh = s.ticker.C
	} else if !want && s.ticker != nil {
		s.ticker.Stop()
		s.ticker = nil
		s.tickCh = nil
	}
}

func (r *Runtime) processObservation(s *observerState, status session.Status, fromChange bool) bool {
	active := status.Active && !status.Paused && status.Frames > 0 && (status.RequestID != s.previousRequest || status.Frames > s.previousFrames)
	s.previousFrames = status.Frames
	s.previousRequest = status.RequestID

	deliveryChanged := active != s.delivering
	if deliveryChanged {
		if active {
			r.delivering.Add(1)
		} else {
			r.delivering.Add(-1)
		}
		s.delivering = active
	}
	if active {
		// Only new delivery is evidence of health. A paused or finished
		// guild's historical frames must not mask a later failure elsewhere.
		r.sourceStatus.Store(1)
		r.pipelineStatus.Store(1)
	}

	// Arm the 1-second delivery/progress ticker only while playback is actively
	// running (or delivering); completely idle/paused sessions do zero polling.
	s.setTicking((status.Active && !status.Paused) || s.delivering)

	bucket := status.Position.Truncate(15 * time.Second)
	bucketChanged := bucket != s.prevBucket
	if bucketChanged {
		s.prevBucket = bucket
	}

	result := status.Last
	if result.Request.AttemptID != s.lastAttempt {
		s.lastAttempt = result.Request.AttemptID
		switch result.Outcome {
		case playback.SourceFailure:
			r.sourceStatus.Store(2)
		case playback.EncodeFailure:
			r.pipelineStatus.Store(2)
		}
	}
	return fromChange || deliveryChanged || bucketChanged
}
