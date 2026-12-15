package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/deacon"
)

// TestGetAgentHeartbeatTime_DeaconHeartbeatFile verifies the Deacon branch
// reads deacon/heartbeat.json, the store the heartbeat path actually writes
// (hq-cqya).
func TestGetAgentHeartbeatTime_DeaconHeartbeatFile(t *testing.T) {
	townRoot := t.TempDir()
	ts := time.Now().UTC().Add(-1 * time.Minute)
	hb := &deacon.Heartbeat{Timestamp: ts, Cycle: 42, LastAction: "patrol"}
	if err := deacon.WriteHeartbeat(townRoot, hb); err != nil {
		t.Fatalf("WriteHeartbeat: %v", err)
	}

	got, ok := getAgentHeartbeatTime(townRoot, beads.DeaconBeadIDTown(), "hq-deacon")
	if !ok {
		t.Fatal("expected heartbeat store for deacon, got none")
	}
	if !got.Equal(ts) {
		t.Errorf("got %v, want %v", got, ts)
	}
}

// TestGetAgentHeartbeatTime_DeaconMalformedFallsBackToMtime verifies a
// malformed heartbeat file falls back to the file mtime, mirroring the
// stuck-agent-dog plugin (hq-qxl9 behavior, hq-cqya consistency).
func TestGetAgentHeartbeatTime_DeaconMalformedFallsBackToMtime(t *testing.T) {
	townRoot := t.TempDir()
	hbFile := deacon.HeartbeatFile(townRoot)
	if err := os.MkdirAll(filepath.Dir(hbFile), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hbFile, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	mtime := time.Now().UTC().Add(-5 * time.Minute)
	if err := os.Chtimes(hbFile, mtime, mtime); err != nil {
		t.Fatal(err)
	}

	got, ok := getAgentHeartbeatTime(townRoot, beads.DeaconBeadIDTown(), "hq-deacon")
	if !ok {
		t.Fatal("expected mtime fallback for malformed heartbeat file, got none")
	}
	if d := got.Sub(mtime); d > time.Second || d < -time.Second {
		t.Errorf("got %v, want mtime %v (±1s)", got, mtime)
	}
}

// TestGetAgentHeartbeatTime_DeaconMissing verifies no store means "no signal"
// rather than a false timestamp (callers fall back to bead/tmux signals).
func TestGetAgentHeartbeatTime_DeaconMissing(t *testing.T) {
	townRoot := t.TempDir()

	got, ok := getAgentHeartbeatTime(townRoot, beads.DeaconBeadIDTown(), "hq-deacon")
	if ok || !got.IsZero() {
		t.Errorf("expected no heartbeat store, got %v ok=%v", got, ok)
	}
}

// TestGetAgentHeartbeatTime_SessionStore verifies non-Deacon agents resolve
// through the session heartbeat store written by 'gt heartbeat'
// (.runtime/heartbeats/<session>.json).
func TestGetAgentHeartbeatTime_SessionStore(t *testing.T) {
	townRoot := t.TempDir()
	sessionName := "gt-witness-game"
	ts := time.Now().UTC().Add(-30 * time.Second)

	dir := filepath.Join(townRoot, ".runtime", "heartbeats")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"timestamp":"` + ts.Format(time.RFC3339Nano) + `","state":"working"}`)
	if err := os.WriteFile(filepath.Join(dir, sessionName+".json"), data, 0644); err != nil {
		t.Fatal(err)
	}

	got, ok := getAgentHeartbeatTime(townRoot, "hq-witness", sessionName)
	if !ok {
		t.Fatal("expected session heartbeat store, got none")
	}
	if !got.Equal(ts) {
		t.Errorf("got %v, want %v", got, ts)
	}
}

// TestGetAgentHeartbeatTime_SessionMissing verifies agents without a session
// heartbeat file contribute no signal.
func TestGetAgentHeartbeatTime_SessionMissing(t *testing.T) {
	townRoot := t.TempDir()

	got, ok := getAgentHeartbeatTime(townRoot, "hq-witness", "gt-witness-game")
	if ok || !got.IsZero() {
		t.Errorf("expected no session heartbeat, got %v ok=%v", got, ok)
	}
}

// TestRunDeaconHealthCheck_ConsultsHeartbeatStore is a source guard: the
// health-check monitor must consult the heartbeat stores in addition to the
// bead updated_at. Bead updated_at is not advanced by heartbeat writes, so
// relying on it alone produces false "unresponsive" verdicts against healthy
// agents (hq-cqya).
func TestRunDeaconHealthCheck_ConsultsHeartbeatStore(t *testing.T) {
	// go test runs with CWD = the package directory.
	src, err := os.ReadFile("deacon.go")
	if err != nil {
		t.Fatalf("reading deacon.go: %v", err)
	}
	body := string(src)

	idx := strings.Index(body, "func runDeaconHealthCheck(")
	if idx < 0 {
		t.Fatal("runDeaconHealthCheck not found in deacon.go")
	}
	fn := body[idx:]
	if end := strings.Index(fn[len("func runDeaconHealthCheck("):], "\nfunc "); end >= 0 {
		// Trim to the end of the function body (next top-level decl).
		fn = fn[:len("func runDeaconHealthCheck(")+end]
	}
	if !strings.Contains(fn, "getAgentHeartbeatTime") {
		t.Error("runDeaconHealthCheck must call getAgentHeartbeatTime (hq-cqya regression guard)")
	}
}
