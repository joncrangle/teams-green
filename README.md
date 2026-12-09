# Teams-Green 🟢

Keep that Teams green.

## Overview

Teams-Green runs in the background and periodically sends a key (F15) to keep your Teams status from going idle. It includes optional WebSocket support for real-time status monitoring and control.

## Features

- **Background Service**: Runs in a background process
- **Configurable Intervals**: Set custom activity intervals (default: 150 seconds)
- **Advanced Timing Control**: Fine-tune focus delays and key processing timing
- **Input Safety**: Automatic detection and deferral when user is actively typing or using the mouse
- **Enhanced Activity Detection**: Detects all user input including keyboard, mouse clicks, mouse movement, scroll wheel, and touch input
- **Enhanced Focus Validation**: Multiple safety checks to prevent key leakage to wrong windows
- **WebSocket Server**: Optional real-time monitoring and control via WebSocket API
- **Simple CLI**: Easy start/stop/status/toggle commands
- **Debug Mode**: Foreground execution with detailed logging
- **Process Management**: Automatic PID tracking and cleanup

## Installation

### From Release

1. Download the latest release from the [releases page](https://github.com/joncrangle/teams-green/releases)
2. Extract the ZIP file to your desired location
3. Run `teams-green.exe` from Command Prompt or PowerShell

### Go Install

```bash
go install github.com/joncrangle/teams-green@latest
```

### Mise

```bash
mise use -g go:github.com/joncrangle/teams-green
```

### Build From Source

```bash
git clone https://github.com/joncrangle/teams-green
cd teams-green
just build
```

## Usage

### Basic Commands

```bash
# Start the service (bare `teams-green` with no subcommand is equivalent)
teams-green start

# Stop the service (asks the daemon to shut down gracefully via its pidfile;
# force-terminates only if it does not exit within 3 seconds)
teams-green stop

# Check service status
teams-green status

# Toggle service on/off
teams-green toggle

# Use a non-default PID file location (works on every subcommand, e.g.)
teams-green status --pid-file C:\path\to\custom.pid
```

The PID file defaults to `%LOCALAPPDATA%\teams-green\teams-green.pid`. It is
owned by the running daemon: removing it is also how `stop` requests a graceful
shutdown, so don't delete it for other reasons while the service is running.

### Advanced Options

```bash
# Start with custom interval (seconds)
teams-green start --interval 120

# Start in debug mode (foreground)
teams-green start --debug

# Start with WebSocket server
teams-green start --websocket --port 8765

# Configure timing delays for reliability (milliseconds)
teams-green start --focus-delay 30 --key-process-delay 150

# Conservative timing to prevent pending notifications
teams-green start --focus-delay 25 --restore-delay 20 --key-process-delay 200

# Fast timing for performance (if Teams responds quickly)
teams-green start --focus-delay 10 --key-process-delay 75

# Enable logging to file with rotation (log-file must be an absolute path)
teams-green start --log-file C:\path\to\teams-green.log --log-rotate

# Use JSON logging format
teams-green start --log-format json --log-file C:\path\to\teams-green.log

# Combine options for troubleshooting (debug mode logs to stdout)
teams-green start --debug --focus-delay 50 --key-process-delay 150
```

Without `--log-file`, a background (non-debug) start writes logs to
`teams-green.log` next to the PID file (`%LOCALAPPDATA%\teams-green\` by
default); debug/foreground mode logs to stdout instead.

### WebSocket API

When WebSocket is enabled, connect to `ws://127.0.0.1:8765` to receive real-time events:

```json
{
  "service": "teams-green",
  "status": "running",
  "pid": 1234,
  "message": "Service started",
  "timestamp": "2025-01-20T10:30:00Z",
  "type": "status",
  "teams_windows": 2,
  "failure_streak": 0
}
```

#### Security & Connection Management

- **Localhost Only**: WebSocket server only accepts connections from 127.0.0.1/localhost for security
- **Origin Validation**: Validates Origin headers to prevent cross-site WebSocket hijacking
- **Connection Limits**: Maximum 50 concurrent connections to prevent resource exhaustion
- **Automatic Cleanup**: Disconnected clients are automatically removed from the registry

#### Connection Stability Features

- **Ping/Pong Support**: Send `{"type": "ping"}` to test connection health - server responds with `{"type": "pong"}`
- **Read Timeouts**: 60-second read timeout by default (`--websocket-read-timeout`) to detect inactive connections
- **Extended Timeouts**: 60-second read/write timeouts by default (`--websocket-read-timeout` / `--websocket-write-timeout`), with a 5-minute idle timeout (`--websocket-idle-timeout`) before idle clients are disconnected
- **Graceful Error Handling**: Timeout errors logged at debug level to reduce noise
- **Automatic Reconnection**: Clients should implement reconnection logic for best results

#### Message Types

- `status` - Service state changes and initial connection state
- `ping` - Connection health check request from client
- `pong` - Response to ping messages from server

#### Event Broadcasting

The WebSocket server automatically broadcasts events to all connected clients when:

- Service starts or stops
- Service state changes (including failure warnings and server errors)
- Teams activity resumes after a failure streak

Broadcasts are deadline-bounded per client (a stalled client cannot block the
service) and are sent concurrently across clients.

## Configuration

The service accepts the following flags:

| Flag                  | Short | Default | Description                                                                |
| --------------------- | ----- | ------- | -------------------------------------------------------------------------- |
| `--debug`             | `-d`  | `false` | Run in foreground with debug logging                                       |
| `--interval`          | `-i`  | `150`   | Activity interval in seconds (2.5 minutes)                                 |
| `--websocket`         | `-w`  | `false` | Enable WebSocket server                                                    |
| `--port`              | `-p`  | `8765`  | WebSocket server port                                                      |
| `--focus-delay`       |       | `150`   | Delay after setting focus before sending key (ms)                          |
| `--restore-delay`     |       | `100`   | Delay after restoring minimized window (ms)                                |
| `--key-process-delay` |       | `150`   | Delay before restoring original focus (ms)                                 |
| `--input-threshold`   |       | `2000`  | Consider input active if within this time (ms)                             |
| `--activity-mode`     |       | `focus` | Activity mode: 'focus' (bring Teams forward) or 'global' (no focus change) |
| `--log-format`        |       | `text`  | Log format: text or json                                                   |
| `--log-file`          |       | ``      | Log file path, must be absolute (empty = default log next to PID file; debug mode logs to stdout instead) |
| `--log-rotate`        |       | `false` | Enable log rotation (also rotates during the run, not just at startup)    |
| `--max-log-size`      |       | `10`    | Maximum log file size in MB                                                |
| `--max-log-age`       |       | `30`    | Maximum log file age in days                                               |
| `--pid-file`          |       | ``      | PID file path, all commands (empty = `%LOCALAPPDATA%\teams-green\teams-green.pid`) |
| `--websocket-read-timeout`  |       | `0`     | WebSocket read timeout in seconds (0 = default 60)                         |
| `--websocket-write-timeout` |       | `0`     | WebSocket write timeout in seconds (0 = default 60)                        |
| `--websocket-idle-timeout`  |       | `0`     | WebSocket idle timeout in seconds (0 = default 300)                        |

### Activity Modes

Teams-Green supports two activity modes:

- focus (default): Attempts to locate and focus a Teams window before sending the F15 key. This provides targeted delivery but may cause a brief taskbar highlight or focus flash.
- global: Sends the F15 key as a global input event without changing window focus (it still verifies a Teams window exists). Use this if window flashing is distracting or focus cannot reliably be changed (e.g., strict system policies). Note the key goes to the currently focused application, so effectiveness depends on Teams/the foreground app actually receiving it — verify presence stays green in your setup.

Focus mode safety: the key is only sent after Teams focus is verified. If focus cannot be set, no key is sent (it would otherwise land in your foreground app); the failure counts toward the failure streak/backoff instead.

Example:

```bash
teams-green start --activity-mode global --interval 120
```

### Timing Configuration

The timing delays control how the service interacts with Teams windows:

- **`--focus-delay`**: Time to wait after focusing a Teams window before sending the key. Increase if Teams needs more time to process focus changes.
- **`--restore-delay`**: Time to wait after restoring a minimized Teams window. Increase if Windows is slow to restore windows.
- **`--key-process-delay`**: Time to wait before restoring focus to the original window. **Most important for preventing pending notifications** - increase to 150-200ms if Teams shows pending items.

## Development

### Requirements

- Go 1.27.5 or later (see `go.mod`)
- Windows OS (uses Win32 APIs)
- Just (for task management)

```bash
# See Justfile recipes
just
```

### Project Structure

```
teams-green/
├── cmd/                # CLI commands and root configuration
├── internal/
│   ├── config/         # Configuration and logging setup
│   ├── service/        # Core service logic and Windows integration
│   └── websocket/      # WebSocket server, client management, and event broadcasting
├── .golangci.yml       # Linting configuration
├── .goreleaser.yaml    # Release configuration
└── main.go             # Application entry point
```

## How It Works

Teams-Green works by:

1. **Process Detection**: Locates running Microsoft Teams processes
2. **Smart Activity Detection**: Monitors all user input (keyboard, mouse clicks, mouse movement, scroll wheel, touch) and intelligently resets the activity timer when any interaction is detected
3. **Efficient Resource Usage**: Uses Windows GetLastInputInfo API for comprehensive input detection with minimal system impact
4. **Window Targeting**: Finds and focuses Teams windows with enhanced focus validation
5. **Smart Key Simulation**: Sends F15 keys with configurable timing to prevent pending notifications
6. **Focus Protection**: Multiple validation checks prevent keys from going to wrong windows
7. **Background Operation**: Runs as a detached process with PID file management
8. **Status Monitoring**: Tracks service state and provides real-time feedback

### Key Safety Features

- **Comprehensive Input Detection**: Automatically detects and defers Teams operations when user is actively providing any input (keyboard, mouse clicks, mouse movement, scroll wheel, touch)
- **Activity-Based Timer Reset**: When any user input is detected, the Teams activity interval is reset, ensuring natural user behavior takes precedence
- **Efficient Monitoring**: Single Windows API call (GetLastInputInfo) provides comprehensive input detection with minimal system impact
- **Configurable Sensitivity**: Adjustable input threshold (default 2000ms) to tune detection sensitivity
- **Enhanced Focus Validation**: Double-checks window focus before and after key sending
- **Configurable Timing**: Adjustable delays to work with different system performance levels
- **Post-Send Verification**: Confirms focus state after key operations to detect interference

## Troubleshooting

### Service Won't Start

- Check if Teams is running
- Ensure no other instance is already running: `teams-green status`
- Try running in debug mode: `teams-green start --debug`

### Teams Still Goes Idle

- Reduce the interval: `teams-green start --interval 60`
- Check Windows focus policies and permissions
- Ensure Teams has proper window focus

### Teams Shows Pending Notifications After Key Send

- **Most Common Issue**: Increase key processing delay: `teams-green start --key-process-delay 150`
- Try conservative timing: `teams-green start --focus-delay 30 --key-process-delay 200`
- Run in debug mode to monitor timing: `teams-green start --debug --key-process-delay 150`

### Keys Going to Wrong Applications

- The service includes multiple safety checks to prevent this
- Enhanced input detection now monitors all input types: keyboard, mouse (clicks AND movement), scroll wheel, and touch
- Activity detection automatically resets the interval timer when any user input is detected
- Input threshold can be adjusted with `--input-threshold` flag (increase for more conservative detection)
- Run with debug logging to see protection mechanisms in action

### Performance Issues

- Use faster timing for responsive systems: `teams-green start --focus-delay 10 --key-process-delay 75`
- Increase delays for slower systems: `teams-green start --focus-delay 50 --key-process-delay 200`

### Activity Detection Behavior

- **Mouse Activity**: Any mouse movement, clicking, dragging, or scroll wheel usage will reset the Teams activity timer
- **Keyboard Activity**: Any key press will reset the timer
- **Touch Input**: Touch screen interactions will reset the timer (on supported devices)
- **Efficient Monitoring**: Uses Windows GetLastInputInfo API - single system call detects all input types with millisecond precision
- **Configurable Threshold**: Adjust sensitivity with `--input-threshold` flag (default 2000ms means any input within the last 2000ms is considered "active")
- **Smart Timer Reset**: When activity is detected, the full interval timer is reset (e.g., if the interval is 150s, the next Teams activity is scheduled 150s from the last detected input)

### WebSocket Connection Issues

- **Security Restrictions**: WebSocket server only accepts localhost connections (127.0.0.1) with validated origins
- **Connection Limits**: Maximum 50 concurrent connections - additional connections will be rejected
- **Frequent Disconnections**: The WebSocket implementation includes keep-alive messages and extended timeouts to reduce disconnections
- **Timeout Errors**: These are now logged at debug level - use `--debug` flag to see detailed connection information
- Verify the port is not in use: `netstat -an | findstr 8765`
- Try a different port: `teams-green start --websocket --port 9000`
- Check Windows Firewall settings

### Connection Health Monitoring

- WebSocket connections support ping/pong for health checking
- Clients can send `{"type": "ping"}` to test connection health
- Server responds with `{"type": "pong"}` messages
- Default timeouts are 60 seconds read/write and 5 minutes idle (configurable via `--websocket-*-timeout` flags)
- Automatic client cleanup removes disconnected connections

### Fine-Tuning Timing

**If Teams shows pending notifications:**

```bash
# Start with conservative delays
teams-green start --key-process-delay 200

# Gradually reduce if working well
teams-green start --key-process-delay 150
```

**If Teams doesn't register the activity:**

```bash
# Increase focus delay to ensure Teams processes the focus change
teams-green start --focus-delay 50 --key-process-delay 150
```

**For optimal performance:**

```bash
# Test different combinations based on your system
teams-green start --debug --focus-delay 25 --key-process-delay 125
```

## License

This project is licensed under the MIT License - see the [LICENSE](LICENSE) file for details.

## Disclaimer

Use this tool at your own risk. The author is not responsible for any misuse or damage caused by this software. Always ensure compliance with your organization's IT policies.
