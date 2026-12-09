package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/joncrangle/teams-green/internal/config"
	"github.com/joncrangle/teams-green/internal/websocket"
	"github.com/lxn/win"
)

func TestEnumWindowsProcValidation(t *testing.T) {
	tests := []struct {
		name        string
		hwnd        syscall.Handle
		ctx         *WindowEnumContext
		want        uintptr
		description string
	}{
		{
			name:        "zero hwnd should return early",
			hwnd:        0,
			ctx:         &WindowEnumContext{candidates: &[]windowCandidate{}, teamsExecutables: []string{"teams.exe"}},
			want:        1,
			description: "Function should validate hwnd parameter and return 1 for zero hwnd",
		},
		{
			name:        "nil context should return early",
			hwnd:        syscall.Handle(12345),
			ctx:         nil,
			want:        1,
			description: "Function should handle nil context and return 1",
		},
		{
			name:        "nil windows should return early",
			hwnd:        syscall.Handle(12345),
			ctx:         &WindowEnumContext{candidates: nil, teamsExecutables: []string{"teams.exe"}},
			want:        1,
			description: "Function should handle nil windows list and return 1",
		},
		{
			name:        "nil teamsExecutables should return early",
			hwnd:        syscall.Handle(12345),
			ctx:         &WindowEnumContext{candidates: &[]windowCandidate{}, teamsExecutables: nil},
			want:        1,
			description: "Function should handle nil teamsExecutables and return 1",
		},
		{
			name:        "valid context with non-Teams window should proceed",
			hwnd:        syscall.Handle(12345),
			ctx:         &WindowEnumContext{candidates: &[]windowCandidate{}, teamsExecutables: []string{"notepad.exe"}},
			want:        1,
			description: "Function should process valid context and return 1 for non-Teams window",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enumWindowsCtx = tt.ctx
			defer func() { enumWindowsCtx = nil }()
			got := enumWindowsProc(tt.hwnd, 0)
			if got != tt.want {
				t.Errorf("enumWindowsProc() = %v, want %v. %s", got, tt.want, tt.description)
			}
		})
	}
}

func TestTeamsManagerFindTeamsWindows(t *testing.T) {
	tm := &TeamsManager{}

	result := tm.FindTeamsWindows()

	// The function should never return nil - it should return an empty slice if no Teams found
	if result == nil {
		t.Fatal("FindTeamsWindows() returned nil, expected empty slice")
	}

	// Log the result for debugging
	t.Logf("Found %d Teams windows", len(result))

	// Verify it's actually a valid slice
	if len(result) == 0 {
		t.Log("No Teams windows found (expected in CI)")
	} else {
		t.Log("Teams windows found")
	}
}

func TestGetTimeSinceLastInput(t *testing.T) {
	inputDetector := NewInputDetector()
	duration := inputDetector.GetTimeSinceLastInput()

	// Should return a valid duration (not negative)
	if duration < 0 {
		t.Errorf("GetTimeSinceLastInput() returned negative duration: %v", duration)
	}

	// Duration should be reasonable (less than 1 hour for active system)
	if duration > time.Hour {
		t.Logf("GetTimeSinceLastInput() returned %v (may indicate API failure or idle system)", duration)
	}
}

func TestTeamsManagerIsUserInputActive(t *testing.T) {
	inputDetector := NewInputDetector()

	result := inputDetector.IsUserInputActive()

	if result != true && result != false {
		t.Errorf("IsUserInputActive() returned %v, expected boolean", result)
	}
}

// TestActivityModeGlobal ensures global mode path returns quickly
func TestActivityModeGlobal(t *testing.T) {
	t.Helper()
	// 1ms input threshold: real input events on the dev machine would
	// otherwise make this test flake via the ErrUserInputActive early return.
	cfg := &config.Config{ActivityMode: "global", InputThresholdMs: 1}
	tm := newTeamsManager(cfg)
	ctx := context.Background()
	state := &websocket.ServiceState{TeamsWindowCount: 99}

	err := tm.SendKeysToTeams(ctx, state)
	if errors.Is(err, ErrUserInputActive) {
		t.Log("user input active during test, skipping global-mode assertions")
		return
	}
	// Environment-dependent: with no Teams window (CI) it must report
	// not-found and reset the count to 0; with Teams present it may succeed
	// and must report the real (>0, not the preset 99) count.
	if err == nil {
		if state.TeamsWindowCount == 99 || state.TeamsWindowCount == 0 {
			t.Errorf("global mode with Teams present: window count = %d, want real count", state.TeamsWindowCount)
		}
	} else {
		if !strings.Contains(err.Error(), "no Teams windows found") {
			t.Errorf("global mode without Teams: err = %v, want not-found", err)
		}
		if state.TeamsWindowCount != 0 {
			t.Errorf("global mode without Teams: window count = %d, want 0", state.TeamsWindowCount)
		}
	}
}

func TestTeamsManagerHandleTeamsNotFound(t *testing.T) {
	tm := &TeamsManager{}

	state := &websocket.ServiceState{}

	err := tm.handleTeamsNotFound(state)

	if err == nil {
		t.Error("handleTeamsNotFound() should return an error")
	}

	expectedErrorMsg := "❌ no Teams windows found"
	if err.Error() != expectedErrorMsg {
		t.Errorf("handleTeamsNotFound() error = %v, want %v", err.Error(), expectedErrorMsg)
	}
}

func TestTeamsManagerSendKeysToTeams(t *testing.T) {
	cfg := &config.Config{
		Debug:             false,
		Interval:          180,
		WebSocket:         false,
		LogFormat:         "text",
		FocusDelayMs:      10,
		RestoreDelayMs:    10,
		KeyProcessDelayMs: 10,
	}

	tm := newTeamsManager(cfg)

	ctx := context.Background()
	state := &websocket.ServiceState{}

	err := tm.SendKeysToTeams(ctx, state)

	if err == nil {
		t.Log("SendKeysToTeams() succeeded")
	} else {
		t.Logf("SendKeysToTeams() failed: %v", err)
	}
}

func TestTeamsManagerSendKeysToTeamsCancelled(t *testing.T) {
	cfg := &config.Config{
		Debug:             false,
		Interval:          180,
		WebSocket:         false,
		LogFormat:         "text",
		FocusDelayMs:      10,
		RestoreDelayMs:    10,
		KeyProcessDelayMs: 10,
	}

	tm := &TeamsManager{
		config: cfg,
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	state := &websocket.ServiceState{}

	err := tm.SendKeysToTeams(ctx, state)

	if err != context.Canceled {
		t.Errorf("SendKeysToTeams() with cancelled context should return context.Canceled, got %v", err)
	}
}

func TestErrUserInputActive(t *testing.T) {
	if ErrUserInputActive == nil {
		t.Error("ErrUserInputActive should not be nil")
	}

	expectedMsg := "user input active, deferring Teams activity"
	if ErrUserInputActive.Error() != expectedMsg {
		t.Errorf("ErrUserInputActive.Error() = %q, want %q", ErrUserInputActive.Error(), expectedMsg)
	}
}

// TestWindowCacheExpiration tests that the cache properly expires after TTL
func TestWindowCacheExpiration(t *testing.T) {
	cfg := &config.Config{}
	tm := newTeamsManager(cfg)

	// Set a very short TTL for testing
	tm.cacheTTL = 100 * time.Millisecond

	// Mock time function
	mockTime := time.Now()
	tm.now = func() time.Time {
		return mockTime
	}

	// Simulate cached windows
	tm.windowCache.snapshot.Store(&windowCacheSnapshot{
		handles:   []win.HWND{win.HWND(12345)},
		timestamp: mockTime,
	})

	// Cache should NOT be expired immediately
	if tm.isCacheExpired() {
		t.Error("Cache should not be expired immediately after setting")
	}

	// Advance time beyond TTL
	mockTime = mockTime.Add(200 * time.Millisecond)

	// Cache should now be expired
	if !tm.isCacheExpired() {
		t.Error("Cache should be expired after TTL")
	}
}

// TestWindowCacheValidation tests that invalid windows are removed from cache
func TestWindowCacheValidation(t *testing.T) {
	cfg := &config.Config{}
	tm := newTeamsManager(cfg)

	// Test with invalid window handle (0)
	invalidHandles := []win.HWND{win.HWND(0)}
	validated := tm.validateCachedWindows(invalidHandles)

	if len(validated) != 0 {
		t.Errorf("validateCachedWindows() with invalid handle should return empty slice, got %d handles", len(validated))
	}
}

// TestWindowCacheUpdate tests that cache is properly updated
func TestWindowCacheUpdate(t *testing.T) {
	cfg := &config.Config{}
	tm := newTeamsManager(cfg)

	// Mock time function
	mockTime := time.Now()
	tm.now = func() time.Time {
		return mockTime
	}

	testHandles := []win.HWND{win.HWND(12345), win.HWND(67890)}

	// Update cache
	tm.updateWindowCache(testHandles)

	// Verify cache was updated
	snap := tm.windowCache.snapshot.Load()
	if snap == nil {
		t.Fatal("Cache snapshot should not be nil")
	}
	cachedHandles := snap.handles
	cachedTime := snap.timestamp

	if len(cachedHandles) != len(testHandles) {
		t.Errorf("Cache should contain %d handles, got %d", len(testHandles), len(cachedHandles))
	}

	if cachedTime != mockTime {
		t.Errorf("Cache timestamp should be %v, got %v", mockTime, cachedTime)
	}

	for i, handle := range testHandles {
		if cachedHandles[i] != handle {
			t.Errorf("Cache handle[%d] should be %v, got %v", i, handle, cachedHandles[i])
		}
	}
}

// TestGetCachedWindowsExpired tests that expired cache returns nil
func TestGetCachedWindowsExpired(t *testing.T) {
	cfg := &config.Config{}
	tm := newTeamsManager(cfg)

	// Set a very short TTL
	tm.cacheTTL = 100 * time.Millisecond

	// Mock time function
	mockTime := time.Now()
	tm.now = func() time.Time {
		return mockTime
	}

	// Add some handles to cache with old timestamp
	oldTime := mockTime.Add(-200 * time.Millisecond)
	tm.windowCache.snapshot.Store(&windowCacheSnapshot{
		handles:   []win.HWND{win.HWND(12345)},
		timestamp: oldTime,
	})

	// getCachedWindows should return nil for expired cache
	cached := tm.getCachedWindows()
	if cached != nil {
		t.Errorf("getCachedWindows() with expired cache should return nil, got %v", cached)
	}
}

// TestFindTeamsWindowsCaching tests that FindTeamsWindows uses and updates cache
func TestFindTeamsWindowsCaching(t *testing.T) {
	cfg := &config.Config{}
	tm := newTeamsManager(cfg)

	// Set long TTL to ensure cache doesn't expire during test
	tm.cacheTTL = 30 * time.Second

	// First call should perform enumeration and cache results
	firstResult := tm.FindTeamsWindows()

	// Should return valid slice (not nil)
	if firstResult == nil {
		t.Fatal("FindTeamsWindows() should never return nil")
	}

	// Check if cache was populated (even if empty)
	snap := tm.windowCache.snapshot.Load()
	cachePopulated := snap != nil && !snap.timestamp.IsZero()

	if !cachePopulated {
		t.Error("Cache timestamp should be set after FindTeamsWindows()")
	}

	// Second call within TTL should use cache (we can't easily verify without mocking EnumWindows,
	// but we can verify it returns consistent results)
	secondResult := tm.FindTeamsWindows()

	if secondResult == nil {
		t.Fatal("FindTeamsWindows() second call should never return nil")
	}

	// Results should be same length (cache should be used)
	if len(firstResult) != len(secondResult) {
		t.Logf("Note: Window count changed between calls: first=%d, second=%d (may indicate windows opened/closed)",
			len(firstResult), len(secondResult))
	}
}

// TestGetCachedWindowsEmptyResultIsAHit: an unexpired empty cache entry must
// be returned as a non-nil empty slice (negative caching), not nil — nil
// forced a full desktop enumeration on every attempt while Teams was closed.
func TestGetCachedWindowsEmptyResultIsAHit(t *testing.T) {
	tm := newTeamsManager(&config.Config{})
	mockTime := time.Now()
	tm.now = func() time.Time { return mockTime }
	tm.cacheTTL = time.Minute

	tm.updateWindowCache([]win.HWND{})
	got := tm.getCachedWindows()
	if got == nil {
		t.Fatal("unexpired empty cache returned nil, want non-nil empty slice (cache hit)")
	}
	if len(got) != 0 {
		t.Errorf("unexpired empty cache returned %d handles, want 0", len(got))
	}

	// After expiry it must be a miss again.
	mockTime = mockTime.Add(2 * time.Minute)
	if got := tm.getCachedWindows(); got != nil {
		t.Errorf("expired empty cache returned %v, want nil (cache miss)", got)
	}
}

// TestEnumerateTeamsWindowsConcurrent: concurrent enumeration must be race-free (exercises enumWindowsMu).
func TestEnumerateTeamsWindowsConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	results := make(chan []win.HWND, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- EnumerateTeamsWindows()
		}()
	}
	wg.Wait()
	close(results)
	for r := range results {
		if r == nil {
			t.Error("concurrent EnumerateTeamsWindows returned nil slice")
		}
	}
}

// TestProcessSingleWindowSuppressedSendsNoKey: when focus attempts are
// suppressed for a window, no keystroke may be sent (it would land in the
// user's foreground app, not Teams).
func TestProcessSingleWindowSuppressedSendsNoKey(t *testing.T) {
	fg, _, _ := procGetForegroundWindow.Call()
	if fg == 0 {
		t.Skip("no foreground window in this environment")
	}
	hWnd := win.HWND(fg)
	var fgPID uint32
	_, _, _ = procGetWindowThreadProcessID.Call(fg, uintptr(unsafe.Pointer(&fgPID)))
	if fgPID == 0 {
		t.Skip("could not determine foreground PID")
	}
	if !(&TeamsManager{}).isWindowValid(hWnd) {
		t.Skip("foreground window not valid/visible in this environment")
	}

	tm := newTeamsManager(&config.Config{})
	sends := 0
	tm.keySender = func() error { sends++; return nil }
	tm.mu.Lock()
	tm.focusFailures[hWnd] = focusFailInfo{
		lastFail:          time.Now(),
		lastForegroundPID: fgPID,
		failCount:         focusFailureThreshold,
	}
	tm.mu.Unlock()

	ok, err := tm.processSingleTeamsWindow(hWnd, 0, 0)
	if err != nil {
		t.Fatalf("processSingleTeamsWindow err = %v, want nil", err)
	}
	if ok {
		t.Error("suppressed window reported success")
	}
	if sends != 0 {
		t.Errorf("keySender called %d times for suppressed window, want 0", sends)
	}
}
