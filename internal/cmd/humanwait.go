package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/humanwait"
	"github.com/steveyegge/gastown/internal/workspace"
)

var (
	humanwaitDigestDryRun bool
	humanwaitDigestJSON   bool
	humanwaitListJSON     bool
	humanwaitMarkStore    string
)

var humanwaitCmd = &cobra.Command{
	Use:   "humanwait",
	GroupID: GroupDiag,
	Short: "Blocked-on-human push path (digest + marker)",
	Long: `Surface beads that are explicitly marked as blocked on a human.

The push path (ga-vvw) exists so a bead flagged "waiting on human" can
never again sit silently in a note — the hq-3xd class of stall (9 days
unread). Queue admission is EXPLICIT: a bead joins the queue only while it
carries the "blocked-on-human" label. Nothing is inferred from bead text.

Surfaces:
  - a rolling digest bead in the town store (one bead, append-only cycle
    log, top-N cap + total count — digest-collapse pattern), refreshed by
    the daemon human_wait_dog zero-LLM standing job;
  - a one-line session-start marker ('gt humanwait marker', wired into
    'gt prime');
  - items unresolved for >= 48h are stale and re-surface (oldest first)
    until resolved;
  - each item carries its bead ID as correlation id.

Examples:
  gt humanwait digest            # run one push-path cycle now
  gt humanwait list              # show the current queue
  gt humanwait marker            # one-line session-start marker
  gt humanwait mark hq-3xd       # explicitly mark a bead blocked-on-human
  gt humanwait unmark hq-3xd     # clear the marker`,
}

var humanwaitDigestCmd = &cobra.Command{
	Use:   "digest",
	Short: "Run one blocked-on-human push-path cycle",
	Long: `Scan all town stores for open beads carrying the explicit
"blocked-on-human" marker, reconcile first-seen state (48h staleness),
refresh the rolling digest bead, and persist state for the session-start
marker. This is the same cycle the daemon human_wait_dog runs on its
interval — run it manually after marking beads to surface them immediately.

Zero LLM calls: pure bd queries and text rendering.`,
	RunE: runHumanwaitDigest,
}

var humanwaitListCmd = &cobra.Command{
	Use:   "list",
	Short: "Show the current blocked-on-human queue",
	Long: `Scan all town stores and list open beads carrying the explicit
"blocked-on-human" marker, oldest first. Stale items (>= 48h unresolved)
are tagged STALE.`,
	RunE: runHumanwaitList,
}

var humanwaitMarkerCmd = &cobra.Command{
	Use:   "marker",
	Short: "Print the one-line session-start marker (fast path)",
	Long: `Print a single marker line when beads are blocked on a human; print
nothing when the queue is empty. Reads the daemon-maintained state file
(no bd queries) so it is safe to call from session-start hooks. Run
'gt humanwait digest' (or wait for the human_wait_dog cycle) to refresh
the state.`,
	RunE: runHumanwaitMarker,
}

var humanwaitMarkCmd = &cobra.Command{
	Use:   "mark <bead-id>",
	Short: "Explicitly mark a bead as blocked-on-human",
	Long: `Add the "blocked-on-human" label to a bead — the explicit marker the
push path keys on. The label is never set by inference anywhere in the
system; this command (or 'bd update <id> --add-label blocked-on-human')
is the only way a bead enters the queue.`,
	Args: cobra.ExactArgs(1),
	RunE: runHumanwaitMark,
}

var humanwaitUnmarkCmd = &cobra.Command{
	Use:   "unmark <bead-id>",
	Short: "Clear the blocked-on-human marker from a bead",
	Long: `Remove the "blocked-on-human" label from a bead. The bead leaves the
push-path queue on the next cycle.`,
	Args: cobra.ExactArgs(1),
	RunE: runHumanwaitUnmark,
}

func init() {
	humanwaitDigestCmd.Flags().BoolVar(&humanwaitDigestDryRun, "dry-run", false,
		"Scan and render the digest without writing state or updating the digest bead")
	humanwaitDigestCmd.Flags().BoolVar(&humanwaitDigestJSON, "json", false, "Output result as JSON")
	humanwaitListCmd.Flags().BoolVar(&humanwaitListJSON, "json", false, "Output queue as JSON")
	humanwaitMarkCmd.Flags().StringVar(&humanwaitMarkStore, "store", "",
		"Store name to operate on (default: auto-route by bead ID prefix)")
	humanwaitCmd.AddCommand(humanwaitDigestCmd, humanwaitListCmd, humanwaitMarkerCmd, humanwaitMarkCmd, humanwaitUnmarkCmd)
	rootCmd.AddCommand(humanwaitCmd)
}

func runHumanwaitDigest(cmd *cobra.Command, args []string) error {
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return fmt.Errorf("not in a Gas Town workspace: %w", err)
	}

	stores := humanwait.DiscoverStores(townRoot)
	if len(stores) == 0 {
		return fmt.Errorf("no beads stores found under %s", townRoot)
	}

	res, cycleErr := humanwait.RunCycle(humanwait.CycleOptions{
		TownRoot: townRoot,
		Stores:   stores,
		DryRun:   humanwaitDigestDryRun,
	})
	if res == nil {
		return cycleErr
	}

	if humanwaitDigestJSON {
		out := map[string]any{
			"dry_run":        humanwaitDigestDryRun,
			"total":          len(res.Items),
			"new":            res.NewCount,
			"resolved":       res.ResolvedCount,
			"digest_bead_id": res.DigestBeadID,
			"items":          res.Items,
		}
		if res != nil && res.State != nil {
			out["cycle"] = res.State.Cycle
		}
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			return err
		}
	} else {
		staleCount := 0
		for _, it := range res.Items {
			if it.Stale {
				staleCount++
			}
		}
		fmt.Fprintf(cmd.OutOrStdout(), "humanwait: cycle — total=%d stale=%d new=%d resolved=%d\n",
			len(res.Items), staleCount, res.NewCount, res.ResolvedCount)
		if res.DigestBeadID != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "digest bead: %s\n", res.DigestBeadID)
		}
		if humanwaitDigestDryRun {
			fmt.Fprintf(cmd.OutOrStdout(), "\n%s\n", res.DigestBody)
		}
		for _, it := range res.Items {
			staleTag := ""
			if it.Stale {
				staleTag = " STALE"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "  [%s]%s %s — %s\n", it.CorrID(), staleTag, it.AgeString(), it.Title)
		}
	}

	// A soft cycle error (scan or digest-bead failure) is reported but does
	// not mask a successfully rendered result.
	return cycleErr
}

func runHumanwaitList(cmd *cobra.Command, args []string) error {
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return fmt.Errorf("not in a Gas Town workspace: %w", err)
	}

	stores := humanwait.DiscoverStores(townRoot)
	issuesByStore := make(map[string][]*beads.Issue, len(stores))
	var scanErrs []string
	for _, ref := range stores {
		issues, err := humanwait.ScanStore(ref)
		if err != nil {
			scanErrs = append(scanErrs, fmt.Sprintf("%s: %v", ref.Name, err))
			continue
		}
		issuesByStore[ref.Name] = issues
	}

	state, err := humanwait.LoadState(humanwait.StatePath(townRoot))
	if err != nil {
		return err
	}
	items := humanwait.BuildItems(issuesByStore, state, time.Now().UTC(), humanwait.DefaultStaleAfter)
	humanwait.SortItems(items)

	if humanwaitListJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(items)
	}

	if len(items) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "humanwait: queue empty — nothing is blocked on a human")
	} else {
		staleCount := 0
		for _, it := range items {
			if it.Stale {
				staleCount++
			}
		}
		fmt.Fprintf(cmd.OutOrStdout(), "humanwait: %d bead(s) blocked on human (%d stale >= %s)\n\n",
			len(items), staleCount, humanwait.DefaultStaleAfter)
		for _, it := range items {
			staleTag := ""
			if it.Stale {
				staleTag = " STALE"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "  [%s]%s age=%s pri=P%d assignee=%s — %s\n",
				it.CorrID(), staleTag, it.AgeString(), it.Priority, orHumanwaitDash(it.Assignee), it.Title)
			fmt.Fprintf(cmd.OutOrStdout(), "      store=%s created=%s first-seen=%s\n",
				it.Store, formatHumanwaitTime(it.CreatedAt), formatHumanwaitTimeOrDash(it.FirstSeen))
		}
		fmt.Fprintln(cmd.OutOrStdout(), "\nAct: bd show <id> → human action → bd close <id> (or gt humanwait unmark <id>)")
	}

	for _, e := range scanErrs {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: store scan failed: %s\n", e)
	}
	if len(scanErrs) == len(stores) && len(stores) > 0 {
		return fmt.Errorf("all %d store scans failed", len(stores))
	}
	return nil
}

func runHumanwaitMarker(cmd *cobra.Command, args []string) error {
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		// Outside a workspace: no marker. The session-start hook must never
		// fail hard on this.
		return nil
	}
	state, err := humanwait.LoadState(humanwait.StatePath(townRoot))
	if err != nil {
		return nil // best-effort: never wedge session start on state reads
	}
	items := humanwait.ItemsFromState(state, time.Now().UTC(), humanwait.DefaultStaleAfter)
	line := humanwait.RenderMarker(items)
	if line != "" {
		fmt.Fprintln(cmd.OutOrStdout(), line)
	}
	return nil
}

func runHumanwaitMark(cmd *cobra.Command, args []string) error {
	return runHumanwaitSetLabel(cmd, args[0], true)
}

func runHumanwaitUnmark(cmd *cobra.Command, args []string) error {
	return runHumanwaitSetLabel(cmd, args[0], false)
}

func runHumanwaitSetLabel(cmd *cobra.Command, beadID string, add bool) error {
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return fmt.Errorf("not in a Gas Town workspace: %w", err)
	}

	var b *beads.Beads
	if humanwaitMarkStore != "" {
		// Explicit store override: name from DiscoverStores or a raw dir.
		dir := humanwaitMarkStore
		if !strings.Contains(dir, string(os.PathSeparator)) {
			found := false
			for _, ref := range humanwait.DiscoverStores(townRoot) {
				if ref.Name == humanwaitMarkStore {
					dir = ref.Dir
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("unknown store %q (known: %s)", humanwaitMarkStore, knownStoreNames(townRoot))
			}
		}
		b = beads.NewWithBeadsDir(townRoot, dir)
	} else {
		// Auto-route by bead ID prefix via routes.jsonl.
		b = beads.New(townRoot)
	}

	opts := beads.UpdateOptions{}
	if add {
		opts.AddLabels = []string{humanwait.MarkerLabel}
	} else {
		opts.RemoveLabels = []string{humanwait.MarkerLabel}
	}
	if err := b.Update(beadID, opts); err != nil {
		return fmt.Errorf("%s %s: %w", verbForHumanwait(add), beadID, err)
	}
	verb := "marked"
	if !add {
		verb = "unmarked"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s [%s] (label %q %s)\n", verb, beadID, humanwait.MarkerLabel,
		map[bool]string{true: "added", false: "removed"}[add])
	fmt.Fprintln(cmd.OutOrStdout(), "next digest cycle will surface the change (or run: gt humanwait digest)")
	return nil
}

func verbForHumanwait(add bool) string {
	if add {
		return "mark"
	}
	return "unmark"
}

func knownStoreNames(townRoot string) string {
	refs := humanwait.DiscoverStores(townRoot)
	names := make([]string, 0, len(refs))
	for _, r := range refs {
		names = append(names, r.Name)
	}
	return strings.Join(names, ", ")
}

func orHumanwaitDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func formatHumanwaitTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func formatHumanwaitTimeOrDash(t time.Time) string {
	return formatHumanwaitTime(t)
}

// outputHumanWaitMarker prints the one-line blocked-on-human session-start
// marker (ga-vvw push path). Best-effort by design: it reads the
// daemon-maintained state file only (no bd queries, no network), so it can
// never slow down or wedge session start. Silent when the queue is empty —
// no line means nothing is blocked on a human.
func outputHumanWaitMarker(ctx RoleContext) {
	state, err := humanwait.LoadState(humanwait.StatePath(ctx.TownRoot))
	if err != nil {
		return
	}
	items := humanwait.ItemsFromState(state, time.Now().UTC(), humanwait.DefaultStaleAfter)
	line := humanwait.RenderMarker(items)
	if line == "" {
		return
	}
	fmt.Printf("\n%s\n\n", line)
}
