package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/config"
)

// Tests in this file pin the agent-bead resolution routing for
// `gt agents resolve --rig <rig>` (hq-1xbt, bundled with ga-d6v — same
// root-cause class as ga-9bw / a3849919). Agent beads (gt:agent) live in the
// town/hq DB BY DESIGN (beads.ForAgentBead), but the resolver used to reject
// matches found only in a town source when --rig was given ("patrol await/state
// commands require a rig-local agent bead") and exit 1 — breaking resolution
// of every town-only agent bead, e.g. ga-game-refinery / ga-game-witness
// reported by the game/refinery cycle (hq-wisp-bjux15).
//
// The mock bd below reproduces the town-only agent-bead split: agent-bead
// queries only return the bead when they reach the serving DB; any other DB
// returns an empty list. Pre-fix, the town-only resolve failed with the
// rig-local-required error (exit 1); post-fix it resolves with the ID and
// town provenance. The rig-scoped test pins the mirror case (a legacy
// rig-placed bead still resolves), and the no-match test pins that genuinely
// missing beads still fail loudly.

const agentResolveMockBDTemplate = `#!/bin/sh
LOG='__LOG__'
SERVE_BEADS='__SERVE_BEADS__'
AGENT_BEADS='__AGENT_BEADS__'
printf 'BEADS_DIR=%s PWD=%s ARGS=%s\n' "${BEADS_DIR:-<unset>}" "$(pwd)" "$*" >> "$LOG"
cmd=""
for arg in "$@"; do
  case "$arg" in
    --*) ;;
    *) cmd="$arg"; break ;;
  esac
done
case "$cmd" in
  mol)
    printf '{"wisps":[],"count":0}\n'
    exit 0
    ;;
  query)
    printf '[]\n'
    exit 0
    ;;
  list)
    case " $* " in
      *" --label=gt:agent "*)
        if [ "${BEADS_DIR:-}" = "$SERVE_BEADS" ]; then
          printf '%s\n' "$AGENT_BEADS"
        else
          printf '[]\n'
        fi
        ;;
      *)
        printf '[]\n'
        ;;
    esac
    exit 0
    ;;
esac
exit 0
`

// setupAgentResolveTestTown builds a fake Gas Town workspace with rig
// "gastown" having its OWN beads workspace, and chdirs INTO the rig dir —
// the real-world failing context (`gt agents resolve --rig gastown` run from
// inside the rig, e.g. /gt/game). Restores cwd on cleanup.
func setupAgentResolveTestTown(t *testing.T) (string, string) {
	t.Helper()
	townRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}
	for _, dir := range []string{
		filepath.Join(townRoot, "mayor"),
		filepath.Join(townRoot, ".beads"),
		filepath.Join(townRoot, "gastown"),
		filepath.Join(townRoot, "gastown", ".beads"),
	} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(townRoot, "mayor", "town.json"), []byte(`{"name":"test"}`), 0644); err != nil {
		t.Fatalf("write town.json: %v", err)
	}
	if err := config.SaveRigsConfig(filepath.Join(townRoot, "mayor", "rigs.json"), &config.RigsConfig{
		Version: config.CurrentRigsVersion,
		Rigs: map[string]config.RigEntry{
			"gastown": {GitURL: "https://example.invalid/gastown.git"},
		},
	}); err != nil {
		t.Fatalf("SaveRigsConfig: %v", err)
	}
	rigPath := filepath.Join(townRoot, "gastown")
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(rigPath); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	return townRoot, rigPath
}

// installAgentResolveBD installs a mock bd that returns the refinery agent
// bead only when agent-bead queries reach serveBeadsDir. Returns the call-log
// path for routing assertions.
func installAgentResolveBD(t *testing.T, townRoot, serveBeadsDir, agentBeadID string) string {
	t.Helper()
	agentBeadsJSON := strings.ReplaceAll(`[{"id":"__ID__","title":"Refinery in gastown","issue_type":"agent","labels":["gt:agent"],"status":"open","description":"role_type: refinery\nrig: gastown\nagent_state: idle"}]`, "__ID__", agentBeadID)
	logPath := filepath.Join(townRoot, "bd-agent-resolve.log")
	script := strings.NewReplacer(
		"__LOG__", logPath,
		"__SERVE_BEADS__", serveBeadsDir,
		"__AGENT_BEADS__", agentBeadsJSON,
	).Replace(agentResolveMockBDTemplate)
	installFakeBD(t, script)
	return logPath
}

// withAgentsResolveFlags sets the resolve flags for one test and restores them.
func withAgentsResolveFlags(t *testing.T, role, rig string, asJSON bool) {
	t.Helper()
	oldRole, oldRig, oldJSON, oldQuiet := agentsResolveRole, agentsResolveRig, agentsResolveJSON, agentsResolveQuiet
	agentsResolveRole, agentsResolveRig, agentsResolveJSON, agentsResolveQuiet = role, rig, asJSON, false
	t.Cleanup(func() {
		agentsResolveRole, agentsResolveRig, agentsResolveJSON, agentsResolveQuiet = oldRole, oldRig, oldJSON, oldQuiet
	})
}

// TestAgentsResolveTownOnlyBeadResolvesWithRig is the hq-1xbt regression pin:
// a town-only agent bead (the design placement for gt:agent beads) must
// resolve with --rig and exit 0. Pre-fix the resolver found the bead in the
// town source and then errored ("found only in town-issues; patrol await/state
// commands require a rig-local agent bead") — exit 1 for ga-game-refinery /
// ga-game-witness.
func TestAgentsResolveTownOnlyBeadResolvesWithRig(t *testing.T) {
	townRoot, rigPath := setupAgentResolveTestTown(t)
	agentBeadID := "gt-gastown-refinery"
	logPath := installAgentResolveBD(t, townRoot, filepath.Join(townRoot, ".beads"), agentBeadID)
	withAgentsResolveFlags(t, "refinery", "gastown", false)

	out := captureStdout(t, func() {
		if err := runAgentsResolve(agentsResolveCmd, nil); err != nil {
			t.Fatalf("runAgentsResolve: %v (hq-1xbt regression: town-only agent bead must resolve with --rig)", err)
		}
	})
	if got := strings.TrimSpace(out); got != agentBeadID {
		t.Fatalf("resolved %q, want %q", got, agentBeadID)
	}

	// Routing pin: the resolver must still read BOTH databases — the rig DB
	// as the (now-empty, legacy) fallback and the town DB as the authoritative
	// source — and succeed despite the empty rig result.
	assertAgentResolveReadsBothDBs(t, logPath,
		filepath.Join(rigPath, ".beads"),
		filepath.Join(townRoot, ".beads"))
}

// TestAgentsResolveTownOnlyBeadJSONProvenance pins that --json reports the
// town provenance for a town-only bead (the non-error signal callers use to
// distinguish sources) instead of failing.
func TestAgentsResolveTownOnlyBeadJSONProvenance(t *testing.T) {
	townRoot, _ := setupAgentResolveTestTown(t)
	agentBeadID := "gt-gastown-refinery"
	installAgentResolveBD(t, townRoot, filepath.Join(townRoot, ".beads"), agentBeadID)
	withAgentsResolveFlags(t, "refinery", "gastown", true)

	out := captureStdout(t, func() {
		if err := runAgentsResolve(agentsResolveCmd, nil); err != nil {
			t.Fatalf("runAgentsResolve --json: %v", err)
		}
	})
	var res agentsResolveResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal json output %q: %v", out, err)
	}
	if res.ID != agentBeadID {
		t.Fatalf("resolved id = %q, want %q", res.ID, agentBeadID)
	}
	if res.Source != string(agentSourceTownIssues) {
		t.Fatalf("source = %q, want %q (town-only bead served from town DB)", res.Source, agentSourceTownIssues)
	}
}

// TestAgentsResolveRigScopedBeadStillResolves pins the mirror case from the
// hq-1xbt acceptance criteria ("regression test covers town-only vs
// rig-scoped agent beads"): a legacy rig-placed agent bead resolves from the
// rig source (rank-preferred) exactly as before.
func TestAgentsResolveRigScopedBeadStillResolves(t *testing.T) {
	townRoot, rigPath := setupAgentResolveTestTown(t)
	agentBeadID := "gt-gastown-refinery"
	installAgentResolveBD(t, townRoot, filepath.Join(rigPath, ".beads"), agentBeadID)
	withAgentsResolveFlags(t, "refinery", "gastown", false)

	out := captureStdout(t, func() {
		if err := runAgentsResolve(agentsResolveCmd, nil); err != nil {
			t.Fatalf("runAgentsResolve: %v (rig-scoped agent bead must still resolve)", err)
		}
	})
	if got := strings.TrimSpace(out); got != agentBeadID {
		t.Fatalf("resolved %q, want %q", got, agentBeadID)
	}

	// JSON variant pins the rig provenance for the rig-scoped bead.
	withAgentsResolveFlags(t, "refinery", "gastown", true)
	jsonOut := captureStdout(t, func() {
		if err := runAgentsResolve(agentsResolveCmd, nil); err != nil {
			t.Fatalf("runAgentsResolve --json: %v", err)
		}
	})
	var res agentsResolveResult
	if err := json.Unmarshal([]byte(jsonOut), &res); err != nil {
		t.Fatalf("unmarshal json output %q: %v", jsonOut, err)
	}
	if res.Source != string(agentSourceRigIssues) {
		t.Fatalf("source = %q, want %q (rig-placed bead served from rig DB)", res.Source, agentSourceRigIssues)
	}
}

// TestAgentsResolveNoMatchStillFails pins that the fix does not paper over
// genuinely missing agent beads: no match in either DB still fails loudly.
func TestAgentsResolveNoMatchStillFails(t *testing.T) {
	townRoot, _ := setupAgentResolveTestTown(t)
	// Serve the bead from a directory no query reaches: every DB read is empty.
	installAgentResolveBD(t, townRoot, filepath.Join(townRoot, "nonexistent"), "gt-gastown-refinery")
	withAgentsResolveFlags(t, "refinery", "gastown", false)

	err := runAgentsResolve(agentsResolveCmd, nil)
	if err == nil {
		t.Fatal("runAgentsResolve: want error for missing agent bead, got nil")
	}
	if !strings.Contains(err.Error(), "no agent bead found") {
		t.Fatalf("error = %q, want 'no agent bead found' diagnostic", err)
	}
}

// assertAgentResolveReadsBothDBs pins that agent-bead list reads reached both
// the rig DB (legacy fallback) and the town DB (authoritative source).
func assertAgentResolveReadsBothDBs(t *testing.T, logPath, rigBeadsDir, townBeadsDir string) {
	t.Helper()
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mock bd log: %v", err)
	}
	sawRigRead, sawTownRead := false, false
	for _, line := range strings.Split(string(logData), "\n") {
		if !strings.Contains(line, "--label=gt:agent") {
			continue
		}
		switch {
		case strings.Contains(line, "BEADS_DIR="+rigBeadsDir+" "):
			sawRigRead = true
		case strings.Contains(line, "BEADS_DIR="+townBeadsDir+" "):
			sawTownRead = true
		}
	}
	if !sawRigRead || !sawTownRead {
		t.Fatalf("expected agent-bead reads against both rig (%v) and town (%v) DBs; sawRig=%v sawTown=%v; log:\n%s",
			rigBeadsDir, townBeadsDir, sawRigRead, sawTownRead, logData)
	}
}
