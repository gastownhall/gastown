package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/steveyegge/gastown/internal/deacon"
)

// setupResumeTestTown creates a minimal fake town workspace (mayor/ secondary
// marker), chdir's into it, and scrubs agent-identity env vars so the test is
// deterministic regardless of the environment running `go test` (which may
// itself be an agent session with GT_ROLE/BD_ACTOR/GT_ROOT set).
func setupResumeTestTown(t *testing.T) string {
	t.Helper()
	townRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(townRoot, "mayor"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GT_ROLE", "")
	t.Setenv("BD_ACTOR", "")
	t.Setenv("GT_TOWN_ROOT", townRoot)
	t.Setenv("GT_ROOT", townRoot)
	t.Chdir(townRoot)
	return townRoot
}

func TestDeaconResumeAgentCaller(t *testing.T) {
	tests := []struct {
		name    string
		gtRole  string
		bdActor string
		want    string
	}{
		{name: "human (no identity)", gtRole: "", bdActor: "", want: ""},
		{name: "deacon session", gtRole: "deacon", bdActor: "deacon", want: "GT_ROLE=deacon"},
		{name: "dog session", gtRole: "dog", bdActor: "dog/delta", want: "GT_ROLE=dog"},
		{name: "bd actor only", gtRole: "", bdActor: "mayor", want: "BD_ACTOR=mayor"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GT_ROLE", tt.gtRole)
			t.Setenv("BD_ACTOR", tt.bdActor)
			if got := deaconResumeAgentCaller(); got != tt.want {
				t.Errorf("deaconResumeAgentCaller() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRunDeaconResumeRefusesAgentCallerWhenPaused pins the pause-law-D5
// hard gate (hq-u1vg): a paused Deacon must NOT be resumable from an agent
// session. The 2026-12-16T00:33Z near-miss ran 'gt deacon resume' before
// checking pause state and briefly lifted a human pause; the CLI now refuses
// agent callers unconditionally and leaves the pause file untouched.
func TestRunDeaconResumeRefusesAgentCallerWhenPaused(t *testing.T) {
	townRoot := setupResumeTestTown(t)
	if err := deacon.Pause(townRoot, "load safety", "human"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GT_ROLE", "deacon")

	err := runDeaconResume(deaconResumeCmd, nil)
	if err == nil {
		t.Fatal("runDeaconResume() error = nil, want refusal for agent caller")
	}

	// The pause must survive: still paused, same state.
	paused, state, err := deacon.IsPaused(townRoot)
	if err != nil {
		t.Fatal(err)
	}
	if !paused {
		t.Fatal("pause was lifted despite agent caller refusal")
	}
	if state == nil || state.PausedBy != "human" {
		t.Errorf("pause state = %+v, want preserved human pause", state)
	}
}

// TestRunDeaconResumeRefusesAgentCallerWhenNotPaused verifies the refusal is
// unconditional: agents never run resume, paused or not (the patrol's only
// legal response to a pause is to stop, never to lift it).
func TestRunDeaconResumeRefusesAgentCallerWhenNotPaused(t *testing.T) {
	setupResumeTestTown(t)
	t.Setenv("BD_ACTOR", "mayor")

	if err := runDeaconResume(deaconResumeCmd, nil); err == nil {
		t.Fatal("runDeaconResume() error = nil, want refusal for agent caller")
	}
}

// TestRunDeaconResumeAllowsHumanCallerWhenNotPaused verifies the human path is
// untouched: without agent identity env vars, resume on an unpaused Deacon is
// a clean no-op.
func TestRunDeaconResumeAllowsHumanCallerWhenNotPaused(t *testing.T) {
	setupResumeTestTown(t)

	if err := runDeaconResume(deaconResumeCmd, nil); err != nil {
		t.Fatalf("runDeaconResume() error = %v, want nil for human caller", err)
	}
}
