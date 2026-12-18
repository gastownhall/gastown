package doltserver

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/gofrs/flock"
)

// TestRestart_NoGapForRogueServers checks that Restart stops the bd idle
// monitors before the old server goes down, and holds dolt.lock from before
// the stop until the new server has started. Without that, an idle monitor
// could spawn a rogue server that takes the port between the stop and the
// start. (GH#2690)
func TestRestart_NoGapForRogueServers(t *testing.T) {
	townRoot := t.TempDir()
	daemonDir := filepath.Dir(DefaultConfig(townRoot).LogFile)
	if err := os.MkdirAll(daemonDir, 0755); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(daemonDir, "dolt.lock")

	// lockHeld reports whether another process would find dolt.lock taken.
	lockHeld := func() bool {
		probe := flock.New(lockPath)
		locked, err := probe.TryLock()
		if err != nil {
			t.Fatalf("probing dolt.lock: %v", err)
		}
		if locked {
			_ = probe.Unlock()
			return false
		}
		return true
	}

	var steps []string
	step := func(name string) {
		if lockHeld() {
			name += " (locked)"
		}
		steps = append(steps, name)
	}

	saved := []any{restartStopIdleMonitorsFn, restartIsRunningFn, restartStopFn,
		restartKillImpostersFn, restartListDatabasesFn, restartStartFn}
	t.Cleanup(func() {
		restartStopIdleMonitorsFn = saved[0].(func(string) int)
		restartIsRunningFn = saved[1].(func(string) (bool, int, error))
		restartStopFn = saved[2].(func(string) error)
		restartKillImpostersFn = saved[3].(func(string) error)
		restartListDatabasesFn = saved[4].(func(string) ([]string, error))
		restartStartFn = saved[5].(func(string, *Config) error)
	})

	restartStopIdleMonitorsFn = func(string) int { step("stop idle monitors"); return 1 }
	restartIsRunningFn = func(string) (bool, int, error) { return true, 4242, nil }
	restartStopFn = func(string) error { step("stop server"); return nil }
	restartKillImpostersFn = func(string) error { step("kill imposters"); return nil }
	restartListDatabasesFn = func(string) ([]string, error) { return []string{"hq"}, nil }
	restartStartFn = func(string, *Config) error { step("start server"); return nil }

	if err := Restart(townRoot); err != nil {
		t.Fatalf("Restart: %v", err)
	}

	want := []string{
		"stop idle monitors (locked)",
		"stop server (locked)",
		"kill imposters (locked)",
		"start server (locked)",
	}
	if !reflect.DeepEqual(steps, want) {
		t.Errorf("restart steps:\n got  %q\n want %q", steps, want)
	}
	if lockHeld() {
		t.Error("dolt.lock still held after Restart returned")
	}
}
