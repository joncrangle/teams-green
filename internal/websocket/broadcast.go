package websocket

import (
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/net/websocket"
)

// sendToConn applies a fresh write deadline to every send. Without the
// deadline a single stalled client can block the caller (often the main
// loop) forever; without refreshing it, a deadline set by an earlier direct
// send (e.g. a pong) would eventually expire and poison later broadcasts to
// a healthy client. Concurrent sends are safe: x/net/websocket.Conn
// serialises frame writes per connection internally.
func (s *ServiceState) sendToConn(conn *websocket.Conn, msg string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if err := conn.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	return websocket.Message.Send(conn, msg)
}

// Broadcast sends an event to all connected WebSocket clients.
// It handles JSON marshaling, client cleanup, and error recovery.
// The function is thread-safe and snapshots clients under a read lock
// before sending to avoid holding the lock during network I/O.
func Broadcast(e *Event, state *ServiceState) {
	// Set timestamp for the event
	e.Timestamp = time.Now()

	// Snapshot clients (and live counters) under read lock to avoid holding
	// the lock during network I/O.
	state.Mutex.RLock()
	clients := make([]*websocket.Conn, 0, len(state.Clients))
	for conn := range state.Clients {
		clients = append(clients, conn)
	}
	e.TeamsWindowCount = state.TeamsWindowCount
	e.FailureStreak = state.FailureStreak
	writeTimeout := state.WriteTimeout
	state.Mutex.RUnlock()

	// Marshal the event to JSON
	data, err := json.Marshal(e)
	if err != nil {
		slog.Error("Failed to marshal event to JSON",
			slog.String("error", err.Error()),
			slog.String("event_type", e.Service))
		return
	}
	msg := string(data)

	// Send to all clients outside the lock. Each send is deadline-bounded
	// (in sendToConn) so one dead client cannot stall the broadcast loop;
	// sends to different clients still happen sequentially, but a hung
	// client now only delays others by at most the write timeout.
	var disconnected []*websocket.Conn //nolint:gosimple // clearer than inline slice
	wg := sync.WaitGroup{}
	disconnectedMu := sync.Mutex{}
	for _, conn := range clients {
		wg.Add(1)
		go func(conn *websocket.Conn) {
			defer wg.Done()
			if err := state.sendToConn(conn, msg, writeTimeout); err != nil {
				slog.Debug("WebSocket client disconnected during broadcast, cleaning up",
					slog.String("error", err.Error()))
				disconnectedMu.Lock()
				disconnected = append(disconnected, conn)
				disconnectedMu.Unlock()
			}
		}(conn)
	}
	wg.Wait()

	// Clean up disconnected clients under write lock
	if len(disconnected) > 0 {
		state.Mutex.Lock()
		for _, conn := range disconnected {
			if _, ok := state.Clients[conn]; ok {
				conn.Close()
				delete(state.Clients, conn)
			}
		}
		state.Mutex.Unlock()

		slog.Debug("Cleaned up disconnected WebSocket clients",
			slog.Int("disconnected_count", len(disconnected)))
	}
}
