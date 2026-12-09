package service

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/joncrangle/teams-green/internal/config"

	"golang.org/x/sys/windows"
)

const (
	stillActiveExitCode = 259 // STILL_ACTIVE on Windows (fallback path only)
	pidFilePermissions  = 0o644
)

// IsProcessRunning checks if a process with the given PID is currently running.
// Primary check is WaitForSingleObject with a zero timeout on a SYNCHRONIZE
// handle (signalled = exited); the exit-code check is only a fallback, since
// a process that legitimately exits with code 259 (STILL_ACTIVE) would
// otherwise look alive forever.
func IsProcessRunning(pid int) bool {
	if pid <= 0 {
		return false
	}
	if h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid)); err == nil && h != 0 {
		ret, werr := windows.WaitForSingleObject(h, 0)
		_ = windows.CloseHandle(h)
		if werr == nil {
			return ret != 0 // WAIT_TIMEOUT means still running
		}
	}
	// Fallback: exit-code check with QUERY_LIMITED_INFORMATION (succeeds for
	// processes owned by other users/elevated processes).
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() {
		_ = windows.CloseHandle(handle)
	}()
	var exitCode uint32
	if err := windows.GetExitCodeProcess(handle, &exitCode); err != nil {
		return false
	}
	return exitCode == stillActiveExitCode
}

// processExeBase returns the lowercase base name of the executable image for pid,
// or "" if it cannot be determined.
func processExeBase(pid int) string {
	if pid <= 0 {
		return ""
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil || h == 0 {
		return ""
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var buf [windows.MAX_PATH]uint16
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return ""
	}
	return strings.ToLower(filepath.Base(windows.UTF16ToString(buf[:size])))
}

// expectedExeBase is the lowercase base name of this executable ("teams-green"
// in production, the test binary under `go test`, the temp exe under `go run`).
func expectedExeBase() string {
	self, err := os.Executable()
	if err != nil {
		return ""
	}
	return strings.ToLower(filepath.Base(self))
}

// isServiceProcess reports whether pid plausibly is a teams-green daemon:
// its image name matches this executable's base name. If the image name
// cannot be determined it returns true (unknown) so callers fall back to the
// plain liveness check rather than refusing to act; a *definitive* mismatch
// means the pidfile PID was reused by another program.
func isServiceProcess(pid int) bool {
	base := processExeBase(pid)
	if base == "" {
		return true
	}
	expected := expectedExeBase()
	if expected == "" {
		return true
	}
	return base == expected
}

// pidFileInfo is the parsed content of a pidfile: "<pid>\n<exeBase>\n".
// The exeBase field (absent in legacy pid-only files) lets stop/status verify
// identity without depending on the querying binary having the same name as
// the daemon binary was started from.
type pidFileInfo struct {
	pid     int
	exeBase string
}

// parsePidFileContent parses pidfile contents; a bare pid (legacy) is accepted.
func parsePidFileContent(content string) (pidFileInfo, error) {
	fields := strings.Fields(content)
	if len(fields) == 0 {
		return pidFileInfo{}, fmt.Errorf("empty pid file")
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil {
		return pidFileInfo{}, err
	}
	info := pidFileInfo{pid: pid}
	if len(fields) > 1 {
		info.exeBase = strings.ToLower(fields[1])
	}
	return info, nil
}

// readPidFile reads and parses a pidfile. A missing file returns an error
// satisfying os.IsNotExist (unwrapped os.ReadFile error).
func readPidFile(path string) (pidFileInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return pidFileInfo{}, err
	}
	return parsePidFileContent(string(data))
}

// pidFileMatchesService reports whether pidfile info identifies a
// teams-green process: stored exeBase must match this executable when
// present; otherwise fall back to querying the live process image.
func pidFileMatchesService(info pidFileInfo) bool {
	if info.exeBase != "" {
		expected := expectedExeBase()
		if expected == "" {
			return true
		}
		return info.exeBase == expected
	}
	return isServiceProcess(info.pid)
}

// waitForProcessExit waits up to timeout for pid to exit; returns true if it did.
func waitForProcessExit(pid int, timeout time.Duration) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil || h == 0 {
		// No handle: fall back to polling liveness.
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if !IsProcessRunning(pid) {
				return true
			}
			time.Sleep(25 * time.Millisecond)
		}
		return !IsProcessRunning(pid)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	ret, err := windows.WaitForSingleObject(h, uint32(timeout.Milliseconds()))
	return err == nil && ret == 0 // WAIT_OBJECT_0
}

// Start launches the teams-green service in the background or foreground based on configuration.
func Start(cfg *config.Config) error {
	// Check if service is already running
	if err := checkServiceAlreadyRunning(cfg); err != nil {
		return err
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("failed to get executable path: %w", err)
	}

	// A background (non-debug) daemon without a log file would discard every
	// log line (InitLogger falls back to io.Discard), making failures
	// invisible. Default it to teams-green.log next to the pidfile.
	if !cfg.Debug && cfg.LogFile == "" {
		cfg.LogFile = defaultLogFilePath(cfg)
	}

	args := buildCommandArgs(cfg)

	if cfg.Debug {
		return startInForeground(exe, args)
	}

	return startInBackground(exe, args, cfg)
}

// defaultLogFilePath returns teams-green.log in the pidfile's directory.
func defaultLogFilePath(cfg *config.Config) string {
	p := filepath.Join(filepath.Dir(cfg.PidFile()), "teams-green.log")
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// checkServiceAlreadyRunning checks if the service is already running and handles stale PID files.
func checkServiceAlreadyRunning(cfg *config.Config) error {
	info, err := readPidFile(cfg.PidFile())
	if err != nil {
		if os.IsNotExist(err) {
			return nil // No PID file, service not running
		}
		if _, parseErr := os.Stat(cfg.PidFile()); parseErr == nil {
			// File exists but is unparseable: clean it up below.
			os.Remove(cfg.PidFile())
			return nil
		}
		return fmt.Errorf("failed to read PID file: %w", err)
	}

	if IsProcessRunning(info.pid) && pidFileMatchesService(info) {
		return fmt.Errorf("service already running (PID %d)", info.pid)
	}

	// Stale PID file: process dead, or PID reused by an unrelated program.
	os.Remove(cfg.PidFile())
	return nil
}

// buildCommandArgs constructs the command line arguments for the service.
func buildCommandArgs(cfg *config.Config) []string {
	args := []string{"run", fmt.Sprintf("--interval=%d", cfg.Interval)}
	if cfg.WebSocket {
		args = append(args, "--websocket", fmt.Sprintf("--port=%d", cfg.Port))
	}
	if cfg.Debug {
		args = append(args, "--debug")
	}
	if cfg.LogFile != "" {
		args = append(args, fmt.Sprintf("--log-file=%s", cfg.LogFile))
	}
	if cfg.LogFormat != "" {
		args = append(args, fmt.Sprintf("--log-format=%s", cfg.LogFormat))
	}
	if cfg.LogRotate {
		args = append(args, "--log-rotate")
	}
	// Forward every remaining field: the child re-parses flags, and anything
	// omitted here silently reverts to the child's defaults (the original bug).
	if cfg.ActivityMode != "" {
		args = append(args, fmt.Sprintf("--activity-mode=%s", cfg.ActivityMode))
	}
	args = append(args,
		fmt.Sprintf("--focus-delay=%d", cfg.FocusDelayMs),
		fmt.Sprintf("--restore-delay=%d", cfg.RestoreDelayMs),
		fmt.Sprintf("--key-process-delay=%d", cfg.KeyProcessDelayMs),
		fmt.Sprintf("--input-threshold=%d", cfg.InputThresholdMs),
		fmt.Sprintf("--max-log-size=%d", cfg.MaxLogSize),
		fmt.Sprintf("--max-log-age=%d", cfg.MaxLogAge),
		fmt.Sprintf("--websocket-read-timeout=%d", cfg.WebSocketReadTimeout),
		fmt.Sprintf("--websocket-write-timeout=%d", cfg.WebSocketWriteTimeout),
		fmt.Sprintf("--websocket-idle-timeout=%d", cfg.WebSocketIdleTimeout),
	)
	return args
}

// startInForeground runs the service in the foreground for debugging.
func startInForeground(exe string, args []string) error {
	cmd := exec.Command(exe, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// startInBackground runs the service in the background with proper Windows attributes.
func startInBackground(exe string, args []string, cfg *config.Config) error {
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start service: %w", err)
	}
	pid := cmd.Process.Pid

	// Readiness: the child claims the pidfile itself once it has actually
	// started (see Service.Run). Wait for that instead of reporting success
	// blindly — a child that fails validation/bind exits immediately and
	// must surface as a start failure here, not a phantom "started".
	deadline := time.Now().Add(3 * time.Second)
	for {
		if info, err := readPidFile(cfg.PidFile()); err == nil && info.pid == pid {
			slog.Info("Service started in background", "pid", pid)
			return nil
		}
		if !IsProcessRunning(pid) {
			waitErr := cmd.Wait()
			return fmt.Errorf("❌ service exited during startup: %w", waitErr)
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Alive but never claimed its pidfile: don't leave an orphan behind.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	return fmt.Errorf("❌ service (PID %d) did not signal readiness within 3s", pid)
}

// writePidFile writes "<pid>\n<exeBase>\n" to the PID file atomically.
// It fails if the pid file already exists to avoid races where two instances
// start nearly simultaneously. If a stale pid file exists pointing to a dead
// process, the caller should have removed it prior to calling this function
// (claimPidFile does that check for the service itself).
func writePidFile(cfg *config.Config, pid int) error {
	pidContent := fmt.Sprintf("%d\n%s\n", pid, expectedExeBase())
	// Use O_CREATE|O_EXCL for atomic creation; O_WRONLY to write.
	f, err := os.OpenFile(cfg.PidFile(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, pidFilePermissions)
	if err != nil {
		if os.IsExist(err) {
			return fmt.Errorf("❌ pid file already exists: %w", err)
		}
		return fmt.Errorf("❌ failed to create pid file: %w", err)
	}
	defer f.Close()
	if _, err := f.WriteString(pidContent); err != nil {
		return fmt.Errorf("❌ failed to write pid file: %w", err)
	}
	// Ensure contents are flushed.
	if err := f.Sync(); err != nil {
		return fmt.Errorf("❌ failed to sync pid file: %w", err)
	}
	return nil
}

// claimPidFile registers the current process as the running service: it
// refuses if a live teams-green process already owns the pidfile, clears a
// stale/unparseable one, then writes our own. Called by Service.Run.
func claimPidFile(cfg *config.Config, pid int) error {
	path := cfg.PidFile()
	if info, err := readPidFile(path); err == nil {
		if info.pid != pid && IsProcessRunning(info.pid) && pidFileMatchesService(info) {
			return fmt.Errorf("service already running (PID %d)", info.pid)
		}
		_ = os.Remove(path) // stale, reused, ours, or dead: safe to replace
	} else if !os.IsNotExist(err) {
		_ = os.Remove(path) // unparseable: replace
	}
	return writePidFile(cfg, pid)
}

// removePidFileIfOwned removes the pidfile only if it still names pid, so a
// shutting-down instance never deletes a successor's file.
func removePidFileIfOwned(cfg *config.Config, pid int) {
	if info, err := readPidFile(cfg.PidFile()); err == nil && info.pid == pid {
		_ = os.Remove(cfg.PidFile())
	}
}

// Stop terminates the running teams-green service process. It first asks
// the daemon to shut down gracefully by removing the pidfile (Service.Run
// polls for exactly that), waits a grace period, and only then falls back
// to TerminateProcess.
func Stop(cfg *config.Config) error {
	info, err := readPidFile(cfg.PidFile())
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("❌ service not running (no PID file found)")
		}
		// Exists but unparseable.
		return cleanupPidFileWithError(cfg, fmt.Errorf("invalid PID file: %w", err))
	}
	pid := info.pid

	if !IsProcessRunning(pid) {
		return cleanupPidFileWithError(cfg, fmt.Errorf("process not running"))
	}

	// Never signal/kill a reused PID that belongs to an unrelated program.
	if !pidFileMatchesService(info) {
		return cleanupPidFileWithError(cfg, fmt.Errorf("process %d is not a teams-green process (stale PID file)", pid))
	}

	// Graceful path: removing the pidfile is the shutdown signal.
	if err := os.Remove(cfg.PidFile()); err != nil && !os.IsNotExist(err) {
		slog.Warn("Failed to remove PID file to signal shutdown", "pid", pid, "error", err)
	}
	if waitForProcessExit(pid, 3*time.Second) {
		slog.Info("Service stopped gracefully", "pid", pid)
		return nil
	}

	// Fallback: force-terminate and wait so an immediate `start` doesn't
	// race the dying process.
	slog.Warn("Service did not stop gracefully, terminating", "pid", pid)
	proc, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("❌ process not found: %w", err)
	}
	if err := proc.Kill(); err != nil {
		return fmt.Errorf("❌ failed to stop process (PID %d): %w", pid, err)
	}
	if !waitForProcessExit(pid, 3*time.Second) {
		return fmt.Errorf("❌ process %d did not exit within 3s of termination request", pid)
	}
	removePidFileIfOwned(cfg, pid)
	slog.Info("Service stopped", "pid", pid)
	return nil
}

func cleanupPidFileWithError(cfg *config.Config, err error) error {
	if removeErr := os.Remove(cfg.PidFile()); removeErr != nil {
		return fmt.Errorf("❌ %w (cleanup failed: %w)", err, removeErr)
	}
	return err
}

// GetEnhancedStatus checks if the service is running and returns detailed status information.
func GetEnhancedStatus(cfg *config.Config) (bool, int, *StatusInfo, error) {
	info, err := readPidFile(cfg.PidFile())
	if err != nil {
		if os.IsNotExist(err) {
			return false, 0, nil, nil // Not running, no error
		}
		if _, statErr := os.Stat(cfg.PidFile()); statErr != nil {
			return false, 0, nil, fmt.Errorf("failed to read PID file: %w", err)
		}
		// Exists but unparseable: clean up and report.
		if removeErr := os.Remove(cfg.PidFile()); removeErr != nil {
			return false, 0, nil, fmt.Errorf("invalid PID file (%w) and failed to cleanup (%w)", err, removeErr)
		}
		return false, 0, nil, fmt.Errorf("invalid PID file (cleaned up): %w", err)
	}
	pid := info.pid

	if IsProcessRunning(pid) && pidFileMatchesService(info) {
		// Get actual Teams window count by detecting windows
		teamsWindowCount := getTeamsWindowCountForStatus()

		info := &StatusInfo{
			TeamsWindowCount: teamsWindowCount,
			FailureStreak:    0, // Can't get this from external process
		}
		return true, pid, info, nil
	}

	// Process not running, clean up stale PID file
	if removeErr := os.Remove(cfg.PidFile()); removeErr != nil {
		return false, pid, nil, fmt.Errorf("stale PID file found but failed to cleanup: %w", removeErr)
	}
	return false, pid, nil, nil // Stale PID cleaned up
}

// StatusInfo contains detailed information about the service's current state.
type StatusInfo struct {
	TeamsWindowCount int // Number of detected Teams windows
	FailureStreak    int // Current failure streak count
}

// getTeamsWindowCountForStatus detects Teams windows for status reporting.
func getTeamsWindowCountForStatus() int {
	return len(EnumerateTeamsWindows())
}
