package bot

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/log"
	"github.com/gorilla/websocket"

	"github.com/GrainedLotus515/gobard/internal/config"
	"github.com/GrainedLotus515/gobard/internal/playback"
	"github.com/GrainedLotus515/gobard/internal/session"
)

type gatewayFake struct {
	opens  chan error
	delays chan time.Duration
}

// gatewayFixture runs the recovery loop with instant backoff. Each open
// attempt reports on opens and returns the result from results.
func gatewayFixture(t *testing.T, results func(attempt int) error) (*Runtime, gatewayFake) {
	t.Helper()
	r := runtimeFixture(t)
	fake := gatewayFake{opens: make(chan error, 256), delays: make(chan time.Duration, 256)}
	attempt := 0
	r.gatewayWait = func(ctx context.Context, delay time.Duration) bool {
		fake.delays <- delay
		return ctx.Err() == nil
	}
	r.gatewayOpen = func(ctx context.Context) error {
		attempt++
		err := results(attempt)
		fake.opens <- err
		return err
	}
	r.work.Add(1)
	go func() { defer r.work.Done(); r.gatewayLoop() }()
	return r, fake
}

func (f gatewayFake) next(t *testing.T) error {
	t.Helper()
	select {
	case err := <-f.opens:
		return err
	case <-time.After(time.Second):
		t.Fatal("Gateway recovery stopped attempting to reconnect")
		return nil
	}
}

func (f gatewayFake) idle(t *testing.T) {
	t.Helper()
	select {
	case <-f.opens:
		t.Fatal("Gateway recovery attempted to reconnect")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestGatewayRecoveryOutlastsLongOutageAndLaterDisconnects(t *testing.T) {
	outage := errors.New("dial tcp: lookup gateway.discord.gg: no such host")
	const failures = 20
	r, fake := gatewayFixture(t, func(attempt int) error {
		if attempt <= failures {
			return outage
		}
		return nil
	})
	r.disconnected <- struct{}{}
	for range failures {
		if err := fake.next(t); err == nil {
			t.Fatal("open succeeded during the outage")
		}
	}
	// Opening returns before RESUMED when Discord replays missed events, so
	// connected may still be false here. Recovery must stay available.
	if err := fake.next(t); err != nil {
		t.Fatal(err)
	}
	fake.idle(t)
	previous := time.Duration(0)
	for range failures + 1 {
		delay := <-fake.delays
		if delay <= 0 || delay > gatewayMaximumBackoff {
			t.Fatalf("backoff %v outside (0, %v]", delay, gatewayMaximumBackoff)
		}
		if delay < previous/2 {
			t.Fatalf("backoff shrank from %v to %v", previous, delay)
		}
		previous = delay
	}
	if previous < gatewayMaximumBackoff*3/4 {
		t.Fatalf("backoff %v did not reach the cap", previous)
	}
	// The socket opened above is lost before RESUMED: recovery runs again
	// and carries the capped backoff rather than resetting to 1s.
	r.disconnected <- struct{}{}
	if err := fake.next(t); err != nil {
		t.Fatal(err)
	}
	if delay := <-fake.delays; delay < gatewayMaximumBackoff*3/4 || delay > gatewayMaximumBackoff {
		t.Fatalf("pre-RESUMED disconnect delay = %v, want carried cap [%v, %v]", delay, gatewayMaximumBackoff*3/4, gatewayMaximumBackoff)
	}
	// Once READY or RESUMED arrives, a subsequent disconnect resets backoff.
	r.resumeRuntime()
	r.connected.Store(false)
	r.disconnected <- struct{}{}
	if err := fake.next(t); err != nil {
		t.Fatal(err)
	}
	if delay := <-fake.delays; delay <= 0 || delay > gatewayInitialBackoff {
		t.Fatalf("post-RESUMED disconnect delay = %v, want reset within (0, %v]", delay, gatewayInitialBackoff)
	}
}

func TestGatewayRecoverySkipsOpenAfterResumed(t *testing.T) {
	r, fake := gatewayFixture(t, func(int) error { return nil })
	r.connected.Store(true)
	r.disconnected <- struct{}{}
	fake.idle(t)
}

func TestGatewayRecoveryDeclinesTerminalCloseCode(t *testing.T) {
	r, fake := gatewayFixture(t, func(int) error { return &websocket.CloseError{Code: 4004} })
	r.disconnected <- struct{}{}
	if err := fake.next(t); err == nil {
		t.Fatal("authentication failure reported success")
	}
	r.disconnected <- struct{}{}
	fake.idle(t)
}

func TestGatewayRecoveryShutdownDuringBackoff(t *testing.T) {
	r := runtimeFixture(t)
	waiting := make(chan struct{})
	r.gatewayWait = func(ctx context.Context, _ time.Duration) bool {
		close(waiting)
		<-ctx.Done()
		return false
	}
	r.gatewayOpen = func(context.Context) error {
		t.Error("opened during shutdown")
		return nil
	}
	r.work.Add(1)
	go func() { defer r.work.Done(); r.gatewayLoop() }()
	r.disconnected <- struct{}{}
	<-waiting
	closed := make(chan struct{})
	go func() { r.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close did not join Gateway recovery during backoff")
	}
}

func op9GatewayServer(t *testing.T, dropFirst <-chan struct{}) (string, <-chan int) {
	t.Helper()
	var connections atomic.Int32
	ops := make(chan int, 8)
	var wsURL string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		n := connections.Add(1)
		if err := conn.WriteJSON(map[string]any{
			"op": 10,
			"d":  map[string]any{"heartbeat_interval": 45000},
		}); err != nil {
			return
		}
		var client struct {
			Op int `json:"op"`
		}
		if err := conn.ReadJSON(&client); err != nil {
			return
		}
		ops <- client.Op
		switch n {
		case 1:
			if err := conn.WriteJSON(readyGatewayPayload("sess-1", wsURL)); err != nil {
				return
			}
			<-dropFirst
			return
		case 2:
			// Simulate Discord rejecting Op 6 Resume with non-resumable Op 9.
			if err := conn.WriteJSON(map[string]any{"op": 9, "d": false}); err != nil {
				return
			}
			return
		default:
			if err := conn.WriteJSON(readyGatewayPayload("sess-2", wsURL)); err != nil {
				return
			}
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
	})
	wsURL = "ws" + strings.TrimPrefix(server.URL, "http")
	return wsURL, ops
}

func readyGatewayPayload(sessionID, resumeURL string) map[string]any {
	return map[string]any{
		"op": 0, "t": "READY", "s": 1,
		"d": map[string]any{
			"session_id":         sessionID,
			"resume_gateway_url": resumeURL,
			"user":               map[string]any{"id": "100"},
			"guilds":             []any{},
		},
	}
}

func waitRuntimeReady(t *testing.T, r *Runtime) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for r.Ready(context.Background()) != nil {
		if time.Now().After(deadline) {
			t.Fatalf("runtime not ready: %v", r.Ready(context.Background()))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func expectGatewayOp(t *testing.T, ops <-chan int, want int, label string) {
	t.Helper()
	select {
	case op := <-ops:
		if op != want {
			t.Fatalf("%s op = %d, want %d", label, op, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s (op %d)", label, want)
	}
}

func TestGatewayRecoverySurvivesOp9RejectedResume(t *testing.T) {
	dropFirst := make(chan struct{})
	var dropOnce sync.Once
	releaseFirst := func() { dropOnce.Do(func() { close(dropFirst) }) }
	wsURL, ops := op9GatewayServer(t, dropFirst)
	// Release the first handler before server.Close runs (t.Cleanup is LIFO).
	t.Cleanup(releaseFirst)

	logger := log.New(io.Discard)
	engine, err := playback.New(mappingOpener{}, logger)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := session.NewManager(context.Background(), engine, 2, 2, 20, session.Defaults{Volume: 100, DuckTarget: 70})
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRuntime(context.Background(), &config.Config{DiscordToken: "test-token", PlayCommandConcurrency: 2, DefaultVolume: 100}, manager, runtimeResolver{}, runtimeResolver{}, logger)
	if err != nil {
		manager.Close()
		t.Fatal(err)
	}
	// Join normally when healthy; if a regression deadlocks OpenContext, bound
	// cleanup so this test fails fast instead of hanging the whole suite.
	t.Cleanup(func() {
		if !t.Failed() {
			r.Close()
			return
		}
		closed := make(chan struct{})
		go func() { r.Close(); close(closed) }()
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Log("Runtime.Close did not join within 2s after test failure")
		}
	})
	r.gatewayWait = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }
	r.discord.Client.Transport = httpRoundTrip(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"url":"` + wsURL + `"}`)),
		}, nil
	})

	if err := r.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	expectGatewayOp(t, ops, 2, "initial Identify")
	waitRuntimeReady(t, r)

	// Drop the first connection so gatewayLoop sends Op 6 Resume and receives Op 9.
	releaseFirst()
	expectGatewayOp(t, ops, 6, "reconnect Resume")
	// After Op 9, OpenContext must return ErrInvalidSession without deadlocking,
	// discard resume state, and recover via a fresh Op 2 Identify.
	expectGatewayOp(t, ops, 2, "post-Op9 Identify")
	waitRuntimeReady(t, r)
	if got := r.regGeneration.Load(); got < 2 {
		t.Fatalf("regGeneration = %d, want >= 2 after fresh READY", got)
	}
}
