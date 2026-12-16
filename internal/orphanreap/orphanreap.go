// Package orphanreap implements the shared machinery for terminating
// orphaned server-side opencode sessions when a tmux pane is killed or
// respawned (hq-53e root cause of hq-ccc, follow-up hq-lokp).
//
// A tmux pane respawn (gt handoff, daemon stuck-agent restart, auto-respawn)
// replaces the pane's frontend process, but the frontend's server-side
// session inside the shared "opencode serve" survives and keeps taking
// turns — running duplicate patrols, closing wisps it does not own, and
// manufacturing further echo-wake orphans.
//
// The proven recipe (mayor, hq-53e 2026-12-04) is: correlate the owning
// frontend PID (with /proc start ticks, to survive PID reuse) with the
// server-side session it created (session created-at matches pane start),
// verify the frontend is gone, then DELETE the session via the serve API.
// This package holds the record format, the liveness gates, the serve-side
// correlation, and the delete decision, so every kill/respawn path
// (handoff preamble, daemon restart) shares one fail-safe implementation.
//
// Safety gates, all fail-safe (when in doubt, do NOT delete):
//   - never delete the currently running session (self-session check)
//   - never delete while the recorded frontend is alive (start-tick correlated)
//   - never delete a session whose directory differs from the record
//   - records older than RecordTTL are discarded un-deleted
//   - transient serve/API failures keep the record for a later retry
package orphanreap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/opencode"
)

const (
	// RecordTTL bounds how long a predecessor record can live. Restarts are
	// minutes apart; a record older than a day describes a generation that has
	// already been superseded — discard, never delete.
	RecordTTL = 24 * time.Hour

	// DefaultCorrelationTolerance is how far a server-side session's
	// created-at may sit from the owning pane's process start and still
	// count as pane-bound. The frontend creates its serve session within
	// ~1s of pane start (observed); 15s absorbs GPU/load latency while
	// keeping echo-wake sessions (created seconds to minutes later) out
	// of the window.
	DefaultCorrelationTolerance = 15 * time.Second

	// DefaultListMaxPages caps the serve session-list pagination walk so a
	// misbehaving cursor can never loop forever.
	DefaultListMaxPages = 20

	// procStatPath is the Linux procfs root used for start-tick correlation.
	// On non-Linux the liveness check degrades to "unknown" and callers
	// skip deletion (fail-safe).
	procStatPath = "/proc"

	// userHZ is the kernel USER_HZ (clock ticks per second) used to convert
	// /proc <pid>/stat starttime ticks into wall-clock seconds. 100 on every
	// mainstream Linux kernel; a wrong value only widens/narrows the
	// correlation window, which the fail-safe gates absorb.
	userHZ = 100
)

// Record is the JSON payload of the predecessor-session record file
// (constants.FilePredecessorSession) written before a pane kill/respawn.
type Record struct {
	SessionID   string `json:"session_id"`
	Directory   string `json:"directory"`
	PanePID     int    `json:"pane_pid"`
	PaneStart   uint64 `json:"pane_start_ticks"`
	RecordedAt  int64  `json:"recorded_at_unix"`
	Role        string `json:"role,omitempty"`
	SessionName string `json:"session_name,omitempty"`
}

// RecordPathIn returns the record file path for a work directory.
func RecordPathIn(workDir string) string {
	return filepath.Join(workDir, constants.DirRuntime, constants.FilePredecessorSession)
}

// SessionDeleter is the slice of the opencode client the reaper uses.
// Interface so callers can inject a fake without a live serve.
type SessionDeleter interface {
	GetSession(ctx context.Context, id string) (*opencode.SessionInfo, error)
	InterruptSession(ctx context.Context, id string) error
	DeleteSession(ctx context.Context, id string) error
}

// ProcessStartTicks returns the process start time in clock ticks since boot
// (/proc/<pid>/stat field 22), or 0 when unreadable. Used to distinguish a
// reused PID from the original frontend.
func ProcessStartTicks(pid int) uint64 {
	data, err := os.ReadFile(fmt.Sprintf("%s/%d/stat", procStatPath, pid))
	if err != nil {
		return 0
	}
	start, ok := ParseProcStartTicks(data)
	if !ok {
		return 0
	}
	return start
}

// ParseProcStartTicks extracts field 22 (starttime) from /proc/<pid>/stat
// content. The comm field (2) may contain spaces and parentheses, so parsing
// resumes after the LAST ')'.
func ParseProcStartTicks(stat []byte) (uint64, bool) {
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

// ProcessStartEpoch converts a process's /proc start ticks into a wall-clock
// start time (btime + ticks/USER_HZ). Second resolution is sufficient: the
// correlation tolerance is orders of magnitude larger. Returns ok=false on
// non-Linux or unreadable procfs — callers must treat that as "cannot
// correlate" and fail safe.
func ProcessStartEpoch(pid int) (time.Time, bool) {
	ticks := ProcessStartTicks(pid)
	if ticks == 0 {
		return time.Time{}, false
	}
	btime, ok := bootTimeUnix()
	if !ok {
		return time.Time{}, false
	}
	return time.Unix(btime+int64(ticks)/userHZ, 0), true
}

// bootTimeUnix reads the machine boot time (Unix seconds) from /proc/stat.
func bootTimeUnix() (int64, bool) {
	data, err := os.ReadFile(procStatPath + "/stat")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "btime ") {
			v, err := strconv.ParseInt(strings.TrimSpace(line[len("btime "):]), 10, 64)
			if err != nil {
				return 0, false
			}
			return v, true
		}
	}
	return 0, false
}

// FrontendLiveness correlates the recorded frontend PID with its recorded
// start ticks:
//
//	"alive"   — PID running with matching start ticks (a zombie counts as dead:
//	            the pane respawn killed it, tmux has not reaped it yet)
//	"dead"    — PID gone, or start ticks mismatch (PID reused by another process)
//	"unknown" — cannot determine (no PID recorded, non-Linux, unreadable procfs)
func FrontendLiveness(panePID int, recordedStart uint64) string {
	if panePID <= 0 {
		return "unknown"
	}
	statPath := fmt.Sprintf("%s/%d/stat", procStatPath, panePID)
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
	start, ok := ParseProcStartTicks(data)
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

// SameDirectory compares record vs session directories tolerantly (Clean +
// best-effort EvalSymlinks so /gt-style symlinks do not false-mismatch).
func SameDirectory(a, b string) bool {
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

// WriteRecord atomically-ish writes the record (single writer: the killing
// session or the daemon; the reaper consumer removes it after use).
func WriteRecord(path string, rec Record) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

// AppendLog appends one audit line next to the record file. Best-effort.
func AppendLog(recordPath, line string) {
	logPath := filepath.Join(filepath.Dir(recordPath), constants.FileHandoffReapLog)
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().UTC().Format(time.RFC3339), line)
}

// Reap executes the reaping decision for one record file and returns a
// human-readable action string. The record is consumed (removed) on terminal
// outcomes; transient serve/API failures keep it so a later attempt can
// retry. Never returns a fatal error for missing/invalid input — callers run
// this best-effort and must not block agent startup or daemon recovery on it.
//
// currentSessionID is the caller's own server-side session (empty when the
// caller is not an agent session, e.g. the daemon); a record naming it is
// removed without delete (the self-delete trap: deleting the running session
// kills the runner).
func Reap(path string, dryRun bool, log io.Writer, newClient func() (SessionDeleter, error), currentSessionID string) (string, error) {
	logf := func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		fmt.Fprintln(log, line)
		AppendLog(path, line)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "no-record (nothing to reap)", nil
		}
		return "", fmt.Errorf("reading predecessor record %s: %w", path, err)
	}

	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		_ = os.Remove(path)
		logf("invalid predecessor record removed: %v", err)
		return "invalid-record (removed)", nil
	}

	age := time.Since(time.Unix(rec.RecordedAt, 0))
	if age > RecordTTL || rec.RecordedAt == 0 {
		_ = os.Remove(path)
		logf("stale predecessor record removed (age %s, session %s)", age.Round(time.Hour), rec.SessionID)
		return "stale-record (removed, not deleted)", nil
	}

	if rec.SessionID == "" {
		_ = os.Remove(path)
		logf("predecessor record has no session id; removed")
		return "empty-record (removed)", nil
	}

	if rec.SessionID == currentSessionID {
		// Running inside the very session the record names: deleting it would
		// kill the runner (the self-delete trap). Never do this.
		_ = os.Remove(path)
		logf("record names the CURRENT session %s; removed without delete", rec.SessionID)
		return "self-session (removed, not deleted)", nil
	}

	liveness := FrontendLiveness(rec.PanePID, rec.PaneStart)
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

	client, err := newClient()
	if err != nil {
		// No reachable serve: nothing to clean up. Keep the record — a serve
		// that appears later still gets the cleanup on the next attempt.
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
	if sess == nil {
		// Defensive: a client returning (nil, nil) is a contract violation.
		// Fail safe — keep the record for retry rather than panic.
		logf("cannot verify predecessor session %s (nil session); keeping record for retry", rec.SessionID)
		return "verify-failed (record kept)", nil
	}

	if !SameDirectory(rec.Directory, sess.Location.Directory) {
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

// CorrelatePaneSessions returns the serve sessions that look pane-bound to
// the given pane: same work directory, created AFTER the pane process start
// and within tolerance of it (the mayor's pane_pid→start→session-created
// recipe). The pane frontend creates its serve session within ~1s of pane
// start; sessions created BEFORE the pane start belong to an earlier pane
// generation (or to an echo-wake) and are never candidates.
//
// The result is sorted by created-at ascending — the earliest session in the
// window is the pane frontend's own session; later ones in the window are
// typically echo-wake artifacts.
//
// An empty result (or a zero paneStart) means "cannot correlate": callers
// must fail safe (no record, no delete).
func CorrelatePaneSessions(sessions []opencode.SessionInfo, dir string, paneStart time.Time, tolerance time.Duration) []opencode.SessionInfo {
	if paneStart.IsZero() || tolerance <= 0 {
		return nil
	}
	var out []opencode.SessionInfo
	for _, s := range sessions {
		if !SameDirectory(s.Location.Directory, dir) {
			continue
		}
		if s.Time.Created <= 0 {
			continue
		}
		created := time.UnixMilli(s.Time.Created)
		diff := created.Sub(paneStart)
		if diff < 0 || diff > tolerance {
			continue
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Time.Created < out[j].Time.Created
	})
	return out
}
