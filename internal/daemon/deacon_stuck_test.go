package daemon

// hq-ek6i tests: pause-awareness, resume grace window, pane-activity hang
// detection, and config-driven heartbeat thresholds for the Deacon watchdog.

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	beadsdk "github.com/steveyegge/beads"
	"github.com/steveyegge/gastown/internal/deacon"
	"github.com/steveyegge/gastown/internal/tmux"
)

// writeFakeTmuxStuck creates a fake tmux binary for hq-ek6i tests. Beyond the
// liveness-gate fake (has-session / display-message pane pid / kill-session
// logging) it supports controllable capture-pane output:
//
//   - TMUX_FAKE_CAPTURE_FAIL=1  → capture-pane exits 1 (probe = unknown)
//   - TMUX_FAKE_CAPTURE_SEQ=<f> → each capture-pane call prints the next line
//     of <f> (counter in <f>.cnt; clamped to the last line when exhausted) —
//     simulates a pane whose content changes between captures
//   - TMUX_FAKE_PANE_CONTENT=<f> → capture-pane prints the file verbatim —
//     simulates a static (or externally rewritten) pane
//   - neither set               → capture-pane prints nothing (empty pane)
func writeFakeTmuxStuck(t *testing.T, dir string) {
	t.Helper()
	script := `#!/usr/bin/env bash
# Fake tmux for hq-ek6i stuck-detection tests.
cmd=""
target=""
skip_next=0
skip_flag=""
for arg in "$@"; do
  if [[ "$skip_next" -eq 1 ]]; then
    if [[ "$skip_flag" == "-t" ]]; then target="$arg"; fi
    skip_next=0
    continue
  fi
  case "$arg" in
    -L|-F|-p|-S) skip_flag="$arg"; skip_next=1 ;;
    -t)          skip_flag="$arg"; skip_next=1 ;;
    -u)          ;;
    *)           if [[ -z "$cmd" ]]; then cmd="$arg"; fi ;;
  esac
done

if [[ -n "${TMUX_LOG:-}" && "$cmd" == "kill-session" ]]; then
  echo "kill-session $target" >> "$TMUX_LOG"
fi

case "$cmd" in
  has-session)
    exit 0
    ;;
  display-message)
    echo "${TMUX_FAKE_PANE_PID:-1}"
    exit 0
    ;;
  capture-pane)
    if [[ "${TMUX_FAKE_CAPTURE_FAIL:-0}" == "1" ]]; then
      exit 1
    fi
    if [[ -n "${TMUX_FAKE_CAPTURE_SEQ:-}" && -f "${TMUX_FAKE_CAPTURE_SEQ:-}" ]]; then
      cnt_file="${TMUX_FAKE_CAPTURE_SEQ}.cnt"
      n=$(cat "$cnt_file" 2>/dev/null || echo 0)
      n=$((n + 1))
      echo "$n" > "$cnt_file"
      lines=$(wc -l < "${TMUX_FAKE_CAPTURE_SEQ}")
      if (( n > lines )); then n=$lines; fi
      sed -n "${n}p" "${TMUX_FAKE_CAPTURE_SEQ}"
      exit 0
    fi
    if [[ -n "${TMUX_FAKE_PANE_CONTENT:-}" && -f "${TMUX_FAKE_PANE_CONTENT:-}" ]]; then
      cat "${TMUX_FAKE_PANE_CONTENT}"
      exit 0
    fi
    exit 0
    ;;
  list-panes)
    exit 1
    ;;
esac
exit 0
`
	path := filepath.Join(dir, "tmux")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake tmux: %v", err)
	}
}

// stuckTestEnv holds the shared setup for hq-ek6i watchdog tests.
type stuckTestEnv struct {
	daemon   *Daemon
	logBuf   *strings.Builder
	townRoot string
	tmuxLog  string
}

func setupStuckTest(t *testing.T, panePID string, stores map[string]beadsdk.Storage) *stuckTestEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows — fake tmux requires bash")
	}

	townRoot := t.TempDir()
	fakeBinDir := t.TempDir()
	tmuxLog := filepath.Join(t.TempDir(), "tmux.log")
	if err := os.WriteFile(tmuxLog, []byte{}, 0o644); err != nil {
		t.Fatalf("create tmux log: %v", err)
	}

	writeFakeTmuxStuck(t, fakeBinDir)
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX_LOG", tmuxLog)
	t.Setenv("TMUX_FAKE_PANE_PID", panePID)

	var logBuf strings.Builder
	d := &Daemon{
		config:      &Config{TownRoot: townRoot},
		logger:      log.New(&logBuf, "", 0),
		tmux:        tmux.NewTmux(),
		ctx:         context.Background(),
		beadsStores: stores,
	}
	return &stuckTestEnv{daemon: d, logBuf: &logBuf, townRoot: townRoot, tmuxLog: tmuxLog}
}

func (e *stuckTestEnv) killSessionCalls() int {
	data, err := os.ReadFile(e.tmuxLog)
	if err != nil {
		return 0
	}
	return strings.Count(string(data), "kill-session")
}

func (e *stuckTestEnv) log() string {
	return e.logBuf.String()
}

// activeWorkStores returns bead stores with one in_progress issue, so the
// nudge-path idle guard (hasActiveWork) passes.
func activeWorkStores() map[string]beadsdk.Storage {
	return map[string]beadsdk.Storage{
		"hq": &searchStorage{results: map[string][]*beadsdk.Issue{
			"in_progress": {{ID: "hq-ek6i-work"}},
		}},
	}
}

// writePaneContent writes a pane-content fixture file and points the fake
// tmux capture-pane at it. Returns the path so tests can rewrite it.
func writePaneContent(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pane-content.txt")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write pane content: %v", err)
	}
	t.Setenv("TMUX_FAKE_PANE_CONTENT", path)
	return path
}

// --- Pause-awareness (hq-ek6i facet a / hq-6i6wd) -------------------------

// TestCheckDeaconHeartbeat_PausedSkipsStuckDetection reproduces the overnight
// kill-loop precondition: a human-paused Deacon with a very stale heartbeat
// and a live pane. The watchdog must stay completely dark — no nudge, no
// kill, no restart — because a paused Deacon cannot heartbeat by design.
func TestCheckDeaconHeartbeat_PausedSkipsStuckDetection(t *testing.T) {
	livePID := livePanePID(t)
	env := setupStuckTest(t, livePID, nil)
	if err := deacon.Pause(env.townRoot, "load-safety window", "human"); err != nil {
		t.Fatalf("pause deacon: %v", err)
	}
	writeDeaconHeartbeat(t, env.townRoot, 65*time.Minute) // very stale

	env.daemon.checkDeaconHeartbeat()

	out := env.log()
	if !strings.Contains(out, "PAUSED") {
		t.Errorf("expected pause-skip log, got:\n%s", out)
	}
	if strings.Contains(out, "STUCK DEACON") {
		t.Errorf("paused Deacon must not be flagged stuck, got:\n%s", out)
	}
	if env.killSessionCalls() != 0 {
		t.Errorf("paused Deacon must not be killed, got kill-session calls:\n%s", out)
	}
	if !env.daemon.deaconPauseSeen {
		t.Error("expected deaconPauseSeen to latch while paused")
	}
}

// TestCheckDeaconHeartbeat_PausedThenResumedTransition covers facet (b): the
// 07:08:31Z false-positive kill of a healthy Deacon whose pause had just been
// lifted — its heartbeat was still pre-resume and the watchdog killed it. The
// paused->resumed transition must open a resume grace window instead.
func TestCheckDeaconHeartbeat_PausedThenResumedTransition(t *testing.T) {
	livePID := livePanePID(t)
	env := setupStuckTest(t, livePID, nil)
	if err := deacon.Pause(env.townRoot, "load-safety window", "human"); err != nil {
		t.Fatalf("pause deacon: %v", err)
	}
	writeDeaconHeartbeat(t, env.townRoot, 65*time.Minute)

	// Tick 1: paused — watchdog dark, pause latched.
	env.daemon.checkDeaconHeartbeat()
	if !env.daemon.deaconPauseSeen {
		t.Fatalf("expected deaconPauseSeen after paused tick, log:\n%s", env.log())
	}

	// Operator lifts the pause; the Deacon has not woken yet (no fresh heartbeat).
	if err := deacon.Resume(env.townRoot); err != nil {
		t.Fatalf("resume deacon: %v", err)
	}

	// Tick 2: transition detected — resume window opens, no kill.
	env.daemon.checkDeaconHeartbeat()
	out := env.log()
	if !strings.Contains(out, "RESUMED") {
		t.Errorf("expected resume-transition log, got:\n%s", out)
	}
	if env.daemon.deaconResumeAt.IsZero() {
		t.Error("expected deaconResumeAt set on transition")
	}
	if env.daemon.deaconPauseSeen {
		t.Error("expected deaconPauseSeen cleared on transition")
	}
	if env.killSessionCalls() != 0 {
		t.Errorf("resumed Deacon must not be killed on the transition tick:\n%s", out)
	}

	// Tick 3: still inside the resume window — staleness actions held.
	env.daemon.checkDeaconHeartbeat()
	out = env.log()
	if !strings.Contains(out, "within resume grace window") {
		t.Errorf("expected resume-window hold log, got:\n%s", out)
	}
	if env.killSessionCalls() != 0 {
		t.Errorf("resumed Deacon must not be killed inside the resume window:\n%s", out)
	}
}

// TestCheckDeaconHeartbeat_ResumeWindowExpires verifies the window is bounded:
// once it elapses without a fresh heartbeat, normal stuck detection resumes
// (a dead frontend here still gets the kill).
func TestCheckDeaconHeartbeat_ResumeWindowExpires(t *testing.T) {
	deadPID := deadPanePID(t)
	env := setupStuckTest(t, deadPID, nil)
	writeDeaconHeartbeat(t, env.townRoot, 65*time.Minute)
	// Resume observed 25 minutes ago — past the default 20m very-stale window.
	env.daemon.deaconResumeAt = time.Now().Add(-25 * time.Minute)

	env.daemon.checkDeaconHeartbeat()

	out := env.log()
	if !strings.Contains(out, "resume grace window elapsed") {
		t.Errorf("expected window-expiry log, got:\n%s", out)
	}
	if !env.daemon.deaconResumeAt.IsZero() {
		t.Error("expected deaconResumeAt cleared after window expiry")
	}
	if !strings.Contains(out, "killing stuck Deacon session") {
		t.Errorf("expected kill after window expiry with dead frontend, got:\n%s", out)
	}
}

// TestCheckDeaconHeartbeat_ResumeWindowBlocksFrozenKill: inside the window a
// frozen pane must NOT trigger the kill — the window is the stronger signal
// (the Deacon was deliberately paused moments ago).
func TestCheckDeaconHeartbeat_ResumeWindowBlocksFrozenKill(t *testing.T) {
	livePID := livePanePID(t)
	env := setupStuckTest(t, livePID, nil)
	writePaneContent(t, "frozen pane content\n")
	writeDeaconHeartbeat(t, env.townRoot, 65*time.Minute)
	env.daemon.deaconResumeAt = time.Now().Add(-5 * time.Minute)

	env.daemon.checkDeaconHeartbeat()

	out := env.log()
	if !strings.Contains(out, "within resume grace window") {
		t.Errorf("expected resume-window hold log, got:\n%s", out)
	}
	if env.killSessionCalls() != 0 {
		t.Errorf("resume window must block the kill, got kill-session calls:\n%s", out)
	}
}

// TestRestartStuckDeacon_PausedRefusesKill is the defense-in-depth guard: if
// any path reaches a restart with a paused Deacon, the kill is refused (it
// would not clear the pause and would only churn).
func TestRestartStuckDeacon_PausedRefusesKill(t *testing.T) {
	livePID := livePanePID(t)
	env := setupStuckTest(t, livePID, nil)
	if err := deacon.Pause(env.townRoot, "load-safety window", "human"); err != nil {
		t.Fatalf("pause deacon: %v", err)
	}

	env.daemon.restartStuckDeacon("hq-deacon", "test reason")

	out := env.log()
	if !strings.Contains(out, "refusing kill/restart") {
		t.Errorf("expected refuse log, got:\n%s", out)
	}
	if env.killSessionCalls() != 0 {
		t.Errorf("paused Deacon must not be killed by restartStuckDeacon:\n%s", out)
	}
}

// --- Pane-activity hang detection (hq-ek6i facets c/d, fww83) -------------

// newProbeEnv builds a Daemon wired to the fake tmux (fresh binary dir on
// PATH) for sampler unit tests. Call BEFORE writePaneContent / capture-seq
// setup so the env vars land in the same test scope.
func newProbeEnv(t *testing.T) *Daemon {
	t.Helper()
	fakeBinDir := t.TempDir()
	writeFakeTmuxStuck(t, fakeBinDir)
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX_FAKE_PANE_PID", "11111") // stable pane-generation label
	townRoot := t.TempDir()
	return &Daemon{
		config: &Config{TownRoot: townRoot},
		logger: log.New(io.Discard, "", 0),
		tmux:   tmux.NewTmux(),
		ctx:    context.Background(),
	}
}

// TestProbeDeaconPaneActivity unit-tests the sampler verdicts.
func TestProbeDeaconPaneActivity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows — fake tmux requires bash")
	}

	t.Run("active: content changed since previous tick", func(t *testing.T) {
		d := newProbeEnv(t)
		writePaneContent(t, "turn output v1\n")
		// Arm a previous-tick sample with different content (same pane pid).
		if d.deaconPaneSamples == nil {
			d.deaconPaneSamples = make(map[string]deaconPaneSample)
		}
		d.deaconPaneSamples["hq-deacon"] = deaconPaneSample{
			contentHash: hashPaneContent("older content\n"),
			panePID:     d.deaconPanePID("hq-deacon"),
			at:          time.Now(),
		}
		if v := d.probeDeaconPaneActivity("hq-deacon"); v != paneVerdictActive {
			t.Errorf("expected Active for changed content, got %v", v)
		}
	})

	t.Run("active: content changed within the tick", func(t *testing.T) {
		d := newProbeEnv(t)
		seqPath := filepath.Join(t.TempDir(), "seq.txt")
		if err := os.WriteFile(seqPath, []byte("thinking...\nstreaming output line 2\n"), 0o644); err != nil {
			t.Fatalf("write seq: %v", err)
		}
		t.Setenv("TMUX_FAKE_CAPTURE_SEQ", seqPath)
		// First capture prints line 1, in-tick second capture prints line 2 → active.
		if v := d.probeDeaconPaneActivity("hq-deacon"); v != paneVerdictActive {
			t.Errorf("expected Active for within-tick change, got %v", v)
		}
	})

	t.Run("quiet: identical content accumulates freeze count", func(t *testing.T) {
		d := newProbeEnv(t)
		writePaneContent(t, "static frozen pane\n")
		if v := d.probeDeaconPaneActivity("hq-deacon"); v != paneVerdictQuiet {
			t.Fatalf("expected Quiet on first static probe, got %v", v)
		}
		if d.deaconPaneSamples["hq-deacon"].quietCount != 1 {
			t.Errorf("expected quietCount 1 after first probe, got %d", d.deaconPaneSamples["hq-deacon"].quietCount)
		}
		if v := d.probeDeaconPaneActivity("hq-deacon"); v != paneVerdictQuiet {
			t.Fatalf("expected Quiet on second static probe, got %v", v)
		}
		if d.deaconPaneSamples["hq-deacon"].quietCount != 2 {
			t.Errorf("expected quietCount 2 after second probe, got %d", d.deaconPaneSamples["hq-deacon"].quietCount)
		}
	})

	t.Run("active resets the freeze count", func(t *testing.T) {
		d := newProbeEnv(t)
		contentPath := writePaneContent(t, "static frozen pane\n")
		d.probeDeaconPaneActivity("hq-deacon")
		d.probeDeaconPaneActivity("hq-deacon")
		if d.deaconPaneSamples["hq-deacon"].quietCount != 2 {
			t.Fatalf("precondition: expected quietCount 2, got %d", d.deaconPaneSamples["hq-deacon"].quietCount)
		}
		// Pane starts streaming again.
		if err := os.WriteFile(contentPath, []byte("new streaming output\n"), 0o644); err != nil {
			t.Fatalf("rewrite pane content: %v", err)
		}
		if v := d.probeDeaconPaneActivity("hq-deacon"); v != paneVerdictActive {
			t.Fatalf("expected Active after content change, got %v", v)
		}
		if d.deaconPaneSamples["hq-deacon"].quietCount != 0 {
			t.Errorf("expected freeze count reset on active verdict, got %d", d.deaconPaneSamples["hq-deacon"].quietCount)
		}
	})

	t.Run("unknown: capture failure", func(t *testing.T) {
		d := newProbeEnv(t)
		writePaneContent(t, "whatever\n")
		t.Setenv("TMUX_FAKE_CAPTURE_FAIL", "1")
		if v := d.probeDeaconPaneActivity("hq-deacon"); v != paneVerdictUnknown {
			t.Errorf("expected Unknown on capture failure, got %v", v)
		}
	})

	t.Run("pane generation change resets freeze count", func(t *testing.T) {
		d := newProbeEnv(t)
		writePaneContent(t, "static content\n")
		d.probeDeaconPaneActivity("hq-deacon")
		if d.deaconPaneSamples["hq-deacon"].quietCount != 1 {
			t.Fatalf("precondition: expected quietCount 1, got %d", d.deaconPaneSamples["hq-deacon"].quietCount)
		}
		// Pane is killed and respawned (new frontend pid); identical startup
		// content must not inherit the previous generation's freeze count.
		t.Setenv("TMUX_FAKE_PANE_PID", "22222")
		if v := d.probeDeaconPaneActivity("hq-deacon"); v != paneVerdictQuiet {
			t.Fatalf("expected Quiet for new-generation static pane, got %v", v)
		}
		if d.deaconPaneSamples["hq-deacon"].quietCount != 1 {
			t.Errorf("expected freeze count reset to 1 on pane generation change, got %d", d.deaconPaneSamples["hq-deacon"].quietCount)
		}
	})
}

// TestDeaconKillDeferred_ActivePaneDefersOverride is the core facet-(b)/(c)
// regression: past the kill bound, a pane that is actively changing is a long
// turn — the override kill must NOT fire.
func TestDeaconKillDeferred_ActivePaneDefersOverride(t *testing.T) {
	livePID := livePanePID(t)
	env := setupStuckTest(t, livePID, nil)
	writePaneContent(t, "streaming thinking output\n")

	// Previous-tick sample with older content → changed → active.
	if env.daemon.deaconPaneSamples == nil {
		env.daemon.deaconPaneSamples = make(map[string]deaconPaneSample)
	}
	env.daemon.deaconPaneSamples["hq-deacon"] = deaconPaneSample{
		contentHash: hashPaneContent("previous tick content\n"),
		panePID:     env.daemon.deaconPanePID("hq-deacon"),
		at:          time.Now(),
	}

	if env.daemon.deaconKillDeferred("hq-deacon", 90*time.Minute, time.Hour, "heartbeat age", "cap") != true {
		t.Errorf("expected deferral for active pane past the limit, log:\n%s", env.log())
	}
	if out := env.log(); !strings.Contains(out, "mid-turn") {
		t.Errorf("expected mid-turn deferral log, got:\n%s", out)
	}
	if env.killSessionCalls() != 0 {
		t.Errorf("active pane must not be killed, got kill-session calls:\n%s", env.log())
	}
}

// TestDeaconKillDeferred_UnknownPaneFallsBackToKill: when pane activity cannot
// be probed, the pre-hq-ek6i elapsed-time behavior applies so the safety net
// never regresses into a no-kill state.
func TestDeaconKillDeferred_UnknownPaneFallsBackToKill(t *testing.T) {
	livePID := livePanePID(t)
	env := setupStuckTest(t, livePID, nil)
	writePaneContent(t, "content\n")
	t.Setenv("TMUX_FAKE_CAPTURE_FAIL", "1")

	if env.daemon.deaconKillDeferred("hq-deacon", 90*time.Minute, time.Hour, "heartbeat age", "cap") != false {
		t.Errorf("expected kill to proceed when pane activity is unprobeable, log:\n%s", env.log())
	}
	if out := env.log(); !strings.Contains(out, "unprobeable") {
		t.Errorf("expected unprobeable fallback log, got:\n%s", out)
	}
}

// TestCheckDeaconHeartbeat_NudgeSkippedWhenPaneActive is the facet-(c)
// regression: a Deacon mid-turn on a long patrol turn (actively changing pane)
// must not receive HEALTH_CHECK nudges just because its heartbeat aged past
// the stale threshold.
func TestCheckDeaconHeartbeat_NudgeSkippedWhenPaneActive(t *testing.T) {
	livePID := livePanePID(t)
	env := setupStuckTest(t, livePID, activeWorkStores())
	// Sequence mode: the two in-tick captures differ → active verdict.
	seqPath := filepath.Join(t.TempDir(), "seq.txt")
	if err := os.WriteFile(seqPath, []byte("patrol turn output part 1\npatrol turn output part 2\n"), 0o644); err != nil {
		t.Fatalf("write seq: %v", err)
	}
	t.Setenv("TMUX_FAKE_CAPTURE_SEQ", seqPath)
	writeDeaconHeartbeat(t, env.townRoot, 10*time.Minute) // stale, not very stale

	env.daemon.checkDeaconHeartbeat()

	out := env.log()
	if !strings.Contains(out, "nudge skipped: pane actively changing") {
		t.Errorf("expected activity-based nudge skip, got:\n%s", out)
	}
	if strings.Contains(out, "nudging session") {
		t.Errorf("active pane must not be nudged, got:\n%s", out)
	}
}

// --- Config-driven thresholds (hq-ek6i fix direction 3) -------------------

// TestCheckDeaconHeartbeat_ThresholdsFromConfig verifies the watchdog honors
// operational.deacon.heartbeat_stale_threshold instead of the compiled-in 5m:
// with a 30s threshold a 45s-old heartbeat is stale; with the default 5m the
// same heartbeat is fresh and untouched.
func TestCheckDeaconHeartbeat_ThresholdsFromConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows — fake tmux requires bash")
	}

	t.Run("configured 30s threshold: 45s heartbeat is stale", func(t *testing.T) {
		townRoot := t.TempDir()
		fakeBinDir := t.TempDir()
		writeFakeTmuxStuck(t, fakeBinDir)
		t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("TMUX_FAKE_PANE_PID", deadPanePID(t))

		settings := `{"type":"town-settings","version":1,"operational":{"deacon":{"heartbeat_stale_threshold":"30s"}}}`
		settingsDir := filepath.Join(townRoot, "settings")
		if err := os.MkdirAll(settingsDir, 0o755); err != nil {
			t.Fatalf("mkdir settings: %v", err)
		}
		if err := os.WriteFile(filepath.Join(settingsDir, "config.json"), []byte(settings), 0o644); err != nil {
			t.Fatalf("write settings: %v", err)
		}
		writeDeaconHeartbeat(t, townRoot, 45*time.Second)

		var logBuf strings.Builder
		d := &Daemon{
			config: &Config{TownRoot: townRoot},
			logger: log.New(&logBuf, "", 0),
			tmux:   tmux.NewTmux(),
			ctx:    context.Background(),
		}
		d.checkDeaconHeartbeat()
		if !strings.Contains(logBuf.String(), "heartbeat is stale") {
			t.Errorf("expected stale reading with 30s threshold, got:\n%s", logBuf.String())
		}
	})

	t.Run("default threshold: 45s heartbeat is fresh", func(t *testing.T) {
		townRoot := t.TempDir()
		fakeBinDir := t.TempDir()
		writeFakeTmuxStuck(t, fakeBinDir)
		t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("TMUX_FAKE_PANE_PID", deadPanePID(t))
		writeDeaconHeartbeat(t, townRoot, 45*time.Second)

		var logBuf strings.Builder
		d := &Daemon{
			config: &Config{TownRoot: townRoot},
			logger: log.New(&logBuf, "", 0),
			tmux:   tmux.NewTmux(),
			ctx:    context.Background(),
		}
		d.checkDeaconHeartbeat()
		if strings.Contains(logBuf.String(), "heartbeat is stale") {
			t.Errorf("45s heartbeat must be fresh under the default 5m threshold, got:\n%s", logBuf.String())
		}
	})
}

// TestHashPaneContent sanity-checks the hashing helper used by the sampler.
func TestHashPaneContent(t *testing.T) {
	if hashPaneContent("a") == hashPaneContent("b") {
		t.Error("different content must hash differently")
	}
	if hashPaneContent("same") != hashPaneContent("same") {
		t.Error("identical content must hash identically")
	}
}
