package daemon

// hq-vnpp regression: daemon ensureDeaconRunning builds a real
// deacon.Manager, whose nudge-poller spawn resolves os.Executable(). Under
// `go test` that is the daemon.test binary; spawning it detached as
// "nudge-poller <session>" does NOT dispatch a subcommand — the testing
// framework ignores positional args and re-runs the whole suite, and every
// copy can spawn more copies. That fork bomb orphaned ~800 daemon.test
// processes (27.5GB RSS, cgroup OOM, oom_kill=3) during a 2026-12-16
// live-container test run. nudge.StartPoller now refuses test-binary
// self-spawn (ErrSpawnRefusedTestBinary); this test pins the guarantee on
// the exact banked path: ensureDeaconRunning -> deacon.Manager.Start ->
// startNudgePoller.

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestEnsureDeaconRunning_NeverSpawnsTestBinaryPoller(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mock tmux script uses POSIX shell")
	}
	// Expired crash-loop backoff + live pane: the guard auto-clears and
	// ensureDeaconRunning proceeds into deacon.Manager.Start, which calls
	// startNudgePoller on both the already-running and the restart branch.
	env, townRoot := setupCrashLoopTest(t, livePanePID(t), 30*time.Minute, 40*time.Minute)

	env.daemon.ensureDeaconRunning()

	// Whichever Manager.Start branch ran, a refused poller spawn must leave
	// no trace: pre-fix, StartPoller wrote a PID file here (and orphaned a
	// detached daemon.test copy re-running this very suite).
	pidDir := filepath.Join(townRoot, ".runtime", "nudge_poller")
	entries, err := os.ReadDir(pidDir)
	if err == nil && len(entries) > 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("ensureDeaconRunning left test-binary poller PID file(s): %s",
			strings.Join(names, ", "))
	}
}