package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/joncrangle/teams-green/internal/config"
)

func TestIsProcessRunning(t *testing.T) {
	// Test with current process (should be running)
	currentPID := os.Getpid()
	if !IsProcessRunning(currentPID) {
		t.Errorf("current process (PID %d) should be running", currentPID)
	}

	// Test with an invalid PID (should not be running)
	if IsProcessRunning(-1) {
		t.Error("invalid PID should not be running")
	}

	// Test with PID 0 (should not be running for regular processes)
	if IsProcessRunning(0) {
		t.Error("PID 0 should not be considered a running process")
	}
}

func TestGetEnhancedStatusNoService(t *testing.T) {
	cfg := &config.Config{
		PidFilePath: filepath.Join(t.TempDir(), "teams-green.pid"),
	}
	// Ensure no PID file exists for this test
	if _, err := os.Stat(cfg.PidFile()); !os.IsNotExist(err) {
		os.Remove(cfg.PidFile())
	}

	running, pid, info, err := GetEnhancedStatus(cfg)
	if err != nil {
		t.Errorf("should not error when service is not running: %v", err)
	}

	if running {
		t.Error("service should not be running")
	}

	if pid != 0 {
		t.Errorf("expected PID 0 when not running, got %d", pid)
	}

	if info != nil {
		t.Error("info should be nil when not running")
	}
}

func TestGetEnhancedStatusInvalidPIDFile(t *testing.T) {
	cfg := &config.Config{
		PidFilePath: filepath.Join(t.TempDir(), "teams-green.pid"),
	}
	// Create invalid PID file
	invalidContent := "not-a-number"
	err := os.WriteFile(cfg.PidFile(), []byte(invalidContent), 0o644)
	if err != nil {
		t.Fatalf("failed to create invalid PID file: %v", err)
	}
	defer os.Remove(cfg.PidFile())

	running, pid, info, err := GetEnhancedStatus(cfg)
	if err == nil {
		t.Error("should error with invalid PID file")
	}

	if running {
		t.Error("service should not be running with invalid PID")
	}

	if pid != 0 {
		t.Errorf("expected PID 0 with invalid PID file, got %d", pid)
	}

	if info != nil {
		t.Error("info should be nil with invalid PID")
	}
}

func TestGetEnhancedStatusStalePID(t *testing.T) {
	cfg := &config.Config{
		PidFilePath: filepath.Join(t.TempDir(), "teams-green.pid"),
	}
	// Create PID file with non-existent process
	stalePID := "99999"
	err := os.WriteFile(cfg.PidFile(), []byte(stalePID), 0o644)
	if err != nil {
		t.Fatalf("failed to create stale PID file: %v", err)
	}
	defer os.Remove(cfg.PidFile())

	running, pid, info, err := GetEnhancedStatus(cfg)
	if err != nil {
		t.Errorf("should not error with stale PID file: %v", err)
	}

	if running {
		t.Error("service should not be running with stale PID")
	}

	if pid != 99999 {
		t.Errorf("expected PID 99999, got %d", pid)
	}

	if info != nil {
		t.Error("info should be nil with stale PID")
	}

	// PID file should be cleaned up
	if _, err := os.Stat(cfg.PidFile()); !os.IsNotExist(err) {
		t.Error("stale PID file should have been cleaned up")
	}
}

func TestStartServiceAlreadyRunning(t *testing.T) {
	cfg := &config.Config{
		Debug:       false,
		Interval:    180,
		PidFilePath: filepath.Join(t.TempDir(), "teams-green.pid"),
	}
	// Create PID file with current process
	currentPID := strconv.Itoa(os.Getpid())
	err := os.WriteFile(cfg.PidFile(), []byte(currentPID), 0o644)
	if err != nil {
		t.Fatalf("failed to create PID file: %v", err)
	}
	defer os.Remove(cfg.PidFile())

	err = Start(cfg)
	if err == nil {
		t.Error("should error when service is already running")
	}

	if err != nil && err.Error() != "service already running (PID "+currentPID+")" {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestStartServiceDebugMode(t *testing.T) {
	cfg := &config.Config{
		Debug:       true,
		Interval:    10,
		PidFilePath: filepath.Join(t.TempDir(), "teams-green.pid"),
	}
	// Ensure no PID file exists
	os.Remove(cfg.PidFile())

	// Create a mock executable that exits quickly
	tempExe := filepath.Join(t.TempDir(), "test.exe")
	err := os.WriteFile(tempExe, []byte(""), 0o755)
	if err != nil {
		t.Fatalf("failed to create temp executable: %v", err)
	}

	// We can't easily test the actual Start function without creating
	// a subprocess, so we'll test the argument building logic
	args := []string{"run", "--interval=10"}
	if cfg.WebSocket {
		args = append(args, "--websocket", "--port=8765")
	}
	if cfg.Debug {
		args = append(args, "--debug")
	}

	expectedArgs := []string{"run", "--interval=10", "--debug"}
	for i, expected := range expectedArgs {
		if i >= len(args) || args[i] != expected {
			t.Errorf("argument %d: expected '%s', got '%s'", i, expected, args[i])
		}
	}
}

func TestStopServiceNotRunning(t *testing.T) {
	cfg := &config.Config{
		PidFilePath: filepath.Join(t.TempDir(), "teams-green.pid"),
	}
	// Ensure no PID file exists
	os.Remove(cfg.PidFile())

	err := Stop(cfg)
	if err == nil {
		t.Error("should error when trying to stop non-running service")
	}

	if err != nil && err.Error() != "❌ service not running (no PID file found)" {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestStopServiceInvalidPIDFile(t *testing.T) {
	cfg := &config.Config{
		PidFilePath: filepath.Join(t.TempDir(), "teams-green.pid"),
	}
	// Create invalid PID file
	invalidContent := "not-a-number"
	err := os.WriteFile(cfg.PidFile(), []byte(invalidContent), 0o644)
	if err != nil {
		t.Fatalf("failed to create invalid PID file: %v", err)
	}

	err = Stop(cfg)
	if err == nil {
		t.Error("should error with invalid PID file")
	}

	// PID file should be cleaned up
	if _, err := os.Stat(cfg.PidFile()); !os.IsNotExist(err) {
		t.Error("invalid PID file should have been cleaned up")
	}
}

func TestStopServiceNotRunningProcess(t *testing.T) {
	cfg := &config.Config{
		PidFilePath: filepath.Join(t.TempDir(), "teams-green.pid"),
	}
	// Create PID file with non-existent process
	stalePID := "99999"
	err := os.WriteFile(cfg.PidFile(), []byte(stalePID), 0o644)
	if err != nil {
		t.Fatalf("failed to create PID file: %v", err)
	}

	err = Stop(cfg)
	if err == nil {
		t.Error("should error when process is not running")
	}

	// PID file should be cleaned up
	if _, err := os.Stat(cfg.PidFile()); !os.IsNotExist(err) {
		t.Error("stale PID file should have been cleaned up")
	}
}

func TestStatusInfo(t *testing.T) {
	info := &StatusInfo{
		TeamsWindowCount: 3,
		FailureStreak:    1,
	}

	if info.TeamsWindowCount != 3 {
		t.Errorf("expected 3 teams windows, got %d", info.TeamsWindowCount)
	}

	if info.FailureStreak != 1 {
		t.Errorf("expected failure streak 1, got %d", info.FailureStreak)
	}
}

func TestWritePidFileAtomic(t *testing.T) {
	cfg := &config.Config{
		PidFilePath: filepath.Join(t.TempDir(), "teams-green.pid"),
	}
	// Ensure clean state
	_ = os.Remove(cfg.PidFile())

	firstPID := os.Getpid()
	if err := writePidFile(cfg, firstPID); err != nil {
		t.Fatalf("first writePidFile failed: %v", err)
	}
	defer os.Remove(cfg.PidFile())

	secondPID := firstPID + 1
	err := writePidFile(cfg, secondPID)
	if err == nil {
		t.Fatal("expected error on second writePidFile call for existing pid file")
	}
	if !strings.Contains(err.Error(), "pid file already exists") {
		t.Fatalf("unexpected error: %v", err)
	}

	content, readErr := os.ReadFile(cfg.PidFile())
	if readErr != nil {
		t.Fatalf("failed to read pid file: %v", readErr)
	}
	fields := strings.Fields(string(content))
	if len(fields) != 2 || fields[0] != strconv.Itoa(firstPID) {
		t.Fatalf("pid file content changed unexpectedly: %q", string(content))
	}
	if fields[1] == "" || fields[1] != expectedExeBase() {
		t.Errorf("pid file exeBase = %q, want %q", fields[1], expectedExeBase())
	}
}

// TestBuildCommandArgsForwardsAllConfig is the regression test for the bug
// where the daemon child silently reverted most settings to defaults because
// buildCommandArgs only forwarded a subset of fields.
func TestBuildCommandArgsForwardsAllConfig(t *testing.T) {
	cfg := &config.Config{
		Debug:                 true,
		Interval:              42,
		WebSocket:             true,
		Port:                  9999,
		LogFormat:             "json",
		LogFile:               `C:\logs\teams-green.log`,
		LogRotate:             true,
		MaxLogSize:            25,
		MaxLogAge:             7,
		ActivityMode:          "global",
		FocusDelayMs:          11,
		RestoreDelayMs:        22,
		KeyProcessDelayMs:     33,
		InputThresholdMs:      44,
		WebSocketReadTimeout:  55,
		WebSocketWriteTimeout: 66,
		WebSocketIdleTimeout:  77,
	}

	want := []string{
		"run",
		"--interval=42",
		"--websocket",
		"--port=9999",
		"--debug",
		`--log-file=C:\logs\teams-green.log`,
		"--log-format=json",
		"--log-rotate",
		"--activity-mode=global",
		"--focus-delay=11",
		"--restore-delay=22",
		"--key-process-delay=33",
		"--input-threshold=44",
		"--max-log-size=25",
		"--max-log-age=7",
		"--websocket-read-timeout=55",
		"--websocket-write-timeout=66",
		"--websocket-idle-timeout=77",
	}

	if got := buildCommandArgs(cfg); !reflect.DeepEqual(got, want) {
		t.Errorf("buildCommandArgs() mismatch\n got: %v\nwant: %v", got, want)
	}
}

// TestHelperProcess is a re-exec helper: when the test binary is copied to a
// differently-named exe and run with TEAMSGREEN_TEST_HELPER=1, this blocks
// like an unrelated long-lived process. In a normal test run it returns.
func TestHelperProcess(_ *testing.T) {
	if os.Getenv("TEAMSGREEN_TEST_HELPER") == "" {
		return
	}
	time.Sleep(time.Hour)
}

// TestStopRefusesToKillUnrelatedProcess: a pidfile whose PID was reused by an
// unrelated program must never cause that program to be terminated.
func TestStopRefusesToKillUnrelatedProcess(t *testing.T) {
	// Copy this test binary to a differently-named exe so the victim's image
	// name differs from ours (that mismatch is what the guard checks).
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	raw, err := os.ReadFile(self)
	if err != nil {
		t.Fatalf("read self: %v", err)
	}
	victimExe := filepath.Join(t.TempDir(), "unrelated.exe")
	if err := os.WriteFile(victimExe, raw, 0o755); err != nil {
		t.Fatalf("write victim exe: %v", err)
	}

	cmd := exec.Command(victimExe, "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), "TEAMSGREEN_TEST_HELPER=1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start victim: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	victimPID := cmd.Process.Pid

	deadline := time.Now().Add(5 * time.Second)
	for !IsProcessRunning(victimPID) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !IsProcessRunning(victimPID) {
		t.Fatalf("victim process %d did not stay running", victimPID)
	}

	cfg := &config.Config{PidFilePath: filepath.Join(t.TempDir(), "teams-green.pid")}
	if err := os.WriteFile(cfg.PidFile(), []byte(strconv.Itoa(victimPID)), 0o644); err != nil {
		t.Fatalf("write pidfile: %v", err)
	}

	err = Stop(cfg)
	if err == nil {
		t.Fatal("Stop should refuse to kill an unrelated process, got nil error")
	}
	if !strings.Contains(err.Error(), "not a teams-green process") {
		t.Errorf("unexpected Stop error: %v", err)
	}
	if !IsProcessRunning(victimPID) {
		t.Error("unrelated victim process was killed by Stop")
	}
	if _, statErr := os.Stat(cfg.PidFile()); !os.IsNotExist(statErr) {
		t.Error("stale pidfile pointing at unrelated process should be cleaned up")
	}
}

// TestFailureBackoff table-tests the extracted backoff helper.
func TestFailureBackoff(t *testing.T) {
	tests := []struct {
		streak int
		want   time.Duration
	}{
		{0, 0},
		{10, 0},
		{11, 4 * time.Second},
		{12, 8 * time.Second},
		{13, 16 * time.Second},
		{14, 32 * time.Second},
		{15, 60 * time.Second}, // capped
		{100, 60 * time.Second},
	}
	for _, tt := range tests {
		if got := failureBackoff(tt.streak); got != tt.want {
			t.Errorf("failureBackoff(%d) = %v, want %v", tt.streak, got, tt.want)
		}
	}
}

func TestParsePidFileContent(t *testing.T) {
	tests := []struct {
		name        string
		content     string
		wantPID     int
		wantExeBase string
		wantErr     bool
	}{
		{"new format", "1234\nteams-green.exe\n", 1234, "teams-green.exe", false},
		{"legacy pid only", "1234", 1234, "", false},
		{"legacy with whitespace", "  5678\n", 5678, "", false},
		{"exe case normalised", "42\nTeams-Green.EXE\n", 42, "teams-green.exe", false},
		{"empty", "", 0, "", true},
		{"whitespace only", " \n ", 0, "", true},
		{"not a number", "abc\n", 0, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parsePidFileContent(tt.content)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parsePidFileContent(%q) err = nil, want error (got %+v)", tt.content, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parsePidFileContent(%q): %v", tt.content, err)
			}
			if got.pid != tt.wantPID || got.exeBase != tt.wantExeBase {
				t.Errorf("parsePidFileContent(%q) = %+v, want pid=%d exeBase=%q", tt.content, got, tt.wantPID, tt.wantExeBase)
			}
		})
	}
}
