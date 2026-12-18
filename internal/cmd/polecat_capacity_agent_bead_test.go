package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/config"
)

// GO/NO-GO probe tests for the ga-d6v scope #2 fail-loud hardening (ga-zbi
// residual): polecat directories whose agent beads are missing from the
// town/hq DB must produce a visible anomaly row (snapshot.MissingAgentBeads)
// instead of silently feeding nil fields into DecideWorkstate.
//
// NO-GO (pre-fix): the same synthetic scenario produced recovery_blocked=1
// with NO anomaly row anywhere — the snapshot field did not exist — so the
// phantom NEEDS_RECOVERY (cleanup_status=<missing>) was indistinguishable
// from a real recovery state (hq-g8ni / ga-zbi class). Reproduce against the
// pre-fix binary with scripts/gate_probes/polecat-agent-bead-missing.sh
// (silent recovery_blocked, no missing_agent_beads in --json output);
// `git show` of the pre-fix polecat_capacity.go confirms the field is absent.
//
// GO (post-fix): the anomaly row is present, the conservative
// recovery-blocked count is kept (a broken lease is not silently replaced by
// a double-spawn), and an ID-route Show fallback rescues beads that the
// ListAgentBeads label filter misses (e.g. legacy beads without gt:agent).

const missingAgentBeadMockBDTemplate = `#!/bin/sh
LOG='__LOG__'
SHOW_MODE='__SHOW_MODE__'
AGENT_BEAD_JSON='__AGENT_BEAD_JSON__'
printf 'BEADS_DIR=%s ARGS=%s\n' "${BEADS_DIR:-<unset>}" "$*" >> "$LOG"
cmd=""
for arg in "$@"; do
  case "$arg" in
    --*) ;;
    *) cmd="$arg"; break ;;
  esac
done
case "$cmd" in
  mol|query)
    printf '[]\n'
    exit 0
    ;;
  show)
    if [ "$SHOW_MODE" = "present" ]; then
      printf '%s\n' "$AGENT_BEAD_JSON"
      exit 0
    fi
    printf 'issue not found\n' >&2
    exit 1
    ;;
  list)
    printf '[]\n'
    exit 0
    ;;
esac
exit 0
`

// setupMissingAgentBeadTestTown builds a fake town with scheduler cap
// maxPolecats, rig "gastown" (prefix falls back to "gt"), and one polecat
// directory "bobby" with NO agent bead anywhere. Chdirs into townRoot;
// restores cwd on cleanup.
func setupMissingAgentBeadTestTown(t *testing.T, maxPolecats int) string {
	t.Helper()
	townRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}
	for _, dir := range []string{
		filepath.Join(townRoot, "mayor"),
		filepath.Join(townRoot, ".beads"),
		filepath.Join(townRoot, "gastown", "polecats", "bobby"),
	} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	configureScheduler(t, townRoot, maxPolecats, 1)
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
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(townRoot); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	return townRoot
}

// installMissingAgentBeadBD installs a mock bd where every list query is
// empty (the agent bead is missing from both issues and wisps tables).
// showMode "missing" makes `show <id>` fail (bead truly absent); "present"
// makes it return the clean-idle bead (ID-route fallback rescue case).
func installMissingAgentBeadBD(t *testing.T, townRoot, showMode, agentBeadID string) {
	t.Helper()
	agentBeadJSON := strings.ReplaceAll(`[{"id":"__ID__","title":"Polecat bobby in gastown","issue_type":"agent","labels":["gt:agent"],"status":"open","description":"role_type: polecat\nrig: gastown\nagent_state: idle\ncleanup_status: clean"}]`, "__ID__", agentBeadID)
	script := strings.NewReplacer(
		"__LOG__", filepath.Join(townRoot, "bd-missing-agent.log"),
		"__SHOW_MODE__", showMode,
		"__AGENT_BEAD_JSON__", agentBeadJSON,
	).Replace(missingAgentBeadMockBDTemplate)
	installFakeBD(t, script)
}

// TestCapacitySnapshotMissingAgentBeadAnomalyRow is the GO probe: a polecat
// dir with no agent bead anywhere yields the anomaly row AND keeps the
// conservative recovery-blocked count. Pre-fix this was a silent phantom
// (NO-GO: recovery_blocked=1, no anomaly row — see file header).
func TestCapacitySnapshotMissingAgentBeadAnomalyRow(t *testing.T) {
	townRoot := setupMissingAgentBeadTestTown(t, 2)
	agentID := testPolecatAgentID(townRoot, "gastown", "bobby")
	installMissingAgentBeadBD(t, townRoot, "missing", agentID)

	snapshot, err := polecatCapacitySnapshotForTownNoCleanup(townRoot)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(snapshot.MissingAgentBeads) != 1 || snapshot.MissingAgentBeads[0] != agentID {
		t.Fatalf("MissingAgentBeads = %v, want [%s] (anomaly row must be present — GO probe)", snapshot.MissingAgentBeads, agentID)
	}
	// Conservative accounting: the missing-bead polecat stays recovery-blocked
	// and counts toward capacity (a broken lease is not silently replaced by
	// a double-spawn), but the anomaly row makes it loud.
	if snapshot.RecoveryBlocked != 1 {
		t.Errorf("RecoveryBlocked = %d, want 1 (conservative count for missing-bead polecat)", snapshot.RecoveryBlocked)
	}
	if snapshot.Free != 1 {
		t.Errorf("Free = %d, want 1 (max=2 minus the blocked slot)", snapshot.Free)
	}
}

// TestCapacitySnapshotMissingAgentBeadIDFallbackRescues is the GO probe for
// the ID-route fallback: when ListAgentBeads misses a bead (e.g. legacy bead
// without the gt:agent label) but `show <id>` finds it, the snapshot uses the
// bead instead of recording a false anomaly.
func TestCapacitySnapshotMissingAgentBeadIDFallbackRescues(t *testing.T) {
	townRoot := setupMissingAgentBeadTestTown(t, 2)
	agentID := testPolecatAgentID(townRoot, "gastown", "bobby")
	installMissingAgentBeadBD(t, townRoot, "present", agentID)

	snapshot, err := polecatCapacitySnapshotForTownNoCleanup(townRoot)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(snapshot.MissingAgentBeads) != 0 {
		t.Fatalf("MissingAgentBeads = %v, want empty (ID-route Show fallback should have rescued %s)", snapshot.MissingAgentBeads, agentID)
	}
	if snapshot.ReusableIdle != 1 {
		t.Errorf("ReusableIdle = %d, want 1 (rescued bead is clean-idle)", snapshot.ReusableIdle)
	}
	if snapshot.RecoveryBlocked != 0 {
		t.Errorf("RecoveryBlocked = %d, want 0 (rescued bead must not phantom-block)", snapshot.RecoveryBlocked)
	}
}

// TestPolecatAdmissionErrorMentionsDegradedCensus pins the admission-error
// note: denials caused (in part) by missing agent beads say so instead of
// sending operators chasing ghost recovery states.
func TestPolecatAdmissionErrorMentionsDegradedCensus(t *testing.T) {
	err := &polecatCapacityAdmissionError{
		Snapshot: polecatCapacitySnapshot{
			Max:               1,
			RecoveryBlocked:   1,
			capacityUsed:      1,
			MissingAgentBeads: []string{"gt-gastown-polecat-bobby"},
		},
		Reason: "configured scheduler.max_polecats capacity is full",
	}
	msg := err.Error()
	if !strings.Contains(msg, "degraded census") || !strings.Contains(msg, "gt-gastown-polecat-bobby") {
		t.Fatalf("admission error %q should mention the degraded census and the missing bead ID", msg)
	}
}

// testPolecatAgentID mirrors the production agent-ID construction so the
// tests do not hardcode the prefix derivation.
func testPolecatAgentID(townRoot, rigName, polecatName string) string {
	prefix := beads.GetPrefixForRig(townRoot, rigName)
	return beads.PolecatBeadIDWithPrefix(prefix, rigName, polecatName)
}
