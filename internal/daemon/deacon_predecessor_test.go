package daemon

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/opencode"
	"github.com/steveyegge/gastown/internal/orphanreap"
	"github.com/steveyegge/gastown/internal/tmux"
)

// writeFakeTmuxPredecessor creates a fake tmux binary for predecessor
// capture/reap tests. The pane pid is read from TMUX_PANE_PID_FILE at query
// time (so a test can switch the pane from live to dead mid-flow), with
// TMUX_FAKE_PANE_PID as fallback. display-message branches on the -p format:
// pane_current_command answers TMUX_FAKE_PANE_CMD (default "claude", which
// matches the default runtime process names so deacon.Manager.Start sees the
// agent alive and takes the fast ErrAlreadyRunning path). kill-session calls
// are logged to TMUX_LOG.
func writeFakeTmuxPredecessor(t *testing.T, dir string) {
	t.Helper()
	script := `#!/usr/bin/env bash
cmd=""
target=""
pfmt=""
skip_next=0
skip_flag=""
for arg in "$@"; do
  if [[ "$skip_next" -eq 1 ]]; then
    case "$skip_flag" in
      -t) target="$arg" ;;
      -p) pfmt="$arg" ;;
    esac
    skip_next=0
    continue
  fi
  case "$arg" in
    -L|-F|-p) skip_flag="$arg"; skip_next=1 ;;
    -t)       skip_flag="$arg"; skip_next=1 ;;
    -u)       ;;
    *)        if [[ -z "$cmd" ]]; then cmd="$arg"; fi ;;
  esac
done

if [[ -n "${TMUX_LOG:-}" && "$cmd" == "kill-session" ]]; then
  echo "kill-session $target" >> "$TMUX_LOG"
fi

case "$cmd" in
  has-session)
    exit 0
    ;;
  display-message)
    case "$pfmt" in
      *pane_current_command*) echo "${TMUX_FAKE_PANE_CMD:-claude}" ;;
      *)
        if [[ -n "${TMUX_PANE_PID_FILE:-}" ]]; then
          cat "$TMUX_PANE_PID_FILE"
        else
          echo "${TMUX_FAKE_PANE_PID:-1}"
        fi
        ;;
    esac
    exit 0
    ;;
esac
exit 0
`
	path := filepath.Join(dir, "tmux")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake tmux: %v", err)
	}
}

// predecessorTestEnv holds the shared setup for predecessor capture/reap tests.
type predecessorTestEnv struct {
	daemon   *Daemon
	logBuf   *strings.Builder
	townRoot string
	pidFile  string
	tmuxLog  string
}

func setupPredecessorTest(t *testing.T) *predecessorTestEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows — fake tmux requires bash")
	}

	townRoot := t.TempDir()
	fakeBinDir := t.TempDir()
	tmuxLog := filepath.Join(t.TempDir(), "tmux.log")
	pidFile := filepath.Join(t.TempDir(), "pane_pid")
	if err := os.WriteFile(tmuxLog, []byte{}, 0o644); err != nil {
		t.Fatalf("create tmux log: %v", err)
	}
	if err := os.WriteFile(pidFile, []byte("1"), 0o644); err != nil {
		t.Fatalf("create pid file: %v", err)
	}

	writeFakeTmuxPredecessor(t, fakeBinDir)
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX_LOG", tmuxLog)
	t.Setenv("TMUX_PANE_PID_FILE", pidFile)

	var logBuf strings.Builder
	d := &Daemon{
		config: &Config{TownRoot: townRoot},
		logger: log.New(&logBuf, "", 0),
		tmux:   tmux.NewTmux(),
		ctx:    context.Background(),
	}
	return &predecessorTestEnv{daemon: d, logBuf: &logBuf, townRoot: townRoot, pidFile: pidFile, tmuxLog: tmuxLog}
}

// startHelperPane starts a sacrificial live process standing in for the pane
// frontend (its /proc start ticks feed the correlation window) and writes its
// pid into the fake tmux pane-pid file.
func (e *predecessorTestEnv) startHelperPane(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "600")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	if err := os.WriteFile(e.pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644); err != nil {
		t.Fatalf("write pane pid file: %v", err)
	}
	return cmd.Process.Pid
}

func (e *predecessorTestEnv) killSessionCalls(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(e.tmuxLog)
	if err != nil {
		return 0
	}
	return strings.Count(string(data), "kill-session")
}

// newFakeServe starts an httptest server speaking the serve endpoints the
// capture/reap path uses, and swaps the daemon's client seam to it.
//
//	listSessions: response pages for GET /api/session (nil = empty list)
//	sess:         single-session response for GET /api/session/<id> (nil = 404)
func newFakeServe(t *testing.T, listSessions [][]opencode.SessionInfo, sess *opencode.SessionInfo) (deletedIDs, interruptedIDs *[]string) {
	t.Helper()
	var mu sync.Mutex
	deleted := []string{}
	interrupted := []string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/session":
			page := 0
			if q := r.URL.Query().Get("cursor"); q != "" {
				page = 1
			}
			items := []map[string]any{}
			if page < len(listSessions) {
				for _, s := range listSessions[page] {
					items = append(items, map[string]any{
						"id":       s.ID,
						"location": map[string]any{"directory": s.Location.Directory},
						"time":     map[string]any{"created": s.Time.Created},
					})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data":   items,
				"cursor": map[string]any{"next": ""},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/session/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/session/")
			if sess == nil || sess.ID != id {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"_tag":"SessionNotFoundError"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"id":       sess.ID,
				"location": map[string]any{"directory": sess.Location.Directory},
				"time":     map[string]any{"created": sess.Time.Created},
			}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/interrupt"):
			id := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/session/"), "/")[0]
			interrupted = append(interrupted, id)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/session/"):
			deleted = append(deleted, strings.TrimPrefix(r.URL.Path, "/api/session/"))
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	original := newDeaconServeClient
	newDeaconServeClient = func() (*opencode.Client, error) {
		return opencode.NewClientForService(&opencode.ServiceInfo{
			ID:       "svc-test",
			Version:  "2.5.1",
			URL:      srv.URL,
			PID:      os.Getpid(),
			Password: "test-password",
		}, srv.Client()), nil
	}
	t.Cleanup(func() { newDeaconServeClient = original })
	return &deleted, &interrupted
}

// stubServeUnavailable swaps the client seam to one that always fails.
func stubServeUnavailable(t *testing.T) {
	t.Helper()
	original := newDeaconServeClient
	newDeaconServeClient = func() (*opencode.Client, error) {
		return nil, context.DeadlineExceeded
	}
	t.Cleanup(func() { newDeaconServeClient = original })
}

// countServeClientFactory swaps the client seam to a counter (no server).
func countServeClientFactory(t *testing.T) *int {
	t.Helper()
	calls := 0
	original := newDeaconServeClient
	newDeaconServeClient = func() (*opencode.Client, error) {
		calls++
		return nil, context.DeadlineExceeded
	}
	t.Cleanup(func() { newDeaconServeClient = original })
	return &calls
}

func mkServeSession(id, dir string, createdMS int64) opencode.SessionInfo {
	var s opencode.SessionInfo
	s.ID = id
	s.Location.Directory = dir
	s.Time.Created = createdMS
	return s
}

func TestCaptureDeaconPredecessorSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows")
	}

	t.Run("records the unique pane-bound candidate", func(t *testing.T) {
		env := setupPredecessorTest(t)
		helperPID := env.startHelperPane(t)
		paneStart, ok := orphanreap.ProcessStartEpoch(helperPID)
		if !ok {
			t.Skip("procfs start epoch unavailable")
		}
		deaconDir := filepath.Join(env.townRoot, "deacon")
		_ = os.MkdirAll(deaconDir, 0o755)
		newFakeServe(t, [][]opencode.SessionInfo{
			{
				mkServeSession("ses_bound", deaconDir, paneStart.UnixMilli()+1000),
				// Noise: wrong dir, out of window.
				mkServeSession("ses_other_dir", "/gt/mayor", paneStart.UnixMilli()+1000),
				mkServeSession("ses_old_gen", deaconDir, paneStart.UnixMilli()-60000),
			},
		}, nil)

		rec, okRec := env.daemon.captureDeaconPredecessorSession("hq-deacon")
		if !okRec {
			t.Fatalf("capture failed; log:\n%s", env.logBuf.String())
		}
		if rec.SessionID != "ses_bound" {
			t.Errorf("SessionID = %q, want ses_bound", rec.SessionID)
		}
		if rec.PanePID != helperPID {
			t.Errorf("PanePID = %d, want %d", rec.PanePID, helperPID)
		}
		if rec.PaneStart != orphanreap.ProcessStartTicks(helperPID) {
			t.Errorf("PaneStart = %d, want %d", rec.PaneStart, orphanreap.ProcessStartTicks(helperPID))
		}
		if rec.Role != "deacon" || rec.SessionName != "hq-deacon" {
			t.Errorf("Role/SessionName = %q/%q", rec.Role, rec.SessionName)
		}

		data, err := os.ReadFile(orphanreap.RecordPathIn(deaconDir))
		if err != nil {
			t.Fatalf("record file not written: %v\nlog:\n%s", err, env.logBuf.String())
		}
		if !strings.Contains(string(data), "ses_bound") {
			t.Errorf("record file does not name the session: %s", data)
		}
	})

	t.Run("zero candidates — no record", func(t *testing.T) {
		env := setupPredecessorTest(t)
		helperPID := env.startHelperPane(t)
		paneStart, ok := orphanreap.ProcessStartEpoch(helperPID)
		if !ok {
			t.Skip("procfs start epoch unavailable")
		}
		deaconDir := filepath.Join(env.townRoot, "deacon")
		newFakeServe(t, [][]opencode.SessionInfo{
			{
				// Same dir but created before pane start: older generation.
				mkServeSession("ses_old_gen", deaconDir, paneStart.UnixMilli()-60000),
				// Same dir but far too late: echo-wake, outside the window.
				mkServeSession("ses_echo", deaconDir, paneStart.UnixMilli()+int64(orphanreap.DefaultCorrelationTolerance/time.Millisecond)+1000),
			},
		}, nil)

		if _, okRec := env.daemon.captureDeaconPredecessorSession("hq-deacon"); okRec {
			t.Errorf("expected no record with zero candidates; log:\n%s", env.logBuf.String())
		}
		if _, err := os.Stat(orphanreap.RecordPathIn(deaconDir)); !os.IsNotExist(err) {
			t.Errorf("record file should not exist: %v", err)
		}
		if !strings.Contains(env.logBuf.String(), "0 candidate") {
			t.Errorf("expected zero-candidate log, got:\n%s", env.logBuf.String())
		}
	})

	t.Run("ambiguous generation (two candidates) — no record", func(t *testing.T) {
		env := setupPredecessorTest(t)
		helperPID := env.startHelperPane(t)
		paneStart, ok := orphanreap.ProcessStartEpoch(helperPID)
		if !ok {
			t.Skip("procfs start epoch unavailable")
		}
		deaconDir := filepath.Join(env.townRoot, "deacon")
		newFakeServe(t, [][]opencode.SessionInfo{
			{
				mkServeSession("ses_bound", deaconDir, paneStart.UnixMilli()+1000),
				mkServeSession("ses_echo", deaconDir, paneStart.UnixMilli()+5000),
			},
		}, nil)

		if _, okRec := env.daemon.captureDeaconPredecessorSession("hq-deacon"); okRec {
			t.Errorf("expected no record with ambiguous candidates; log:\n%s", env.logBuf.String())
		}
		if !strings.Contains(env.logBuf.String(), "2 candidate") {
			t.Errorf("expected two-candidate log, got:\n%s", env.logBuf.String())
		}
	})

	t.Run("dead pane pid — no record, serve never contacted", func(t *testing.T) {
		env := setupPredecessorTest(t)
		dead := deadPanePID(t)
		if err := os.WriteFile(env.pidFile, []byte(dead), 0o644); err != nil {
			t.Fatalf("write pid file: %v", err)
		}
		calls := countServeClientFactory(t)

		if _, okRec := env.daemon.captureDeaconPredecessorSession("hq-deacon"); okRec {
			t.Errorf("expected no record with a dead pane pid; log:\n%s", env.logBuf.String())
		}
		if *calls != 0 {
			t.Errorf("serve client factory called %d times, want 0 (procfs gate must fire first)", *calls)
		}
	})

	t.Run("serve unreachable — no record", func(t *testing.T) {
		env := setupPredecessorTest(t)
		env.startHelperPane(t)
		stubServeUnavailable(t)

		if _, okRec := env.daemon.captureDeaconPredecessorSession("hq-deacon"); okRec {
			t.Errorf("expected no record when serve is unreachable; log:\n%s", env.logBuf.String())
		}
		if !strings.Contains(env.logBuf.String(), "serve unreachable") {
			t.Errorf("expected serve-unreachable log, got:\n%s", env.logBuf.String())
		}
	})
}

func TestReapDeaconPredecessorRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows")
	}

	t.Run("dead frontend — session deleted, record consumed", func(t *testing.T) {
		env := setupPredecessorTest(t)
		deaconDir := filepath.Join(env.townRoot, "deacon")
		_ = os.MkdirAll(deaconDir, 0o755)
		dead := deadPanePID(t)
		deadInt, err := strconv.Atoi(dead)
		if err != nil {
			t.Fatalf("parse dead pid: %v", err)
		}
		rec := orphanreap.Record{
			SessionID:   "ses_pred",
			Directory:   deaconDir,
			PanePID:     deadInt,
			PaneStart:   12345,
			RecordedAt:  time.Now().Unix(),
			Role:        "deacon",
			SessionName: "hq-deacon",
		}
		if err := orphanreap.WriteRecord(orphanreap.RecordPathIn(deaconDir), rec); err != nil {
			t.Fatalf("write record: %v", err)
		}
		sess := mkServeSession("ses_pred", deaconDir, time.Now().UnixMilli())
		deleted, interrupted := newFakeServe(t, nil, &sess)

		env.daemon.reapDeaconPredecessorRecord(rec)

		if len(*deleted) != 1 || (*deleted)[0] != "ses_pred" {
			t.Errorf("deleted = %v, want [ses_pred]; log:\n%s", *deleted, env.logBuf.String())
		}
		if len(*interrupted) != 1 || (*interrupted)[0] != "ses_pred" {
			t.Errorf("interrupted = %v, want [ses_pred] (interrupt-before-delete recipe)", *interrupted)
		}
		if _, err := os.Stat(orphanreap.RecordPathIn(deaconDir)); !os.IsNotExist(err) {
			t.Errorf("record file should be consumed after delete: %v", err)
		}
	})

	t.Run("frontend still alive — waits, record NOT consumed", func(t *testing.T) {
		env := setupPredecessorTest(t)
		deaconDir := filepath.Join(env.townRoot, "deacon")
		_ = os.MkdirAll(deaconDir, 0o755)
		helperPID := env.startHelperPane(t) // still alive: the pane kill has not landed
		rec := orphanreap.Record{
			SessionID:  "ses_pred",
			Directory:  deaconDir,
			PanePID:    helperPID,
			PaneStart:  orphanreap.ProcessStartTicks(helperPID),
			RecordedAt: time.Now().Unix(),
		}
		if err := orphanreap.WriteRecord(orphanreap.RecordPathIn(deaconDir), rec); err != nil {
			t.Fatalf("write record: %v", err)
		}
		sess := mkServeSession("ses_pred", deaconDir, time.Now().UnixMilli())
		deleted, _ := newFakeServe(t, nil, &sess)

		env.daemon.reapDeaconPredecessorRecord(rec)

		if len(*deleted) != 0 {
			t.Errorf("deleted = %v, want none while the frontend is alive", *deleted)
		}
		if _, err := os.Stat(orphanreap.RecordPathIn(deaconDir)); err != nil {
			t.Errorf("record file must survive the wait loop: %v\nlog:\n%s", err, env.logBuf.String())
		}
		if !strings.Contains(env.logBuf.String(), "still alive") {
			t.Errorf("expected wait-loop log, got:\n%s", env.logBuf.String())
		}
	})
}

// TestRestartStuckDeacon_CaptureThenKillThenReap pins the wiring: the pane-
// bound session is captured BEFORE the kill, the kill happens, and the reaper
// runs afterwards (waiting while the frontend is still alive — the fake tmux
// does not actually kill the helper, so the wait branch is the expected end
// state).
func TestRestartStuckDeacon_CaptureThenKillThenReap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows")
	}

	env := setupPredecessorTest(t)
	helperPID := env.startHelperPane(t)
	paneStart, ok := orphanreap.ProcessStartEpoch(helperPID)
	if !ok {
		t.Skip("procfs start epoch unavailable")
	}
	deaconDir := filepath.Join(env.townRoot, "deacon")
	_ = os.MkdirAll(deaconDir, 0o755)
	newFakeServe(t, [][]opencode.SessionInfo{
		{mkServeSession("ses_bound", deaconDir, paneStart.UnixMilli()+1000)},
	}, nil)

	env.daemon.restartStuckDeacon("hq-deacon", "test-reason")

	out := env.logBuf.String()
	if env.killSessionCalls(t) != 1 {
		t.Errorf("kill-session calls = %d, want 1; log:\n%s", env.killSessionCalls(t), out)
	}
	if !strings.Contains(out, "predecessor capture: recorded pane-bound session ses_bound") {
		t.Errorf("expected capture log, got:\n%s", out)
	}
	if !strings.Contains(out, "predecessor reap: pane frontend") {
		t.Errorf("expected reap wait log (frontend alive under fake tmux), got:\n%s", out)
	}
	// The record must still exist: the fake tmux never killed the helper, so
	// the reaper correctly refused to consume it.
	if _, err := os.Stat(orphanreap.RecordPathIn(deaconDir)); err != nil {
		t.Errorf("record should survive while frontend alive: %v\nlog:\n%s", err, out)
	}
}

// TestRestartStuckDeacon_DeadFrontendNoCapture verifies the kill path stays
// untouched when the pane pid is dead: no capture, no serve contact, kill still
// proceeds (the safety net must not regress — hq-ccc liveness gate contract).
func TestRestartStuckDeacon_DeadFrontendNoCapture(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows")
	}

	env := setupPredecessorTest(t)
	dead := deadPanePID(t)
	if err := os.WriteFile(env.pidFile, []byte(dead), 0o644); err != nil {
		t.Fatalf("write pid file: %v", err)
	}
	calls := countServeClientFactory(t)

	env.daemon.restartStuckDeacon("hq-deacon", "test-reason")

	if env.killSessionCalls(t) != 1 {
		t.Errorf("kill-session calls = %d, want 1 (safety net must still fire)", env.killSessionCalls(t))
	}
	if *calls != 0 {
		t.Errorf("serve client factory called %d times, want 0", *calls)
	}
	if _, err := os.Stat(filepath.Join(env.townRoot, "deacon", constants.DirRuntime, constants.FilePredecessorSession)); !os.IsNotExist(err) {
		t.Errorf("no record expected with a dead pane pid: %v", err)
	}
}