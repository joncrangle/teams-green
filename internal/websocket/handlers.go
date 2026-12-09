package websocket

import (
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/joncrangle/teams-green/internal/config"
	"golang.org/x/net/websocket"
	"golang.org/x/time/rate"
)

// Event represents a WebSocket message exchanged between the service and clients.
// It contains service status information and control messages like ping/pong.
type Event struct {
	Service          string    `json:"service"`                  // Service name (e.g., "teams-green")
	Status           string    `json:"status"`                   // Current service status
	PID              int       `json:"pid"`                      // Process ID of the service
	Timestamp        time.Time `json:"timestamp"`                // When the event was created
	Message          string    `json:"message,omitempty"`        // Optional human-readable message
	Type             string    `json:"type,omitempty"`           // Message type: "ping", "pong", "status", "keepalive"
	TeamsWindowCount int       `json:"teams_windows,omitempty"`  // Detected Teams windows (populated by Broadcast/sendInitialState)
	FailureStreak    int       `json:"failure_streak,omitempty"` // Consecutive Teams-activity failures
}

const (
	maxConnections = 50        // Limit concurrent connections
	maxMessageSize = 10 * 1024 // 10KB maximum message size (DoS protection)
)

const (
	messagesPerSecond = 10
	rateBurstSize     = 20
)

// HandleConnection manages a WebSocket client connection with proper lifecycle management,
// connection limits, keep-alive handling, and message processing.
func HandleConnection(ws *websocket.Conn, state *ServiceState, config config.ConfigProvider) {
	// Bound frame payloads BEFORE any receive buffers them: the length check
	// in the read loop runs after Message.Receive has already allocated the
	// whole frame, so MaxPayloadBytes is what actually caps memory use.
	ws.MaxPayloadBytes = maxMessageSize

	// Check and enforce connection limits
	if !checkConnectionLimit(ws, state) {
		return
	}

	// Register client and send initial state
	setupClientConnection(ws, state, config)

	// Set up cleanup handler
	defer cleanupClientConnection(ws, state)

	// Handle incoming messages
	handleClientMessages(ws, state, config)
}

// checkConnectionLimit enforces the maximum number of concurrent connections.
// Uses atomic compare-and-swap to prevent race conditions.
func checkConnectionLimit(ws *websocket.Conn, state *ServiceState) bool {
	for {
		current := atomic.LoadInt32(&state.activeConnections)
		if current >= maxConnections {
			slog.Warn("Connection rejected - too many active connections",
				slog.Int("active", int(current)),
				slog.Int("max", maxConnections))
			ws.Close()
			return false
		}
		// Try to increment atomically
		if atomic.CompareAndSwapInt32(&state.activeConnections, current, current+1) {
			return true
		}
		// CAS failed, retry loop
	}
}

func getRemoteAddr(ws *websocket.Conn) string {
	if ws != nil && ws.Request() != nil {
		return ws.Request().RemoteAddr
	}
	return "unknown"
}

// setupClientConnection registers the client and sends the current service state.
func setupClientConnection(ws *websocket.Conn, state *ServiceState, config config.ConfigProvider) {
	// Register client (initialise the map so a zero-value ServiceState is safe)
	state.Mutex.Lock()
	if state.Clients == nil {
		state.Clients = make(map[*websocket.Conn]bool)
	}
	state.Clients[ws] = true
	clientCount := len(state.Clients)
	state.Mutex.Unlock()

	slog.Info("WebSocket client connected",
		slog.String("remote_addr", getRemoteAddr(ws)),
		slog.Int("total_clients", clientCount),
		slog.Int("active_connections", int(atomic.LoadInt32(&state.activeConnections))))

	// Send current service state to new client
	sendInitialState(ws, state, config)
}

// sendInitialState sends the current service status to a newly connected client.
func sendInitialState(ws *websocket.Conn, state *ServiceState, config config.ConfigProvider) {
	state.Mutex.RLock()
	currentEvent := Event{
		Service:          "teams-green",
		Status:           state.State,
		PID:              state.PID,
		Type:             "status",
		Timestamp:        time.Now(),
		TeamsWindowCount: state.TeamsWindowCount,
		FailureStreak:    state.FailureStreak,
	}
	state.Mutex.RUnlock()
	if msg, err := json.Marshal(currentEvent); err == nil {
		_ = state.sendToConn(ws, string(msg), config.GetWebSocketWriteTimeout())
	}
}

// cleanupClientConnection removes the client from the registry and closes the connection.
func cleanupClientConnection(ws *websocket.Conn, state *ServiceState) {
	atomic.AddInt32(&state.activeConnections, -1)

	state.Mutex.Lock()
	delete(state.Clients, ws)
	remainingClients := len(state.Clients)
	state.Mutex.Unlock()

	ws.Close()
	slog.Info("WebSocket client disconnected",
		slog.String("remote_addr", getRemoteAddr(ws)),
		slog.Int("remaining_clients", remainingClients),
		slog.Int("active_connections", int(atomic.LoadInt32(&state.activeConnections))))
}

// handleClientMessages processes incoming WebSocket messages in a loop.
func handleClientMessages(ws *websocket.Conn, state *ServiceState, config config.ConfigProvider) {
	connLimiter := rate.NewLimiter(rate.Limit(messagesPerSecond), rateBurstSize)
	readTimeout := config.GetWebSocketReadTimeout()
	idleTimeout := config.GetWebSocketIdleTimeout()
	lastMsg := time.Now()
	for {
		// Each read is bounded by the read timeout, and by the idle timeout
		// when that is shorter, so the idle deadline is honoured instead of
		// configured-but-unused. A read timeout before the idle deadline
		// simply loops and re-arms.
		deadline := readTimeout
		if idleTimeout > 0 {
			if untilIdle := idleTimeout - time.Since(lastMsg); untilIdle < deadline {
				deadline = untilIdle
			}
			if deadline <= 0 && time.Since(lastMsg) >= idleTimeout {
				slog.Debug("WebSocket idle timeout, closing connection",
					slog.String("remote_addr", getRemoteAddr(ws)),
					slog.Duration("idle", time.Since(lastMsg)))
				return
			}
		}
		if err := ws.SetReadDeadline(time.Now().Add(deadline)); err != nil {
			slog.Debug("Failed to set read deadline", slog.String("error", err.Error()))
			return
		}

		var msg string
		err := websocket.Message.Receive(ws, &msg)
		if err != nil {
			if isTimeoutError(err) && idleTimeout > 0 && time.Since(lastMsg) < idleTimeout {
				continue // read deadline hit, but client is not idle-expired yet
			}
			handleReceiveError(err, ws, state)
			return
		}
		lastMsg = time.Now()

		// Check message size (MaxPayloadBytes already bounds allocation)
		if len(msg) >= maxMessageSize {
			slog.Warn("Message too large, closing connection",
				slog.Int("size", len(msg)),
				slog.Int("max", maxMessageSize),
				slog.String("remote_addr", getRemoteAddr(ws)))
			ws.Close()
			return
		}

		// Rate limit check before processing
		if !connLimiter.Allow() {
			slog.Debug("Rate limit exceeded, dropping message",
				slog.String("remote_addr", getRemoteAddr(ws)))
			continue
		}

		// Process message
		if err := handleMessage(ws, msg, state, config); err != nil {
			slog.Debug("Error handling message",
				slog.String("error", err.Error()),
				slog.String("remote_addr", getRemoteAddr(ws)))
		}
	}
}

// handleReceiveError processes WebSocket receive errors appropriately.
func handleReceiveError(err error, ws *websocket.Conn, _ *ServiceState) {
	if err == io.EOF {
		return // Clean disconnect
	}

	if isTimeoutError(err) {
		slog.Debug("WebSocket read timeout (client may be idle)",
			slog.String("remote_addr", getRemoteAddr(ws)))
	} else {
		slog.Debug("WebSocket read error",
			slog.String("error", err.Error()),
			slog.String("remote_addr", getRemoteAddr(ws)))
	}
}

// handleMessage processes incoming WebSocket messages.
func handleMessage(ws *websocket.Conn, msg string, state *ServiceState, config config.ConfigProvider) error {
	// Try to parse as JSON event
	var event Event
	if err := json.Unmarshal([]byte(msg), &event); err != nil {
		// Log malformed JSON at debug level for troubleshooting
		slog.Debug("Malformed WebSocket message",
			slog.String("error", err.Error()),
			slog.String("remote_addr", getRemoteAddr(ws)))
		return nil
	}

	// Handle ping messages by sending a pong response (for client compatibility)
	if event.Type == "ping" {
		state.Mutex.RLock()
		pongEvent := Event{
			Service:          "teams-green",
			Status:           state.State,
			PID:              state.PID,
			Message:          "pong",
			Type:             "pong",
			Timestamp:        time.Now(),
			TeamsWindowCount: state.TeamsWindowCount,
			FailureStreak:    state.FailureStreak,
		}
		state.Mutex.RUnlock()
		if pongMsg, err := json.Marshal(pongEvent); err == nil {
			return state.sendToConn(ws, string(pongMsg), config.GetWebSocketWriteTimeout())
		}
	}

	return nil
}

// isTimeoutError checks if the error is a timeout-related error by examining the error message.
func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "timeout") || strings.Contains(err.Error(), "i/o timeout")
}
