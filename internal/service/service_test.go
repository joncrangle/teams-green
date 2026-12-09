package service

import (
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/joncrangle/teams-green/internal/config"
	"github.com/joncrangle/teams-green/internal/websocket"
)

//nolint:staticcheck // SA5011: False positive - t.Fatal exits, svc cannot be nil after check
func TestNewService(t *testing.T) {
	cfg := &config.Config{
		Debug:     false,
		Interval:  180,
		WebSocket: false,
		LogFormat: "text",
	}

	svc := NewService(cfg)
	if svc == nil {
		t.Fatal("expected service but got nil")
	}

	if svc.config == nil {
		t.Error("service config should not be nil")
	}

	if svc.state == nil {
		t.Error("service state should not be nil")
	}

	if svc.teamsMgr == nil {
		t.Error("service teams manager should not be nil")
	}

	if svc.state.State != "stopped" {
		t.Errorf("initial state should be 'stopped', got '%s'", svc.state.State)
	}

	if svc.state.PID != os.Getpid() {
		t.Errorf("expected PID %d, got %d", os.Getpid(), svc.state.PID)
	}
}

func TestServiceSetState(t *testing.T) {
	cfg := &config.Config{
		Debug:     false,
		Interval:  180,
		WebSocket: false,
		LogFormat: "text",
	}

	svc := NewService(cfg)

	// Test setting state without emitting
	svc.SetState("running", false)
	if svc.state.State != "running" {
		t.Errorf("expected state 'running', got '%s'", svc.state.State)
	}

	// Test setting state with emitting (should not panic when websocket disabled)
	svc.SetState("stopped", true)
	if svc.state.State != "stopped" {
		t.Errorf("expected state 'stopped', got '%s'", svc.state.State)
	}
}

func TestServiceSetStateWithWebSocket(t *testing.T) {
	// Find an available port
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("failed to find available port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	cfg := &config.Config{
		Debug:     false,
		Interval:  180,
		WebSocket: true,
		Port:      port,
		LogFormat: "text",
	}

	svc := NewService(cfg)

	// Start websocket server for testing
	server := websocket.NewServer(cfg.Port, svc.state, cfg)
	err = server.Start()
	if err != nil {
		t.Fatalf("failed to start websocket server: %v", err)
	}
	defer server.Stop()

	// Test setting state with emitting
	svc.SetState("running", true)
	if svc.state.State != "running" {
		t.Errorf("expected state 'running', got '%s'", svc.state.State)
	}
}

func TestServiceMainLoop(t *testing.T) {
	cfg := &config.Config{
		Debug:     false,
		Interval:  180,
		WebSocket: false,
		LogFormat: "text",
	}

	svc := NewService(cfg)

	// Create a context that cancels immediately for predictable behavior
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately

	// Run main loop with canceled context
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.MainLoop(ctx, 100*time.Millisecond)
	}()

	// Wait for completion with generous timeout since context is already canceled
	select {
	case <-done:
		// Success - main loop should exit immediately due to canceled context
	case <-time.After(500 * time.Millisecond):
		t.Error("main loop did not exit in time with canceled context")
	}
}

func TestTeamsManager(t *testing.T) {
	cfg := &config.Config{
		Debug:     false,
		Interval:  180,
		WebSocket: false,
		LogFormat: "text",
	}

	tm := &TeamsManager{
		config: cfg,
	}

	if tm.config == nil {
		t.Error("config should not be nil")
	}
}

func TestDiscoverTeamsExecutables(t *testing.T) {
	executables := teamsExecutables

	if len(executables) == 0 {
		t.Error("should discover at least some teams executables")
	}

	// Check for basic expected executables
	expectedExes := []string{"ms-teams.exe", "teams.exe", "msteams.exe"}
	for _, expected := range expectedExes {
		found := slices.Contains(executables, expected)
		if !found {
			t.Errorf("expected to find executable '%s' in discovered list", expected)
		}
	}
}

// TestHandleFailureSchedulesBackoffWithoutSleep: above the backoff threshold
// handleFailure must push the next attempt out by the backoff duration
// *without sleeping* (the old implementation blocked the loop for up to 60s),
// and at/below the threshold it must leave the schedule untouched.
func TestHandleFailureSchedulesBackoffWithoutSleep(t *testing.T) {
	cfg := &config.Config{Interval: 10, LogFormat: "text"}
	svc := NewService(cfg)

	setStreak := func(n int) {
		svc.state.Mutex.Lock()
		svc.state.FailureStreak = n
		svc.state.Mutex.Unlock()
	}
	setNext := func(at time.Time) {
		svc.activityCheckMutex.Lock()
		svc.nextTeamsActivity = at
		svc.activityCheckMutex.Unlock()
	}
	getNext := func() time.Time {
		svc.activityCheckMutex.RLock()
		defer svc.activityCheckMutex.RUnlock()
		return svc.nextTeamsActivity
	}

	// High streak (15): cap backoff is 60s. teamsMissingCount=99 skips the
	// log/broadcast block.
	setStreak(15)
	setNext(time.Now())
	start := time.Now()
	svc.handleFailure(context.Background(), errors.New("boom"), 99)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("handleFailure took %v; backoff must schedule, not sleep", elapsed)
	}
	if next := getNext(); next.Before(start.Add(59*time.Second)) || next.After(start.Add(62*time.Second)) {
		t.Errorf("nextTeamsActivity = %v, want ~60s after %v", next, start)
	}

	// Low streak: schedule untouched.
	setStreak(5)
	sentinel := time.Now().Add(42 * time.Second)
	setNext(sentinel)
	svc.handleFailure(context.Background(), errors.New("boom"), 99)
	if next := getNext(); !next.Equal(sentinel) {
		t.Errorf("nextTeamsActivity = %v, want unchanged %v at low streak", next, sentinel)
	}
}
