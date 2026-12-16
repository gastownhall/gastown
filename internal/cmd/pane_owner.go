package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/steveyegge/gastown/internal/opencode"
	"github.com/steveyegge/gastown/internal/orphanreap"
	"github.com/steveyegge/gastown/internal/tmux"
)

// Pane ownership guard (hq-lokp candidate 3 — agent-side ownership check).
//
// Echo-wake orphans and stale server-side sessions keep running after their
// tmux pane has been killed or respawned (hq-ccc ghost-race factory). This
// guard lets a session check, at any mutation point, whether it still owns
// the pane generation it was born in:
//
//	gt pane-owner   # exit 0 = owner · 1 = superseded/paneless · 2 = unknown
//
// Agents should stand down on exit 1 (another generation owns the pane; any
// mutation this session makes races the fresh one) and fail open on exit 2
// (cannot determine — proceed, the daemon-side reaper is the backstop).
//
// Verdict rules — all fail-safe; "superseded" is declared ONLY with positive
// evidence that a different session was created at this pane's start:
//
//   - owner:      my serve session was created within the pane-start window
//     (the mayor's pane_pid→process-start→session-created correlation,
//     hq-53e). Compaction does NOT false-positive this: a compacted session
//     keeps its id and created time (verified live 2026-12-16), so it stays
//     inside the window it was born in.
//   - superseded: my server-side session no longer exists, or a DIFFERENT
//     session was created at my pane's start — my pane generation was
//     replaced and the fresh session owns the role.
//   - paneless:   no GT_SESSION (a serve session not bound to a managed
//     pane — the echo-wake/API-created pattern), or the named tmux session
//     does not exist at all.
//   - unknown:    anything else undeterminable (procfs unreadable, tmux or
//     serve unreachable, no session correlates to the pane start). Callers
//     must fail open here — never stand down on a guess.

const (
	// PaneOwnerExitOwner: this session is the pane-bound session.
	PaneOwnerExitOwner = 0
	// PaneOwnerExitSuperseded: another generation owns the pane (also used
	// for paneless — both mean "stand down").
	PaneOwnerExitSuperseded = 1
	// PaneOwnerExitUnknown: cannot determine; callers fail open.
	PaneOwnerExitUnknown = 2
)

// Test seams — swapped by the test suite.
var (
	paneOwnerNewTmux        = tmux.NewTmux
	paneOwnerNewServeClient = func() (*opencode.Client, error) { return opencode.NewClient() }
)

var paneOwnerCmd = &cobra.Command{
	Use:   "pane-owner",
	Short: "Report whether the current opencode session still owns its tmux pane (internal)",
	Long: `Internal ownership guard for agent sessions (hq-lokp candidate 3).

Correlates $OPENCODE_SESSION_ID with the tmux pane bound via $GT_SESSION
using the pane_pid→process-start→session-created recipe: the session a
pane's frontend creates within ~1s of pane start is the pane-bound one.

Exit codes:
  0  owner      — this session was created at the pane's start; it owns the pane
  1  superseded — a different session owns the pane (generation replaced),
                  or this session is not pane-bound at all (paneless)
  2  unknown    — cannot determine (fail open: proceed with caution)

Only declares "superseded" with positive evidence (a different session
created at this pane's start). Compacted sessions keep their identity and
never false-positive.`,
	Hidden: true,
	RunE:   runPaneOwner,
}

func init() {
	rootCmd.AddCommand(paneOwnerCmd)
}

func runPaneOwner(cmd *cobra.Command, args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	verdict, evidence := evaluatePaneOwnership(ctx,
		strings.TrimSpace(os.Getenv("OPENCODE_SESSION_ID")),
		strings.TrimSpace(os.Getenv("GT_SESSION")),
	)
	// Verdict + evidence on stderr: stdout stays clean for scripting.
	fmt.Fprintf(os.Stderr, "pane-owner: %s: %s\n", verdict, evidence)

	switch verdict {
	case "owner":
		return nil
	case "superseded", "paneless":
		os.Exit(PaneOwnerExitSuperseded)
	default:
		os.Exit(PaneOwnerExitUnknown)
	}
	return nil // unreachable on non-owner verdicts
}

// evaluatePaneOwnership runs the full correlation and returns the verdict
// ("owner"/"superseded"/"paneless"/"unknown") plus human-readable evidence.
func evaluatePaneOwnership(ctx context.Context, me, gtSession string) (string, string) {
	if me == "" {
		return "unknown", "OPENCODE_SESSION_ID not set — not a serve session; guard not applicable"
	}
	if gtSession == "" {
		return "paneless", "GT_SESSION not set — serve session is not bound to a managed tmux pane"
	}

	t := paneOwnerNewTmux()
	hasSession, err := t.HasSession(gtSession)
	if err != nil {
		// Transient tmux problem: fail open rather than stand down everyone.
		return "unknown", fmt.Sprintf("cannot query tmux session %s (%v)", gtSession, err)
	}
	if !hasSession {
		return "paneless", fmt.Sprintf("tmux session %s does not exist — pane generation gone", gtSession)
	}

	pidStr, err := t.GetPanePID(gtSession)
	if err != nil {
		return "unknown", fmt.Sprintf("cannot read pane pid of %s (%v)", gtSession, err)
	}
	panePID, err := strconv.Atoi(strings.TrimSpace(pidStr))
	if err != nil || panePID <= 0 {
		return "unknown", fmt.Sprintf("bad pane pid %q for %s", pidStr, gtSession)
	}
	paneStart, ok := orphanreap.ProcessStartEpoch(panePID)
	if !ok {
		return "unknown", fmt.Sprintf("cannot read process start of pane pid %d (procfs unavailable?)", panePID)
	}

	client, err := paneOwnerNewServeClient()
	if err != nil {
		return "unknown", fmt.Sprintf("opencode serve unreachable (%v)", err)
	}

	mySess, err := client.GetSession(ctx, me)
	if errors.Is(err, opencode.ErrNotFound) {
		return "superseded", fmt.Sprintf("server-side session %s no longer exists — this process is a ghost", me)
	}
	if err != nil {
		return "unknown", fmt.Sprintf("cannot fetch own session %s (%v)", me, err)
	}

	sessions, err := client.ListSessions(ctx, orphanreap.DefaultListMaxPages)
	if err != nil {
		return "unknown", fmt.Sprintf("cannot list serve sessions (%v)", err)
	}

	candidates := orphanreap.CorrelatePaneSessions(sessions, mySess.Location.Directory, paneStart, orphanreap.DefaultCorrelationTolerance)
	for _, c := range candidates {
		if c.ID == me {
			return "owner", fmt.Sprintf("session %s was created %s within the start window of pane pid %d (pane start %s)",
				me, time.UnixMilli(mySess.Time.Created).Format(time.RFC3339), panePID, paneStart.Format(time.RFC3339))
		}
	}
	if len(candidates) > 0 {
		bound := candidates[0]
		return "superseded", fmt.Sprintf("pane pid %d (start %s) is bound to session %s created %s; this session (%s) was created %s — pane generation replaced, stand down",
			panePID, paneStart.Format(time.RFC3339), bound.ID,
			time.UnixMilli(bound.Time.Created).Format(time.RFC3339),
			me, time.UnixMilli(mySess.Time.Created).Format(time.RFC3339))
	}
	return "unknown", fmt.Sprintf("no session correlates to pane pid %d start %s — cannot prove ownership either way (fail open)",
		panePID, paneStart.Format(time.RFC3339))
}
