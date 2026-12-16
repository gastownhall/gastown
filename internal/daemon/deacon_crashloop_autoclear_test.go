package daemon

// hq-2tkg daemon-level tests: the crash-loop guard must auto-clear stale
// expired backoff state so an expired backoff can never disable the deacon's
// auto-restart safety net indefinitely.
//
// Evidence (2026-12-16 overnight, hq-2tkg): stuck-agent-dog falsely killed the
// deacon at 00:48:56Z; after 5 restarts the crash-loop flag was set; backoff
// expired at 00:57:15Z but the flag persisted for 8+ hours — every heartbeat
// logged "Deacon is in crash loop, skipping restart" / "skipping heartbeat kill
// check" while the deacon was alive and healthy. Had the deacon actually died
// in that window, the kill check would have stayed disabled.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// setupCrashLoopTest builds a stuck-test daemon whose restart tracker holds
// the deacon in crash-loop state, and returns the town root so tests can
// assert the persisted state file.
func setupCrashLoopTest(t *testing.T, panePID string, backoffAgo, sinceAgo time.Duration) (*stuckTestEnv, string) {
	t.Helper()
	env := setupStuckTest(t, panePID, nil)

	// RestartTracker.Save writes <townRoot>/daemon/restart_state.json; the
	// directory must exist (as it does in production /gt/daemon).
	if err := os.MkdirAll(filepath.Join(env.townRoot, "daemon"), 0o755); err != nil {
		t.Fatalf("mkdir daemon state dir: %v", err)
	}

	now := time.Now()
	rt := NewRestartTracker(env.townRoot, RestartTrackerConfig{})
	rt.state.Agents["deacon"] = &AgentRestartInfo{
		LastRestart:    now.Add(-sinceAgo),
		RestartCount:   5,
		BackoffUntil:   now.Add(-backoffAgo),
		CrashLoopSince: now.Add(-sinceAgo),
	}
	if err := rt.Save(); err != nil {
		t.Fatalf("save initial restart state: %v", err)
	}
	env.daemon.restartTracker = rt
	return env, env.townRoot
}

// persistedCrashLoopSince reads the on-disk restart state and returns the
// deacon's CrashLoopSince (zero value when cleared or absent).
func persistedCrashLoopSince(t *testing.T, townRoot string) (time.Time, int) {
	t.Helper()
	rt := NewRestartTracker(townRoot, RestartTrackerConfig{})
	if err := rt.Load(); err != nil {
		t.Fatalf("reload restart state: %v", err)
	}
	info, ok := rt.state.Agents["deacon"]
	if !ok {
		return time.Time{}, 0
	}
	return info.CrashLoopSince, info.RestartCount
}

// TestCheckDeaconHeartbeat_CrashLoopGuard_AutoClearsOnFreshHeartbeat: the
// overnight false-positive shape — crash-loop flag set by a kill of a healthy
// deacon, backoff expired, deacon now heartbeating fresh. The guard must
// auto-clear (healthy signal) instead of skipping the kill check forever.
func TestCheckDeaconHeartbeat_CrashLoopGuard_AutoClearsOnFreshHeartbeat(t *testing.T) {
	// Dead pane pid: the healthy verdict must come from the fresh heartbeat,
	// not the pane signal.
	env, townRoot := setupCrashLoopTest(t, deadPanePID(t), 30*time.Minute, 40*time.Minute)
	writeDeaconHeartbeat(t, townRoot, 1*time.Minute) // fresh — within stale threshold

	env.daemon.checkDeaconHeartbeat()

	out := env.log()
	if !strings.Contains(out, "Auto-cleared expired crash-loop backoff") {
		t.Errorf("expected auto-clear log, got:\n%s", out)
	}
	if strings.Contains(out, "skipping heartbeat kill check") {
		t.Errorf("guard must not skip the kill check after auto-clear, got:\n%s", out)
	}
	if strings.Contains(out, "STUCK DEACON") {
		t.Errorf("fresh heartbeat must not flag the deacon stuck, got:\n%s", out)
	}
	if env.killSessionCalls() != 0 {
		t.Errorf("healthy deacon must not be killed, kill calls:\n%s", out)
	}
	since, count := persistedCrashLoopSince(t, townRoot)
	if !since.IsZero() || count != 0 {
		t.Errorf("crash-loop state not persisted as cleared: since=%v count=%d", since, count)
	}
}

// TestCheckDeaconHeartbeat_CrashLoopGuard_TTLClearThenKillProceeds reproduces
// the bead's IMPACT scenario: the deacon is genuinely stuck (very stale
// heartbeat, dead pane), the crash-loop flag's backoff expired, and the flag
// has aged past the TTL. Before hq-2tkg the guard skipped the kill check
// forever; after the TTL auto-clear the safety net must fire again.
func TestCheckDeaconHeartbeat_CrashLoopGuard_TTLClearThenKillProceeds(t *testing.T) {
	env, townRoot := setupCrashLoopTest(t, deadPanePID(t), 35*time.Minute, 45*time.Minute)
	writeDeaconHeartbeat(t, townRoot, 25*time.Minute) // very stale (> 20m default)

	env.daemon.checkDeaconHeartbeat()

	out := env.log()
	if !strings.Contains(out, "Auto-cleared expired crash-loop backoff") {
		t.Errorf("expected TTL auto-clear log, got:\n%s", out)
	}
	if strings.Contains(out, "skipping heartbeat kill check") {
		t.Errorf("kill check must run after TTL auto-clear, got:\n%s", out)
	}
	if !strings.Contains(out, "killing stuck Deacon session") {
		t.Errorf("safety net must fire after TTL auto-clear, got:\n%s", out)
	}
	if env.killSessionCalls() == 0 {
		t.Errorf("expected kill-session call, got none:\n%s", out)
	}
	since, _ := persistedCrashLoopSince(t, townRoot)
	if !since.IsZero() {
		t.Errorf("crash-loop state not persisted as cleared: since=%v", since)
	}
}

// TestCheckDeaconHeartbeat_CrashLoopGuard_HoldsWhileBackoffActive: while the
// backoff window is still open the guard must keep holding — auto-clear only
// applies to EXPIRED backoff.
func TestCheckDeaconHeartbeat_CrashLoopGuard_HoldsWhileBackoffActive(t *testing.T) {
	// Backoff 5 minutes into the future; flag aged 10m (within TTL too, so
	// neither clear path may fire).
	env, townRoot := setupCrashLoopTest(t, deadPanePID(t), -5*time.Minute, 10*time.Minute)
	writeDeaconHeartbeat(t, townRoot, 25*time.Minute) // would kill if the guard released

	env.daemon.checkDeaconHeartbeat()

	out := env.log()
	if !strings.Contains(out, "skipping heartbeat kill check") {
		t.Errorf("guard must hold while backoff is active, got:\n%s", out)
	}
	if strings.Contains(out, "Auto-cleared expired crash-loop backoff") {
		t.Errorf("no auto-clear while backoff is active, got:\n%s", out)
	}
	if env.killSessionCalls() != 0 {
		t.Errorf("must not kill while the guard holds, kill calls:\n%s", out)
	}
	since, count := persistedCrashLoopSince(t, townRoot)
	if since.IsZero() || count != 5 {
		t.Errorf("state must be untouched while backoff active: since=%v count=%d", since, count)
	}
}

// TestEnsureDeaconRunning_CrashLoopGuard_AutoClearsViaLivePane: the exact
// overnight log message ("Deacon is in crash loop, skipping restart") came
// from ensureDeaconRunning. With the backoff expired and the pane frontend
// alive (no heartbeat file yet after a restart), the guard must auto-clear via
// the pane liveness signal and proceed to startup.
func TestEnsureDeaconRunning_CrashLoopGuard_AutoClearsViaLivePane(t *testing.T) {
	env, townRoot := setupCrashLoopTest(t, livePanePID(t), 30*time.Minute, 40*time.Minute)
	// No heartbeat file: health must come from the live pane frontend.

	env.daemon.ensureDeaconRunning()

	out := env.log()
	if !strings.Contains(out, "Auto-cleared expired crash-loop backoff") {
		t.Errorf("expected auto-clear log, got:\n%s", out)
	}
	if strings.Contains(out, "skipping restart") {
		t.Errorf("startup must not be skipped after auto-clear, got:\n%s", out)
	}
	since, _ := persistedCrashLoopSince(t, townRoot)
	if !since.IsZero() {
		t.Errorf("crash-loop state not persisted as cleared: since=%v", since)
	}
}

// TestDeaconObservedHealthy covers the health probe behind the auto-clear.
func TestDeaconObservedHealthy(t *testing.T) {
	t.Run("fresh heartbeat is healthy", func(t *testing.T) {
		env := setupStuckTest(t, deadPanePID(t), nil)
		writeDeaconHeartbeat(t, env.townRoot, 1*time.Minute)
		if !env.daemon.deaconObservedHealthy() {
			t.Error("fresh heartbeat must read healthy")
		}
	})
	t.Run("live pane is healthy without heartbeat", func(t *testing.T) {
		env := setupStuckTest(t, livePanePID(t), nil)
		if !env.daemon.deaconObservedHealthy() {
			t.Error("live pane frontend must read healthy")
		}
	})
	t.Run("stale heartbeat and dead pane is unhealthy", func(t *testing.T) {
		env := setupStuckTest(t, deadPanePID(t), nil)
		writeDeaconHeartbeat(t, env.townRoot, 25*time.Minute)
		if env.daemon.deaconObservedHealthy() {
			t.Error("stale heartbeat + dead pane must read unhealthy")
		}
	})
	t.Run("no heartbeat and dead pane is unhealthy", func(t *testing.T) {
		env := setupStuckTest(t, deadPanePID(t), nil)
		if env.daemon.deaconObservedHealthy() {
			t.Error("no liveness signal must read unhealthy")
		}
	})
}
