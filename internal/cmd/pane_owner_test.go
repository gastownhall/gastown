package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/opencode"
	"github.com/steveyegge/gastown/internal/orphanreap"
)

// writeFakeTmuxPaneOwner creates a minimal fake tmux for pane-owner tests:
// has-session answers TMUX_FAKE_HAS_SESSION (default 0 = exists), and
// display-message "#{pane_pid}" echoes TMUX_FAKE_PANE_PID.
func writeFakeTmuxPaneOwner(t *testing.T, dir string) {
	t.Helper()
	script := `#!/usr/bin/env bash
cmd=""
skip_next=0
skip_flag=""
for arg in "$@"; do
  if [[ "$skip_next" -eq 1 ]]; then
    skip_next=0
    continue
  fi
  case "$arg" in
    -L|-F|-p|-t) skip_flag="$arg"; skip_next=1 ;;
    -u)          ;;
    *)           if [[ -z "$cmd" ]]; then cmd="$arg"; fi ;;
  esac
done

case "$cmd" in
  has-session)
    if [[ "${TMUX_FAKE_HAS_SESSION:-0}" != "0" ]]; then
      echo "can't find session: $cmd target" >&2
      exit 1
    fi
    exit 0
    ;;
  display-message)
    echo "${TMUX_FAKE_PANE_PID:-1}"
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

// newPaneOwnerServe starts an httptest serve for pane-owner tests and swaps
// the client seam to it. mySess nil → GetSession 404s.
func newPaneOwnerServe(t *testing.T, mySess *opencode.SessionInfo, listed []opencode.SessionInfo) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/session":
			items := []map[string]any{}
			for _, s := range listed {
				items = append(items, map[string]any{
					"id":       s.ID,
					"location": map[string]any{"directory": s.Location.Directory},
					"time":     map[string]any{"created": s.Time.Created},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data":   items,
				"cursor": map[string]any{"next": ""},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/session/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/session/")
			if mySess == nil || mySess.ID != id {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"_tag":"SessionNotFoundError"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"id":       mySess.ID,
				"location": map[string]any{"directory": mySess.Location.Directory},
				"time":     map[string]any{"created": mySess.Time.Created},
			}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	original := paneOwnerNewServeClient
	paneOwnerNewServeClient = func() (*opencode.Client, error) {
		return opencode.NewClientForService(&opencode.ServiceInfo{
			ID: "svc-test", Version: "2.5.1", URL: srv.URL, PID: os.Getpid(), Password: "test",
		}, srv.Client()), nil
	}
	t.Cleanup(func() { paneOwnerNewServeClient = original })
}

func stubPaneOwnerServeDown(t *testing.T) {
	t.Helper()
	original := paneOwnerNewServeClient
	paneOwnerNewServeClient = func() (*opencode.Client, error) {
		return nil, context.DeadlineExceeded
	}
	t.Cleanup(func() { paneOwnerNewServeClient = original })
}

func setupPaneOwnerTest(t *testing.T, panePID string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows — fake tmux requires bash")
	}
	fakeBinDir := t.TempDir()
	writeFakeTmuxPaneOwner(t, fakeBinDir)
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX_FAKE_PANE_PID", panePID)
}

func mkPaneSession(id, dir string, createdMS int64) opencode.SessionInfo {
	var s opencode.SessionInfo
	s.ID = id
	s.Location.Directory = dir
	s.Time.Created = createdMS
	return s
}

func TestEvaluatePaneOwnership(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows")
	}

	// The test binary stands in for the pane frontend: alive, with readable
	// /proc start ticks. paneStart is therefore "now minus a few ms".
	setupPaneOwnerTest(t, strconv.Itoa(os.Getpid()))
	paneStart, ok := orphanreap.ProcessStartEpoch(os.Getpid())
	if !ok {
		t.Skip("procfs start epoch unavailable")
	}
	dir := t.TempDir()
	ctx := context.Background()

	t.Run("owner — session created at pane start", func(t *testing.T) {
		mine := mkPaneSession("ses_me", dir, paneStart.UnixMilli()+1000)
		newPaneOwnerServe(t, &mine, []opencode.SessionInfo{mine})

		verdict, evidence := evaluatePaneOwnership(ctx, "ses_me", "hq-dog-alpha")
		if verdict != "owner" {
			t.Errorf("verdict = %q, want owner; evidence: %s", verdict, evidence)
		}
	})

	t.Run("superseded — different session owns the pane", func(t *testing.T) {
		// The pane (re)started with a fresh session; this process belongs to
		// the replaced generation: created well outside the pane-start window.
		bound := mkPaneSession("ses_fresh", dir, paneStart.UnixMilli()+1000)
		mine := mkPaneSession("ses_old", dir, paneStart.UnixMilli()+120000)
		newPaneOwnerServe(t, &mine, []opencode.SessionInfo{bound, mine})

		verdict, evidence := evaluatePaneOwnership(ctx, "ses_old", "hq-dog-alpha")
		if verdict != "superseded" {
			t.Errorf("verdict = %q, want superseded; evidence: %s", verdict, evidence)
		}
		if !strings.Contains(evidence, "ses_fresh") {
			t.Errorf("evidence must name the pane-bound session: %s", evidence)
		}
	})

	t.Run("superseded — own session deleted from serve (ghost)", func(t *testing.T) {
		newPaneOwnerServe(t, nil, nil) // GetSession 404s

		verdict, evidence := evaluatePaneOwnership(ctx, "ses_ghost", "hq-dog-alpha")
		if verdict != "superseded" {
			t.Errorf("verdict = %q, want superseded; evidence: %s", verdict, evidence)
		}
	})

	t.Run("paneless — no GT_SESSION", func(t *testing.T) {
		verdict, evidence := evaluatePaneOwnership(ctx, "ses_x", "")
		if verdict != "paneless" {
			t.Errorf("verdict = %q, want paneless; evidence: %s", verdict, evidence)
		}
	})

	t.Run("paneless — tmux session gone", func(t *testing.T) {
		t.Setenv("TMUX_FAKE_HAS_SESSION", "1") // has-session fails → not found
		newPaneOwnerServe(t, nil, nil)

		verdict, _ := evaluatePaneOwnership(ctx, "ses_x", "hq-gone")
		if verdict != "paneless" {
			t.Errorf("verdict = %q, want paneless", verdict)
		}
	})

	t.Run("unknown — no OPENCODE_SESSION_ID", func(t *testing.T) {
		verdict, _ := evaluatePaneOwnership(ctx, "", "hq-dog-alpha")
		if verdict != "unknown" {
			t.Errorf("verdict = %q, want unknown", verdict)
		}
	})

	t.Run("unknown — serve unreachable", func(t *testing.T) {
		stubPaneOwnerServeDown(t)
		verdict, evidence := evaluatePaneOwnership(ctx, "ses_x", "hq-dog-alpha")
		if verdict != "unknown" {
			t.Errorf("verdict = %q, want unknown (fail open); evidence: %s", verdict, evidence)
		}
	})

	t.Run("unknown — nothing correlates to pane start", func(t *testing.T) {
		// My session exists but no session in the list falls in the pane's
		// start window (e.g., fresh pane whose session is not created yet).
		mine := mkPaneSession("ses_me", dir, paneStart.UnixMilli()+120000)
		newPaneOwnerServe(t, &mine, []opencode.SessionInfo{mine})

		verdict, evidence := evaluatePaneOwnership(ctx, "ses_me", "hq-dog-alpha")
		if verdict != "unknown" {
			t.Errorf("verdict = %q, want unknown (fail open); evidence: %s", verdict, evidence)
		}
	})

	t.Run("unknown — tmux query error", func(t *testing.T) {
		// No fake tmux on PATH: HasSession hits a missing binary → error →
		// fail open (never stand down on a tmux hiccup).
		emptyBin := t.TempDir()
		t.Setenv("PATH", emptyBin)
		verdict, _ := evaluatePaneOwnership(ctx, "ses_x", "hq-dog-alpha")
		if verdict != "unknown" {
			t.Errorf("verdict = %q, want unknown on tmux error", verdict)
		}
	})
}
