package cmd

import (
	"errors"
	"testing"

	"github.com/steveyegge/gastown/internal/deacon"
	"github.com/steveyegge/gastown/internal/session"
)

// fakeCensusTmux is a censusTmux stub for heartbeat census tests.
type fakeCensusTmux struct {
	sessions []string
	err      error
	alive    map[string]bool
}

func (f *fakeCensusTmux) ListSessions() ([]string, error) {
	return f.sessions, f.err
}

func (f *fakeCensusTmux) IsAgentAlive(session string) bool {
	return f.alive[session]
}

// withTestRegistry installs a prefix registry containing only the given
// prefix, so census population assertions are deterministic regardless of
// the developer's real rigs. Restored on cleanup.
func withTestRegistry(t *testing.T, prefix string) {
	t.Helper()
	old := session.DefaultRegistry()
	r := session.NewPrefixRegistry()
	r.Register(prefix, prefix+"-rig")
	session.SetDefaultRegistry(r)
	t.Cleanup(func() { session.SetDefaultRegistry(old) })
}

// swapDeaconHeartbeatSeams replaces the census and bead-sync hooks so
// syncDeaconHeartbeatStores tests are hermetic. Restored on cleanup.
func swapDeaconHeartbeatSeams(t *testing.T, healthy, unhealthy int) {
	t.Helper()
	oldCensus := deaconAgentCensusFn
	oldBeadSync := deaconAgentBeadHeartbeatSync
	deaconAgentCensusFn = func() (int, int) { return healthy, unhealthy }
	deaconAgentBeadHeartbeatSync = func(string) {}
	t.Cleanup(func() {
		deaconAgentCensusFn = oldCensus
		deaconAgentBeadHeartbeatSync = oldBeadSync
	})
}

func TestCensusSessions_CountsKnownSessions(t *testing.T) {
	withTestRegistry(t, "testrig")

	fake := &fakeCensusTmux{
		sessions: []string{
			"hq-deacon",     // known, alive
			"hq-mayor",      // known, alive
			"testrig-w1",    // known, alive
			"testrig-w2",    // known, dead — zombie session
			"unrelated-run", // unknown — must be ignored
			"dotfiles",      // unknown — must be ignored
		},
		alive: map[string]bool{
			"hq-deacon":  true,
			"hq-mayor":   true,
			"testrig-w1": true,
			"testrig-w2": false,
		},
	}

	healthy, unhealthy := censusSessions(fake)
	if healthy != 3 {
		t.Errorf("healthy = %d, want 3", healthy)
	}
	if unhealthy != 1 {
		t.Errorf("unhealthy = %d, want 1", unhealthy)
	}
}

func TestCensusSessions_ListErrorIsZeroPopulation(t *testing.T) {
	fake := &fakeCensusTmux{err: errors.New("no server running")}

	healthy, unhealthy := censusSessions(fake)
	if healthy != 0 || unhealthy != 0 {
		t.Errorf("census = (%d, %d), want (0, 0) when tmux is unreachable", healthy, unhealthy)
	}
}

func TestSyncDeaconHeartbeatStores_WritesCensus(t *testing.T) {
	townRoot := t.TempDir()
	swapDeaconHeartbeatSeams(t, 3, 1)

	if err := syncDeaconHeartbeatStores(townRoot, "health scan"); err != nil {
		t.Fatalf("syncDeaconHeartbeatStores: %v", err)
	}

	hb := deacon.ReadHeartbeat(townRoot)
	if hb == nil {
		t.Fatal("expected heartbeat file after sync")
	}
	// hq-quze regression pin: the census used to be hardcoded 0/0, so the
	// dashboard reported "zero healthy agents" while tmux sessions were alive.
	if hb.HealthyAgents != 3 {
		t.Errorf("HealthyAgents = %d, want 3", hb.HealthyAgents)
	}
	if hb.UnhealthyAgents != 1 {
		t.Errorf("UnhealthyAgents = %d, want 1", hb.UnhealthyAgents)
	}
	if hb.LastAction != "health scan" {
		t.Errorf("LastAction = %q, want 'health scan'", hb.LastAction)
	}
	if hb.Cycle != 1 {
		t.Errorf("Cycle = %d, want 1", hb.Cycle)
	}
}

func TestSyncDeaconHeartbeatStores_NoActionKeepsCensusAndIncrementsCycle(t *testing.T) {
	townRoot := t.TempDir()
	swapDeaconHeartbeatSeams(t, 5, 2)

	if err := syncDeaconHeartbeatStores(townRoot, ""); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := syncDeaconHeartbeatStores(townRoot, ""); err != nil {
		t.Fatalf("second write: %v", err)
	}

	hb := deacon.ReadHeartbeat(townRoot)
	if hb == nil {
		t.Fatal("expected heartbeat file after sync")
	}
	if hb.HealthyAgents != 5 || hb.UnhealthyAgents != 2 {
		t.Errorf("census = (%d, %d), want (5, 2)", hb.HealthyAgents, hb.UnhealthyAgents)
	}
	if hb.Cycle != 2 {
		t.Errorf("Cycle = %d, want 2", hb.Cycle)
	}
	if hb.LastAction != "" {
		t.Errorf("LastAction = %q, want empty for no-action path", hb.LastAction)
	}
}
