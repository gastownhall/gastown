package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// RestartTrackerConfig holds configurable parameters for restart tracking.
// All fields have sensible defaults if zero-valued.
type RestartTrackerConfig struct {
	// InitialBackoff is the delay before the first retry (default 30s).
	InitialBackoff time.Duration `json:"initial_backoff,omitempty"`

	// MaxBackoff is the maximum backoff delay (default 10m).
	MaxBackoff time.Duration `json:"max_backoff,omitempty"`

	// BackoffMultiplier scales the backoff on each retry (default 2.0).
	BackoffMultiplier float64 `json:"backoff_multiplier,omitempty"`

	// CrashLoopWindow is the time window for counting crash-loop restarts (default 15m).
	CrashLoopWindow time.Duration `json:"crash_loop_window,omitempty"`

	// CrashLoopCount is how many restarts within the window trigger crash-loop state (default 5).
	CrashLoopCount int `json:"crash_loop_count,omitempty"`

	// StabilityPeriod is how long an agent must run without restarting
	// before its backoff resets (default 30m).
	StabilityPeriod time.Duration `json:"stability_period,omitempty"`

	// PauseBackoff is the fixed delay applied when an agent is paused due
	// to a transient external limit (e.g., Claude usage-limit reached)
	// rather than a true crash. Does not escalate and does not count toward
	// the crash-loop fault budget. Default 60s — long enough for the
	// quota_dog patrol to rotate accounts (5m cadence), short enough to
	// recover quickly when the limit resets.
	PauseBackoff time.Duration `json:"pause_backoff,omitempty"`

	// CrashLoopTTL is the maximum time a crash-loop flag (CrashLoopSince)
	// may persist once its backoff has expired, for agents NOT observed
	// healthy (hq-2tkg). Previously the flag only cleared via manual
	// 'gt daemon clear-backoff', which disabled the auto-restart safety net
	// indefinitely (2026-12-16 overnight: the deacon's flag held 8+ hours
	// past backoff_until expiry while the deacon was alive and healthy).
	// With a TTL the guard hold is bounded: after the TTL the flag clears,
	// one restart attempt is allowed, and a genuine crash loop re-escalates
	// within CrashLoopWindow. Default 30m.
	CrashLoopTTL time.Duration `json:"crash_loop_ttl,omitempty"`
}

// DefaultRestartTrackerConfig returns the default restart tracker configuration.
func DefaultRestartTrackerConfig() RestartTrackerConfig {
	return RestartTrackerConfig{
		InitialBackoff:    30 * time.Second,
		MaxBackoff:        10 * time.Minute,
		BackoffMultiplier: 2.0,
		CrashLoopWindow:   15 * time.Minute,
		CrashLoopCount:    5,
		StabilityPeriod:   30 * time.Minute,
		PauseBackoff:      60 * time.Second,
		CrashLoopTTL:      30 * time.Minute,
	}
}

// withDefaults returns a config with zero fields filled from defaults.
func (c RestartTrackerConfig) withDefaults() RestartTrackerConfig {
	d := DefaultRestartTrackerConfig()
	if c.InitialBackoff <= 0 {
		c.InitialBackoff = d.InitialBackoff
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = d.MaxBackoff
	}
	if c.BackoffMultiplier <= 0 {
		c.BackoffMultiplier = d.BackoffMultiplier
	}
	if c.CrashLoopWindow <= 0 {
		c.CrashLoopWindow = d.CrashLoopWindow
	}
	if c.CrashLoopCount <= 0 {
		c.CrashLoopCount = d.CrashLoopCount
	}
	if c.StabilityPeriod <= 0 {
		c.StabilityPeriod = d.StabilityPeriod
	}
	if c.PauseBackoff <= 0 {
		c.PauseBackoff = d.PauseBackoff
	}
	if c.CrashLoopTTL <= 0 {
		c.CrashLoopTTL = d.CrashLoopTTL
	}
	return c
}

// RestartTracker tracks agent restart attempts with exponential backoff.
// This prevents runaway restart loops when an agent keeps crashing.
type RestartTracker struct {
	mu       sync.RWMutex
	townRoot string
	config   RestartTrackerConfig
	state    *RestartState
}

// RestartState persists restart tracking data.
type RestartState struct {
	Agents map[string]*AgentRestartInfo `json:"agents"`
}

// AgentRestartInfo tracks restart info for a single agent.
type AgentRestartInfo struct {
	LastRestart    time.Time `json:"last_restart"`
	RestartCount   int       `json:"restart_count"`
	BackoffUntil   time.Time `json:"backoff_until"`
	CrashLoopSince time.Time `json:"crash_loop_since,omitempty"`
}

// NewRestartTracker creates a new restart tracker with the given config.
// Zero-valued config fields are filled with defaults.
func NewRestartTracker(townRoot string, cfg RestartTrackerConfig) *RestartTracker {
	return &RestartTracker{
		townRoot: townRoot,
		config:   cfg.withDefaults(),
		state:    &RestartState{Agents: make(map[string]*AgentRestartInfo)},
	}
}

// restartStateFile returns the path to the restart state file.
func (rt *RestartTracker) restartStateFile() string {
	return filepath.Join(rt.townRoot, "daemon", "restart_state.json")
}

// Load loads the restart state from disk.
func (rt *RestartTracker) Load() error {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	data, err := os.ReadFile(rt.restartStateFile())
	if err != nil {
		if os.IsNotExist(err) {
			return nil // No state file yet
		}
		return err
	}

	return json.Unmarshal(data, rt.state)
}

// Save persists the restart state to disk.
func (rt *RestartTracker) Save() error {
	rt.mu.RLock()
	defer rt.mu.RUnlock()

	data, err := json.MarshalIndent(rt.state, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(rt.restartStateFile(), data, 0600)
}

// CanRestart checks if an agent can be restarted (not in backoff).
func (rt *RestartTracker) CanRestart(agentID string) bool {
	rt.mu.RLock()
	defer rt.mu.RUnlock()

	info, exists := rt.state.Agents[agentID]
	if !exists {
		return true
	}

	// Check if in crash loop
	if !info.CrashLoopSince.IsZero() {
		return false
	}

	// Check backoff period
	return time.Now().After(info.BackoffUntil)
}

// RecordRestart records a restart attempt and calculates next backoff.
func (rt *RestartTracker) RecordRestart(agentID string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	now := time.Now()
	info, exists := rt.state.Agents[agentID]
	if !exists {
		info = &AgentRestartInfo{}
		rt.state.Agents[agentID] = info
	}

	// Check if previous restart was stable (long ago)
	if !info.LastRestart.IsZero() && now.Sub(info.LastRestart) > rt.config.StabilityPeriod {
		// Reset backoff - agent was stable
		info.RestartCount = 0
		info.CrashLoopSince = time.Time{}
	}

	info.LastRestart = now
	info.RestartCount++

	// Calculate backoff with exponential increase
	backoffDuration := rt.config.InitialBackoff
	for i := 1; i < info.RestartCount && backoffDuration < rt.config.MaxBackoff; i++ {
		backoffDuration = time.Duration(float64(backoffDuration) * rt.config.BackoffMultiplier)
	}
	if backoffDuration > rt.config.MaxBackoff {
		backoffDuration = rt.config.MaxBackoff
	}
	info.BackoffUntil = now.Add(backoffDuration)

	// Check for crash loop
	if info.RestartCount >= rt.config.CrashLoopCount {
		windowStart := now.Add(-rt.config.CrashLoopWindow)
		if info.LastRestart.After(windowStart) {
			info.CrashLoopSince = now
		}
	}
}

// RecordPause records that an agent is paused due to a transient external
// limit (e.g., Claude usage-limit reached) rather than a crashing.
//
// Applies the fixed PauseBackoff delay without escalating, and does NOT
// increment RestartCount or set CrashLoopSince. Use this when the agent's
// failure is a rate-limit response — restarts under these conditions are
// not a sign of instability and should not count against the crash-loop
// fault budget.
func (rt *RestartTracker) RecordPause(agentID string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	now := time.Now()
	info, exists := rt.state.Agents[agentID]
	if !exists {
		info = &AgentRestartInfo{}
		rt.state.Agents[agentID] = info
	}

	info.LastRestart = now
	info.BackoffUntil = now.Add(rt.config.PauseBackoff)
}

// RecordSuccess records that an agent is running successfully.
// Call this periodically for healthy agents to reset their backoff.
func (rt *RestartTracker) RecordSuccess(agentID string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	info, exists := rt.state.Agents[agentID]
	if !exists {
		return
	}

	// If agent has been stable for the stability period, reset tracking
	if time.Since(info.LastRestart) > rt.config.StabilityPeriod {
		info.RestartCount = 0
		info.CrashLoopSince = time.Time{}
		info.BackoffUntil = time.Time{}
	}
}

// IsInCrashLoop returns true if the agent is detected as crash-looping.
func (rt *RestartTracker) IsInCrashLoop(agentID string) bool {
	rt.mu.RLock()
	defer rt.mu.RUnlock()

	info, exists := rt.state.Agents[agentID]
	if !exists {
		return false
	}
	return !info.CrashLoopSince.IsZero()
}

// AutoClearExpiredCrashLoop implements the hq-2tkg auto-clear of stale
// crash-loop backoff state. The crash-loop flag (CrashLoopSince) previously
// held the restart guard until a human ran 'gt daemon clear-backoff' — the
// 2026-12-16 overnight incident left the deacon's auto-restart safety net
// disabled for 8+ hours AFTER backoff_until expired, while the deacon was
// alive and healthy (the flag was set by a false-positive stuck kill).
//
// The flag now auto-clears when BOTH conditions hold:
//
//  1. backoff_until has passed — no active backoff window; and
//  2. either:
//     a. the agent is observed healthy (caller-supplied liveness probe:
//     fresh heartbeat or live pane frontend). The flag is then stale,
//     typically left by a false-positive kill of a working agent; or
//     b. the flag has aged past CrashLoopTTL — a bounded hold for genuinely
//     unhealthy/dead agents so the restart safety net re-engages instead of
//     waiting forever for manual intervention.
//
// healthy must be supplied by the caller: the tracker itself has no liveness
// signal. Returns whether state was cleared and a short reason for logging.
func (rt *RestartTracker) AutoClearExpiredCrashLoop(agentID string, healthy bool, now time.Time) (bool, string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	info, exists := rt.state.Agents[agentID]
	if !exists || info.CrashLoopSince.IsZero() {
		return false, ""
	}
	if now.Before(info.BackoffUntil) {
		// Backoff window still active — the guard stays engaged; this is the
		// restart-throttling the crash-loop state exists for.
		return false, ""
	}

	if healthy {
		rt.clearCrashLoopLocked(info)
		return true, "agent observed healthy after backoff expiry"
	}
	if now.Sub(info.CrashLoopSince) >= rt.config.CrashLoopTTL {
		rt.clearCrashLoopLocked(info)
		return true, fmt.Sprintf("crash-loop flag aged past %s TTL", rt.config.CrashLoopTTL)
	}
	return false, ""
}

// clearCrashLoopLocked zeroes the crash-loop bookkeeping for an agent.
// Caller must hold rt.mu.
func (rt *RestartTracker) clearCrashLoopLocked(info *AgentRestartInfo) {
	info.CrashLoopSince = time.Time{}
	info.RestartCount = 0
	info.BackoffUntil = time.Time{}
}

// GetBackoffRemaining returns how long until the agent can be restarted.
func (rt *RestartTracker) GetBackoffRemaining(agentID string) time.Duration {
	rt.mu.RLock()
	defer rt.mu.RUnlock()

	info, exists := rt.state.Agents[agentID]
	if !exists {
		return 0
	}

	remaining := time.Until(info.BackoffUntil)
	if remaining < 0 {
		return 0
	}
	return remaining
}

// ClearCrashLoop manually clears the crash loop state for an agent.
func (rt *RestartTracker) ClearCrashLoop(agentID string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	if info, exists := rt.state.Agents[agentID]; exists {
		rt.clearCrashLoopLocked(info)
	}
}

// ClearAgentBackoff clears the crash loop and backoff state for an agent on disk.
// Used by 'gt daemon clear-backoff' to reset an agent stuck in crash loop.
// The daemon reloads this on next heartbeat (or immediately on SIGUSR2).
func ClearAgentBackoff(townRoot, agentID string) error {
	rt := NewRestartTracker(townRoot, RestartTrackerConfig{})
	if err := rt.Load(); err != nil {
		return fmt.Errorf("loading restart state: %w", err)
	}
	rt.ClearCrashLoop(agentID)
	return rt.Save()
}
