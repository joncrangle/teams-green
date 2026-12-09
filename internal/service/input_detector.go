package service

import (
	"log/slog"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows API declarations for input detection
var (
	user32InputAPI       = windows.NewLazySystemDLL("user32.dll")
	kernel32InputAPI     = windows.NewLazySystemDLL("kernel32.dll")
	procGetLastInputInfo = user32InputAPI.NewProc("GetLastInputInfo")
	procGetTickCount     = kernel32InputAPI.NewProc("GetTickCount")
)

// LASTINPUTINFO contains the time of the last input event
type LASTINPUTINFO struct {
	cbSize uint32
	dwTime uint32
}

// InputDetector interface for user input detection
type InputDetector interface {
	IsUserInputActive() bool
	GetTimeSinceLastInput() time.Duration
}

// inputDetector implementation
type inputDetector struct {
	threshold time.Duration
}

// NewInputDetector creates a new input detector with default threshold (2000ms)
func NewInputDetector() InputDetector {
	return &inputDetector{
		threshold: 2000 * time.Millisecond, // Default threshold
	}
}

// NewInputDetectorWithThreshold creates a new input detector with custom threshold
func NewInputDetectorWithThreshold(threshold time.Duration) InputDetector {
	return &inputDetector{
		threshold: threshold,
	}
}

// GetTimeSinceLastInput returns the duration since the last keyboard, mouse, or touch input event.
// This uses the Windows GetLastInputInfo API which tracks all user input activity including:
// - All keyboard input (any key press/release)
// - All mouse activity (movement, clicks, scroll wheel)
// - Touch input (on supported devices)
// - Pen input (on supported devices)
func (id *inputDetector) GetTimeSinceLastInput() time.Duration {
	var lii LASTINPUTINFO
	lii.cbSize = uint32(unsafe.Sizeof(lii))

	ret, _, _ := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&lii)))
	if ret == 0 {
		// API call failed: assume input IS active (defer Teams activity).
		// The opposite default would steal focus exactly when detection is
		// broken.
		slog.Debug("GetLastInputInfo failed, assuming recent input")
		return 0
	}

	currentTick, _, _ := procGetTickCount.Call()

	return time.Duration(elapsedTicks(uint32(currentTick), lii.dwTime)) * time.Millisecond
}

// elapsedTicks returns current-last in 32-bit tick arithmetic, handling the
// ~49.7-day wraparound. Pure function for testing.
func elapsedTicks(current, last uint32) uint64 {
	if current >= last {
		return uint64(current) - uint64(last)
	}
	// Wrapped: elapsed = (2^32 - last) + current (mod 2^32 arithmetic).
	return (uint64(0xFFFFFFFF) - uint64(last) + 1) + uint64(current)
}

// IsUserInputActive checks if any user input (keyboard, mouse, touch) occurred recently.
// Returns true if input was detected within the configured threshold, indicating active user interaction.
func (id *inputDetector) IsUserInputActive() bool {
	timeSince := id.GetTimeSinceLastInput()

	if timeSince < id.threshold {
		slog.Debug("Recent user input detected",
			slog.Duration("time_since_input", timeSince),
			slog.Duration("threshold", id.threshold))
		return true
	}

	return false
}
