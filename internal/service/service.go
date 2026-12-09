// Package service implements the main functionality of the teams-green application.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"runtime/metrics"
	"sync"
	"syscall"
	"time"

	"github.com/joncrangle/teams-green/internal/config"
	"github.com/joncrangle/teams-green/internal/websocket"
	"github.com/lxn/win"
	ws "golang.org/x/net/websocket"
)

const (
	healthCheckInterval = 5 * time.Minute
	memoryThreshold     = 100 * 1024 * 1024 // 100MB
	goroutineThreshold  = 50
	maxMissingLogs      = 3
	failureBackoffStart = 10
	maxBackoffSeconds   = 60
	panicRestartDelay   = 10 * time.Second
	maxPanicRestarts    = 5             // Circuit breaker: max restarts per hour
	panicRestartWindow  = 1 * time.Hour // Time window for panic restart tracking
)

// Service manages the teams-green application lifecycle and activity monitoring.
type Service struct {
	config             *config.Config
	state              *websocket.ServiceState
	teamsMgr           *TeamsManager
	lastUserActivity   time.Time
	nextTeamsActivity  time.Time
	activityCheckMutex sync.RWMutex
	panicRestarts      []time.Time
	panicMutex         sync.Mutex
	mainLoopWG         sync.WaitGroup // Tracks main loop goroutine lifecycle
	inputDetector      InputDetector
}

// updateActivityState atomically updates service scheduling timestamps and shared state following
// a successful Teams activity cycle. This reduces lock interleaving between state.Mutex and
// activityCheckMutex and ensures timing and observable state advance together.
func (s *Service) updateActivityState(activityTime time.Time) {
	// Lock order: activityCheckMutex then state.Mutex to avoid potential deadlocks.
	s.activityCheckMutex.Lock()
	s.state.Mutex.Lock()

	s.state.LastActivity = activityTime
	// TeamsWindowCount is recorded by SendKeysToTeams from the actual
	// enumeration (not assumed to be 1 here).
	s.state.FailureStreak = 0
	s.nextTeamsActivity = activityTime.Add(time.Duration(s.config.Interval) * time.Second)

	s.state.Mutex.Unlock()
	s.activityCheckMutex.Unlock()
}

func newTeamsManager(cfg *config.Config) *TeamsManager {
	return &TeamsManager{
		now:                time.Now,
		config:             cfg,
		focusFailures:      make(map[win.HWND]focusFailInfo),
		lastEscalation:     make(map[win.HWND]time.Time),
		escalationCooldown: escalationCooldownDefault,
		windowCache:        &windowCacheWithAtomics{},
		cacheTTL:           windowCacheTTLDefault,
	}
}

// canRestartAfterPanic checks if we should restart after a panic (circuit breaker)
func (s *Service) canRestartAfterPanic() bool {
	s.panicMutex.Lock()
	defer s.panicMutex.Unlock()

	now := time.Now()
	windowStart := now.Add(-panicRestartWindow)

	// Filter to keep only restarts within the window
	var validRestarts []time.Time
	for _, t := range s.panicRestarts {
		if t.After(windowStart) {
			validRestarts = append(validRestarts, t)
		}
	}
	s.panicRestarts = validRestarts

	if len(s.panicRestarts) >= maxPanicRestarts {
		slog.Error("Circuit breaker: too many panic restarts, giving up",
			slog.Int("restarts", len(s.panicRestarts)),
			slog.Duration("window", panicRestartWindow))
		return false
	}

	s.panicRestarts = append(s.panicRestarts, now)
	return true
}

func NewService(cfg *config.Config) *Service {
	// Initialize global logger
	config.InitLogger(cfg)

	state := &websocket.ServiceState{
		State:            "stopped",
		PID:              os.Getpid(),
		Clients:          make(map[*ws.Conn]bool),
		LastActivity:     time.Now(),
		TeamsWindowCount: 0,
		FailureStreak:    0,
		WriteTimeout:     cfg.GetWebSocketWriteTimeout(),
	}

	teamsMgr := newTeamsManager(cfg)

	now := time.Now()
	return &Service{
		config:            cfg,
		state:             state,
		teamsMgr:          teamsMgr,
		lastUserActivity:  now,
		nextTeamsActivity: now.Add(time.Duration(cfg.Interval) * time.Second),
		panicRestarts:     make([]time.Time, 0, maxPanicRestarts),
		mainLoopWG:        sync.WaitGroup{},
		inputDetector:     NewInputDetectorWithThreshold(cfg.GetInputThreshold()),
	}
}

func (s *Service) SetState(newState string, emit bool) {
	s.state.Mutex.Lock()
	s.state.State = newState
	currentPID := s.state.PID
	currentState := s.state.State
	s.state.Mutex.Unlock()

	if emit && s.config.WebSocket {
		websocket.Broadcast(&websocket.Event{
			Service: "teams-green",
			Status:  currentState,
			PID:     currentPID,
			Message: fmt.Sprintf("State changed to %s", currentState),
		}, s.state)
	}
	slog.Info("Service state changed",
		"state", currentState,
		"pid", currentPID)
}

func (s *Service) MainLoop(ctx context.Context, loopTime time.Duration) {
	ticker := time.NewTicker(loopTime)
	defer ticker.Stop()

	// Separate ticker for user activity, polled at a quarter of the input
	// threshold (clamped 100ms–1s) instead of a fixed 500ms: fewer wakeups
	// when the threshold is generous, still responsive when it is tight.
	// This ticker also drives Teams activity (see below), which removes the
	// old phase mismatch that stretched the effective interval up to 2×.
	pollInterval := s.config.GetInputThreshold() / 4
	if pollInterval < 100*time.Millisecond {
		pollInterval = 100 * time.Millisecond
	}
	if pollInterval > time.Second {
		pollInterval = time.Second
	}
	activityTicker := time.NewTicker(pollInterval)
	defer activityTicker.Stop()

	teamsMissingCount := 0

	// Health check tracking
	var lastHealthCheck time.Time

	// Register this goroutine in WaitGroup and ensure it's deregistered
	s.mainLoopWG.Add(1)
	defer s.mainLoopWG.Done()

	// Panic recovery for main loop
	defer func() {
		if r := recover(); r != nil {
			slog.Error("Main loop panic recovered", slog.Any("error", r))
			// Don't restart if context is already done
			if ctx.Err() != nil {
				return
			}
			// Circuit breaker: limit restarts to prevent infinite loop
			if !s.canRestartAfterPanic() {
				slog.Error("Giving up after too many panic restarts")
				return
			}
			// Attempt to restart the loop after a delay, but wake immediately
			// on shutdown instead of sleeping through the full delay.
			select {
			case <-ctx.Done():
				return
			case <-time.After(panicRestartDelay):
			}
			if ctx.Err() == nil {
				slog.Info("Attempting to restart main loop after panic")
				// Register new goroutine before spawning
				s.mainLoopWG.Add(1)
				go func() {
					defer s.mainLoopWG.Done()
					s.MainLoop(ctx, loopTime)
				}()
			}
		}
	}()

	slog.Info("Main loop started",
		slog.Duration("interval", loopTime))

	for {
		select {
		case <-ctx.Done():
			slog.Info("Main loop stopping")
			return
		case <-activityTicker.C:
			// Check context again before processing
			if ctx.Err() != nil {
				return
			}
			// Quick user activity check, then Teams activity if due. Driving
			// this from the fast ticker (not the Interval ticker) means the
			// schedule set by handleUserActivity/updateActivityState is
			// honoured to within one poll interval.
			s.handleUserActivity()
			// Health check here (not on the coarse Interval ticker) so the
			// 5-minute cadence holds even when Interval exceeds it.
			s.handleHealthCheck(time.Now(), &lastHealthCheck)
			if err := s.handleTeamsActivity(ctx, &teamsMissingCount); err != nil {
				s.handleFailure(ctx, err, teamsMissingCount)
			}
		case <-ticker.C:
			// Check context again before processing
			if ctx.Err() != nil {
				slog.Info("Main loop stopping due to context cancellation")
				return
			}

			// Log time until next Teams activity in MM:SS format
			s.activityCheckMutex.RLock()
			timeUntilNext := time.Until(s.nextTeamsActivity)
			s.activityCheckMutex.RUnlock()

			if timeUntilNext > 0 {
				minutes := int(timeUntilNext.Minutes())
				seconds := int(timeUntilNext.Seconds()) % 60
				slog.Debug("Next Teams activity scheduled",
					slog.Int("minutes", minutes),
					slog.Int("seconds", seconds))
			} else {
				slog.Debug("Teams activity ready")
			}

			// (Health check and Teams activity are driven by the faster
			// activity ticker above, not this coarse ticker.)
		}
	}
}

func (s *Service) safeTeamsActivity(ctx context.Context) (err error) {
	// Check context before attempting Teams activity
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Panic recovery for Teams activity
	defer func() {
		if r := recover(); r != nil {
			slog.Error("Teams activity panic recovered", slog.Any("error", r))
			err = fmt.Errorf("teams activity panic: %v", r)
		}
	}()

	// For tests with very short timeouts, don't perform Teams activity
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return s.teamsMgr.SendKeysToTeams(ctx, s.state)
	}
}

func (s *Service) handleHealthCheck(now time.Time, lastHealthCheck *time.Time) {
	if now.Sub(*lastHealthCheck) >= healthCheckInterval {
		s.performHealthCheck()
		*lastHealthCheck = now
	}
}

func (s *Service) handleUserActivity() bool {
	// Check for active input - detects keyboard, mouse, touch
	if s.inputDetector.IsUserInputActive() {
		now := time.Now()
		s.activityCheckMutex.Lock()
		s.lastUserActivity = now
		s.nextTeamsActivity = now.Add(time.Duration(s.config.Interval) * time.Second)
		s.activityCheckMutex.Unlock()
		return true
	}
	return false
}

func (s *Service) handleTeamsActivity(ctx context.Context, teamsMissingCount *int) error {
	// Only attempt Teams activity if interval has elapsed
	if !s.shouldSendTeamsActivity() {
		return nil
	}

	// Attempt Teams activity with error recovery
	if err := s.safeTeamsActivity(ctx); err != nil {
		// Check if this is user input deferral (not an actual failure)
		if !errors.Is(err, ErrUserInputActive) {
			// This is an actual failure. Schedule the next attempt one
			// interval out: handleTeamsActivity now runs on the fast ticker,
			// so without this it would retry on every poll.
			*teamsMissingCount++
			s.state.Mutex.Lock()
			s.state.FailureStreak++
			s.state.Mutex.Unlock()
			s.activityCheckMutex.Lock()
			s.nextTeamsActivity = time.Now().Add(time.Duration(s.config.Interval) * time.Second)
			s.activityCheckMutex.Unlock()

			return err
		}
		// User input detected during Teams activity: retry shortly (the
		// activity poll will keep pushing the deadline out while the user
		// is active); don't count it as a failure.
		s.activityCheckMutex.Lock()
		s.nextTeamsActivity = time.Now().Add(time.Second)
		s.activityCheckMutex.Unlock()
	} else {
		// Success - update activity tracking and advance next scheduled activity
		activityTime := time.Now()
		// If there was a failure streak, log and broadcast before resetting to preserve prior value
		s.state.Mutex.RLock()
		prevStreak := s.state.FailureStreak
		windowCount := s.state.TeamsWindowCount
		pid := s.state.PID
		s.state.Mutex.RUnlock()
		if prevStreak > 0 {
			slog.Info("Teams activity resumed",
				slog.Int("was_failure_streak", prevStreak),
				slog.Int("teams_windows", windowCount))
			if s.config.WebSocket {
				websocket.Broadcast(&websocket.Event{
					Service: "teams-green",
					Status:  "running",
					PID:     pid,
					Message: fmt.Sprintf("Teams activity resumed (found %d windows)", windowCount),
				}, s.state)
			}
		}
		// Atomic state + schedule update
		s.updateActivityState(activityTime)
		*teamsMissingCount = 0
	}
	return nil
}

func (s *Service) handleFailure(ctx context.Context, err error, teamsMissingCount int) {
	if teamsMissingCount <= maxMissingLogs {
		s.state.Mutex.RLock()
		failureStreak := s.state.FailureStreak
		pid := s.state.PID
		s.state.Mutex.RUnlock()

		slog.Warn("⚠️Teams activity failed",
			slog.String("error", err.Error()),
			slog.Int("missing_count", teamsMissingCount),
			slog.Int("failure_streak", failureStreak))
		if s.config.WebSocket {
			websocket.Broadcast(&websocket.Event{
				Service: "teams-green",
				Status:  "warning",
				PID:     pid,
				Message: err.Error(),
			}, s.state)
		}
	}

	// Exponential backoff for excessive failures (4s, 8s, 16s, ... capped at
	// 60s), expressed as scheduling rather than sleeping: sleeping here used
	// to block the poll loop (and thus user-activity detection) for the whole
	// backoff. The fast ticker honours nextTeamsActivity, so we simply push
	// the next attempt out — never earlier than the retry already scheduled
	// by handleTeamsActivity.
	if ctx.Err() != nil {
		return
	}
	s.state.Mutex.RLock()
	streak := s.state.FailureStreak
	s.state.Mutex.RUnlock()
	if streak > failureBackoffStart {
		backoffDuration := failureBackoff(streak)
		slog.Info("Applying failure backoff", slog.Duration("duration", backoffDuration))

		s.activityCheckMutex.Lock()
		if retryAt := time.Now().Add(backoffDuration); s.nextTeamsActivity.Before(retryAt) {
			s.nextTeamsActivity = retryAt
		}
		s.activityCheckMutex.Unlock()
	}
}

// failureBackoff returns the exponential backoff for a failure streak:
// 4s, 8s, 16s, ... capped at maxBackoffSeconds. Pure function for testing.
func failureBackoff(streak int) time.Duration {
	if streak <= failureBackoffStart {
		return 0
	}
	shift := min(streak-failureBackoffStart, 5)
	return min(time.Duration(1<<shift)*2*time.Second, maxBackoffSeconds*time.Second)
}

func (s *Service) shouldSendTeamsActivity() bool {
	s.activityCheckMutex.RLock()
	defer s.activityCheckMutex.RUnlock()
	return time.Now().After(s.nextTeamsActivity)
}

func (s *Service) performHealthCheck() {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("Health check panic recovered", slog.Any("error", r))
		}
	}()

	slog.Debug("Performing health check")

	// Check memory usage via runtime/metrics: ReadMemStats stops the world,
	// and a forced GC against live heap >100MB would not reclaim anything.
	samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(samples)
	var allocBytes uint64
	if len(samples) == 1 && samples[0].Value.Kind() == metrics.KindUint64 {
		allocBytes = samples[0].Value.Uint64()
	}

	if allocBytes > memoryThreshold { // 100MB threshold
		slog.Warn("High memory usage detected",
			slog.Uint64("alloc_mb", allocBytes/1024/1024))
	}

	// Check goroutine count
	goroutineCount := runtime.NumGoroutine()
	if goroutineCount > goroutineThreshold {
		slog.Warn("High goroutine count", slog.Int("count", goroutineCount))
	}

	// Check WebSocket connections if enabled
	if s.config.WebSocket {
		s.state.Mutex.RLock()
		clientCount := len(s.state.Clients)
		s.state.Mutex.RUnlock()

		slog.Debug("Health check completed",
			slog.Uint64("memory_mb", allocBytes/1024/1024),
			slog.Int("goroutines", goroutineCount),
			slog.Int("websocket_clients", clientCount))
	}
}

func (s *Service) Run() error {
	// Setup cancellable context for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start WebSocket server if enabled
	var wsServer *websocket.Server
	if s.config.WebSocket {
		wsServer = websocket.NewServer(s.config.Port, s.state, s.config)
		if err := wsServer.Start(); err != nil {
			return fmt.Errorf("failed to start WebSocket server: %w", err)
		}

		// Graceful server shutdown
		go func() {
			<-ctx.Done()
			wsServer.Stop()
		}()
	}

	// Claim the pidfile: this is both the single-instance guard for
	// foreground/direct `run` invocations and the readiness signal the
	// background launcher waits for.
	if err := claimPidFile(s.config, os.Getpid()); err != nil {
		return fmt.Errorf("failed to claim PID file: %w", err)
	}
	defer removePidFileIfOwned(s.config, os.Getpid())

	// Watcher goroutine: `stop` removes the pidfile to request graceful
	// shutdown (no TerminateProcess needed in the common path), and an
	// unexpected WebSocket Serve failure also shuts the service down rather
	// than leaving a core loop running with a dead server.
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if wsServer != nil {
					if err := wsServer.ServeError(); err != nil {
						slog.Error("WebSocket server failed, shutting down", slog.String("error", err.Error()))
						cancel()
						return
					}
				}
				if info, err := readPidFile(s.config.PidFile()); err != nil || info.pid != os.Getpid() {
					slog.Info("PID file removed or replaced, shutting down")
					cancel()
					return
				}
			}
		}
	}()

	s.SetState("running", s.config.WebSocket)

	// Start main loop. Pre-register with the WaitGroup before spawning:
	// MainLoop also Adds/Dones itself (so direct callers in tests are safe),
	// and this pre-Add guarantees Wait() below cannot return before the
	// goroutine has even been scheduled.
	s.mainLoopWG.Add(1)
	go func() {
		defer s.mainLoopWG.Done()
		s.MainLoop(ctx, time.Duration(s.config.Interval)*time.Second)
	}()

	// Wait for shutdown: OS signal, or the pidfile watcher cancelling ctx.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	select {
	case <-sigs:
		signal.Stop(sigs)
	case <-ctx.Done():
		signal.Stop(sigs)
	}

	slog.Info("Shutting down service")
	cancel()
	s.SetState("stopped", s.config.WebSocket)

	// Wait for main loop goroutines to finish
	s.mainLoopWG.Wait()

	// Properly close log files
	config.CloseLogFile()
	return nil
}
