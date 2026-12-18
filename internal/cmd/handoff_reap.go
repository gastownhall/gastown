package cmd

import (
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/steveyegge/gastown/internal/opencode"
	"github.com/steveyegge/gastown/internal/orphanreap"
	"github.com/steveyegge/gastown/internal/style"
	"github.com/steveyegge/gastown/internal/tmux"
)

// Predecessor-session reaping (hq-53e root cause of hq-ccc; daemon-kill-path
// extension hq-lokp).
//
// A tmux pane respawn (gt handoff, gt handoff --cycle, daemon recovery)
// replaces the pane's frontend process, but the frontend's server-side
// session inside the shared "opencode serve" survives and keeps taking
// turns — running duplicate patrols, closing wisps it does not own, and
// manufacturing further echo-wake orphans. Every pane restart deterministically
// produces one orphan within seconds (mayor, 2026-12-04).
//
// The fix, following the hierarchy in hq-ccc and the mayor's proven cull
// recipe (hq-53e): before respawn, the handing-off session records its
// server-side identity ($OPENCODE_SESSION_ID + owning frontend PID + /proc
// start ticks + work directory) to .runtime/predecessor-session.json. The
// respawn command's preamble then runs `gt handoff-reap --file <record>` in
// the FRESH pane — after respawn-pane -k has killed the old frontend. The
// reaper only deletes the predecessor when it can prove the frontend is gone
// (PID dead or start ticks mismatched = PID reused) and the session belongs
// to the recorded work directory. The delete never runs from inside the
// predecessor's own turn (self-delete kills the runner — the trap documented
// in the ghost-cull recipe).
//
// The record format, liveness gates, and delete decision live in
// internal/orphanreap, shared with the daemon's stuck-Deacon restart path
// (restartStuckDeacon), which captures the pane-bound session before its kill
// and reaps it after respawn (hq-lokp). The wrappers below keep this file's
// historical names for the cobra command and the test suite.
//
// Safety gates, all fail-safe (when in doubt, do NOT delete):
//   - never delete the currently running session ($OPENCODE_SESSION_ID match)
//   - never delete while the recorded frontend is alive (start-tick correlated)
//   - never delete a session whose directory differs from the record
//   - records older than orphanreap.RecordTTL are discarded un-deleted
//   - transient serve/API failures keep the record for a later retry

// definitelyDeadPID is a PID that can never exist on Linux (above any
// pid_max) — used by tests to force the "dead" liveness branch without
// racing real processes.
const definitelyDeadPID = math.MaxInt32

// predecessorRecord and sessionDeleter alias the shared implementation so the
// cobra command and tests keep their historical names.
type (
	predecessorRecord = orphanreap.Record
	sessionDeleter    = orphanreap.SessionDeleter
)

// newReapClient constructs the live client; swapped in tests.
var newReapClient = func() (sessionDeleter, error) { return opencode.NewClient() }

var handoffReapCmd = &cobra.Command{
	Use:   "handoff-reap",
	Short: "Terminate the predecessor opencode session recorded for a handoff (internal)",
	Long: `Internal helper invoked by the gt handoff respawn preamble.

Reads the predecessor record written by gt handoff before respawn and,
when the recorded frontend process is confirmed dead, terminates the
predecessor's server-side session in the shared opencode serve so it
cannot continue running as an orphan (hq-53e/hq-ccc).

Every decision is fail-safe: the reaper never deletes the live session,
never deletes while the recorded frontend is alive, and never deletes a
session whose work directory does not match the record.`,
	Hidden: true,
	RunE:   runHandoffReap,
}

var (
	handoffReapFile   string
	handoffReapDryRun bool
)

func init() {
	handoffReapCmd.Flags().StringVar(&handoffReapFile, "file", "", "Path to the predecessor record JSON (required)")
	handoffReapCmd.Flags().BoolVar(&handoffReapDryRun, "dry-run", false, "Report what would be done without deleting anything")
	rootCmd.AddCommand(handoffReapCmd)
}

func runHandoffReap(cmd *cobra.Command, args []string) error {
	if handoffReapFile == "" {
		return fmt.Errorf("--file is required")
	}
	action, err := reapPredecessorRecord(handoffReapFile, handoffReapDryRun, os.Stderr)
	if err != nil {
		// Best-effort by contract: report but exit 0 so the respawn preamble
		// always reaches the agent runtime.
		fmt.Fprintf(os.Stderr, "handoff-reap: %v\n", err)
		return nil
	}
	fmt.Fprintf(os.Stderr, "handoff-reap: %s\n", action)
	return nil
}

// collectPredecessorRecord gathers the live identity needed for the record.
// ok is false when the runtime is not opencode (no $OPENCODE_SESSION_ID),
// in which case no record is written and the preamble is a no-op.
// workDir is the canonical session home — it must match the path the respawn
// preamble uses (buildRestartCommandWithOpts derives the record path from
// sessionWorkDir), and it is the directory the reaper validates the target
// session against.
func collectPredecessorRecord(t *tmux.Tmux, pane, sessionName, role, workDir string) (predecessorRecord, bool) {
	sessionID := strings.TrimSpace(os.Getenv("OPENCODE_SESSION_ID"))
	if sessionID == "" {
		return predecessorRecord{}, false
	}
	rec := predecessorRecord{
		SessionID:   sessionID,
		Directory:   workDir,
		RecordedAt:  time.Now().Unix(),
		Role:        role,
		SessionName: sessionName,
	}
	if t != nil && pane != "" {
		if pidStr, err := t.GetPanePID(pane); err == nil {
			if pid, convErr := strconv.Atoi(strings.TrimSpace(pidStr)); convErr == nil && pid > 0 {
				rec.PanePID = pid
				rec.PaneStart = orphanreap.ProcessStartTicks(pid)
			}
		}
	}
	return rec, true
}

// Thin delegation wrappers — the implementation lives in internal/orphanreap
// (shared with the daemon's stuck-Deacon restart path, hq-lokp).

func writePredecessorRecord(path string, rec predecessorRecord) error {
	return orphanreap.WriteRecord(path, rec)
}

func processStartTicks(pid int) uint64 {
	return orphanreap.ProcessStartTicks(pid)
}

func parseProcStartTicks(stat []byte) (uint64, bool) {
	return orphanreap.ParseProcStartTicks(stat)
}

func frontendLiveness(panePID int, recordedStart uint64) string {
	return orphanreap.FrontendLiveness(panePID, recordedStart)
}

func sameDirectory(a, b string) bool {
	return orphanreap.SameDirectory(a, b)
}

func appendReapLog(recordPath, line string) {
	orphanreap.AppendLog(recordPath, line)
}

func reapPredecessorRecord(path string, dryRun bool, log io.Writer) (string, error) {
	return orphanreap.Reap(path, dryRun, log, newReapClient, strings.TrimSpace(os.Getenv("OPENCODE_SESSION_ID")))
}

// recordPredecessorForHandoff writes the predecessor record consumed by the
// respawn preamble (`gt handoff-reap --file <workDir>/.runtime/predecessor-session.json`).
// Called by gt handoff / gt handoff --cycle after the handoff mail is persisted
// and before the pane is respawned. Best-effort: any failure prints a warning
// and the handoff proceeds without orphan cleanup for this generation.
func recordPredecessorForHandoff(t *tmux.Tmux, pane, sessionName, role string) {
	townRoot := detectTownRootFromCwd()
	if townRoot == "" {
		return
	}
	workDir, err := sessionWorkDir(sessionName, townRoot)
	if err != nil {
		return
	}
	rec, ok := collectPredecessorRecord(t, pane, sessionName, role, workDir)
	if !ok {
		return // not an opencode-runtime session — nothing server-side to reap
	}
	recordPath := orphanreap.RecordPathIn(workDir)
	if err := writePredecessorRecord(recordPath, rec); err != nil {
		style.PrintWarning("could not record predecessor session (%v) — orphan cleanup skipped for this handoff", err)
	}
}

// unused-import guards: constants is referenced by the record path helper
// usage above through orphanreap; keep the import list tidy.
