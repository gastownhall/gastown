package daemon

import (
	"context"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	beadsdk "github.com/steveyegge/beads"
	"github.com/steveyegge/gastown/internal/tmux"
)

// writeFakeTmuxLiveness creates a fake tmux binary for liveness-gate tests:
//   - has-session always succeeds (Deacon session present)
//   - display-message echoes TMUX_FAKE_PANE_PID (the pane frontend pid the
//     liveness gate will probe)
//   - kill-session calls are logged to TMUX_LOG
//
// All other commands exit 0 with empty output, matching the behavior the
// existing heartbeat/idle-guard tests rely on.
func writeFakeTmuxLiveness(t *testing.T, dir string) {
	t.Helper()
	script := `#!/usr/bin/env bash
# Fake tmux for deacon liveness gate tests.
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
    -L|-F|-p) skip_flag="$arg"; skip_next=1 ;;
    -t)       skip_flag="$arg"; skip_next=1 ;;
    -u)       ;;
    *)        if [[ -z "$cmd" ]]; then cmd="$arg"; fi ;;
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

// deadPanePID starts a helper process, kills and reaps it, and returns its
// pid — guaranteed dead by the time the test probes it.
func deadPanePID(t *testing.T) string {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait() // reap so the pid no longer resolves
	return strconv.Itoa(pid)
}

// livePanePID starts a sacrificial long-lived helper process and returns its
// pid. The liveness gate treats it as a live pane frontend; if a test reaches
// the kill path, KillSessionWithProcesses harmlessly reaps the helper instead
// of the test binary (which would die from the SIGTERM).
func livePanePID(t *testing.T) string {
	t.Helper()
	cmd := exec.Command("sleep", "600")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	pid := strconv.Itoa(cmd.Process.Pid)
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	return pid
}

// livenessTestEnv holds the shared setup for checkDeaconHeartbeat liveness tests.
type livenessTestEnv struct {
	daemon  *Daemon
	logBuf  *strings.Builder
	tmuxLog string
}

func setupLivenessTest(t *testing.T, panePID string) *livenessTestEnv {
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

	writeFakeTmuxLiveness(t, fakeBinDir)
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX_LOG", tmuxLog)
	t.Setenv("TMUX_FAKE_PANE_PID", panePID)

	var logBuf strings.Builder
	d := &Daemon{
		config: &Config{TownRoot: townRoot},
		logger: log.New(&logBuf, "", 0),
		tmux:   tmux.NewTmux(),
		ctx:    context.Background(),
		beadsStores: map[string]beadsdk.Storage{
			"hq": &searchStorage{results: map[string][]*beadsdk.Issue{}},
		},
	}
	return &livenessTestEnv{daemon: d, logBuf: &logBuf, tmuxLog: tmuxLog}
}

func (e *livenessTestEnv) killSessionCalls() int {
	data, err := os.ReadFile(e.tmuxLog)
	if err != nil {
		return 0
	}
	return strings.Count(string(data), "kill-session")
}

// TestCheckDeaconHeartbeat_LivenessGate very-stale heartbeat path: a live pane
// frontend defers the kill within the hard cap; a dead frontend still kills;
// past the cap the override now requires freeze evidence (hq-ek6i): an actively
// changing pane defers (mid-turn), a pane frozen across the quorum of probes
// kills. hq-ccc ghost-race prevention + hq-ek6i false-kill prevention.
func TestCheckDeaconHeartbeat_LivenessGate(t *testing.T) {
	livePID := livePanePID(t) // sacrificial child: alive, and safe for KillSessionWithProcesses to reap

	tests := []struct {
		name         string
		heartbeatAge time.Duration
		panePID      string
		ticks        int // checkDeaconHeartbeat invocations (freeze quorum needs 2 probes)
		wantDeferred bool
		wantOverride bool
		wantKill     bool
		desc         string
	}{
		{
			name:         "very stale, frontend alive, age within cap — kill deferred",
			heartbeatAge: 21 * time.Minute,
			panePID:      livePID,
			ticks:        1,
			wantDeferred: true,
			desc:         "Live frontend mid-turn must not be killed; the kill would orphan the server-side session (hq-ccc)",
		},
		{
			name:         "very stale, frontend dead — kill proceeds",
			heartbeatAge: 21 * time.Minute,
			panePID:      "", // filled with deadPanePID in the loop
			ticks:        1,
			wantKill:     true,
			desc:         "Dead frontend means a genuinely stuck session; the safety net must still fire",
		},
		{
			name:         "very stale, frontend alive, age over hard cap, pane frozen across quorum — kill proceeds",
			heartbeatAge: 61 * time.Minute,
			panePID:      livePID,
			ticks:        2, // fake tmux capture is constant: probe 1 arms the freeze count, probe 2 meets the quorum
			wantOverride: true,
			wantKill:     true,
			desc:         "A frontend alive an hour without a heartbeat AND a frozen pane is hung; the override must fire once freeze evidence accumulates (hq-ek6i)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			panePID := tc.panePID
			if panePID == "" {
				panePID = deadPanePID(t)
			}
			env := setupLivenessTest(t, panePID)
			writeDeaconHeartbeat(t, env.daemon.config.TownRoot, tc.heartbeatAge)

			ticks := tc.ticks
			if ticks == 0 {
				ticks = 1
			}
			for i := 0; i < ticks; i++ {
				env.daemon.checkDeaconHeartbeat()
			}

			out := env.logBuf.String()
			if tc.wantDeferred && !strings.Contains(out, "deferring kill") {
				t.Errorf("%s\nexpected deferral log, got:\n%s", tc.desc, out)
			}
			if tc.wantOverride && !strings.Contains(out, "liveness gate overridden") {
				t.Errorf("%s\nexpected override log, got:\n%s", tc.desc, out)
			}
			if tc.wantKill && !strings.Contains(out, "killing stuck Deacon session") {
				t.Errorf("%s\nexpected kill log, got:\n%s", tc.desc, out)
			}
			if !tc.wantKill && env.killSessionCalls() != 0 {
				t.Errorf("%s\nexpected no kill-session calls, got:\n%s", tc.desc, out)
			}
		})
	}
}

// TestCheckDeaconHeartbeat_LivenessGatePreRestart covers the pre-restart kill
// path: after a daemon-driven Deacon restart, a live frontend defers the kill
// while within 3x the grace period (the first heartbeat may be slow under GPU
// latency), and past that bound the hq-ek6i freeze quorum applies: an active
// pane defers, a pane frozen across the quorum of probes kills.
func TestCheckDeaconHeartbeat_LivenessGatePreRestart(t *testing.T) {
	livePID := livePanePID(t) // sacrificial child: alive, and safe for KillSessionWithProcesses to reap

	tests := []struct {
		name         string
		startedAgo   time.Duration
		heartbeatAge time.Duration
		ticks        int
		wantDeferred bool
		wantKill     bool
		desc         string
	}{
		{
			name:         "pre-restart heartbeat, frontend alive, within 3x grace — kill deferred",
			startedAgo:   6 * time.Minute,  // past default 5m grace, within 15m bound
			heartbeatAge: 30 * time.Minute, // predates the restart
			ticks:        1,
			wantDeferred: true,
			desc:         "Restarted Deacon slow to first heartbeat must not be killed",
		},
		{
			name:         "pre-restart heartbeat, frontend alive, elapsed over 3x grace, pane frozen across quorum — kill proceeds",
			startedAgo:   20 * time.Minute, // past the 15m bound
			heartbeatAge: 60 * time.Minute,
			ticks:        2, // fake tmux capture is constant: probe 1 arms the freeze count, probe 2 meets the quorum
			wantKill:     true,
			desc:         "Beyond 3x grace with no fresh heartbeat and a frozen pane the kill must fire even with a live frontend (hq-ek6i)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := setupLivenessTest(t, livePID)
			writeDeaconHeartbeat(t, env.daemon.config.TownRoot, tc.heartbeatAge)
			env.daemon.deaconLastStarted = time.Now().Add(-tc.startedAgo)

			ticks := tc.ticks
			if ticks == 0 {
				ticks = 1
			}
			for i := 0; i < ticks; i++ {
				env.daemon.checkDeaconHeartbeat()
			}

			out := env.logBuf.String()
			if tc.wantDeferred && !strings.Contains(out, "deferring kill") {
				t.Errorf("%s\nexpected deferral log, got:\n%s", tc.desc, out)
			}
			if tc.wantKill && !strings.Contains(out, "killing stuck Deacon session") {
				t.Errorf("%s\nexpected kill log, got:\n%s", tc.desc, out)
			}
			if !tc.wantKill && env.killSessionCalls() != 0 {
				t.Errorf("%s\nexpected no kill-session calls, got:\n%s", tc.desc, out)
			}
		})
	}
}

// TestDeaconFrontendAlive unit-tests the pane-frontend liveness probe.
func TestDeaconFrontendAlive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows — fake tmux requires bash")
	}

	t.Run("alive pid reported by tmux", func(t *testing.T) {
		fakeBinDir := t.TempDir()
		writeFakeTmuxLiveness(t, fakeBinDir)
		t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("TMUX_FAKE_PANE_PID", strconv.Itoa(os.Getpid()))
		d := &Daemon{tmux: tmux.NewTmux(), logger: log.New(io.Discard, "", 0)}
		if !d.deaconFrontendAlive("hq-deacon") {
			t.Error("expected live pane pid to be reported alive")
		}
	})

	t.Run("dead pid reported by tmux", func(t *testing.T) {
		fakeBinDir := t.TempDir()
		writeFakeTmuxLiveness(t, fakeBinDir)
		t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("TMUX_FAKE_PANE_PID", deadPanePID(t))
		d := &Daemon{tmux: tmux.NewTmux(), logger: log.New(io.Discard, "", 0)}
		if d.deaconFrontendAlive("hq-deacon") {
			t.Error("expected dead pane pid to be reported not alive")
		}
	})

	t.Run("tmux error treated as not alive", func(t *testing.T) {
		// No fake tmux on PATH and no real tmux reachable: probe must fail closed.
		emptyBin := t.TempDir()
		t.Setenv("PATH", emptyBin)
		d := &Daemon{tmux: tmux.NewTmux(), logger: log.New(io.Discard, "", 0)}
		if d.deaconFrontendAlive("hq-deacon") {
			t.Error("expected probe error to be treated as not alive")
		}
	})
}

// TestDeaconKillDeferredBound checks the gate arithmetic directly.
func TestDeaconKillDeferredBound(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows — fake tmux requires bash")
	}

	fakeBinDir := t.TempDir()
	writeFakeTmuxLiveness(t, fakeBinDir)
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	t.Run("frontend alive, elapsed within limit — deferred", func(t *testing.T) {
		t.Setenv("TMUX_FAKE_PANE_PID", strconv.Itoa(os.Getpid()))
		var buf strings.Builder
		d := &Daemon{tmux: tmux.NewTmux(), logger: log.New(&buf, "", 0)}
		if !d.deaconKillDeferred("hq-deacon", 30*time.Minute, time.Hour, "heartbeat age", "cap") {
			t.Error("expected deferral within limit")
		}
		if !strings.Contains(buf.String(), "deferring kill") {
			t.Errorf("expected deferral log, got: %s", buf.String())
		}
	})

	t.Run("frontend alive, elapsed over limit — kill proceeds once pane freeze quorum is met", func(t *testing.T) {
		t.Setenv("TMUX_FAKE_PANE_PID", strconv.Itoa(os.Getpid()))
		var buf strings.Builder
		d := &Daemon{tmux: tmux.NewTmux(), logger: log.New(&buf, "", 0)}
		// Probe 1 past the limit: pane content constant (fake tmux returns
		// empty), freeze count below quorum — deferred pending confirmation
		// (hq-ek6i: a quiet moment between output bursts must not trigger the
		// override on first sighting).
		if !d.deaconKillDeferred("hq-deacon", 90*time.Minute, time.Hour, "heartbeat age", "cap") {
			t.Error("expected first over-limit probe to defer pending freeze confirmation")
		}
		// Probe 2: pane frozen across the quorum — the override kill proceeds.
		if d.deaconKillDeferred("hq-deacon", 90*time.Minute, time.Hour, "heartbeat age", "cap") {
			t.Error("expected kill to proceed past limit once the freeze quorum is met")
		}
		if !strings.Contains(buf.String(), "liveness gate overridden") {
			t.Errorf("expected override log, got: %s", buf.String())
		}
	})

	t.Run("frontend dead — never deferred", func(t *testing.T) {
		t.Setenv("TMUX_FAKE_PANE_PID", deadPanePID(t))
		var buf strings.Builder
		d := &Daemon{tmux: tmux.NewTmux(), logger: log.New(&buf, "", 0)}
		if d.deaconKillDeferred("hq-deacon", time.Minute, time.Hour, "heartbeat age", "cap") {
			t.Error("expected kill to proceed with dead frontend")
		}
		if strings.Contains(buf.String(), "liveness gate") {
			t.Errorf("no gate logging expected with dead frontend, got: %s", buf.String())
		}
	})
}
