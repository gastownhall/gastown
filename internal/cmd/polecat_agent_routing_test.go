package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/polecat"
)

// Tests in this file pin the agent-bead routing for `gt polecat list` and
// `gt polecat identity list` (ga-9bw, sibling of 03517efe). Agent beads
// (gt:agent) live in the town/hq DB, but these commands read them via the rig
// route (bd := beads.New(r.Path) + bd.ListAgentBeads()), under which hq-only
// agent beads read as nil and produce phantom NEEDS_RECOVERY
// (cleanup_status=<missing>) entries that disagree with the fixed capacity
// view (census-mismatch hazard, hq-g8ni / ga-zbi class).
//
// The mock bd below reproduces that split: agent-bead queries only return the
// bead when they reach the town DB; any other DB returns an empty list.
// Pre-fix, the rig-route reads miss the bead and these tests fail with the
// phantom NEEDS_RECOVERY / empty identity list; post-fix both reads land on
// the town DB and the census agrees.

const agentRoutingMockBDTemplate = `#!/bin/sh
LOG='__LOG__'
TOWN_BEADS='__TOWN_BEADS__'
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
  list)
    case " $* " in
      *" --label=gt:agent "*)
        if [ "${BEADS_DIR:-}" = "$TOWN_BEADS" ]; then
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

// setupAgentRoutingTestTown builds a fake Gas Town workspace with one rig
// "gastown" and one polecat worktree "toast", and chdirs into the town root
// (workspace discovery is CWD-based). Restores cwd on cleanup.
func setupAgentRoutingTestTown(t *testing.T) string {
	t.Helper()
	townRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}
	for _, dir := range []string{
		filepath.Join(townRoot, "mayor"),
		filepath.Join(townRoot, ".beads"),
		filepath.Join(townRoot, "gastown", "polecats", "toast"),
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

// installAgentBeadRoutingBD installs a mock bd that returns the clean-idle
// agent bead for polecat "toast" only when agent-bead queries reach the town
// DB. Returns the call-log path for the routing pin.
func installAgentBeadRoutingBD(t *testing.T, townRoot, agentBeadID string) string {
	t.Helper()
	agentBeadsJSON := strings.ReplaceAll(`[{"id":"__ID__","title":"Polecat toast in gastown","issue_type":"agent","labels":["gt:agent"],"status":"open","description":"role_type: polecat\nrig: gastown\nagent_state: idle\ncleanup_status: clean"}]`, "__ID__", agentBeadID)
	logPath := filepath.Join(townRoot, "bd-agent-routing.log")
	script := strings.NewReplacer(
		"__LOG__", logPath,
		"__TOWN_BEADS__", filepath.Join(townRoot, ".beads"),
		"__AGENT_BEADS__", agentBeadsJSON,
	).Replace(agentRoutingMockBDTemplate)
	installFakeBD(t, script)
	return logPath
}

// assertAgentBeadReadOnTownDB pins the routing: the agent-bead list read must
// reach the town/hq DB and must not hit the rig DB. A regression to the rig
// route re-creates the phantom NEEDS_RECOVERY census mismatch (ga-9bw).
func assertAgentBeadReadOnTownDB(t *testing.T, logPath, rigPath string) {
	t.Helper()
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mock bd log: %v", err)
	}
	townPrefix := "BEADS_DIR=" + filepath.Join(filepath.Dir(rigPath), ".beads") + " "
	rigPrefix := "BEADS_DIR=" + filepath.Join(rigPath, ".beads") + " "
	sawTownRead := false
	for _, line := range strings.Split(string(logData), "\n") {
		if !strings.Contains(line, "--label=gt:agent") {
			continue
		}
		switch {
		case strings.HasPrefix(line, townPrefix):
			sawTownRead = true
		case strings.HasPrefix(line, rigPrefix):
			t.Fatalf("agent bead read routed to rig DB — rig-route regression (ga-9bw): %s", line)
		}
	}
	if !sawTownRead {
		t.Fatalf("no agent bead read reached the town DB — routing pin broken; mock bd log:\n%s", logData)
	}
}

func TestPolecatListAgentBeadReadRoutesThroughTownDB(t *testing.T) {
	townRoot := setupAgentRoutingTestTown(t)
	_, r, err := getRig("gastown")
	if err != nil {
		t.Fatalf("getRig: %v", err)
	}
	agentBeadID := polecatBeadIDForRig(r, "gastown", "toast")
	logPath := installAgentBeadRoutingBD(t, townRoot, agentBeadID)

	oldJSON, oldAll := polecatListJSON, polecatListAll
	polecatListJSON, polecatListAll = true, false
	t.Cleanup(func() { polecatListJSON, polecatListAll = oldJSON, oldAll })

	out := captureStdout(t, func() {
		if err := runPolecatList(nil, []string{"gastown"}); err != nil {
			t.Fatalf("runPolecatList: %v", err)
		}
	})

	var items []PolecatListItem
	if err := json.Unmarshal([]byte(out), &items); err != nil {
		t.Fatalf("unmarshal list output %q: %v", out, err)
	}
	if len(items) != 1 || items[0].Name != "toast" || items[0].Rig != "gastown" {
		t.Fatalf("items = %+v, want exactly one gastown/toast", items)
	}
	item := items[0]
	// Post-fix census agreement: the agent bead is read from the town DB, so
	// the clean-idle polecat shows cleanup_status=clean and is NOT phantom
	// recovery-blocked. Pre-fix (rig route) the bead is invisible ->
	// cleanup_status=<missing> -> phantom NEEDS_RECOVERY (fails here first).
	if item.CleanupStatus != "clean" {
		t.Errorf("CleanupStatus = %q, want clean (agent bead missed: rig-route read?)", item.CleanupStatus)
	}
	if item.NeedsRecovery {
		t.Errorf("phantom NEEDS_RECOVERY on clean-idle polecat: %+v (reason=%q)", item, item.Reason)
	}
	if item.Verdict == polecat.WorkstateVerdictNeedsRecovery {
		t.Errorf("verdict = %q, want non-recovery", item.Verdict)
	}
	if item.State != polecat.StateIdle {
		t.Errorf("State = %q, want idle", item.State)
	}

	assertAgentBeadReadOnTownDB(t, logPath, r.Path)
}

func TestPolecatIdentityListAgentBeadReadRoutesThroughTownDB(t *testing.T) {
	townRoot := setupAgentRoutingTestTown(t)
	_, r, err := getRig("gastown")
	if err != nil {
		t.Fatalf("getRig: %v", err)
	}
	agentBeadID := polecatBeadIDForRig(r, "gastown", "toast")
	logPath := installAgentBeadRoutingBD(t, townRoot, agentBeadID)

	oldJSON := polecatIdentityListJSON
	polecatIdentityListJSON = true
	t.Cleanup(func() { polecatIdentityListJSON = oldJSON })

	out := captureStdout(t, func() {
		if err := runPolecatIdentityList(nil, []string{"gastown"}); err != nil {
			t.Fatalf("runPolecatIdentityList: %v", err)
		}
	})

	var infos []IdentityInfo
	if err := json.Unmarshal([]byte(out), &infos); err != nil {
		t.Fatalf("unmarshal identity output %q: %v", out, err)
	}
	// Post-fix: the identity is read from the town DB. Pre-fix (rig route):
	// the town-only agent bead is invisible and the list comes back empty.
	if len(infos) != 1 {
		t.Fatalf("identities = %+v, want exactly one (agent bead missed via rig route?)", infos)
	}
	info := infos[0]
	if info.Name != "toast" || info.AgentState != "idle" || info.CleanupStatus != "clean" {
		t.Errorf("identity = %+v, want toast idle clean", info)
	}

	assertAgentBeadReadOnTownDB(t, logPath, r.Path)
}