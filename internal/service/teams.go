package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/lxn/win"
	"golang.org/x/sys/windows"

	"github.com/joncrangle/teams-green/internal/config"
	"github.com/joncrangle/teams-green/internal/websocket"
)

var (
	user32                       = windows.NewLazySystemDLL("user32.dll")
	kernel32                     = windows.NewLazySystemDLL("kernel32.dll")
	procEnumWindows              = user32.NewProc("EnumWindows")
	procGetWindowThreadProcessID = user32.NewProc("GetWindowThreadProcessId")
	procIsWindowVisible          = user32.NewProc("IsWindowVisible")
	procSetForegroundWindow      = user32.NewProc("SetForegroundWindow")
	procGetForegroundWindow      = user32.NewProc("GetForegroundWindow")
	procIsIconic                 = user32.NewProc("IsIconic")
	procShowWindow               = user32.NewProc("ShowWindow")
	procBringWindowToTop         = user32.NewProc("BringWindowToTop")
	procAllowSetForegroundWindow = user32.NewProc("AllowSetForegroundWindow")
	procAttachThreadInput        = user32.NewProc("AttachThreadInput")
	procGetCurrentThreadID       = kernel32.NewProc("GetCurrentThreadId")
	procGetWindowLong            = user32.NewProc("GetWindowLongW")
	procSetWindowPos             = user32.NewProc("SetWindowPos")
	procIsWindow                 = user32.NewProc("IsWindow")
)

const (
	swRestore       = 9
	swMinimize      = 6
	swShowMinimized = 2
	swShowMaximized = 3
	swShowNormal    = 1
	hwndTop         = uintptr(0)
	hwndTopmost     = ^uintptr(0) // -1
	hwndNotopmost   = ^uintptr(1) // -2
	swpNosize       = 0x0001
	swpNomove       = 0x0002
	swpNoactivate   = 0x0010
)

// ErrUserInputActive is returned when user input is detected during Teams activity
var (
	ErrUserInputActive = errors.New("user input active, deferring Teams activity")
	errStage3Skipped   = errors.New("focus escalation stage 3 skipped")
)

// enumWindowsCtx holds context for EnumWindows callback.
// Set before EnumWindows call, cleared immediately after.
// Guarded by enumWindowsMu: enumeration is not reentrant (the callback needs
// somewhere to put results), and concurrent callers must queue, not corrupt
// each other's candidate lists.
var (
	enumWindowsCtx      *WindowEnumContext
	enumWindowsMu       sync.Mutex
	enumWindowsCallback = syscall.NewCallback(enumWindowsProc)
)

// browserExecutables are processes known to host PIP (picture-in-picture) windows.
var browserExecutables = map[string]bool{
	"zen.exe": true, "firefox.exe": true, "chrome.exe": true, "msedge.exe": true,
	"brave.exe": true, "opera.exe": true, "vivaldi.exe": true, "waterfox.exe": true,
}

// exeBaseForPID returns the lowercase executable base name for a process ID,
// or "" if it cannot be determined. Single implementation of the
// OpenProcess/QueryFullProcessImageName dance used by enumeration, Teams/PIP
// detection, and foreground logging.
func exeBaseForPID(pid uint32) string {
	if pid == 0 {
		return ""
	}
	hProcess, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil || hProcess == 0 {
		return ""
	}
	defer func() { _ = windows.CloseHandle(hProcess) }()
	var exeName [windows.MAX_PATH]uint16
	size := uint32(len(exeName))
	if err := windows.QueryFullProcessImageName(hProcess, 0, &exeName[0], &size); err != nil {
		return ""
	}
	exePath := windows.UTF16ToString(exeName[:size])
	if lastSlash := strings.LastIndexByte(exePath, '\\'); lastSlash != -1 {
		return strings.ToLower(exePath[lastSlash+1:])
	}
	return strings.ToLower(exePath)
}

// windowCandidate is a visible window collected by the EnumWindows callback,
// before its owning executable is resolved (deduped by PID afterwards).
type windowCandidate struct {
	HWND      win.HWND
	ProcessID uint32
}

type WindowEnumContext struct {
	candidates       *[]windowCandidate
	teamsExecutables []string
}

// windowCacheSnapshot holds a thread-safe snapshot of window cache for concurrent access
type windowCacheSnapshot struct {
	handles   []win.HWND
	timestamp time.Time
}

// windowCacheWithAtomics provides thread-safe window cache operations
type windowCacheWithAtomics struct {
	snapshot atomic.Pointer[windowCacheSnapshot]
}

// TeamsManager manages interactions with Teams windows
type TeamsManager struct {
	now    func() time.Time
	config config.ConfigProvider
	// inputDetector is created lazily once and reused (was allocated per call).
	inputDetector InputDetector
	// keySender, when set, replaces the real SendInput call (test seam).
	keySender          func() error
	mu                 sync.Mutex
	focusFailures      map[win.HWND]focusFailInfo
	lastEscalation     map[win.HWND]time.Time
	escalationCooldown time.Duration
	windowCache        *windowCacheWithAtomics
	cacheTTL           time.Duration
}

const (
	focusFailureThreshold        = 3
	focusFailureWindow           = 90 * time.Second
	focusFailureRecordExpiry     = 5 * time.Minute
	maxFocusFailureCountCap      = 1000
	foregroundVerificationChecks = 3
	escalationCooldownDefault    = 3 * time.Minute
	// TTL must exceed the default activity interval (150s) or the cache can
	// never hit in normal operation. Cached handles are still re-validated
	// (existence + owning exe) on every use, so a longer TTL is safe.
	windowCacheTTLDefault = 4 * time.Minute

	// Focus escalation timing delays (milliseconds)
	focusRetryDelay       = 150 * time.Millisecond
	setWindowPosDelay     = 50 * time.Millisecond
	tripleAttachSleep     = 75 * time.Millisecond
	foregroundVerifySleep = 25 * time.Millisecond
	minimizeRestoreDelay  = 35 * time.Millisecond
	minimizeCycleDelay    = 35 * time.Millisecond
	restoreCycleDelay     = 55 * time.Millisecond
	zOrderNudgeDelay      = 25 * time.Millisecond
)

type focusFailInfo struct {
	lastFail          time.Time
	lastForegroundPID uint32
	failCount         int
}

// pruneFocusStateLocked drops expired focus-failure and escalation entries.
// Caller must hold tm.mu. Without this both maps grow by one entry per
// distinct HWND ever seen, forever.
func (tm *TeamsManager) pruneFocusStateLocked(now time.Time) {
	for hWnd, info := range tm.focusFailures {
		if now.Sub(info.lastFail) > focusFailureRecordExpiry {
			delete(tm.focusFailures, hWnd)
		}
	}
	cd := tm.escalationCooldown
	if cd == 0 {
		cd = escalationCooldownDefault
	}
	for hWnd, last := range tm.lastEscalation {
		if now.Sub(last) > cd {
			delete(tm.lastEscalation, hWnd)
		}
	}
}

// recordFocusFailure updates failure tracking for a window focus attempt.
func (tm *TeamsManager) recordFocusFailure(hWnd win.HWND, foregroundPID uint32) {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	if tm.focusFailures == nil {
		return
	}
	if tm.now != nil {
		tm.pruneFocusStateLocked(tm.now())
	}
	info := tm.focusFailures[hWnd]
	// Reset streak if different foreground PID (context changed)
	if info.lastForegroundPID != 0 && info.lastForegroundPID != foregroundPID {
		info.failCount = 0
	}
	info.failCount++
	if tm.now != nil {
		info.lastFail = tm.now()
	}
	info.lastForegroundPID = foregroundPID
	// Cap fail count to avoid unbounded growth
	if info.failCount > maxFocusFailureCountCap {
		info.failCount = maxFocusFailureCountCap
	}
	tm.focusFailures[hWnd] = info
}

// resetFocusFailure clears failure tracking for a window after success.
func (tm *TeamsManager) resetFocusFailure(hWnd win.HWND) {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	if tm.focusFailures == nil {
		return
	}
	delete(tm.focusFailures, hWnd)
}

// shouldSuppressFocus determines if further intrusive focus attempts should be skipped
// for this window to avoid user disruption. Conservative defaults until configurable.
func (tm *TeamsManager) shouldSuppressFocus(hWnd win.HWND, foregroundPID uint32) bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	if tm.focusFailures == nil {
		return false
	}
	info, ok := tm.focusFailures[hWnd]
	if !ok {
		return false
	}
	now := time.Now()
	if tm.now != nil {
		now = tm.now()
	}
	if info.failCount >= focusFailureThreshold && info.lastForegroundPID == foregroundPID && now.Sub(info.lastFail) < focusFailureWindow {
		slog.Debug("Focus suppression active",
			slog.Uint64("hwnd", uint64(uintptr(hWnd))),
			slog.Int("fail_count", info.failCount),
			slog.Uint64("foreground_pid", uint64(foregroundPID)),
			slog.Duration("since_last_fail", now.Sub(info.lastFail)))
		return true
	}
	if now.Sub(info.lastFail) > focusFailureRecordExpiry {
		delete(tm.focusFailures, hWnd)
	}
	return false
}

var teamsExecutables []string

func init() {
	teamsExecutables = []string{
		"ms-teams.exe",
		"teams.exe",
		"msteams.exe",
	}
	for i := range teamsExecutables {
		teamsExecutables[i] = strings.ToLower(teamsExecutables[i])
	}
}

func enumWindowsProc(hwnd syscall.Handle, _ uintptr) uintptr {
	if hwnd == 0 {
		return 1
	}

	ctx := enumWindowsCtx
	if ctx == nil {
		return 1
	}

	if ctx.candidates == nil || ctx.teamsExecutables == nil {
		return 1
	}

	candidates := ctx.candidates

	// Skip invisible windows
	ret, _, _ := procIsWindowVisible.Call(uintptr(hwnd))
	if ret == 0 {
		return 1
	}

	var pid uint32
	_, _, _ = procGetWindowThreadProcessID.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&pid)))

	// Validate PID
	if pid == 0 {
		return 1
	}

	// Record a candidate only. Resolving the executable per-window (the old
	// behaviour) opens a process handle for every visible window on the
	// desktop; EnumerateTeamsWindows resolves each *distinct PID* once after
	// enumeration instead.
	*candidates = append(*candidates, windowCandidate{
		HWND:      win.HWND(hwnd),
		ProcessID: pid,
	})

	return 1
}

// isWindowValid checks if a cached window handle is still valid and visible
func (tm *TeamsManager) isWindowValid(hWnd win.HWND) bool {
	if hWnd == 0 {
		return false
	}

	// Verify window still exists using IsWindow API
	validRet, _, _ := procIsWindow.Call(uintptr(hWnd))
	if validRet == 0 {
		return false
	}

	// Check if window is visible
	ret, _, _ := procIsWindowVisible.Call(uintptr(hWnd))
	if ret == 0 {
		return false
	}

	// Verify window still exists by checking if we can get its thread/process ID
	var pid uint32
	threadID, _, _ := procGetWindowThreadProcessID.Call(uintptr(hWnd), uintptr(unsafe.Pointer(&pid)))
	if threadID == 0 || pid == 0 {
		return false
	}

	return true
}

// isTeamsWindow checks if the given window handle belongs to a Teams process
func (tm *TeamsManager) isTeamsWindow(hWnd win.HWND) bool {
	if hWnd == 0 {
		return false
	}

	var pid uint32
	_, _, _ = procGetWindowThreadProcessID.Call(uintptr(hWnd), uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return false
	}

	return slices.Contains(teamsExecutables, exeBaseForPID(pid))
}

// validateCachedWindows filters out invalid window handles from cache.
// A handle is only valid if it still exists, is visible, AND still belongs
// to a Teams process — Windows recycles HWNDs, so existence alone could
// otherwise send focus/F15 to an unrelated window.
func (tm *TeamsManager) validateCachedWindows(cached []win.HWND) []win.HWND {
	valid := make([]win.HWND, 0, len(cached))
	for _, hWnd := range cached {
		if tm.isWindowValid(hWnd) && tm.isTeamsWindow(hWnd) {
			valid = append(valid, hWnd)
		} else {
			slog.Debug("Removing invalid window from cache",
				slog.Uint64("hwnd", uint64(uintptr(hWnd))))
		}
	}
	return valid
}

// isCacheExpired checks if the window cache has exceeded its TTL
func (tm *TeamsManager) isCacheExpired() bool {
	if tm.windowCache == nil {
		return true
	}

	snap := tm.windowCache.snapshot.Load()
	if snap == nil {
		return true
	}

	now := time.Now()
	if tm.now != nil {
		now = tm.now()
	}

	ttl := tm.cacheTTL
	if ttl == 0 {
		ttl = windowCacheTTLDefault
	}

	return now.Sub(snap.timestamp) > ttl
}

// updateWindowCache stores new window handles in the cache with current timestamp
func (tm *TeamsManager) updateWindowCache(handles []win.HWND) {
	if tm.windowCache == nil {
		return
	}

	now := time.Now()
	if tm.now != nil {
		now = tm.now()
	}

	tm.windowCache.snapshot.Store(&windowCacheSnapshot{
		handles:   handles,
		timestamp: now,
	})

	slog.Debug("Updated window cache",
		slog.Int("count", len(handles)),
		slog.Time("timestamp", now))
}

// getCachedWindows returns cached window handles if valid, otherwise returns nil
func (tm *TeamsManager) getCachedWindows() []win.HWND {
	if tm.windowCache == nil {
		return nil
	}

	snap := tm.windowCache.snapshot.Load()
	if snap == nil {
		return nil
	}

	if tm.isCacheExpired() {
		slog.Debug("Window cache expired")
		return nil
	}

	cached := snap.handles

	if len(cached) == 0 {
		// Negative cache: an unexpired empty result is a valid answer.
		// Returning nil here forced a full desktop enumeration on every
		// attempt while Teams was closed.
		slog.Debug("Using cached empty window result")
		return []win.HWND{}
	}

	validated := tm.validateCachedWindows(cached)
	if len(validated) == 0 {
		slog.Debug("No valid windows in cache after validation")
		return nil
	}

	if len(validated) != len(cached) {
		newSnap := &windowCacheSnapshot{
			handles:   validated,
			timestamp: snap.timestamp, // Keep original timestamp
		}
		// Try to update, but don't worry if it fails (another thread updated it)
		tm.windowCache.snapshot.CompareAndSwap(snap, newSnap)

		slog.Debug("Updated window cache after validation",
			slog.Int("count", len(validated)),
			slog.Time("timestamp", snap.timestamp))
	}

	slog.Debug("Using cached window handles",
		slog.Int("count", len(validated)))

	return validated
}

// EnumerateTeamsWindows performs the actual window enumeration for Teams.
func EnumerateTeamsWindows() []win.HWND {
	// Serialise callers: the callback writes through the package-level ctx.
	enumWindowsMu.Lock()
	defer enumWindowsMu.Unlock()

	var candidates []windowCandidate
	enumWindowsCtx = &WindowEnumContext{
		candidates:       &candidates,
		teamsExecutables: teamsExecutables,
	}
	defer func() { enumWindowsCtx = nil }()

	ret, _, err := procEnumWindows.Call(enumWindowsCallback, 0)
	if ret == 0 {
		slog.Debug("EnumWindows failed", slog.String("error", err.Error()))
		return make([]win.HWND, 0)
	}

	// Resolve each distinct PID's executable once (many windows share a PID,
	// e.g. browsers/Explorer), then keep only Teams-owned windows.
	exeByPID := make(map[uint32]string, len(candidates))
	hwnds := make([]win.HWND, 0)
	for _, cand := range candidates {
		exeBase, ok := exeByPID[cand.ProcessID]
		if !ok {
			exeBase = exeBaseForPID(cand.ProcessID)
			exeByPID[cand.ProcessID] = exeBase
		}
		if exeBase != "" && slices.Contains(teamsExecutables, exeBase) {
			hwnds = append(hwnds, cand.HWND)
		}
	}
	return hwnds
}

func (tm *TeamsManager) FindTeamsWindows() []win.HWND {
	// Try to use cached windows first
	if cached := tm.getCachedWindows(); cached != nil {
		return cached
	}

	// Cache miss or expired - perform full enumeration
	slog.Debug("Cache miss - performing full window enumeration")
	hwnds := EnumerateTeamsWindows()

	// Update cache with newly enumerated windows (even if empty)
	tm.updateWindowCache(hwnds)
	if len(hwnds) > 0 {
		slog.Debug("Found and cached Teams windows",
			slog.Int("count", len(hwnds)))
	} else {
		slog.Debug("No Teams windows found, cached empty result")
	}

	return hwnds
}

func (tm *TeamsManager) setWindowFocusFromPIP(hWnd win.HWND) error {
	if !tm.isWindowValid(hWnd) {
		return fmt.Errorf("window is no longer valid")
	}

	const (
		maxRetries = 3
		retryDelay = 150 * time.Millisecond
	)

	// Get thread IDs for AttachThreadInput
	var targetPID uint32
	targetThreadID, _, _ := procGetWindowThreadProcessID.Call(uintptr(hWnd), uintptr(unsafe.Pointer(&targetPID)))
	currentThreadID, _, _ := procGetCurrentThreadID.Call()

	// Get the PIP window's thread ID
	currentFocus, _, _ := procGetForegroundWindow.Call()
	var pipPID uint32
	pipThreadID, _, _ := procGetWindowThreadProcessID.Call(currentFocus, uintptr(unsafe.Pointer(&pipPID)))

	slog.Debug("Attempting focus switch from PIP window",
		slog.Uint64("pip_hwnd", uint64(currentFocus)),
		slog.Uint64("pip_thread", uint64(pipThreadID)),
		slog.Uint64("target_hwnd", uint64(uintptr(hWnd))),
		slog.Uint64("target_thread", uint64(targetThreadID)),
		slog.Uint64("current_thread", uint64(currentThreadID)))

	for attempt := range maxRetries {
		// Method 1: Try SetWindowPos with HWND_TOP to force window ordering
		ret, _, _ := procSetWindowPos.Call(
			uintptr(hWnd),
			hwndTop,
			0, 0, 0, 0,
			swpNomove|swpNosize)
		if ret != 0 {
			time.Sleep(setWindowPosDelay)
		}

		// Method 2: Triple thread attach - attach our thread to PIP, then PIP to target
		if pipThreadID != 0 && targetThreadID != 0 && currentThreadID != 0 {
			// First attach our thread to the PIP window's thread
			attach1, _, _ := procAttachThreadInput.Call(currentThreadID, pipThreadID, 1)
			if attach1 != 0 {
				// Then attach PIP thread to target thread
				attach2, _, _ := procAttachThreadInput.Call(pipThreadID, targetThreadID, 1)
				if attach2 != 0 {
					// Now try to set foreground with all threads attached
					_, _, _ = procSetForegroundWindow.Call(uintptr(hWnd))
					time.Sleep(tripleAttachSleep)

					// Detach in reverse order
					_, _, _ = procAttachThreadInput.Call(pipThreadID, targetThreadID, 0)
				}
				_, _, _ = procAttachThreadInput.Call(currentThreadID, pipThreadID, 0)
			}
		}

		// Method 3: Direct AttachThreadInput between current and target
		if targetThreadID != currentThreadID {
			attachRet, _, _ := procAttachThreadInput.Call(currentThreadID, targetThreadID, 1)
			if attachRet != 0 {
				_, _, _ = procAllowSetForegroundWindow.Call(uintptr(targetPID))
				_, _, _ = procBringWindowToTop.Call(uintptr(hWnd))
				_, _, _ = procSetForegroundWindow.Call(uintptr(hWnd))

				// Always detach
				_, _, _ = procAttachThreadInput.Call(currentThreadID, targetThreadID, 0)

				time.Sleep(tripleAttachSleep)
			}
		}

		// Check if focus was successfully set
		for i := range foregroundVerificationChecks {
			focusedWindow, _, _ := procGetForegroundWindow.Call()
			if focusedWindow == uintptr(hWnd) {
				slog.Debug("Successfully set focus from PIP window",
					slog.Uint64("hwnd", uint64(uintptr(hWnd))),
					slog.Int("attempt", attempt+1),
					slog.Int("verify_attempt", i+1))
				return nil
			}
			if i < 2 {
				time.Sleep(foregroundVerifySleep)
			}
		}

		// Log failure details for debugging
		if attempt < maxRetries-1 {
			currentFocusWindow, _, _ := procGetForegroundWindow.Call()
			slog.Debug("PIP focus attempt failed, retrying",
				slog.Uint64("hwnd", uint64(uintptr(hWnd))),
				slog.Uint64("current_focus", uint64(currentFocusWindow)),
				slog.Int("attempt", attempt+1))
			time.Sleep(retryDelay)
		}
	}

	return fmt.Errorf("failed to set focus from PIP window after %d attempts", maxRetries)
}

// enhancedAttachFocus attempts a more forceful yet controlled foreground switch using
// staged escalation with Z-order manipulation and thread attachment.
//
// Stage 1: Gentle attempt with ShowWindow(SW_MINIMIZE) + ShowWindow(SW_RESTORE) cycle
//   - Creates a user-like interaction timestamp
//   - Works well with Electron apps that respect recent interaction
//   - Delay: ~100ms
//
// Stage 2: Thread attachment + Z-order nudges (TOP -> TOPMOST -> NOTOPMOST)
//   - AttachThreadInput allows bypassing foreground lock
//   - Z-order manipulation without activation
//   - Delay: ~185ms total
//
// Stage 3 (conditional): Full escalation with repeated visibility cycle
//   - Skipped if window is minimized to avoid flicker
//   - Skipped if cooldown period active (3 min default)
//   - Most intrusive: full minimize/restore + TOPMOST sequence
//   - Delay: ~240ms total
//
// Returns nil on success, error on failure, or errStage3Skipped if stage 3 was not executed
func (tm *TeamsManager) canEscalateStage3(hWnd win.HWND) (bool, string) {
	if hWnd == 0 {
		return false, "invalid_hwnd"
	}
	// Check minimized state first (avoid flashing/restoring minimized windows)
	isMinimized, _, _ := procIsIconic.Call(uintptr(hWnd))
	if isMinimized != 0 {
		return false, "minimized"
	}

	tm.mu.Lock()
	defer tm.mu.Unlock()

	if tm.lastEscalation == nil {
		return true, "ok"
	}
	last, ok := tm.lastEscalation[hWnd]
	if !ok {
		return true, "ok"
	}
	now := time.Now()
	if tm.now != nil {
		now = tm.now()
	}
	cd := tm.escalationCooldown
	if cd == 0 {
		cd = escalationCooldownDefault
	}
	if now.Sub(last) < cd {
		return false, "cooldown"
	}
	return true, "ok"
}

func (tm *TeamsManager) enhancedAttachFocus(hWnd win.HWND) error {
	if !tm.isWindowValid(hWnd) {
		return fmt.Errorf("window is no longer valid")
	}
	var targetPID uint32
	targetThreadID, _, _ := procGetWindowThreadProcessID.Call(uintptr(hWnd), uintptr(unsafe.Pointer(&targetPID)))
	currentThreadID, _, _ := procGetCurrentThreadID.Call()
	if targetThreadID == 0 || currentThreadID == 0 {
		return fmt.Errorf("thread id lookup failed")
	}

	start := time.Now()

	// -----------------------------
	// Stage 1: Gentle attempt with ShowWindow cycle + AllowSetForeground + SetForegroundWindow
	// Rationale: Some browsers / Electron contexts relinquish focus more reliably after a visibility state toggle.
	isMinimized, _, _ := procIsIconic.Call(uintptr(hWnd))
	if isMinimized != 0 {
		// If already minimized, just restore (avoid extra flicker)
		_, _, _ = procShowWindow.Call(uintptr(hWnd), swRestore)
		time.Sleep(minimizeRestoreDelay)
	} else {
		// Minimize + restore cycle to create a recent user-like interaction timestamp
		_, _, _ = procShowWindow.Call(uintptr(hWnd), swMinimize)
		time.Sleep(minimizeCycleDelay)
		_, _, _ = procShowWindow.Call(uintptr(hWnd), swRestore)
		time.Sleep(restoreCycleDelay)
	}
	_, _, _ = procAllowSetForegroundWindow.Call(uintptr(targetPID))
	_, _, _ = procSetForegroundWindow.Call(uintptr(hWnd))
	time.Sleep(90 * time.Millisecond) // slightly longer than original 60ms to survive foreground lock timing
	fw, _, _ := procGetForegroundWindow.Call()
	if fw == uintptr(hWnd) {
		elapsed := time.Since(start)
		slog.Debug("Focus escalation stage 1 success",
			slog.Uint64("hwnd", uint64(uintptr(hWnd))),
			slog.Int("stage", 1),
			slog.Duration("elapsed", elapsed))
		return nil
	}

	// -----------------------------
	// Stage 2: Thread attach + Z-order nudges (TOP -> TOPMOST -> NOTOPMOST) + foreground set
	attachRet, _, _ := procAttachThreadInput.Call(currentThreadID, targetThreadID, 1)
	if attachRet != 0 {
		// Z-order manipulations without activation to influence foreground eligibility
		_, _, _ = procSetWindowPos.Call(uintptr(hWnd), hwndTop, 0, 0, 0, 0, uintptr(swpNomove|swpNosize|swpNoactivate))
		time.Sleep(zOrderNudgeDelay)
		_, _, _ = procSetWindowPos.Call(uintptr(hWnd), hwndTopmost, 0, 0, 0, 0, uintptr(swpNomove|swpNosize|swpNoactivate))
		time.Sleep(zOrderNudgeDelay)
		_, _, _ = procSetWindowPos.Call(uintptr(hWnd), hwndNotopmost, 0, 0, 0, 0, uintptr(swpNomove|swpNosize|swpNoactivate))
		// Final foreground attempt for stage 2
		_, _, _ = procSetForegroundWindow.Call(uintptr(hWnd))
		time.Sleep(110 * time.Millisecond)
		fw2, _, _ := procGetForegroundWindow.Call()
		// Always detach after attempt
		_, _, _ = procAttachThreadInput.Call(currentThreadID, targetThreadID, 0)
		if fw2 == uintptr(hWnd) {
			elapsed := time.Since(start)
			slog.Debug("Focus escalation stage 2 success",
				slog.Uint64("hwnd", uint64(uintptr(hWnd))),
				slog.Int("stage", 2),
				slog.Duration("elapsed", elapsed))
			return nil
		}
	}

	// -----------------------------
	// Stage 3 eligibility (cooldown / minimized avoidance)
	if ok, reason := tm.canEscalateStage3(hWnd); !ok {
		elapsed := time.Since(start)
		slog.Debug("Focus escalation stage 3 skipped",
			slog.Uint64("hwnd", uint64(uintptr(hWnd))),
			slog.Int("stage", 3),
			slog.String("reason", reason),
			slog.Duration("elapsed", elapsed))
		return errStage3Skipped
	}

	// -----------------------------
	// Stage 3: Full escalation – reattach, window state cycle (if not minimized), Z-order nudges, BringWindowToTop, foreground
	attachRet2, _, _ := procAttachThreadInput.Call(currentThreadID, targetThreadID, 1)
	if attachRet2 != 0 {
		// Repeat a visibility cycle only if window is currently not minimized (avoid unnecessary flicker of user-minimized windows)
		isMinimized2, _, _ := procIsIconic.Call(uintptr(hWnd))
		if isMinimized2 == 0 {
			_, _, _ = procShowWindow.Call(uintptr(hWnd), swMinimize)
			time.Sleep(40 * time.Millisecond)
			_, _, _ = procShowWindow.Call(uintptr(hWnd), swRestore)
			time.Sleep(60 * time.Millisecond)
		} else {
			// Ensure restored for key processing
			_, _, _ = procShowWindow.Call(uintptr(hWnd), swRestore)
			time.Sleep(50 * time.Millisecond)
		}

		// Aggressive Z-order sequence
		_, _, _ = procSetWindowPos.Call(uintptr(hWnd), hwndTop, 0, 0, 0, 0, uintptr(swpNomove|swpNosize|swpNoactivate))
		time.Sleep(25 * time.Millisecond)
		_, _, _ = procSetWindowPos.Call(uintptr(hWnd), hwndTopmost, 0, 0, 0, 0, uintptr(swpNomove|swpNosize|swpNoactivate))
		time.Sleep(30 * time.Millisecond)
		_, _, _ = procSetWindowPos.Call(uintptr(hWnd), hwndNotopmost, 0, 0, 0, 0, uintptr(swpNomove|swpNosize|swpNoactivate))
		time.Sleep(25 * time.Millisecond)

		// Bring to top then foreground
		_, _, _ = procBringWindowToTop.Call(uintptr(hWnd))
		_, _, _ = procSetForegroundWindow.Call(uintptr(hWnd))
		time.Sleep(150 * time.Millisecond)
		fw3, _, _ := procGetForegroundWindow.Call()
		_, _, _ = procAttachThreadInput.Call(currentThreadID, targetThreadID, 0)
		if fw3 == uintptr(hWnd) {
			if tm.lastEscalation != nil {
				now := time.Now()
				if tm.now != nil {
					now = tm.now()
				}
				tm.mu.Lock()
				tm.pruneFocusStateLocked(now)
				tm.lastEscalation[hWnd] = now
				tm.mu.Unlock()
			}
			elapsed := time.Since(start)
			slog.Debug("Focus escalation stage 3 success",
				slog.Uint64("hwnd", uint64(uintptr(hWnd))),
				slog.Int("stage", 3),
				slog.Duration("elapsed", elapsed))
			return nil
		}
	}

	elapsed := time.Since(start)
	slog.Debug("Focus escalation failed",
		slog.Uint64("hwnd", uint64(uintptr(hWnd))),
		slog.Duration("elapsed", elapsed))
	return fmt.Errorf("enhanced focus attempts failed")
}

func (tm *TeamsManager) isPIPWindow(hWnd win.HWND) bool {
	// Add safety check for invalid window handle
	if hWnd == 0 {
		return false
	}

	// Get process information to check if it's a browser
	var pid uint32
	_, _, _ = procGetWindowThreadProcessID.Call(uintptr(hWnd), uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return false
	}

	exeBase := exeBaseForPID(pid)
	if exeBase == "" {
		return false
	}

	isBrowser := browserExecutables[exeBase]

	const (
		gwlExstyle     = uintptr(0xFFFFFFEC) // -20 as unsigned
		wsExTopmost    = 0x00000008
		wsExToolwindow = 0x00000080
	)

	// Get window dimensions first
	var rect win.RECT
	if !win.GetWindowRect(hWnd, &rect) {
		return false
	}

	width := int(rect.Right - rect.Left)
	height := int(rect.Bottom - rect.Top)

	// Check if window has topmost attribute (common for PIP windows)
	exStyle, _, _ := procGetWindowLong.Call(uintptr(hWnd), gwlExstyle)
	hasTopmost := exStyle&wsExTopmost != 0

	// Skip tool windows (they're usually system UI elements)
	if exStyle&wsExToolwindow != 0 {
		return false
	}

	// Enhanced PIP detection logic
	if isBrowser {
		// For browsers, look for small topmost windows (typical PIP behavior)
		if hasTopmost && width > 120 && height > 80 && width < 1000 && height < 800 {
			slog.Debug("Detected browser PIP window by process and attributes",
				slog.String("browser", exeBase),
				slog.Int("width", width),
				slog.Int("height", height),
				slog.Bool("topmost", hasTopmost),
				slog.Uint64("hwnd", uint64(uintptr(hWnd))))
			return true
		}

		// Also check for small floating browser windows that might not be topmost
		// Some browsers don't always set topmost for PIP
		if width > 200 && height > 150 && width < 600 && height < 400 {
			// Additional check: small browser windows are likely PIP
			aspectRatio := float64(width) / float64(height)
			if aspectRatio > 1.2 && aspectRatio < 3.0 { // Typical video aspect ratios
				slog.Debug("Detected likely browser PIP window by size and aspect ratio",
					slog.String("browser", exeBase),
					slog.Int("width", width),
					slog.Int("height", height),
					slog.Float64("aspect_ratio", aspectRatio),
					slog.Bool("topmost", hasTopmost),
					slog.Uint64("hwnd", uint64(uintptr(hWnd))))
				return true
			}
		}
	} else {
		// For non-browser windows, use the original logic (topmost + size)
		if hasTopmost && width > 120 && height > 80 && width < 800 && height < 600 {
			slog.Debug("Detected likely PIP window by size and topmost attribute",
				slog.String("process", exeBase),
				slog.Int("width", width),
				slog.Int("height", height),
				slog.Uint64("hwnd", uint64(uintptr(hWnd))))
			return true
		}
	}

	return false
}

func (tm *TeamsManager) shouldRestoreFocus(hWnd win.HWND) bool {
	if hWnd == 0 {
		return false
	}

	// Add safety check to prevent panic
	defer func() {
		if r := recover(); r != nil {
			slog.Debug("Panic recovered in shouldRestoreFocus",
				slog.Any("panic", r),
				slog.Uint64("hwnd", uint64(uintptr(hWnd))))
		}
	}()

	// Don't restore focus to PIP windows as they can cause focus conflicts
	if tm.isPIPWindow(hWnd) {
		slog.Debug("Skipping focus restoration to PIP window",
			slog.Uint64("hwnd", uint64(uintptr(hWnd))))
		return false
	}

	// Check if window is still visible and valid
	ret, _, _ := procIsWindowVisible.Call(uintptr(hWnd))
	if ret == 0 {
		slog.Debug("Skipping focus restoration to invisible window",
			slog.Uint64("hwnd", uint64(uintptr(hWnd))))
		return false
	}

	return true
}

// sendKeystrokes sends the virtual key to Teams.
func (tm *TeamsManager) sendKeystrokes() error {
	if tm.keySender != nil {
		return tm.keySender()
	}
	const vkF15 = 0x7E
	return sendVirtualKey(uint16(vkF15))
}

// isUserInputActive reports recent user input via the shared detector, if any.
func (tm *TeamsManager) isUserInputActive() bool {
	return tm.inputDetector != nil && tm.inputDetector.IsUserInputActive()
}

// activateTeamsWindow attempts to focus/activate a Teams window.
func (tm *TeamsManager) activateTeamsWindow(hWnd win.HWND, wasMinimized bool, restoreDelay time.Duration) error {
	if !tm.isWindowValid(hWnd) {
		return fmt.Errorf("window is no longer valid")
	}

	if wasMinimized {
		// Restore minimized window briefly (stealth with delay)
		_, _, _ = procShowWindow.Call(uintptr(hWnd), swRestore)
		if restoreDelay > 0 {
			time.Sleep(restoreDelay)
		}
	}

	currentFocus, _, _ := procGetForegroundWindow.Call()
	isPIPBlocking := tm.isPIPWindow(win.HWND(currentFocus))

	if isPIPBlocking {
		return tm.setWindowFocusFromPIP(hWnd)
	}

	// One quick direct attempt first (single try) to minimize flashing. The
	// old code ran setWindowFocus's full 3-retry loop here and *then* the full
	// enhancedAttachFocus escalation on top of it — seconds of redundant work.
	_, _, _ = procSetForegroundWindow.Call(uintptr(hWnd))
	time.Sleep(75 * time.Millisecond)
	verify, _, _ := procGetForegroundWindow.Call()
	if verify != uintptr(hWnd) {
		// Escalate using enhancedAttachFocus
		return tm.enhancedAttachFocus(hWnd)
	}
	return nil
}

// restoreOriginalState restores focus to the original active window before
// the keys were sent — but only if the window we activated is *still* the
// foreground window. If the user has clicked elsewhere in the meantime,
// yanking focus back would steal it from them.
func (tm *TeamsManager) restoreOriginalState(currentWindow, activatedWindow uintptr, keyProcessDelay time.Duration) {
	time.Sleep(keyProcessDelay)

	if activatedWindow == 0 {
		return
	}
	if fg, _, _ := procGetForegroundWindow.Call(); fg != activatedWindow {
		slog.Debug("Skipping focus restoration: user focus moved elsewhere",
			slog.Uint64("foreground", uint64(fg)),
			slog.Uint64("activated", uint64(activatedWindow)))
		return
	}

	if currentWindow != 0 && tm.shouldRestoreFocus(win.HWND(currentWindow)) {
		ret, _, callErr := procSetForegroundWindow.Call(currentWindow)
		if ret == 0 {
			lastErr := syscall.GetLastError()
			if errnoVal, ok := lastErr.(syscall.Errno); ok && errnoVal != 0 {
				slog.Debug("Failed to restore focus to original window",
					slog.Uint64("hwnd", uint64(currentWindow)),
					slog.Int("last_error_code", int(errnoVal)),
					slog.String("error", errnoVal.Error()))
			} else {
				slog.Debug("Restore focus blocked by OS focus rules",
					slog.String("detail", "SetForegroundWindow returned 0 with no actionable last error"),
					slog.Uint64("hwnd", uint64(currentWindow)))
			}
			_ = callErr
		} else {
			slog.Debug("Successfully restored focus to original window",
				slog.Uint64("hwnd", uint64(currentWindow)))
		}
	}
}

// processSingleTeamsWindow handles focus and key send for a single Teams window.
func (tm *TeamsManager) processSingleTeamsWindow(hWnd win.HWND, focusDelay, restoreDelay time.Duration) (bool, error) {
	if hWnd == 0 || !tm.isWindowValid(hWnd) {
		return false, nil
	}

	isMinimized, _, _ := procIsIconic.Call(uintptr(hWnd))
	currentFocus, _, _ := procGetForegroundWindow.Call()

	var fgPID uint32
	_, _, _ = procGetWindowThreadProcessID.Call(currentFocus, uintptr(unsafe.Pointer(&fgPID)))

	if tm.shouldSuppressFocus(hWnd, fgPID) {
		tm.mu.Lock()
		failCount := tm.focusFailures[hWnd].failCount
		tm.mu.Unlock()
		slog.Debug("Suppressing focus attempts due to recent failures",
			slog.Uint64("hwnd", uint64(uintptr(hWnd))),
			slog.Uint64("current_focus", uint64(currentFocus)),
			slog.Int("failure_streak", failCount))
		// Do NOT send F15 here: Teams is not focused, so the key would go to
		// the user's foreground app instead.
		return false, nil
	}

	if currentFocus == uintptr(hWnd) {
		if err := tm.sendKeystrokes(); err != nil {
			tm.recordFocusFailure(hWnd, fgPID)
			return false, err
		}
		tm.resetFocusFailure(hWnd)
		return true, nil
	}

	wasMinimized := isMinimized != 0
	focusErr := tm.activateTeamsWindow(hWnd, wasMinimized, restoreDelay)

	var sendErr error

	if focusErr != nil {
		// Teams never got focus: sending F15 now would deliver it to the
		// user's foreground app. Report failure instead of a false success.
		if errors.Is(focusErr, errStage3Skipped) {
			sendErr = fmt.Errorf("focus escalation skipped: %w", errStage3Skipped)
		} else {
			tm.recordFocusFailure(hWnd, fgPID)
			sendErr = focusErr
		}
	} else {
		verifyFocus, _, _ := procGetForegroundWindow.Call()
		if verifyFocus != uintptr(hWnd) {
			tm.recordFocusFailure(hWnd, fgPID)
			sendErr = fmt.Errorf("focus verification failed after activation")
		} else {
			tm.resetFocusFailure(hWnd)
			time.Sleep(focusDelay)
			sendErr = tm.sendKeystrokes()
		}
	}

	// Re-minimize only if the user hasn't started actively using things:
	// don't minimize a Teams window they may have just begun interacting with.
	if wasMinimized && tm.isWindowValid(hWnd) && !tm.isUserInputActive() {
		_, _, _ = procShowWindow.Call(uintptr(hWnd), swShowMinimized)
	}

	return sendErr == nil, sendErr
}

// setTeamsWindowCount records the real found-window count in shared state.
func setTeamsWindowCount(state *websocket.ServiceState, n int) {
	if state == nil {
		return
	}
	state.Mutex.Lock()
	state.TeamsWindowCount = n
	state.Mutex.Unlock()
}

func (tm *TeamsManager) SendKeysToTeams(ctx context.Context, state *websocket.ServiceState) error {
	// Check context first
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Nil-config guard: fall back to a zero Config (getter defaults) instead
	// of panicking halfway through on GetFocusDelay() etc.
	cfg := tm.config
	if cfg == nil {
		cfg = &config.Config{}
	}

	// Check for user input activity first - detects keyboard, mouse, and touch input.
	// Reuse one detector instead of allocating a fresh one per call.
	if tm.inputDetector == nil {
		tm.inputDetector = NewInputDetectorWithThreshold(cfg.GetInputThreshold())
	}
	if tm.inputDetector.IsUserInputActive() {
		slog.Debug("User input detected, deferring Teams key send to avoid interference")
		return ErrUserInputActive
	}

	// Support global activity mode: send key without any window focus changes.
	// Still verify a Teams window exists (and report the real count) — sending
	// F15 to an unrelated foreground app and reporting success was wrong.
	if cfg.GetActivityMode() == "global" {
		hwnds := tm.FindTeamsWindows()
		setTeamsWindowCount(state, len(hwnds))
		if len(hwnds) == 0 {
			return tm.handleTeamsNotFound(state)
		}
		if err := tm.sendKeystrokes(); err != nil {
			return fmt.Errorf("❌ global key send failed: %w", err)
		}
		slog.Debug("Sent global F15 key (activity-mode=global)")
		return nil
	}

	hwnds := tm.FindTeamsWindows()
	setTeamsWindowCount(state, len(hwnds))
	if len(hwnds) == 0 {
		return tm.handleTeamsNotFound(state)
	}

	// Get configurable delays
	focusDelay := cfg.GetFocusDelay()
	restoreDelay := cfg.GetRestoreDelay()
	keyProcessDelay := cfg.GetKeyProcessDelay()

	// Store the currently focused window to restore it later
	currentWindow, _, _ := procGetForegroundWindow.Call()

	// Check if a Teams window is already focused - if so, skip focus change
	// This handles meetings naturally since the meeting window is already focused
	if currentWindow != 0 && tm.isTeamsWindow(win.HWND(currentWindow)) {
		slog.Debug("Teams window already focused, sending key directly without focus change")
		if err := tm.sendKeystrokes(); err != nil {
			return fmt.Errorf("key send failed: %w", err)
		}
		return nil
	}

	// Enhanced PIP window detection and logging
	if currentWindow != 0 {
		currentWindowHandle := win.HWND(currentWindow)

		// Log current window details for debugging
		var pid uint32
		_, _, _ = procGetWindowThreadProcessID.Call(currentWindow, uintptr(unsafe.Pointer(&pid)))
		if pid != 0 {
			if exeBase := exeBaseForPID(pid); exeBase != "" {
				slog.Debug("Current foreground before focus attempt",
					slog.Uint64("fg_hwnd", uint64(currentWindow)),
					slog.Uint64("fg_pid", uint64(pid)),
					slog.String("fg_exe", exeBase))
			}
		}

		// Log if current window is a PIP window for debugging
		if tm.isPIPWindow(currentWindowHandle) {
			slog.Debug("Detected PIP window has focus, will use specialized focus switching",
				slog.Uint64("pip_hwnd", uint64(currentWindow)))
		}
	}

	successCount := 0
	var lastError error
	var activatedWindow uintptr

	for _, hWnd := range hwnds {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ok, err := tm.processSingleTeamsWindow(hWnd, focusDelay, restoreDelay)
		if ok {
			successCount++
			activatedWindow = uintptr(hWnd)
			// One successful F15 to a focused Teams window is enough to keep
			// presence green; processing every window just steals/restores
			// focus repeatedly for seconds.
			break
		}
		if err != nil {
			lastError = err
		}
	}

	tm.restoreOriginalState(currentWindow, activatedWindow, keyProcessDelay)

	if successCount > 0 {
		slog.Debug("Sent keys to Teams windows",
			slog.String("keys", "F15"),
			slog.Int("window_count", successCount),
			slog.Int("total_windows", len(hwnds)),
			slog.Duration("focus_delay", focusDelay),
			slog.Duration("restore_delay", restoreDelay),
			slog.Duration("key_process_delay", keyProcessDelay))
		return nil
	}

	if lastError != nil {
		return fmt.Errorf("❌ failed to send keys to any Teams window: %w", lastError)
	}
	return fmt.Errorf("❌ failed to send keys to any Teams window")
}

func (tm *TeamsManager) handleTeamsNotFound(state *websocket.ServiceState) error {
	setTeamsWindowCount(state, 0)
	return fmt.Errorf("❌ no Teams windows found")
}
