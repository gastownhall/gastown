package daemon

// hq-2tkg tests: crash-loop backoff auto-clear. The crash-loop flag
// (CrashLoopSince) previously held the restart guard until a human ran
// 'gt daemon clear-backoff'; the 2026-12-16 overnight incident left the
// deacon's safety net disabled 8+ hours after backoff_until expired while
// the deacon was healthy. AutoClearExpiredCrashLoop clears the flag once the
// backoff has passed AND the agent is observed healthy, or once the flag ages
// past CrashLoopTTL (bounded hold for dead agents).

import (
	"testing"
	"time"
)

// crashLoopState builds a tracker with one agent in crash-loop state.
func crashLoopState(t *testing.T, cfg RestartTrackerConfig, now time.Time, backoffAgo, sinceAgo time.Duration, restartCount int) *RestartTracker {
	t.Helper()
	rt := NewRestartTracker(t.TempDir(), cfg)
	rt.state.Agents["deacon"] = &AgentRestartInfo{
		LastRestart:    now.Add(-sinceAgo),
		RestartCount:   restartCount,
		BackoffUntil:   now.Add(-backoffAgo),
		CrashLoopSince: now.Add(-sinceAgo),
	}
	return rt
}

func TestDefaultRestartTrackerConfig_CrashLoopTTLDefault(t *testing.T) {
	if got := DefaultRestartTrackerConfig().CrashLoopTTL; got != 30*time.Minute {
		t.Errorf("default CrashLoopTTL = %v, want 30m", got)
	}
}

func TestAutoClearExpiredCrashLoop_HealthyAgentAfterBackoffExpiry(t *testing.T) {
	now := time.Now()
	rt := crashLoopState(t, RestartTrackerConfig{}, now, 30*time.Minute, 40*time.Minute, 5)

	cleared, reason := rt.AutoClearExpiredCrashLoop("deacon", true, now)
	if !cleared {
		t.Fatalf("expected auto-clear for healthy agent with expired backoff, got none (reason %q)", reason)
	}
	if reason == "" {
		t.Error("expected a non-empty clear reason for logging")
	}

	info := rt.state.Agents["deacon"]
	if !info.CrashLoopSince.IsZero() {
		t.Errorf("CrashLoopSince not cleared: %v", info.CrashLoopSince)
	}
	if info.RestartCount != 0 {
		t.Errorf("RestartCount not cleared: %d", info.RestartCount)
	}
	if !info.BackoffUntil.IsZero() {
		t.Errorf("BackoffUntil not cleared: %v", info.BackoffUntil)
	}
	if rt.IsInCrashLoop("deacon") {
		t.Error("IsInCrashLoop still true after auto-clear")
	}
	if !rt.CanRestart("deacon") {
		t.Error("CanRestart still false after auto-clear — safety net still disabled")
	}
}

func TestAutoClearExpiredCrashLoop_HealthyButBackoffActive_HoldsGuard(t *testing.T) {
	now := time.Now()
	// Backoff still in the future (now + 5m): the guard must stay engaged even
	// for a healthy agent — the backoff window is the throttling the state
	// exists for.
	rt := crashLoopState(t, RestartTrackerConfig{}, now, -5*time.Minute, 10*time.Minute, 5)

	cleared, _ := rt.AutoClearExpiredCrashLoop("deacon", true, now)
	if cleared {
		t.Fatal("must not auto-clear while backoff_until is still in the future")
	}
	if !rt.IsInCrashLoop("deacon") {
		t.Error("crash-loop state must be untouched while backoff is active")
	}
}

func TestAutoClearExpiredCrashLoop_UnhealthyWithinTTL_HoldsGuard(t *testing.T) {
	now := time.Now()
	// Backoff expired 31m ago, flag aged 20m — inside the default 30m TTL, so
	// an unhealthy agent keeps the guard engaged until the TTL passes.
	rt := crashLoopState(t, RestartTrackerConfig{}, now, 31*time.Minute, 20*time.Minute, 5)

	cleared, _ := rt.AutoClearExpiredCrashLoop("deacon", false, now)
	if cleared {
		t.Fatal("unhealthy agent within TTL must keep the guard engaged")
	}
	if !rt.IsInCrashLoop("deacon") {
		t.Error("state must be untouched within TTL")
	}
}

func TestAutoClearExpiredCrashLoop_UnhealthyPastTTL_Clears(t *testing.T) {
	now := time.Now()
	// The bead's IMPACT scenario: agent genuinely dead (unhealthy), backoff
	// expired, flag aged past the TTL. The guard must release so the restart
	// safety net re-engages instead of waiting forever for manual intervention.
	rt := crashLoopState(t, RestartTrackerConfig{}, now, 40*time.Minute, 45*time.Minute, 5)

	cleared, reason := rt.AutoClearExpiredCrashLoop("deacon", false, now)
	if !cleared {
		t.Fatal("expected TTL auto-clear for unhealthy aged flag")
	}
	if reason == "" {
		t.Error("expected a non-empty clear reason")
	}
	if rt.IsInCrashLoop("deacon") || !rt.CanRestart("deacon") {
		t.Error("guard must be released after TTL auto-clear")
	}
}

func TestAutoClearExpiredCrashLoop_TTLConfigurable(t *testing.T) {
	now := time.Now()
	cfg := RestartTrackerConfig{CrashLoopTTL: time.Hour}

	// 45m old flag: inside the 1h TTL → hold.
	rt := crashLoopState(t, cfg, now, 40*time.Minute, 45*time.Minute, 5)
	if cleared, _ := rt.AutoClearExpiredCrashLoop("deacon", false, now); cleared {
		t.Fatal("45m-old flag must hold under a 1h TTL")
	}
	// 65m old flag: past the TTL → clear.
	rt = crashLoopState(t, cfg, now, 60*time.Minute, 65*time.Minute, 5)
	if cleared, _ := rt.AutoClearExpiredCrashLoop("deacon", false, now); !cleared {
		t.Fatal("65m-old flag must clear under a 1h TTL")
	}
}

func TestAutoClearExpiredCrashLoop_NoCrashLoop_NoOp(t *testing.T) {
	now := time.Now()
	rt := NewRestartTracker(t.TempDir(), RestartTrackerConfig{})

	// Unknown agent.
	if cleared, reason := rt.AutoClearExpiredCrashLoop("deacon", true, now); cleared || reason != "" {
		t.Errorf("unknown agent must be a no-op, got cleared=%v reason=%q", cleared, reason)
	}
	// Known agent, backoff only (no crash-loop flag).
	rt.state.Agents["mayor"] = &AgentRestartInfo{
		RestartCount: 2,
		BackoffUntil: now.Add(-time.Minute),
	}
	if cleared, _ := rt.AutoClearExpiredCrashLoop("mayor", true, now); cleared {
		t.Error("backoff-only state must not be touched by the crash-loop auto-clear")
	}
	if rt.state.Agents["mayor"].RestartCount != 2 {
		t.Error("backoff-only state must be untouched")
	}
}

func TestAutoClearExpiredCrashLoop_EndToEndEscalationThenRecovery(t *testing.T) {
	// Full lifecycle: repeated restarts escalate into crash-loop state; the
	// guard holds while unhealthy and within TTL; once the TTL passes the flag
	// auto-clears and one more restart attempt is allowed.
	rt := NewRestartTracker(t.TempDir(), RestartTrackerConfig{CrashLoopCount: 2})
	now := time.Now()

	rt.RecordRestart("deacon")
	rt.RecordRestart("deacon")
	if !rt.IsInCrashLoop("deacon") {
		t.Fatal("expected crash-loop escalation after CrashLoopCount restarts")
	}
	// Backoff is active right after the restarts — guard holds.
	if cleared, _ := rt.AutoClearExpiredCrashLoop("deacon", false, now); cleared {
		t.Fatal("guard must hold while backoff is active")
	}
	// Simulate the backoff window elapsing without any restart (guard was
	// engaged, so RecordRestart stopped advancing BackoffUntil).
	later := now.Add(11 * time.Minute) // > MaxBackoff (10m)
	if cleared, _ := rt.AutoClearExpiredCrashLoop("deacon", false, later); cleared {
		t.Fatal("unhealthy agent within TTL must keep the guard engaged after backoff expiry")
	}
	// TTL (30m default) measured from CrashLoopSince (~now): clear at +31m.
	afterTTL := now.Add(31 * time.Minute)
	cleared, reason := rt.AutoClearExpiredCrashLoop("deacon", false, afterTTL)
	if !cleared {
		t.Fatalf("expected TTL auto-clear at %v past escalation, got none", afterTTL.Sub(now))
	}
	t.Logf("auto-clear reason: %s", reason)
	if !rt.CanRestart("deacon") {
		t.Error("restart safety net must be re-enabled after TTL auto-clear")
	}
}
