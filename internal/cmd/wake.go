// gt wake — wake/resume registration for deadline-bearing work.
//
// Anti-stall plan C5 (factory-operations spec R4 "Wake and resume for
// deadline-bearing work", openspec change add-anti-stall-operations).
// This command is the single registration surface for the wake-row
// convention:
//
//   - completion contract (spec R4 scenario "completion contract on
//     incomplete deadline-bearing turns"): a turn ending with a
//     deadline-bearing plan incomplete must post a status bead, request a
//     wake, and name an owner — the three travel together. `gt wake --status`
//     performs all three store-visibly in one registration.
//   - killed-turn RESUME (spec R4 scenario "killed turns get an external
//     resumer"): when a turn/session is killed while carrying deadline-bearing
//     work, the factory records a named external RESUME owner + automatic
//     re-trigger (the resumer triple) via registerKilledTurnResume.
//   - stopped-state resumer triple (spec R4 scenario "resumer triple on
//     every stopped state"): checkStoppedStateDeadlineWork names the
//     violation on session-stop surfaces.
//
// PAUSE LAW (plan sec6:474): everything here writes store-visible bead rows
// ONLY. No scheduler state file is hand-edited, no heartbeat/watchdog pause
// mechanism is bypassed, nothing is spawned. Recording a wake is bookkeeping;
// the re-trigger itself stays with the registered mechanism (e.g. gt sling
// re-dispatch by the named resumer) — spawning remains user-managed and
// there is no self-reschedule authority for non-deadline work (plan sec6:471):
// gt wake REFUSES rows without the C4 deadline marker.
package cmd

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/style"
	"github.com/steveyegge/gastown/internal/workspace"
)

// killedTurnRefireWindow is the named default re-trigger window recorded in
// the resumer triple's time component when the factory registers a killed-turn
// RESUME: the wake fires this far after detection. Design D4 pattern: named
// parameter with an initial default, factory-tunable, tuning recorded on bead.
// Initial default 30m matches the plan's fixed P1/block-age thresholds
// (anti-stall plan sec3; design D4 of add-anti-stall-operations).
const killedTurnRefireWindow = 30 * time.Minute

// killedTurnMechanism is the mechanism component recorded for killed-turn
// RESUME registrations: the deacon re-fires the work through the existing
// pause-aware dispatch machinery.
const killedTurnMechanism = "gt sling re-dispatch"

var (
	wakeAgent     string
	wakeAt        string
	wakeMechanism string
	wakeStatus    bool
	wakeNote      string
)

var wakeCmd = &cobra.Command{
	Use:   "wake <bead-id>",
	Short: "Register a wake/resumer for deadline-bearing work (spec R4)",
	Long: `Register the wake row for a deadline-bearing bead: request a one-shot
wake and name the resumer triple (agent, time, mechanism).

The bead MUST carry the C4 deadline marker (expected-action-by) — wake
registration is for deadline-bearing work only (pause law: no self-reschedule
authority for non-deadline work, plan sec6:471).

With --status, the completion contract's three parts travel together in one
registration: a status bead is posted (cross-row wake reference via wake-for),
the wake is requested (wake-requested), and the owner is named (resumer-triple
+ status-bead fields on the item row).

Examples:
  # Register a resumer on a deadline-bearing bead
  gt wake ga-xvng --agent deacon --at 2026-12-17T23:00:00Z --mechanism "gt sling re-dispatch"

  # Full completion contract: status bead + wake + owner
  gt wake ga-xvng --agent deacon --at 2026-12-17T23:00:00Z \
      --mechanism "gt sling re-dispatch" --status --note "turn ended mid-plan; resume at deadline"`,
	Args:          cobra.ExactArgs(1),
	RunE:          runWake,
	SilenceUsage:  true,
	SilenceErrors: true,
}

func init() {
	rootCmd.AddCommand(wakeCmd)
	wakeCmd.Flags().StringVar(&wakeAgent, "agent", "", "resumer address (required; e.g. deacon)")
	wakeCmd.Flags().StringVar(&wakeAt, "at", "", "wake time / ETA, typically ISO 8601 (required)")
	wakeCmd.Flags().StringVar(&wakeMechanism, "mechanism", "", "how the wake fires, e.g. 'gt sling re-dispatch' (required)")
	wakeCmd.Flags().BoolVar(&wakeStatus, "status", false, "also post the completion-contract status bead (wake-for cross-row reference)")
	wakeCmd.Flags().StringVar(&wakeNote, "note", "", "status note for the status bead (agent state at turn end)")
}

func runWake(cmd *cobra.Command, args []string) error {
	beadID := strings.TrimSpace(args[0])
	if beadID == "" {
		return fmt.Errorf("bead id required")
	}
	if strings.TrimSpace(wakeAgent) == "" {
		return fmt.Errorf("--agent (resumer address) is required")
	}
	if strings.TrimSpace(wakeAt) == "" {
		return fmt.Errorf("--at (wake time / ETA) is required")
	}
	if strings.TrimSpace(wakeMechanism) == "" {
		return fmt.Errorf("--mechanism (how the wake fires) is required")
	}

	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return fmt.Errorf("not in a Gas Town workspace: %w", err)
	}
	b := beads.New(townRoot)

	item, err := b.Show(beadID)
	if err != nil {
		return fmt.Errorf("showing bead %s: %w", beadID, err)
	}
	if item == nil {
		return fmt.Errorf("bead %s not found", beadID)
	}

	f := beads.ParseWakeFields(item)
	if f == nil {
		f = &beads.WakeFields{}
	}
	if !f.IsDeadlineBearing() {
		return fmt.Errorf("bead %s is not deadline-bearing (no expected-action-by field) — "+
			"wake registration is for deadline-bearing work only (pause law: no self-reschedule "+
			"authority for non-deadline work, plan sec6:471)", beadID)
	}

	// Build the new wake registration. Re-registration updates in place
	// (SetWakeFields replaces the wake-field lines, preserves everything else).
	fields := beads.WakeFields{
		ExpectedActionBy:  f.ExpectedActionBy,
		WakeRequested:     strings.TrimSpace(wakeAt),
		ResumerAgent:      strings.TrimSpace(wakeAgent),
		ResumerTime:       strings.TrimSpace(wakeAt),
		ResumerMechanism:  strings.TrimSpace(wakeMechanism),
		StatusBead:        f.StatusBead,
	}

	// Completion contract: post the status bead (cross-row wake reference).
	// Idempotent: reuse the existing status bead when it is still live.
	if wakeStatus {
		statusID := f.StatusBead
		reuse := false
		if statusID != "" {
			if existing, err := b.Show(statusID); err == nil && existing != nil && beads.IsLiveWakeStatus(existing.Status) {
				reuse = true
			}
		}
		if !reuse {
			created, err := createWakeStatusBead(townRoot, b, item, &fields, strings.TrimSpace(wakeNote))
			if err != nil {
				return fmt.Errorf("posting status bead: %w", err)
			}
			fields.StatusBead = created.ID
			statusID = created.ID
		}
		if statusID != "" {
			fields.StatusBead = statusID
		}
	}

	newDesc := beads.SetWakeFields(item, &fields)
	if err := b.Update(beadID, beads.UpdateOptions{Description: &newDesc}); err != nil {
		return fmt.Errorf("updating bead %s: %w", beadID, err)
	}

	fmt.Printf("%s Wake registered on %s\n", style.Bold.Render("✓"), beadID)
	fmt.Printf("  wake-requested:  %s\n", fields.WakeRequested)
	fmt.Printf("  resumer-triple: %s\n", beads.FormatResumerTriple(
		fields.ResumerAgent, fields.ResumerTime, fields.ResumerMechanism))
	if fields.StatusBead != "" {
		fmt.Printf("  status-bead:     %s\n", fields.StatusBead)
	}
	if fields.CompletionContractComplete() {
		fmt.Printf("  %s completion contract complete (status bead + wake + owner travel together)\n",
			style.Bold.Render("✓"))
	} else {
		fmt.Printf("  %s partial registration — the completion contract also requires --status " +
			"(status bead + wake + owner travel together)\n", style.Dim.Render("○"))
	}
	return nil
}

// createWakeStatusBead posts the completion contract's status bead: a live
// row carrying the cross-row wake reference (wake-for) back to the
// deadline-bearing item, the registered resumer triple, and the agent's
// status note. The assignee is the resumer — a named bead row with a
// processor field (spec R4 registered wake form 1).
//
// The status bead is created in the SAME store as the item: the wake-gap
// audit runs per-rig, and a cross-store wake row would be invisible to the
// item's rig audit (L2 cross-row matching is store-local).
func createWakeStatusBead(townRoot string, b *beads.Beads, item *beads.Issue, fields *beads.WakeFields, note string) (*beads.Issue, error) {
	// Resolve the item's owning store from its ID prefix and create there.
	itemStore := beads.ResolveBeadsDirForID(beads.GetTownBeadsPath(townRoot), item.ID)
	sb := b
	if itemStore != "" && itemStore != beads.GetTownBeadsPath(townRoot) {
		sb = beads.NewWithBeadsDir(townRoot, itemStore)
	}

	title := "WAKE: " + item.Title
	if len(title) > 120 {
		title = title[:117] + "..."
	}
	var desc strings.Builder
	desc.WriteString("wake-for: " + item.ID + "\n")
	desc.WriteString("resumer-triple: " + beads.FormatResumerTriple(
		fields.ResumerAgent, fields.ResumerTime, fields.ResumerMechanism) + "\n")
	desc.WriteString("\nStatus bead posted by the completion contract (factory-operations spec R4). ")
	desc.WriteString("Cross-row wake reference: this row wakes " + item.ID + " — the wake-gap ")
	desc.WriteString("audit's cross-row leg matches wake rows by reference.\n")
	if note != "" {
		desc.WriteString("\nStatus note: " + note + "\n")
	}
	created, err := sb.Create(beads.CreateOptions{
		Title:       title,
		Description: desc.String(),
	})
	if err != nil {
		return nil, err
	}
	// Name the resumer as the wake row's processor (a named bead row with a
	// processor field — spec R4 registered wake form 1). CreateOptions has
	// no assignee slot, so assign in a follow-up update (best-effort: a
	// wake row without an assignee still carries the wake-for reference).
	if err := sb.Update(created.ID, beads.UpdateOptions{Assignee: &fields.ResumerAgent}); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not assign status bead %s to resumer: %v\n", created.ID, err)
	}
	return created, nil
}

// registerKilledTurnResume implements the spec R4 killed-turn duty: when a
// turn/session is killed while carrying deadline-bearing work, a named
// external RESUME owner + automatic re-trigger (the resumer triple) is
// recorded on every affected row lacking one, so the factory does not wait
// for a human to notice.
//
// Best-effort store-visible bookkeeping: returns the IDs registered (empty
// on nothing-to-do or on store errors, which are logged by the caller).
// Never touches scheduler state, never spawns (pause law, plan sec6:474).
func registerKilledTurnResume(townRoot, killedAgent, resumerAgent string) []string {
	if townRoot == "" || killedAgent == "" {
		return nil
	}
	if resumerAgent == "" {
		resumerAgent = "deacon"
	}
	// b stays town-rooted; Update routes by bead-ID prefix to the owning
	// store (forIssueID), so cross-store rows write correctly.
	b := beads.New(townRoot)
	// Cross-store census: the killed agent's deadline-bearing work can live
	// in any rig store (a dog dispatched cross-rig has work in the target
	// rig's store). Identity drift tolerance: query the address and its
	// trailing-slash-stripped variant (deacon/ vs deacon).
	addrs := []string{strings.TrimSpace(killedAgent)}
	if trimmed := strings.TrimSuffix(killedAgent, "/"); trimmed != killedAgent {
		addrs = append(addrs, trimmed)
	}
	seenRow := map[string]bool{}
	var rows []*beads.Issue
	for _, addr := range addrs {
		got, err := beads.ListDeadlineBearingByAssigneeAllStores(townRoot, addr)
		if err != nil {
			continue
		}
		for _, row := range got {
			if !seenRow[row.ID] {
				seenRow[row.ID] = true
				rows = append(rows, row)
			}
		}
	}
	if len(rows) == 0 {
		return nil
	}

	refireAt := time.Now().Add(killedTurnRefireWindow).UTC().Format(time.RFC3339)
	var registered []string
	for _, row := range rows {
		f := beads.ParseWakeFields(row)
		if f == nil {
			f = &beads.WakeFields{}
		}
		// Skip rows already carrying an EXTERNAL resumer (the killed agent
		// naming itself is not an external resumer).
		if f.HasResumerTriple() &&
			!strings.EqualFold(strings.TrimSuffix(f.ResumerAgent, "/"), strings.TrimSuffix(killedAgent, "/")) {
			continue
		}
		newFields := beads.WakeFields{
			ExpectedActionBy:  f.ExpectedActionBy,
			WakeRequested:     f.WakeRequested,
			ResumerAgent:      resumerAgent,
			ResumerTime:       refireAt,
			ResumerMechanism:  killedTurnMechanism,
			StatusBead:        f.StatusBead,
		}
		if strings.TrimSpace(newFields.WakeRequested) == "" {
			newFields.WakeRequested = refireAt
		}
		newDesc := beads.SetWakeFields(row, &newFields)
		if err := b.Update(row.ID, beads.UpdateOptions{Description: &newDesc}); err != nil {
			// Best-effort: one failing row does not stop the rest.
			fmt.Fprintf(os.Stderr, "warning: killed-turn resume registration failed for %s: %v\n", row.ID, err)
			continue
		}
		registered = append(registered, row.ID)
	}
	return registered
}

// checkStoppedStateDeadlineWork enforces the spec R4 stopped-state duty at
// session-stop surfaces: a stopped state carrying deadline-bearing work must
// carry a resumer triple — a stopped state with no named triple is
// indistinguishable from abandoned work.
//
// Best-effort and non-fatal: prints the violation with the exact remediation
// and names it on each offending bead (comment). The backstop is the
// wake-gap audit (WAKE-GAP finding) + deacon re-fire; stopping is never
// blocked here.
//
// addresses are candidate bead-assignee formats for the stopping session
// (identity drift between deacon/ vs deacon and rig/polecats/x vs rig/x is
// handled by passing the variants).
func checkStoppedStateDeadlineWork(townRoot string, addresses ...string) []string {
	if townRoot == "" {
		return nil
	}
	b := beads.New(townRoot)
	seenAddr := map[string]bool{}
	seenRow := map[string]bool{}
	var violations []*beads.Issue
	for _, addr := range addresses {
		addr = strings.TrimSpace(addr)
		if addr == "" || seenAddr[addr] {
			continue
		}
		seenAddr[addr] = true
		// Cross-store census (a dog's deadline-bearing work can live in any
		// rig store); store errors are best-effort skips.
		rows, err := beads.ListDeadlineBearingByAssigneeAllStores(townRoot, addr)
		if err != nil {
			continue
		}
		for _, row := range rows {
			if seenRow[row.ID] {
				continue
			}
			seenRow[row.ID] = true
			f := beads.ParseWakeFields(row)
			if f == nil {
				f = &beads.WakeFields{}
			}
			// Violation: no resumer triple at all, or the only triple names
			// the stopping session itself (self-resume is not external).
			if f.HasResumerTriple() && !isSelfAddress(f.ResumerAgent, addresses) {
				continue // covered by an external resumer
			}
			violations = append(violations, row)
		}
	}

	for _, row := range violations {
		f := beads.ParseWakeFields(row)
		deadline := ""
		if f != nil {
			deadline = f.ExpectedActionBy
		}
		fmt.Printf("%s STOPPED-STATE WAKE GAP: %s is deadline-bearing (expected-action-by=%s) "+
			"but carries no external resumer triple — the stopped state is indistinguishable "+
			"from abandoned work (spec R4)\n", style.Dim.Render("⚠"), row.ID, deadline)
		fmt.Printf("  remediation: gt wake %s --agent <resumer> --at <wake-time> --mechanism <mechanism> [--status]\n", row.ID)
		// Name the violation on the bead (best-effort).
		comment := fmt.Sprintf("STOPPED-STATE WAKE GAP (spec R4): session stopped carrying "+
			"deadline-bearing work without a resumer triple; expected-action-by=%s. "+
			"Remediation: gt wake %s --agent <resumer> --at <time> --mechanism <mechanism> [--status]",
			deadline, row.ID)
		if err := b.AddComment(row.ID, comment); err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not name violation on %s: %v\n", row.ID, err)
		}
	}
	return rowIDs(violations)
}

func rowIDs(rows []*beads.Issue) []string {
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	return ids
}

// isSelfAddress reports whether addr matches any of the stopping session's
// candidate addresses (trailing-slash tolerant).
func isSelfAddress(addr string, candidates []string) bool {
	trim := strings.TrimSuffix(strings.TrimSpace(addr), "/")
	for _, c := range candidates {
		if strings.TrimSuffix(strings.TrimSpace(c), "/") == trim {
			return true
		}
	}
	return false
}

// checkStopDeadlineContract is the turn-boundary enforcement of the
// completion contract (spec R4 scenario "completion contract on incomplete
// deadline-bearing turns"): when an agent's turn is about to end while a
// deadline-bearing plan is incomplete and unregistered, the turn must post a
// status bead, request a wake, and name an owner — the three travel together.
//
// Returns a block reason (non-empty) when the contract is violated; empty
// when every deadline-bearing row the agent carries is fully registered.
// Read-only: one bd query per candidate address.
func checkStopDeadlineContract(townRoot, address string) string {
	if townRoot == "" || address == "" {
		return ""
	}
	// Identity drift tolerance: query the detected address and its
	// trailing-slash-stripped variant (deacon/ vs deacon).
	addrs := []string{strings.TrimSpace(address)}
	if trimmed := strings.TrimSuffix(address, "/"); trimmed != address {
		addrs = append(addrs, trimmed)
	}

	seen := map[string]bool{}
	var incomplete []string
	for _, addr := range addrs {
		if addr == "" || seen[addr] {
			continue
		}
		seen[addr] = true
		// Cross-store census: the agent's deadline-bearing plan can live in
		// any rig store (bd list is store-local). Store errors never block a
		// turn — best-effort only.
		rows, err := beads.ListDeadlineBearingByAssigneeAllStores(townRoot, addr)
		if err != nil {
			continue
		}
		for _, row := range rows {
			if seen[row.ID] {
				continue
			}
			seen[row.ID] = true
			f := beads.ParseWakeFields(row)
			if f == nil {
				f = &beads.WakeFields{}
			}
			if f.CompletionContractComplete() {
				continue
			}
			missing := missingContractParts(f)
			incomplete = append(incomplete, fmt.Sprintf("%s (expected-action-by=%s) — missing: %s",
				row.ID, f.ExpectedActionBy, missing))
		}
	}

	if len(incomplete) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("[gt signal stop] Completion contract (spec R4): this turn ends with %d ", len(incomplete)))
	sb.WriteString("deadline-bearing bead(s) incomplete and unregistered:\n")
	for _, line := range incomplete {
		sb.WriteString("  " + line + "\n")
	}
	sb.WriteString("The three travel together: post a status bead, request a wake, and name an owner.\n")
	sb.WriteString("Remediation: gt wake <bead-id> --agent <resumer> --at <wake-time> --mechanism <mechanism> --status\n")
	sb.WriteString("Otherwise the completion contract is violated and the violation is named on the bead.")
	return sb.String()
}

// missingContractParts names which completion-contract parts are missing.
func missingContractParts(f *beads.WakeFields) string {
	var parts []string
	if strings.TrimSpace(f.WakeRequested) == "" {
		parts = append(parts, "wake-requested")
	}
	if strings.TrimSpace(f.StatusBead) == "" {
		parts = append(parts, "status-bead")
	}
	if !f.HasResumerTriple() {
		parts = append(parts, "resumer-triple")
	}
	if len(parts) == 0 {
		return "nothing (contract appears complete)"
	}
	return strings.Join(parts, ", ")
}