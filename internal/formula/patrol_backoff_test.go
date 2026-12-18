package formula

import (
	"strings"
	"testing"
)

// TestPatrolFormulasHaveBackoffLogic verifies that patrol formulas include
// await-signal backoff logic in their loop-or-exit steps.
//
// This is a regression test for a bug where the witness patrol formula's
// await-signal logic was accidentally removed by subsequent commits,
// causing a tight loop when the rig was idle.
//
// See: PR #1052 (original fix), gt-tjm9q (regression report)
// See: gt-0hzeo (refinery stall bug — missing await-signal)
func TestPatrolFormulasHaveBackoffLogic(t *testing.T) {
	// Patrol formulas that must have backoff logic.
	// The loopStepID is the step that contains the await-signal logic;
	// witness/deacon use "loop-or-exit", refinery uses "burn-or-loop".
	type patrolFormula struct {
		name       string
		loopStepID string
		awaitCmd   string // "await-signal" or "await-event"
	}

	patrolFormulas := []patrolFormula{
		{"mol-witness-patrol.formula.toml", "loop-or-exit", "await-signal"},
		{"mol-deacon-patrol.formula.toml", "loop-or-exit", "await-signal"},
		{"mol-refinery-patrol.formula.toml", "burn-or-loop", "await-event"},
	}

	for _, pf := range patrolFormulas {
		t.Run(pf.name, func(t *testing.T) {
			// Read formula content directly from embedded FS
			content, err := formulasFS.ReadFile("formulas/" + pf.name)
			if err != nil {
				t.Fatalf("reading %s: %v", pf.name, err)
			}

			contentStr := string(content)

			// Verify the formula contains the loop/decision step
			doubleQuoted := `id = "` + pf.loopStepID + `"`
			singleQuoted := `id = '` + pf.loopStepID + `'`
			if !strings.Contains(contentStr, doubleQuoted) &&
				!strings.Contains(contentStr, singleQuoted) {
				t.Fatalf("%s: %s step not found", pf.name, pf.loopStepID)
			}

			// Verify the formula contains the required backoff patterns.
			// Witness/deacon use await-signal; refinery uses await-event
			// (file-based event channel system). Both provide backoff logic.
			requiredPatterns := []string{
				pf.awaitCmd,
				"backoff",
				"gt mol step " + pf.awaitCmd,
			}

			for _, pattern := range requiredPatterns {
				if !strings.Contains(contentStr, pattern) {
					t.Errorf("%s missing required pattern %q\n"+
						"The %s step must include %s with backoff logic "+
						"to prevent tight loops when the rig is idle.\n"+
						"See PR #1052 for the original fix.",
						pf.name, pattern, pf.loopStepID, pf.awaitCmd)
				}
			}
		})
	}
}

// TestPatrolFormulasHaveReportCycle verifies that all three patrol formulas
// include `gt patrol report` in their loop step.
//
// The patrol report command atomically closes the current patrol wisp and
// starts a new one, replacing the old squash+new pattern.
//
// Regression test: replaces TestPatrolFormulasHaveSquashCycle (steveyegge/gastown#1371).
func TestPatrolFormulasHaveReportCycle(t *testing.T) {
	type patrolFormula struct {
		name       string
		loopStepID string
	}

	patrolFormulas := []patrolFormula{
		{"mol-witness-patrol.formula.toml", "loop-or-exit"},
		{"mol-deacon-patrol.formula.toml", "loop-or-exit"},
		{"mol-refinery-patrol.formula.toml", "burn-or-loop"},
	}

	for _, pf := range patrolFormulas {
		t.Run(pf.name, func(t *testing.T) {
			content, err := formulasFS.ReadFile("formulas/" + pf.name)
			if err != nil {
				t.Fatalf("reading %s: %v", pf.name, err)
			}

			f, err := Parse(content)
			if err != nil {
				t.Fatalf("parsing %s: %v", pf.name, err)
			}

			var loopDesc string
			for _, step := range f.Steps {
				if step.ID == pf.loopStepID {
					loopDesc = step.Description
					break
				}
			}
			if loopDesc == "" {
				t.Fatalf("%s: %s step not found or has empty description", pf.name, pf.loopStepID)
			}

			// The loop step must use gt patrol report to close current and start next cycle
			if !strings.Contains(loopDesc, "gt patrol report") {
				t.Errorf("%s %s step missing \"gt patrol report\" (close current patrol and start next cycle)\n"+
					"All patrol formulas must use gt patrol report in their loop step.",
					pf.name, pf.loopStepID)
			}
		})
	}
}

// TestPatrolFormulasHaveWispGC verifies that all three patrol formulas
// include `bd mol wisp gc` in their inbox-check step for safe cleanup.
//
// Cleanup is a --dry-run preview inside active patrols (ga-g2o hazard rule);
// destructive GC belongs to the reaper dog, not to patrol sessions.
//
// Regression test for steveyegge/gastown#1712.
func TestPatrolFormulasHaveWispGC(t *testing.T) {
	patrolFormulas := []string{
		"mol-witness-patrol.formula.toml",
		"mol-deacon-patrol.formula.toml",
		"mol-refinery-patrol.formula.toml",
	}

	for _, name := range patrolFormulas {
		t.Run(name, func(t *testing.T) {
			content, err := formulasFS.ReadFile("formulas/" + name)
			if err != nil {
				t.Fatalf("reading %s: %v", name, err)
			}

			f, err := Parse(content)
			if err != nil {
				t.Fatalf("parsing %s: %v", name, err)
			}

			// Find the inbox-check step (first step in all patrol formulas)
			var inboxDesc string
			for _, step := range f.Steps {
				if step.ID == "inbox-check" {
					inboxDesc = step.Description
					break
				}
			}
			if inboxDesc == "" {
				t.Fatalf("%s: inbox-check step not found or has empty description", name)
			}

			if !strings.Contains(inboxDesc, "bd mol wisp gc") {
				t.Errorf("%s inbox-check step missing \"bd mol wisp gc\"\n"+
					"All patrol formulas must run wisp GC at the start of each cycle\n"+
					"to clean up stale wisps from abnormal exits.\n"+
					"See steveyegge/gastown#1712.",
					name)
			}
		})
	}
}

// TestDeaconPatrolDoesNotRunAgeBasedWispGC verifies that the Deacon patrol
// does not reap open step wisps from its own active patrol molecule, and that
// its closed-wisp cleanup is a NON-DESTRUCTIVE preview.
//
// Regression test for hq-3pp.
// Updated for ga-g2o: cleanup must be a --dry-run preview, never --force —
// unscoped wisp GC destroyed live merge-request wisps (ga-wisp-32g) and
// closed MR evidence (ga-wisp-0e1); wisps are dolt_ignore, unrecoverable.
func TestDeaconPatrolDoesNotRunAgeBasedWispGC(t *testing.T) {
	content, err := formulasFS.ReadFile("formulas/mol-deacon-patrol.formula.toml")
	if err != nil {
		t.Fatalf("reading deacon patrol formula: %v", err)
	}

	f, err := Parse(content)
	if err != nil {
		t.Fatalf("parsing deacon patrol formula: %v", err)
	}

	var inboxDesc string
	for _, step := range f.Steps {
		if step.ID == "inbox-check" {
			inboxDesc = step.Description
			break
		}
	}
	if inboxDesc == "" {
		t.Fatal("deacon patrol formula: inbox-check step not found or has empty description")
	}

	if !strings.Contains(inboxDesc, "bd mol wisp gc --closed --dry-run") {
		t.Fatal("deacon inbox-check must keep closed-wisp cleanup as a dry-run preview")
	}
	if strings.Contains(inboxDesc, "bd mol wisp gc --closed --force") {
		t.Fatal("deacon inbox-check must not run destructive closed-wisp GC (ga-g2o)")
	}
	if strings.Contains(inboxDesc, "bd mol wisp gc --age") {
		t.Fatal("deacon inbox-check must not run age-based wisp GC inside the active patrol")
	}
}

// TestPatrolFormulasForbidDestructiveWispGC verifies that no patrol formula
// prescribes destructive `bd mol wisp gc ... --force` cleanup as a command.
//
// ga-g2o: unscoped wisp GC destroyed live merge-request wisps (ga-wisp-32g)
// and closed MR evidence (ga-wisp-0e1); wisps are dolt_ignore, so the loss is
// unrecoverable. Cleanup steps must be --dry-run previews; actual cleanup
// belongs to the reaper dog, which excludes gt:merge-request-labeled wisps.
func TestPatrolFormulasForbidDestructiveWispGC(t *testing.T) {
	patrolFormulas := []string{
		"mol-witness-patrol.formula.toml",
		"mol-deacon-patrol.formula.toml",
		"mol-refinery-patrol.formula.toml",
	}

	for _, name := range patrolFormulas {
		t.Run(name, func(t *testing.T) {
			content, err := formulasFS.ReadFile("formulas/" + name)
			if err != nil {
				t.Fatalf("reading %s: %v", name, err)
			}

			f, err := Parse(content)
			if err != nil {
				t.Fatalf("parsing %s: %v", name, err)
			}

			for _, step := range f.Steps {
				for _, line := range strings.Split(step.Description, "\n") {
					trimmed := strings.TrimSpace(line)
					if strings.HasPrefix(trimmed, "bd mol wisp gc") && strings.Contains(trimmed, "--force") {
						t.Errorf("%s step %q prescribes destructive wisp GC: %q\n"+
							"ga-g2o: patrol formulas must use --dry-run previews only.",
							name, step.ID, trimmed)
					}
				}
			}
		})
	}
}

// TestPatrolFormulasUseDynamicBeadResolution verifies that patrol formulas
// resolve their agent bead ID dynamically at runtime via `gt agents resolve`,
// rather than hardcoding a prefix like `gt-<rig>-refinery`.
//
// Hardcoded IDs break when AgentBeadIDWithPrefix collapses the rig component
// (prefix == rig), producing e.g. "cp-refinery" instead of "gt-cp-refinery".
//
// Regression test for hq-9xs.
func TestPatrolFormulasUseDynamicBeadResolution(t *testing.T) {
	patrolFormulas := []string{
		"mol-witness-patrol.formula.toml",
		"mol-refinery-patrol.formula.toml",
	}
	expectedResolver := map[string]string{
		"mol-witness-patrol.formula.toml":  "YOUR_AGENT_BEAD=$(gt agents resolve --role witness --rig {{rig}})",
		"mol-refinery-patrol.formula.toml": "YOUR_AGENT_BEAD=$(gt agents resolve --role refinery --rig {{rig}})",
	}

	for _, name := range patrolFormulas {
		t.Run(name, func(t *testing.T) {
			content, err := formulasFS.ReadFile("formulas/" + name)
			if err != nil {
				t.Fatalf("reading %s: %v", name, err)
			}

			f, err := Parse(content)
			if err != nil {
				t.Fatalf("parsing %s: %v", name, err)
			}

			// Find the loop/exit step
			var loopDesc string
			for _, step := range f.Steps {
				if step.ID == "loop-or-exit" || step.ID == "burn-or-loop" {
					loopDesc = step.Description
					break
				}
			}
			if loopDesc == "" {
				t.Fatalf("%s: loop step not found or has empty description", name)
			}

			// Must use dynamic resolution through the agent resolver. The older
			// bd-list query only sees one table in one DB and misses wisp-backed
			// or town-stranded agent beads.
			if !strings.Contains(loopDesc, expectedResolver[name]) {
				t.Errorf("%s loop step missing dynamic agent bead resolution via gt agents resolve.\n"+
					"Agent bead IDs must be resolved at runtime, not hardcoded.\n"+
					"See hq-9xs.",
					name)
			}
			if !strings.Contains(loopDesc, `--agent-bead "$YOUR_AGENT_BEAD"`) {
				t.Errorf("%s loop step must pass the resolved agent bead to await", name)
			}
			if !strings.Contains(loopDesc, `gt agents state "$YOUR_AGENT_BEAD" --set idle=0`) {
				t.Errorf("%s loop step must reset state on the resolved agent bead", name)
			}
			if strings.Contains(loopDesc, "bd list --label=gt:agent") {
				t.Errorf("%s loop step still uses legacy bd-list agent resolution", name)
			}

			// Must NOT hardcode gt-<rig> prefix pattern
			if strings.Contains(loopDesc, "gt-<rig>") {
				t.Errorf("%s loop step hardcodes gt-<rig> prefix.\n"+
					"This breaks when AgentBeadIDWithPrefix collapses the ID (prefix == rig).\n"+
					"See hq-9xs.",
					name)
			}
			if strings.Contains(loopDesc, "{{prefix}}-{{rig}}-witness") || strings.Contains(loopDesc, "{{prefix}}-{{rig}}-refinery") {
				t.Errorf("%s loop step hardcodes prefix/rig agent bead instead of resolved ID", name)
			}
		})
	}
}

// TestDeaconPatrolHasHeartbeatSteps verifies the deacon patrol formula
// includes heartbeat refresh steps to prevent the daemon from killing a
// healthy Deacon mid-cycle.
//
// Without heartbeat refreshes, a patrol cycle that exceeds 20 minutes
// (HeartbeatVeryStaleThreshold = 20m) causes the daemon to consider the Deacon
// stuck and kill it, even though the Deacon is actively executing steps.
func TestDeaconPatrolHasHeartbeatSteps(t *testing.T) {
	content, err := formulasFS.ReadFile("formulas/mol-deacon-patrol.formula.toml")
	if err != nil {
		t.Fatalf("reading deacon patrol formula: %v", err)
	}

	f, err := Parse(content)
	if err != nil {
		t.Fatalf("parsing deacon patrol formula: %v", err)
	}

	// The first step must be the heartbeat step (no dependencies)
	if len(f.Steps) == 0 {
		t.Fatal("deacon patrol formula has no steps")
	}
	if f.Steps[0].ID != "heartbeat" {
		t.Errorf("first step should be \"heartbeat\", got %q", f.Steps[0].ID)
	}
	if !strings.Contains(f.Steps[0].Description, "gt deacon heartbeat") {
		t.Error("heartbeat step must contain \"gt deacon heartbeat\" command")
	}

	// inbox-check must depend on heartbeat
	for _, step := range f.Steps {
		if step.ID == "inbox-check" {
			hasHeartbeatDep := false
			for _, dep := range step.Needs {
				if dep == "heartbeat" {
					hasHeartbeatDep = true
					break
				}
			}
			if !hasHeartbeatDep {
				t.Error("inbox-check step must depend on \"heartbeat\" step")
			}
			break
		}
	}

	// There should be a mid-cycle heartbeat step
	foundMid := false
	foundPreAwait := false
	foundMandatoryHandoff := false
	for _, step := range f.Steps {
		if step.ID == "heartbeat-mid" {
			foundMid = true
			if !strings.Contains(step.Description, "gt deacon heartbeat") {
				t.Error("heartbeat-mid step must contain \"gt deacon heartbeat\" command")
			}
		}
		if step.ID == "loop-or-exit" && strings.Contains(step.Description, "pre-await checkpoint") {
			foundPreAwait = true
			if !strings.Contains(step.Description, "gt deacon heartbeat") {
				t.Error("loop-or-exit step must refresh heartbeat before await-signal")
			}
			if strings.Contains(step.Description, "gt handoff -s") && strings.Contains(step.Description, "mandatory") {
				foundMandatoryHandoff = true
			}
			heartbeatPos := strings.Index(step.Description, "gt deacon heartbeat \"pre-await checkpoint\"")
			awaitPos := strings.Index(step.Description, "gt mol step await-signal")
			if heartbeatPos == -1 || awaitPos == -1 {
				t.Error("loop-or-exit step must contain both pre-await heartbeat and await-signal commands")
			} else if heartbeatPos > awaitPos {
				t.Error("pre-await heartbeat must appear before await-signal to close the stale-heartbeat window")
			}
		}
	}
	if !foundMid {
		t.Error("deacon patrol formula must have a \"heartbeat-mid\" step for mid-cycle refresh")
	}
	if !foundPreAwait {
		t.Error("deacon patrol formula must refresh heartbeat again before await-signal")
	}
	if !foundMandatoryHandoff {
		t.Error("deacon patrol formula must require gt handoff after patrol report")
	}
}

// TestPaneOwnerGuardWiring verifies the pane-owner guard (hq-c4k9, hq-wwh5)
// is wired into the town-mutating formulas:
//
//   - mol-deacon-patrol: a cycle-gate step "pane-owner-check" must exist
//     directly after "heartbeat" (needs heartbeat), inbox-check must depend
//     on it, and every step that performs a town mutation (bd close / wisp
//     ops / sling-dispatch / destructive session-process-worker ops) must
//     re-run "gt pane-owner" before mutating.
//   - mol-witness-patrol / mol-refinery-patrol: the same cycle-gate step
//     opens the formula (neither has a heartbeat step) and every
//     town-mutating step carries the inline re-check.
//   - mol-dog-reaper: the same cycle-gate step must gate the first action.
//
// Regression class: town-plane-only formula edits get wiped by
// embedded→town syncs (hq-b3kr), and formula edits can silently drop
// guard blocks. This test pins the wiring in the embedded source so syncs
// are no-ops for the guard and accidental removals fail CI.
func TestPaneOwnerGuardWiring(t *testing.T) {
	// Town-mutating steps that must carry an inline "gt pane-owner" re-check.
	mutationSteps := []string{
		"gate-evaluation",            // bd gate close
		"dispatch-gated-molecules",   // gt sling
		"check-convoy-completion",    // gt convoy check (auto-closes convoys)
		"dolt-health",                // gt dog dispatch / kill-imposters / dolt cleanup
		"orphan-check",               // gt sling mol-orphan-scan
		"session-gc",                 // gt sling mol-session-gc
		"wisp-compact",               // gt compact (wisp ops)
		"compact-report",             // gt compact report (runs compaction)
		"patrol-digest",              // gt patrol digest (bead create/delete)
		"loop-or-exit",               // gt patrol report (wisp chain) + gt handoff
		// hq-wwh5: destructive steps outside the original bd-close/wisp/sling
		// families (were cycle-gate-covered only).
		"orphan-process-cleanup",     // gt deacon cleanup-orphans (SIGTERM sweep)
		"test-pollution-cleanup",     // dolt kill-imposters / dir removal / worktree prune
		"health-scan",                // gt witness/refinery restart (session kill+respawn)
		"zombie-scan",                // gt warrant file (bead creation)
		"dog-pool-maintenance",       // gt dog add / gt dog remove (session+work state)
		"dog-health-check",           // gt warrant file / gt dog clear --force
	}

	content, err := formulasFS.ReadFile("formulas/mol-deacon-patrol.formula.toml")
	if err != nil {
		t.Fatalf("reading deacon patrol formula: %v", err)
	}
	f, err := Parse(content)
	if err != nil {
		t.Fatalf("parsing deacon patrol formula: %v", err)
	}

	// Cycle-gate step: exists, runs the guard, sits directly after heartbeat.
	var gateIdx = -1
	for i, step := range f.Steps {
		if step.ID == "pane-owner-check" {
			gateIdx = i
			if !strings.Contains(step.Description, "gt pane-owner") {
				t.Error("pane-owner-check step must run the \"gt pane-owner\" command")
			}
			if len(step.Needs) != 1 || step.Needs[0] != "heartbeat" {
				t.Errorf("pane-owner-check must depend only on heartbeat, got %v", step.Needs)
			}
		}
	}
	if gateIdx == -1 {
		t.Fatal("deacon patrol formula must have a \"pane-owner-check\" step (hq-c4k9)")
	}
	if gateIdx != 1 || f.Steps[0].ID != "heartbeat" {
		t.Errorf("pane-owner-check must sit directly after heartbeat (first two steps), got steps[0]=%q steps[1]=%q",
			f.Steps[0].ID, f.Steps[1].ID)
	}

	// inbox-check must depend on the gate (so no mutation can precede it).
	for _, step := range f.Steps {
		if step.ID == "inbox-check" {
			hasGateDep := false
			for _, dep := range step.Needs {
				if dep == "pane-owner-check" {
					hasGateDep = true
				}
			}
			if !hasGateDep {
				t.Error("inbox-check step must depend on \"pane-owner-check\" (hq-c4k9)")
			}
		}
	}

	// Every town-mutating step must carry the inline re-check.
	byID := make(map[string]Step, len(f.Steps))
	for _, step := range f.Steps {
		byID[step.ID] = step
	}
	for _, id := range mutationSteps {
		step, ok := byID[id]
		if !ok {
			t.Errorf("mutation step %q missing from formula", id)
			continue
		}
		if !strings.Contains(step.Description, "gt pane-owner") {
			t.Errorf("town-mutating step %q must re-run \"gt pane-owner\" before mutating (hq-c4k9)", id)
		}
	}

	// Witness + refinery patrol formulas (hq-wwh5): the guard was entirely
	// absent there. Same cycle-gate wiring as the reaper formula — the gate
	// opens the formula (neither has a heartbeat step) and every town-mutating
	// step carries the inline re-check.
	checkGateOpensFormula(t, "mol-witness-patrol.formula.toml", []string{
		"inbox-check",            // bd close cleanup wisps / bd create swarm wisps
		"process-cleanups",       // gt session restart / bd close cleanup wisps
		"check-refinery",         // gt session start <rig>/refinery (session wake)
		"survey-workers",         // gt patrol scan --notify (auto-restarts) / bd update orphan reset
		"check-timer-gates",      // bd gate check --escalate (audit bead creation)
		"check-swarm-completion", // bd close swarm tracking wisp
		"loop-or-exit",           // gt patrol report (wisp chain) + gt handoff
	})
	checkGateOpensFormula(t, "mol-refinery-patrol.formula.toml", []string{
		"merged-pr-sweep",            // gt mq post-merge (MR close + branch delete)
		"process-branch",             // bd create conflict-resolution task
		"handle-failures",            // bd update notes / bd create bug
		"merge-push",                 // merge+push + gt mq post-merge
		"generate-summary",           // conditional gt mq post-merge re-run
		"check-integration-branches", // gt mq integration land + bd create/update
		"patrol-cleanup",             // bd close orphaned MR beads
		"burn-or-loop",               // gt patrol report (wisp chain) + gt handoff
	})

	// Reaper dog formula: same cycle-gate wiring.
	reaperContent, err := formulasFS.ReadFile("formulas/mol-dog-reaper.formula.toml")
	if err != nil {
		t.Fatalf("reading mol-dog-reaper formula: %v", err)
	}
	rf, err := Parse(reaperContent)
	if err != nil {
		t.Fatalf("parsing mol-dog-reaper formula: %v", err)
	}
	if len(rf.Steps) == 0 || rf.Steps[0].ID != "pane-owner-check" {
		t.Fatal("mol-dog-reaper formula must open with a \"pane-owner-check\" step (hq-c4k9)")
	}
	if !strings.Contains(rf.Steps[0].Description, "gt pane-owner") {
		t.Error("mol-dog-reaper pane-owner-check must run the \"gt pane-owner\" command")
	}
	if len(rf.Steps) < 2 || rf.Steps[1].ID != "scan" {
		t.Fatal("mol-dog-reaper: scan must follow pane-owner-check")
	}
	hasGateDep := false
	for _, dep := range rf.Steps[1].Needs {
		if dep == "pane-owner-check" {
			hasGateDep = true
		}
	}
	if !hasGateDep {
		t.Error("mol-dog-reaper scan step must depend on \"pane-owner-check\"")
	}
}

// checkGateOpensFormula verifies the pane-owner guard wiring for a patrol
// formula whose first mutating step is NOT a heartbeat (hq-wwh5): the
// "pane-owner-check" gate must open the formula, run "gt pane-owner", the
// first real step must depend on it, and every listed town-mutating step
// must carry an inline "gt pane-owner" re-check.
func checkGateOpensFormula(t *testing.T, fileName string, mutationSteps []string) {
	t.Helper()
	content, err := formulasFS.ReadFile("formulas/" + fileName)
	if err != nil {
		t.Fatalf("reading %s: %v", fileName, err)
	}
	f, err := Parse(content)
	if err != nil {
		t.Fatalf("parsing %s: %v", fileName, err)
	}
	if len(f.Steps) == 0 || f.Steps[0].ID != "pane-owner-check" {
		t.Fatalf("%s must open with a \"pane-owner-check\" step (hq-wwh5)", fileName)
	}
	if !strings.Contains(f.Steps[0].Description, "gt pane-owner") {
		t.Errorf("%s pane-owner-check must run the \"gt pane-owner\" command", fileName)
	}
	byID := make(map[string]Step, len(f.Steps))
	for _, step := range f.Steps {
		byID[step.ID] = step
	}
	inbox, ok := byID["inbox-check"]
	if !ok {
		t.Errorf("%s: inbox-check step missing", fileName)
	} else {
		hasGateDep := false
		for _, dep := range inbox.Needs {
			if dep == "pane-owner-check" {
				hasGateDep = true
			}
		}
		if !hasGateDep {
			t.Errorf("%s inbox-check must depend on \"pane-owner-check\" (hq-wwh5)", fileName)
		}
	}
	for _, id := range mutationSteps {
		step, ok := byID[id]
		if !ok {
			t.Errorf("%s mutation step %q missing from formula", fileName, id)
			continue
		}
		if !strings.Contains(step.Description, "gt pane-owner") {
			t.Errorf("%s mutation step %q must re-run \"gt pane-owner\" before mutating (hq-wwh5)", fileName, id)
		}
	}
}

// TestStrictRecipientAwaitWiring verifies the strict recipient-routed await
// (hq-pp33, phase 3 of events recipient routing) is wired into the patrol
// formulas that loop on await-signal:
//
//   - mol-deacon-patrol and mol-witness-patrol: the loop-or-exit step's
//     await-signal command must carry --recipient-only, so pane-bound
//     patrols wake only on events addressed to their session and paneless
//     orphans (no $GT_SESSION) can never self-wake on the shared broadcast
//     (hq-lokp candidate 2 fan-out root).
//
// Audit note (not pinned as absence): mol-dog-reaper is timer-dispatched
// one-shot with no await loop, and mol-refinery-patrol wakes via the
// file-based await-event channel (a separate mechanism, recipient support
// tracked separately) — neither runs await-signal.
//
// Regression class: embedded→town formula syncs can wipe edits (hq-b3kr),
// and the strict flag can be silently dropped from the command line.
func TestStrictRecipientAwaitWiring(t *testing.T) {
	strictFormulas := []string{
		"mol-deacon-patrol.formula.toml",
		"mol-witness-patrol.formula.toml",
	}

	for _, fileName := range strictFormulas {
		t.Run(fileName, func(t *testing.T) {
			content, err := formulasFS.ReadFile("formulas/" + fileName)
			if err != nil {
				t.Fatalf("reading %s: %v", fileName, err)
			}
			f, err := Parse(content)
			if err != nil {
				t.Fatalf("parsing %s: %v", fileName, err)
			}

			var loopDesc string
			for _, step := range f.Steps {
				if step.ID == "loop-or-exit" {
					loopDesc = step.Description
					break
				}
			}
			if loopDesc == "" {
				t.Fatalf("%s: loop-or-exit step not found", fileName)
			}

			awaitIdx := strings.Index(loopDesc, "gt mol step await-signal")
			if awaitIdx == -1 {
				t.Fatalf("%s: loop-or-exit step missing \"gt mol step await-signal\" (hq-pp33)", fileName)
			}
			// The await command (up to the closing code fence) must be strict.
			cmdEnd := strings.Index(loopDesc[awaitIdx:], "\n```")
			if cmdEnd == -1 {
				t.Fatalf("%s: await-signal command block not terminated (hq-pp33)", fileName)
			}
			cmdBlock := loopDesc[awaitIdx : awaitIdx+cmdEnd]
			if !strings.Contains(cmdBlock, "--recipient-only") {
				t.Errorf("%s: loop-or-exit await-signal must run --recipient-only (strict recipient routing, hq-pp33)\n"+
					"Paneless orphans must never self-wake on the shared broadcast; a session\n"+
					"without $GT_SESSION cannot run strict mode at all.", fileName)
			}
			// Backoff parameters must survive the strict migration (regression
			// guard for the tight-loop bug class, gt-tjm9q/gt-0hzeo).
			if !strings.Contains(cmdBlock, "--backoff-base") {
				t.Errorf("%s: await-signal must keep --backoff-base (hq-pp33 migration must not drop backoff)", fileName)
			}
		})
	}
}
