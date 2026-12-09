package config

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestConfigValidation(t *testing.T) {
	tests := []struct {
		name        string
		config      Config
		expectError bool
	}{
		{
			name: "valid config",
			config: Config{
				Interval:   180,
				Port:       8765,
				WebSocket:  true,
				LogFormat:  "text",
				MaxLogSize: 10,
				MaxLogAge:  30,
			},
			expectError: false,
		},
		{
			name: "valid config minimal",
			config: Config{
				Interval: 10,
			},
			expectError: false,
		},
		{
			name: "invalid interval too low",
			config: Config{
				Interval: 5,
			},
			expectError: true,
		},
		{
			name: "invalid interval too high",
			config: Config{
				Interval: 4000,
			},
			expectError: true,
		},
		{
			name: "invalid port too low",
			config: Config{
				WebSocket: true,
				Port:      1000,
				Interval:  180,
			},
			expectError: true,
		},
		{
			name: "invalid port too high",
			config: Config{
				WebSocket: true,
				Port:      70000,
				Interval:  180,
			},
			expectError: true,
		},
		{
			name: "websocket disabled should not validate port",
			config: Config{
				WebSocket: false,
				Port:      70000,
				Interval:  180,
			},
			expectError: false,
		},
		{
			name: "invalid log format",
			config: Config{
				Interval:  180,
				LogFormat: "invalid",
			},
			expectError: true,
		},
		{
			name: "valid json log format",
			config: Config{
				Interval:  180,
				LogFormat: "json",
			},
			expectError: false,
		},
		{
			name: "log rotation without log file",
			config: Config{
				Interval:  180,
				LogRotate: true,
			},
			expectError: true,
		},
		{
			name: "invalid max log size too low",
			config: Config{
				Interval:   180,
				LogFile:    filepath.Join(os.TempDir(), "test.log"),
				LogRotate:  true,
				MaxLogSize: 0,
				MaxLogAge:  30,
			},
			expectError: true,
		},
		{
			name: "invalid max log size too high",
			config: Config{
				Interval:   180,
				LogFile:    filepath.Join(os.TempDir(), "test.log"),
				LogRotate:  true,
				MaxLogSize: 2000,
				MaxLogAge:  30,
			},
			expectError: true,
		},
		{
			name: "invalid max log age too low",
			config: Config{
				Interval:   180,
				LogFile:    filepath.Join(os.TempDir(), "test.log"),
				LogRotate:  true,
				MaxLogSize: 10,
				MaxLogAge:  0,
			},
			expectError: true,
		},
		{
			name: "invalid max log age too high",
			config: Config{
				Interval:   180,
				LogFile:    filepath.Join(os.TempDir(), "test.log"),
				LogRotate:  true,
				MaxLogSize: 10,
				MaxLogAge:  400,
			},
			expectError: true,
		},
		{
			name: "valid log rotation config",
			config: Config{
				Interval:   180,
				LogFile:    filepath.Join(os.TempDir(), "test.log"),
				LogRotate:  true,
				MaxLogSize: 10,
				MaxLogAge:  30,
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.config.Validate()
			if tt.expectError && err == nil {
				t.Errorf("expected error but got none")
			}
			if !tt.expectError && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestInitLoggerDebugMode(_ *testing.T) {
	cfg := &Config{
		Debug:     true,
		LogFormat: "text",
	}

	InitLogger(cfg)
	// Logger is now set globally, no return value to check
}

func TestInitLoggerJSONFormat(_ *testing.T) {
	cfg := &Config{
		Debug:     true,
		LogFormat: "json",
	}

	InitLogger(cfg)
	// Logger is now set globally, no return value to check
}

func TestInitLoggerWithLogFile(t *testing.T) {
	cfg := &Config{
		Debug:   false,
		LogFile: filepath.Join(t.TempDir(), "test.log"),
	}

	InitLogger(cfg)
	// Logger is now set globally, no return value to check

	// Check if log file was created
	if _, err := os.Stat(cfg.LogFile); os.IsNotExist(err) {
		t.Errorf("log file should have been created")
	}

	// Explicitly close log file to prevent file locking issues on Windows
	CloseLogFile()

	// Force garbage collection to help close any open file handles
	runtime.GC()
	time.Sleep(10 * time.Millisecond)
}

func TestInitLoggerWithRotation(t *testing.T) {
	cfg := &Config{
		Debug:      false,
		LogFile:    filepath.Join(t.TempDir(), "test.log"),
		LogRotate:  true,
		MaxLogSize: 1,
		MaxLogAge:  30,
	}

	InitLogger(cfg)
	// Logger is now set globally, no return value to check

	// Explicitly close log file to prevent file locking issues on Windows
	CloseLogFile()

	// Force garbage collection to help close any open file handles
	runtime.GC()
	time.Sleep(10 * time.Millisecond)
}

func TestSetupLogFileError(t *testing.T) {
	cfg := &Config{
		LogFile:   "C:\\nonexistent\\very\\deep\\invalid\\path\\that\\cannot\\be\\created\\test.log",
		LogRotate: false,
	}

	// Try to make this path definitely invalid by using a file as a directory
	tmpFile := filepath.Join(os.TempDir(), "testfile")
	if err := os.WriteFile(tmpFile, []byte("test"), 0o644); err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile)

	cfg.LogFile = filepath.Join(tmpFile, "invalid", "test.log") // Try to use a file as a directory

	_, err := setupLogFile(cfg)
	if err == nil {
		t.Error("expected error for invalid log file path")
	} else {
		t.Logf("correctly got error: %v", err)
	}
}

func TestRotateLogIfNeeded(t *testing.T) {
	tempDir := t.TempDir()
	logFile := filepath.Join(tempDir, "test.log")

	// Create a test file
	content := strings.Repeat("test log line\n", 100000) // Create a large file
	if err := os.WriteFile(logFile, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to create test log file: %v", err)
	}

	cfg := &Config{
		LogFile:    logFile,
		MaxLogSize: 1, // 1 MB
	}

	err := rotateLogIfNeeded(cfg)
	if err != nil {
		t.Errorf("unexpected error during log rotation: %v", err)
	}
}

func TestRotateLogIfNeededNoFile(t *testing.T) {
	cfg := &Config{
		LogFile:    filepath.Join(os.TempDir(), "nonexistent.log"),
		MaxLogSize: 1,
	}

	err := rotateLogIfNeeded(cfg)
	if err != nil {
		t.Errorf("should not error when file doesn't exist: %v", err)
	}
}

func TestCleanupOldLogs(t *testing.T) {
	tempDir := t.TempDir()
	baseLogFile := filepath.Join(tempDir, "test.log")

	// Create some old log files
	oldLog1 := baseLogFile + ".2023-01-01T12-00-00"
	oldLog2 := baseLogFile + ".2023-01-02T12-00-00"

	if err := os.WriteFile(oldLog1, []byte("old log 1"), 0o644); err != nil {
		t.Fatalf("failed to create old log file: %v", err)
	}
	if err := os.WriteFile(oldLog2, []byte("old log 2"), 0o644); err != nil {
		t.Fatalf("failed to create old log file: %v", err)
	}

	// Set old modification times
	oldTime := time.Now().Add(-40 * 24 * time.Hour) // 40 days ago
	if err := os.Chtimes(oldLog1, oldTime, oldTime); err != nil {
		t.Logf("Failed to set mtime for %s: %v", oldLog1, err)
	}
	if err := os.Chtimes(oldLog2, oldTime, oldTime); err != nil {
		t.Logf("Failed to set mtime for %s: %v", oldLog2, err)
	}

	cfg := &Config{
		LogFile:   baseLogFile,
		MaxLogAge: 30, // 30 days
	}

	err := cleanupOldLogs(cfg)
	if err != nil {
		t.Errorf("unexpected error during cleanup: %v", err)
	}
}

func TestCheckPortAvailable(t *testing.T) {
	// Test with a port that should be available
	err := checkPortAvailable(0) // Port 0 means system will assign available port
	if err != nil {
		t.Errorf("port 0 should be available: %v", err)
	}
}

func TestPidFileInitialization(t *testing.T) {
	cfg := &Config{}
	pidFile := cfg.PidFile()
	if pidFile == "" {
		t.Errorf("PidFile should be initialized")
	}

	if filepath.Base(pidFile) != "teams-green.pid" {
		t.Errorf("PidFile should end with teams-green.pid, got %s", pidFile)
	}
}

func TestConfigValidationPortUnavailable(t *testing.T) {
	// Acquire a real listener to hold a port open on loopback (the address
	// the WebSocket server binds and checkPortAvailable probes)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to open ephemeral listener: %v", err)
	}
	defer ln.Close()

	addr := ln.Addr().String()
	// addr is like 127.0.0.1:54321 or [::]:54321, split on last colon
	portStr := addr[strings.LastIndex(addr, ":")+1:]
	port, convErr := strconv.Atoi(portStr)
	if convErr != nil {
		t.Fatalf("failed to parse port from %s: %v", addr, convErr)
	}

	cfg := Config{ // WebSocket enabled with in-use port
		WebSocket: true,
		Port:      port,
		Interval:  180,
	}

	err = cfg.Validate()
	if err == nil {
		t.Fatalf("expected validation error for in-use port %d", port)
	}
	if !strings.Contains(err.Error(), "port ") || !strings.Contains(err.Error(), " is unavailable") {
		t.Fatalf("unexpected validation error message: %v", err)
	}
}

func TestDelayMethods(t *testing.T) {
	tests := []struct {
		name     string
		config   Config
		expected map[string]time.Duration
	}{
		{
			name: "default values when config is zero",
			config: Config{
				FocusDelayMs:      0,
				RestoreDelayMs:    0,
				KeyProcessDelayMs: 0,
			},
			expected: map[string]time.Duration{
				"focus":      150 * time.Millisecond,
				"restore":    100 * time.Millisecond,
				"keyprocess": 150 * time.Millisecond,
			},
		},
		{
			name: "custom values when config is set",
			config: Config{
				FocusDelayMs:      25,
				RestoreDelayMs:    50,
				KeyProcessDelayMs: 150,
			},
			expected: map[string]time.Duration{
				"focus":      25 * time.Millisecond,
				"restore":    50 * time.Millisecond,
				"keyprocess": 150 * time.Millisecond,
			},
		},
		{
			name: "mixed default and custom values",
			config: Config{
				FocusDelayMs:      30,
				RestoreDelayMs:    0, // Should use default
				KeyProcessDelayMs: 200,
			},
			expected: map[string]time.Duration{
				"focus":      30 * time.Millisecond,
				"restore":    100 * time.Millisecond, // Default
				"keyprocess": 200 * time.Millisecond,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.config.GetFocusDelay(); got != tt.expected["focus"] {
				t.Errorf("GetFocusDelay() = %v, expected %v", got, tt.expected["focus"])
			}
			if got := tt.config.GetRestoreDelay(); got != tt.expected["restore"] {
				t.Errorf("GetRestoreDelay() = %v, expected %v", got, tt.expected["restore"])
			}
			if got := tt.config.GetKeyProcessDelay(); got != tt.expected["keyprocess"] {
				t.Errorf("GetKeyProcessDelay() = %v, expected %v", got, tt.expected["keyprocess"])
			}
		})
	}
}

// TestLogFileCloserRotatesDuringRun: writes past the size threshold rotate
// the file mid-run, the rotated content is preserved, and writing continues
// into the fresh file (the old behaviour only rotated at startup).
func TestLogFileCloserRotatesDuringRun(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	closed := false
	lfc := &LogFileCloser{
		file:     f,
		closed:   &closed,
		mu:       &logFileMutex,
		path:     path,
		maxBytes: 1024,
		cfg:      &Config{LogFile: path, LogRotate: true, MaxLogAge: 30},
	}
	// rotateLocked updates the package-level logFile; restore globals after.
	defer func() {
		logFile = nil
		logFileClosed = true
	}()

	chunk := strings.Repeat("a", 600)
	if _, err := lfc.Write([]byte(chunk)); err != nil {
		t.Fatalf("first write: %v", err)
	}
	// Second write would exceed 1024 bytes -> rotation must happen first.
	if _, err := lfc.Write([]byte(chunk)); err != nil {
		t.Fatalf("second write (rotate): %v", err)
	}
	if _, err := lfc.Write([]byte("tail")); err != nil {
		t.Fatalf("third write: %v", err)
	}
	if err := lfc.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 2 {
		t.Fatalf("expected current + 1 rotated log, got %v", names)
	}
	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read current log: %v", err)
	}
	if string(current) != chunk+"tail" {
		t.Errorf("current log content = %d bytes %q..., want second chunk + tail", len(current), current[:min(10, len(current))])
	}
	for _, name := range names {
		if name == "app.log" {
			continue
		}
		rotated, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read rotated log: %v", err)
		}
		if string(rotated) != chunk {
			t.Errorf("rotated log %s = %d bytes, want first chunk (600)", name, len(rotated))
		}
	}
}
