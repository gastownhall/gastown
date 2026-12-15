package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/opencode"
	"github.com/steveyegge/gastown/internal/style"
	"github.com/steveyegge/gastown/internal/tmux"
)

// Predecessor-session reaping (hq-53e root cause of hq-ccc).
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
// Safety gates, all fail-safe (when in doubt, do NOT delete):
//   - never delete the currently running session ($OPENCODE_SESSION_ID match)
//   - never delete while the recorded frontend is alive (start-tick correlated)
//   - never delete a session whose directory differs from the record
//   - records older than predecessorRecordTTL are discarded un-deleted
//   - transient serve/API failures keep the record for a later retry
const (
	// predecessorRecordTTL bounds how long a predecessor record can live.
	// Handoffs are minutes apart; a record older than a day describes a
	// generation that has already been superseded — discard, never delete.
	predecessorRecordTTL = 24 * time.Hour

	// reapProcStatPath is the Linux procfs stat file used for start-tick
	// correlation. On non-Linux the liveness check degrades to "unknown"
	// and the reaper skips deletion (fail-safe).
	reapProcStatPath = "/proc"
)

// predecessorRecord is the JSON payload of .runtime/predecessor-session.json.
type predecessorRecord struct {
	SessionID   string `json:"session_id"`
	Directory   string `json:"directory"`
	PanePID     int    `json:"pane_pid"`
	PaneStart   uint64 `json:"pane_start_ticks"`
	RecordedAt  int64  `json:"recorded_at_unix"`
	Role        string `json:"role,omitempty"`
	SessionName string `json:"session_name,omitempty"`
}

// sessionDeleter is the slice of the opencode client the reaper uses.
// Interface so tests can inject a fake without a live serve.
type sessionDeleter interface {
	GetSession(ctx context.Context, id string) (*opencode.SessionInfo, error)
	InterruptSession(ctx context.Context, id string) error
	DeleteSession(ctx context.Context, id string) error
}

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
				rec.PaneStart = processStartTicks(pid)
			}
		}
	}
	return rec, true
}

// writePredecessorRecord atomically-ish writes the record (single writer:
// the handing-off session; the preamble consumer removes it after use).
func writePredecessorRecord(path string, rec predecessorRecord) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

// processStartTicks returns the process start time in clock ticks since boot
// (/proc/<pid>/stat field 22), or 0 when unreadable. Used to distinguish a
// reused PID from the original frontend.
func processStartTicks(pid int) uint64 {
	data, err := os.ReadFile(fmt.Sprintf("%s/%d/stat", reapProcStatPath, pid))
	if err != nil {
		return 0
	}
	start, ok := parseProcStartTicks(data)
	if !ok {
		return 0
	}
	return start
}

// parseProcStartTicks extracts field 22 (starttime) from /proc/<pid>/stat
// content. The comm field (2) may contain spaces and parentheses, so parsing
// resumes after the LAST ')'.
func parseProcStartTicks(stat []byte) (uint64, bool) {
	s := string(stat)
	i := strings.LastIndex(s, ")")
	if i < 0 || i+2 >= len(s) {
		return 0, false
	}
	// After ") " the fields are state(3), ppid(4), ... starttime(22).
	fields := strings.Fields(s[i+1:])
	if len(fields) < 20 {
		return 0, false
	}
	v, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// frontendLiveness correlates the recorded frontend PID with its recorded
// start ticks:
//
//	"alive"   — PID running with matching start ticks (a zombie counts as dead:
//	            the pane respawn killed it, tmux has not reaped it yet)
//	"dead"    — PID gone, or start ticks mismatch (PID reused by another process)
//	"unknown" — cannot determine (no PID recorded, non-Linux, unreadable procfs)
func frontendLiveness(panePID int, recordedStart uint64) string {
	if panePID <= 0 {
		return "unknown"
	}
	statPath := fmt.Sprintf("%s/%d/stat", reapProcStatPath, panePID)
	data, err := os.ReadFile(statPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "dead"
		}
		return "unknown"
	}
	if procStateFrom(statPath, data) == "Z" {
		return "dead" // killed but not yet reaped — the frontend IS gone
	}
	if recordedStart == 0 {
		// No start ticks recorded; existence alone says the PID is taken.
		// Conservative: treat as alive (skip deletion) — a reused PID within
		// the record TTL is the only alternative explanation and we refuse
		// to delete on a guess.
		return "alive"
	}
	start, ok := parseProcStartTicks(data)
	if !ok {
		return "unknown"
	}
	if start != recordedStart {
		return "dead" // PID was reused by a different process
	}
	return "alive"
}

// procStateFrom is procState for already-read stat content.
func procStateFrom(path string, data []byte) string {
	s := string(data)
	i := strings.LastIndex(s, ")")
	if i < 0 || i+2 >= len(s) {
		return ""
	}
	fields := strings.Fields(s[i+1:])
	if len(fields) < 1 {
		return ""
	}
	return fields[0]
}

// sameDirectory compares record vs session directories tolerantly (Clean +
// best-effort EvalSymlinks so /gt-style symlinks do not false-mismatch).
func sameDirectory(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	ea, erra := filepath.EvalSymlinks(ca)
	eb, errb := filepath.EvalSymlinks(cb)
	if erra == nil && errb == nil && ea == eb {
		return true
	}
	return false
}

// reapPredecessorRecord executes the reaping decision for one record file and
// returns a human-readable action string. The record is consumed (removed)
// on terminal outcomes; transient serve/API failures keep it so a later
// handoff preamble can retry. Never returns a fatal error for missing/invalid
// input — the preamble must not block agent startup.
func reapPredecessorRecord(path string, dryRun bool, log io.Writer) (string, error) {
	logf := func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		fmt.Fprintln(log, line)
		appendReapLog(path, line)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "no-record (nothing to reap)", nil
		}
		return "", fmt.Errorf("reading predecessor record %s: %w", path, err)
	}

	var rec predecessorRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		_ = os.Remove(path)
		logf("invalid predecessor record removed: %v", err)
		return "invalid-record (removed)", nil
	}

	age := time.Since(time.Unix(rec.RecordedAt, 0))
	if age > predecessorRecordTTL || rec.RecordedAt == 0 {
		_ = os.Remove(path)
		logf("stale predecessor record removed (age %s, session %s)", age.Round(time.Hour), rec.SessionID)
		return "stale-record (removed, not deleted)", nil
	}

	if rec.SessionID == "" {
		_ = os.Remove(path)
		logf("predecessor record has no session id; removed")
		return "empty-record (removed)", nil
	}

	if rec.SessionID == strings.TrimSpace(os.Getenv("OPENCODE_SESSION_ID")) {
		// Running inside the very session the record names: deleting it would
		// kill the runner (the self-delete trap). Never do this.
		_ = os.Remove(path)
		logf("record names the CURRENT session %s; removed without delete", rec.SessionID)
		return "self-session (removed, not deleted)", nil
	}

	liveness := frontendLiveness(rec.PanePID, rec.PaneStart)
	if liveness == "alive" {
		_ = os.Remove(path)
		logf("predecessor frontend PID %d still alive; keeping session %s (removed record)", rec.PanePID, rec.SessionID)
		return "frontend-alive (record removed, session kept)", nil
	}
	if liveness == "unknown" {
		// Cannot prove the frontend is gone — fail safe, keep the record for
		// a later attempt.
		logf("frontend liveness unknown (PID %d); keeping record for retry", rec.PanePID)
		return "frontend-unknown (record kept)", nil
	}

	if dryRun {
		logf("dry-run: would terminate predecessor session %s (frontend PID %d dead)", rec.SessionID, rec.PanePID)
		return "dry-run (would delete " + rec.SessionID + ")", nil
	}

	client, err := newReapClient()
	if err != nil {
		// No reachable serve: nothing to clean up. Keep the record — a serve
		// that appears later still gets the cleanup on the next preamble.
		logf("opencode serve unavailable (%v); keeping record for retry", err)
		return "serve-unavailable (record kept)", nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sess, err := client.GetSession(ctx, rec.SessionID)
	if errors.Is(err, opencode.ErrNotFound) {
		_ = os.Remove(path)
		logf("predecessor session %s already gone; removed record", rec.SessionID)
		return "already-gone (record removed)", nil
	}
	if err != nil {
		logf("cannot verify predecessor session %s (%v); keeping record for retry", rec.SessionID, err)
		return "verify-failed (record kept)", nil
	}

	if !sameDirectory(rec.Directory, sess.Location.Directory) {
		// The session does not live in the recorded work directory. This
		// should be impossible (the ID came from that session's own env);
		// refuse to delete and surface it.
		_ = os.Remove(path)
		logf("predecessor session %s directory %q != record %q; removed record WITHOUT delete (investigate)",
			rec.SessionID, sess.Location.Directory, rec.Directory)
		return "directory-mismatch (record removed, session kept — investigate)", nil
	}

	// hq-53e cull recipe: interrupt in-flight work first (best-effort), then
	// delete. A session that cannot be interrupted is still deletable.
	if err := client.InterruptSession(ctx, rec.SessionID); err != nil && !errors.Is(err, opencode.ErrNotFound) {
		logf("interrupt of %s failed (%v); proceeding to delete", rec.SessionID, err)
	}
	if err := client.DeleteSession(ctx, rec.SessionID); err != nil {
		logf("delete of %s failed (%v); keeping record for retry", rec.SessionID, err)
		return "delete-failed (record kept)", nil
	}

	_ = os.Remove(path)
	logf("terminated orphaned predecessor session %s (frontend PID %d dead, dir %s)",
		rec.SessionID, rec.PanePID, sess.Location.Directory)
	return "deleted " + rec.SessionID, nil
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
	recordPath := filepath.Join(workDir, constants.DirRuntime, constants.FilePredecessorSession)
	if err := writePredecessorRecord(recordPath, rec); err != nil {
		style.PrintWarning("could not record predecessor session (%v) — orphan cleanup skipped for this handoff", err)
	}
}

// appendReapLog appends one audit line next to the record file. Best-effort.
func appendReapLog(recordPath, line string) {
	logPath := filepath.Join(filepath.Dir(recordPath), constants.FileHandoffReapLog)
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().UTC().Format(time.RFC3339), line)
}

// definitelyDeadPID is a PID that can never exist on Linux (above any
// pid_max) — used by tests to force the "dead" liveness branch without
// racing real processes.
const definitelyDeadPID = math.MaxInt32
