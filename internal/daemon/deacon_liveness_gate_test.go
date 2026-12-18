package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	beadsdk "github.com/steveyegge/beads"
	"github.com/steveyegge/gastown/internal/opencode"
	"github.com/steveyegge/gastown/internal/orphanreap"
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

// --- hq-xa3j test seams: the session-level liveness probe -------------------

// withServeClient swaps the daemon's serve-client seam for the duration of a
// test (the package var is shared; tests never run in parallel).
func withServeClient(t *testing.T, fn func() (*opencode.Client, error)) {
	t.Helper()
	prev := newDeaconServeClient
	newDeaconServeClient = fn
	t.Cleanup(func() { newDeaconServeClient = prev })
}

// noServeClient returns a factory that fails to build a client (no service
// discovery): the session probe cannot run — verdict unknown, so the gate
// falls back to pre-hq-xa3j behavior.
func noServeClient(t *testing.T) func() (*opencode.Client, error) {
	t.Helper()
	return func() (*opencode.Client, error) {
		return nil, errors.New("no opencode service discovery (test)")
	}
}

// fakeServeClient returns a factory backed by an httptest serve that lists
// the given sessions. The server is closed with the test.
func fakeServeClient(t *testing.T, sessions []opencode.SessionInfo) func() (*opencode.Client, error) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/session", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(opencode.SessionListPage{Data: sessions}); err != nil {
			t.Errorf("fake serve: encode session list: %v", err)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	svc := &opencode.ServiceInfo{ID: "fake-serve", URL: srv.URL, Password: "test-password"}
	return func() (*opencode.Client, error) {
		return opencode.NewClientForService(svc, nil), nil
	}
}

// deadServeClient returns a factory pointing at a serve that is closed before
// the probe runs (connection refused): the probe's execution plane is down.
func deadServeClient(t *testing.T) func() (*opencode.Client, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // closed before the probe: connection refused
	svc := &opencode.ServiceInfo{ID: "dead-serve", URL: url, Password: "test-password"}
	return func() (*opencode.Client, error) {
		return opencode.NewClientForService(svc, nil), nil
	}
}

// paneBoundSession builds a serve session that correlates to the pane of the
// given frontend pid: same deacon workdir, created one second after pane
// start (inside the correlation tolerance), like a real pane frontend.
func paneBoundSession(t *testing.T, townRoot string, panePID int, id string) opencode.SessionInfo {
	t.Helper()
	start, ok := orphanreap.ProcessStartEpoch(panePID)
	if !ok {
		t.Fatalf("cannot read procfs start of pane pid %d", panePID)
	}
	s := opencode.SessionInfo{ID: id}
	s.Location.Directory = filepath.Join(townRoot, "deacon")
	s.Time.Created = start.Add(time.Second).UnixMilli()
	return s
}

// newProbeTestDaemon builds a minimal daemon (config + fake tmux) for direct
// probeDeaconSessionLiveness tests. The fake tmux reports panePID.
func newProbeTestDaemon(t *testing.T, panePID string) *Daemon {
	t.Helper()
	fakeBinDir := t.TempDir()
	writeFakeTmuxLiveness(t, fakeBinDir)
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX_FAKE_PANE_PID", panePID)
	return &Daemon{
		config: &Config{TownRoot: t.TempDir()},
		logger: log.New(io.Discard, "", 0),
		tmux:   tmux.NewTmux(),
	}
}

// TestCheckDeaconHeartbeat_LivenessGate very-stale heartbeat path: a live pane
// frontend defers the kill within the hard cap; a dead frontend still kills;
// past the cap the override now requires freeze evidence (hq-ek6i) AND a
// session probe that cannot confirm responsiveness (hq-xa3j): an actively
// changing pane defers (mid-turn), while a pane frozen across the quorum of
// probes with no service discovery to consult kills — the pre-hq-xa3j safety
// net must not regress into a no-kill state. The idle-alive deferral itself is
// covered by TestCheckDeaconHeartbeat_IdleAliveDeaconNotKilled.
func TestCheckDeaconHeartbeat_LivenessGate(t *testing.T) {
	livePID := livePanePID(t) // sacrificial child: alive, and safe for KillSessionWithProcesses to reap

	// Determinism: the session probe must not reach a real serve. With no
	// service discovery the probe verdict is unknown and the gate keeps the
	// pre-hq-xa3j freeze-quorum behavior.
	withServeClient(t, noServeClient(t))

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
			name:         "very stale, frontend alive, age over hard cap, pane frozen across quorum, session probe cannot run — kill proceeds",
			heartbeatAge: 61 * time.Minute,
			panePID:      livePID,
			ticks:        2, // fake tmux capture is constant: probe 1 arms the freeze count, probe 2 meets the quorum
			wantOverride: true,
			wantKill:     true,
			desc:         "Without a session probe to consult (no service discovery), a frontend frozen across the quorum is still killed — the safety net must not regress into a no-kill state (hq-ek6i/hq-xa3j)",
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
// pane defers; a pane frozen across the quorum of probes with no session
// probe to consult kills (the session-probe behavior is covered by
// TestCheckDeaconHeartbeat_IdleAliveDeaconNotKilled /
// TestCheckDeaconHeartbeat_HungDeaconKilledWhenSessionUnresponsive).
func TestCheckDeaconHeartbeat_LivenessGatePreRestart(t *testing.T) {
	livePID := livePanePID(t) // sacrificial child: alive, and safe for KillSessionWithProcesses to reap

	// Determinism: the session probe must not reach a real serve. With no
	// service discovery the probe verdict is unknown and the gate keeps the
	// pre-hq-xa3j freeze-quorum behavior.
	withServeClient(t, noServeClient(t))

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

// TestCheckDeaconHeartbeat_IdleAliveDeaconNotKilled is the hq-xa3j acceptance
// test: an alive-but-idle Deacon (pane dead=0, heartbeat stale past the 3x
// very-stale cap, pane output frozen between turns) is NOT killed when the
// session-level liveness probe confirms the pane-bound session responds to
// the serve — idle, not hung. Before hq-xa3j this shape was kill-looped 7x
// in 8.5h on the freeze-probe override alone.
func TestCheckDeaconHeartbeat_IdleAliveDeaconNotKilled(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("pane→session correlation needs procfs (Linux)")
	}
	livePID := livePanePID(t)
	env := setupLivenessTest(t, livePID)
	townRoot := env.daemon.config.TownRoot
	writeDeaconHeartbeat(t, townRoot, 61*time.Minute) // past 3x very-stale (60m default)

	panePID, err := strconv.Atoi(livePID)
	if err != nil {
		t.Fatalf("parse live pane pid: %v", err)
	}
	withServeClient(t, fakeServeClient(t, []opencode.SessionInfo{
		paneBoundSession(t, townRoot, panePID, "ses_idle_alive"),
	}))

	// Two ticks: probe 1 arms the freeze count, probe 2 meets the quorum.
	// The session probe must defer the kill once the quorum is reached.
	for i := 0; i < 2; i++ {
		env.daemon.checkDeaconHeartbeat()
	}

	out := env.logBuf.String()
	if !strings.Contains(out, "idle (not hung); deferring kill (hq-xa3j)") {
		t.Errorf("expected hq-xa3j idle deferral log, got:\n%s", out)
	}
	if env.killSessionCalls() != 0 {
		t.Errorf("idle-alive Deacon must NOT be killed, got kill-session calls:\n%s", out)
	}
}

// TestCheckDeaconHeartbeat_HungDeaconKilledWhenSessionUnresponsive guards the
// other side of hq-xa3j: a genuinely hung Deacon (alive pane, frozen pane,
// serve plane down) is STILL killed + restarted — no regression to genuine
// stuck-agent recovery.
func TestCheckDeaconHeartbeat_HungDeaconKilledWhenSessionUnresponsive(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("freeze-probe path needs procfs pane correlation (Linux)")
	}
	livePID := livePanePID(t)
	env := setupLivenessTest(t, livePID)
	writeDeaconHeartbeat(t, env.daemon.config.TownRoot, 61*time.Minute) // past 3x very-stale (60m default)
	withServeClient(t, deadServeClient(t))                              // serve plane down

	for i := 0; i < 2; i++ {
		env.daemon.checkDeaconHeartbeat()
	}

	out := env.logBuf.String()
	if !strings.Contains(out, "pane-bound session unresponsive; proceeding with kill (hq-xa3j)") {
		t.Errorf("expected unresponsive override log, got:\n%s", out)
	}
	if !strings.Contains(out, "killing stuck Deacon session") {
		t.Errorf("expected kill log, got:\n%s", out)
	}
	if env.killSessionCalls() == 0 {
		t.Errorf("hung Deacon must be killed, got no kill-session call:\n%s", out)
	}
}

// TestProbeDeaconSessionLiveness unit-tests the hq-xa3j session-level
// liveness probe: responsive only on positive serve evidence, unresponsive
// only on serve failure, unknown (safety-net fallback) otherwise.
func TestProbeDeaconSessionLiveness(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("pane→session correlation needs procfs (Linux)")
	}

	t.Run("nil config — unknown", func(t *testing.T) {
		d := &Daemon{logger: log.New(io.Discard, "", 0)}
		if got := d.probeDeaconSessionLiveness("hq-deacon"); got != sessionLivenessUnknown {
			t.Errorf("nil config: expected unknown, got %v", got)
		}
	})

	t.Run("dead pane pid — unknown (procfs unreadable)", func(t *testing.T) {
		d := newProbeTestDaemon(t, deadPanePID(t))
		withServeClient(t, fakeServeClient(t, nil)) // serve up; pane unresolvable anyway
		if got := d.probeDeaconSessionLiveness("hq-deacon"); got != sessionLivenessUnknown {
			t.Errorf("dead pane: expected unknown, got %v", got)
		}
	})

	t.Run("no service discovery — unknown", func(t *testing.T) {
		d := newProbeTestDaemon(t, livePanePID(t))
		withServeClient(t, noServeClient(t))
		if got := d.probeDeaconSessionLiveness("hq-deacon"); got != sessionLivenessUnknown {
			t.Errorf("no service discovery: expected unknown, got %v", got)
		}
	})

	t.Run("serve unreachable — unresponsive", func(t *testing.T) {
		d := newProbeTestDaemon(t, livePanePID(t))
		withServeClient(t, deadServeClient(t))
		if got := d.probeDeaconSessionLiveness("hq-deacon"); got != sessionLivenessUnresponsive {
			t.Errorf("dead serve: expected unresponsive, got %v", got)
		}
	})

	t.Run("serve hangs — unresponsive after timeout + retry", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(150 * time.Millisecond) // slower than the probe timeout below
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		svc := &opencode.ServiceInfo{ID: "hang-serve", URL: srv.URL, Password: "test-password"}
		withServeClient(t, func() (*opencode.Client, error) {
			return opencode.NewClientForService(svc, nil), nil
		})
		prev := deaconSessionProbeTimeout
		deaconSessionProbeTimeout = 10 * time.Millisecond
		t.Cleanup(func() { deaconSessionProbeTimeout = prev })

		d := newProbeTestDaemon(t, livePanePID(t))
		if got := d.probeDeaconSessionLiveness("hq-deacon"); got != sessionLivenessUnresponsive {
			t.Errorf("hanging serve: expected unresponsive, got %v", got)
		}
	})

	t.Run("pane-bound session present — responsive", func(t *testing.T) {
		livePID := livePanePID(t)
		d := newProbeTestDaemon(t, livePID)
		panePID, err := strconv.Atoi(livePID)
		if err != nil {
			t.Fatalf("parse live pane pid: %v", err)
		}
		withServeClient(t, fakeServeClient(t, []opencode.SessionInfo{
			paneBoundSession(t, d.config.TownRoot, panePID, "ses_bound"),
		}))
		if got := d.probeDeaconSessionLiveness("hq-deacon"); got != sessionLivenessResponsive {
			t.Errorf("pane-bound session present: expected responsive, got %v", got)
		}
	})

	t.Run("no pane-bound session — unknown", func(t *testing.T) {
		d := newProbeTestDaemon(t, livePanePID(t))
		// Sessions exist but none in the deacon workdir correlates to the pane.
		other := opencode.SessionInfo{ID: "ses_other"}
		other.Location.Directory = "/somewhere/else"
		withServeClient(t, fakeServeClient(t, []opencode.SessionInfo{other}))
		if got := d.probeDeaconSessionLiveness("hq-deacon"); got != sessionLivenessUnknown {
			t.Errorf("no correlated session: expected unknown, got %v", got)
		}
	})

	t.Run("ambiguous correlation — earliest candidate is the pane's session — responsive", func(t *testing.T) {
		livePID := livePanePID(t)
		d := newProbeTestDaemon(t, livePID)
		panePID, err := strconv.Atoi(livePID)
		if err != nil {
			t.Fatalf("parse live pane pid: %v", err)
		}
		// The pane's own session plus an echo-wake artifact in the same
		// window: the probe is read-only, so the earliest candidate (the
		// pane's own session, per CorrelatePaneSessions ordering) still
		// proves the serve plane responded — defer is the safe verdict.
		withServeClient(t, fakeServeClient(t, []opencode.SessionInfo{
			paneBoundSession(t, d.config.TownRoot, panePID, "ses_own"),
			paneBoundSession(t, d.config.TownRoot, panePID, "ses_echo_wake"),
		}))
		if got := d.probeDeaconSessionLiveness("hq-deacon"); got != sessionLivenessResponsive {
			t.Errorf("ambiguous correlation: expected responsive, got %v", got)
		}
	})
}
