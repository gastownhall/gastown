package daemon

// hq-9z6t tests: condition-based mayor prompting (checkMayorPrompting).
// The heartbeat step must stay dark unless EVERY condition holds: opt-in
// patrol gate, live mayor session, unread >= threshold, cooldown elapsed,
// pane not mid-turn. The nudge action goes through the nudgeMayorSessionFn
// seam so tests observe the poke without driving the real tmux delivery
// protocol.

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	beadsdk "github.com/steveyegge/beads"
	"github.com/steveyegge/gastown/internal/tmux"
)

const mayorTestSession = "hq-mayor"

// writeFakeTmuxMayor creates a fake tmux binary for hq-9z6t tests. It is
// writeFakeTmuxStuck plus has-session control:
//
//   - TMUX_FAKE_HAS_SESSION=0 → has-session exits 1 (session dead)
//   - capture-pane controls (SEQ / CONTENT / FAIL) behave as in the stuck
//     harness: controllable per-capture output, static content, or failure.
func writeFakeTmuxMayor(t *testing.T, dir string) {
	t.Helper()
	script := `#!/usr/bin/env bash
# Fake tmux for hq-9z6t mayor-prompt tests.
cmd=""
target=""
skip_next=0
skip_flag=""
for arg in "$@"; do
  if [[ "$skip_next" -eq 1 ]]; then
    if [[ "$skip_flag" == "-t" ]]; then target="$arg"; fi
    skip_next=0
    continue
  fi
  case "$arg" in
    -L|-F|-p|-S) skip_flag="$arg"; skip_next=1 ;;
    -t)          skip_flag="$arg"; skip_next=1 ;;
    -u)          ;;
    *)           if [[ -z "$cmd" ]]; then cmd="$arg"; fi ;;
  esac
done

case "$cmd" in
  has-session)
    if [[ "${TMUX_FAKE_HAS_SESSION:-1}" == "0" ]]; then
      exit 1
    fi
    exit 0
    ;;
  display-message)
    echo "${TMUX_FAKE_PANE_PID:-1}"
    exit 0
    ;;
  capture-pane)
    if [[ "${TMUX_FAKE_CAPTURE_FAIL:-0}" == "1" ]]; then
      exit 1
    fi
    if [[ -n "${TMUX_FAKE_CAPTURE_SEQ:-}" && -f "${TMUX_FAKE_CAPTURE_SEQ:-}" ]]; then
      cnt_file="${TMUX_FAKE_CAPTURE_SEQ}.cnt"
      n=$(cat "$cnt_file" 2>/dev/null || echo 0)
      n=$((n + 1))
      echo "$n" > "$cnt_file"
      lines=$(wc -l < "${TMUX_FAKE_CAPTURE_SEQ}")
      if (( n > lines )); then n=$lines; fi
      sed -n "${n}p" "${TMUX_FAKE_CAPTURE_SEQ}"
      exit 0
    fi
    if [[ -n "${TMUX_FAKE_PANE_CONTENT:-}" && -f "${TMUX_FAKE_PANE_CONTENT:-}" ]]; then
      cat "${TMUX_FAKE_PANE_CONTENT}"
      exit 0
    fi
    exit 0
    ;;
  list-panes)
    exit 1
    ;;
esac
exit 0
`
	path := filepath.Join(dir, "tmux")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake tmux: %v", err)
	}
}

// mayorPromptEnv holds the shared setup for hq-9z6t tests.
type mayorPromptEnv struct {
	daemon   *Daemon
	logBuf   *strings.Builder
	townRoot string
}

func (e *mayorPromptEnv) log() string { return e.logBuf.String() }

// setupMayorPromptTest builds a Daemon wired to the fake tmux with the
// mayor patrol ENABLED and the in-tick pane confirmation delay shortened.
func setupMayorPromptTest(t *testing.T, stores map[string]beadsdk.Storage) *mayorPromptEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows — fake tmux requires bash")
	}

	townRoot := t.TempDir()
	fakeBinDir := t.TempDir()
	writeFakeTmuxMayor(t, fakeBinDir)
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX_FAKE_PANE_PID", "424242")

	var logBuf strings.Builder
	d := &Daemon{
		config: &Config{TownRoot: townRoot},
		patrolConfig: &DaemonPatrolConfig{
			Type:    "daemon-patrol",
			Version: 1,
			Patrols: &PatrolsConfig{Mayor: &PatrolConfig{Enabled: true}},
		},
		logger:      log.New(&logBuf, "", 0),
		tmux:        tmux.NewTmux(),
		ctx:         context.Background(),
		beadsStores: stores,
	}
	// Keep the in-tick pane confirmation cheap for tests.
	origDelay := deaconPaneActivitySampleDelay
	deaconPaneActivitySampleDelay = 5 * time.Millisecond
	t.Cleanup(func() { deaconPaneActivitySampleDelay = origDelay })

	return &mayorPromptEnv{daemon: d, logBuf: &logBuf, townRoot: townRoot}
}

// stubMayorNudge swaps nudgeMayorSessionFn to record prompts instead of
// driving the real tmux delivery protocol. Returns the recorded
// "<session>|<message>" entries.
func stubMayorNudge(t *testing.T) *[]string {
	t.Helper()
	original := nudgeMayorSessionFn
	var prompts []string
	nudgeMayorSessionFn = func(_ *Daemon, session, message string) error {
		prompts = append(prompts, session+"|"+message)
		return nil
	}
	t.Cleanup(func() { nudgeMayorSessionFn = original })
	return &prompts
}

// stubMayorNudgeErr swaps nudgeMayorSessionFn to always fail.
func stubMayorNudgeErr(t *testing.T) {
	t.Helper()
	original := nudgeMayorSessionFn
	nudgeMayorSessionFn = func(_ *Daemon, _, _ string) error {
		return fmt.Errorf("simulated nudge failure")
	}
	t.Cleanup(func() { nudgeMayorSessionFn = original })
}

// mailStorage is a minimal beadsdk.Storage stub for mayorMailUnread tests.
// SearchIssues returns the fixture mail issues regardless of filter —
// storeListFromDir queries by label+assignee with no status filter, and the
// per-identity-variant loop dedupes by ID. Unused methods panic via the
// embedded nil interface, surfacing accidental calls.
type mailStorage struct {
	beadsdk.Storage
	messages []*beadsdk.Issue
	err      error
}

func (s *mailStorage) SearchIssues(_ context.Context, _ string, _ beadsdk.IssueFilter) ([]*beadsdk.Issue, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.messages, nil
}

// mailIssue builds an open mayor mail bead; read marks it with the "read"
// label (ToMessage derives Read from status closed or the read label).
func mailIssue(id string, read bool) *beadsdk.Issue {
	issue := &beadsdk.Issue{
		ID:       id,
		Title:    "test mail",
		Status:   beadsdk.StatusOpen,
		Assignee: "mayor/",
	}
	if read {
		issue.Labels = []string{"gt:message", "read"}
	} else {
		issue.Labels = []string{"gt:message"}
	}
	return issue
}

func mailStores(messages ...*beadsdk.Issue) map[string]beadsdk.Storage {
	return map[string]beadsdk.Storage{
		"hq": &mailStorage{messages: messages},
	}
}

// --- Patrol gate (opt-in, default disabled) --------------------------------

// TestIsPatrolEnabled_MayorOptIn pins the GTM hard boundary: the mayor
// prompting patrol is DISABLED unless explicitly enabled in daemon.json.
func TestIsPatrolEnabled_MayorOptIn(t *testing.T) {
	tests := []struct {
		name string
		cfg  *DaemonPatrolConfig
		want bool
	}{
		{"nil config — default disabled", nil, false},
		{"nil patrols — default disabled", &DaemonPatrolConfig{}, false},
		{"mayor entry missing — default disabled", &DaemonPatrolConfig{Patrols: &PatrolsConfig{}}, false},
		{"mayor present but not enabled", &DaemonPatrolConfig{Patrols: &PatrolsConfig{Mayor: &PatrolConfig{Enabled: false}}}, false},
		{"mayor explicitly enabled", &DaemonPatrolConfig{Patrols: &PatrolsConfig{Mayor: &PatrolConfig{Enabled: true}}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsPatrolEnabled(tt.cfg, "mayor"); got != tt.want {
				t.Errorf("IsPatrolEnabled(%v) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

// --- Condition gating -------------------------------------------------------

// TestCheckMayorPrompting_DisabledByDefault is the safe-MR guard: with no
// patrol config at all (the shipped state), a mayor with piled unread mail
// is NEVER nudged.
func TestCheckMayorPrompting_DisabledByDefault(t *testing.T) {
	env := setupMayorPromptTest(t, mailStores(
		mailIssue("hq-m1", false), mailIssue("hq-m2", false), mailIssue("hq-m3", false),
	))
	env.daemon.patrolConfig = nil // shipped default: no daemon.json mayor entry
	writePaneContent(t, "static mayor pane\n")
	prompts := stubMayorNudge(t)

	env.daemon.checkMayorPrompting()

	if len(*prompts) != 0 {
		t.Errorf("default-disabled mayor patrol must not nudge, got %v", *prompts)
	}
	if !env.daemon.mayorLastPokeAt.IsZero() {
		t.Error("default-disabled mayor patrol must not set mayorLastPokeAt")
	}
}

// TestCheckMayorPrompting_PokesWhenConditionsMet is the happy path: enabled
// patrol, live session, unread >= 3, quiet pane, no cooldown → exactly one
// MAIL_CHECK nudge with the unread count, and the cooldown anchor is set.
func TestCheckMayorPrompting_PokesWhenConditionsMet(t *testing.T) {
	env := setupMayorPromptTest(t, mailStores(
		mailIssue("hq-m1", false), mailIssue("hq-m2", false), mailIssue("hq-m3", false),
		mailIssue("hq-m4", true), // read — must not count
	))
	writePaneContent(t, "static mayor pane\n")
	prompts := stubMayorNudge(t)

	env.daemon.checkMayorPrompting()

	if len(*prompts) != 1 {
		t.Fatalf("expected exactly one nudge, got %v (log:\n%s)", *prompts, env.log())
	}
	want := mayorTestSession + "|MAIL_CHECK: 3 unread messages — process inbox"
	if (*prompts)[0] != want {
		t.Errorf("nudge mismatch:\n got %q\nwant %q", (*prompts)[0], want)
	}
	if env.daemon.mayorLastPokeAt.IsZero() {
		t.Error("expected mayorLastPokeAt set after successful nudge")
	}
	if !strings.Contains(env.log(), "Mayor nudged for unread mail") {
		t.Errorf("expected poke log, got:\n%s", env.log())
	}
}

// TestCheckMayorPrompting_SkipsBelowUnreadMin: 2 unread < default threshold
// 3 → no nudge.
func TestCheckMayorPrompting_SkipsBelowUnreadMin(t *testing.T) {
	env := setupMayorPromptTest(t, mailStores(
		mailIssue("hq-m1", false), mailIssue("hq-m2", false),
	))
	writePaneContent(t, "static mayor pane\n")
	prompts := stubMayorNudge(t)

	env.daemon.checkMayorPrompting()

	if len(*prompts) != 0 {
		t.Errorf("below unread_min must not nudge, got %v", *prompts)
	}
}

// TestCheckMayorPrompting_SkipsWhenSessionDead: a dead mayor session is
// ensureMayorRunning's problem, not a prompting target.
func TestCheckMayorPrompting_SkipsWhenSessionDead(t *testing.T) {
	env := setupMayorPromptTest(t, mailStores(
		mailIssue("hq-m1", false), mailIssue("hq-m2", false), mailIssue("hq-m3", false),
	))
	t.Setenv("TMUX_FAKE_HAS_SESSION", "0")
	writePaneContent(t, "static mayor pane\n")
	prompts := stubMayorNudge(t)

	env.daemon.checkMayorPrompting()

	if len(*prompts) != 0 {
		t.Errorf("dead mayor session must not be nudged, got %v", *prompts)
	}
}

// TestCheckMayorPrompting_SkipsWhenPaneActive is the hq-ek6i lesson applied
// to prompting: a mayor mid-turn on a long turn (actively changing pane)
// must not receive MAIL_CHECK noise.
func TestCheckMayorPrompting_SkipsWhenPaneActive(t *testing.T) {
	env := setupMayorPromptTest(t, mailStores(
		mailIssue("hq-m1", false), mailIssue("hq-m2", false), mailIssue("hq-m3", false),
	))
	// Sequence mode: the two in-tick captures differ → active verdict.
	seqPath := filepath.Join(t.TempDir(), "seq.txt")
	if err := os.WriteFile(seqPath, []byte("mayor turn output part 1\nmayor turn output part 2\n"), 0o644); err != nil {
		t.Fatalf("write seq: %v", err)
	}
	t.Setenv("TMUX_FAKE_CAPTURE_SEQ", seqPath)
	prompts := stubMayorNudge(t)

	env.daemon.checkMayorPrompting()

	if len(*prompts) != 0 {
		t.Errorf("mid-turn mayor must not be nudged, got %v", *prompts)
	}
	if !strings.Contains(env.log(), "pane actively changing") {
		t.Errorf("expected mid-turn skip log, got:\n%s", env.log())
	}
	if !env.daemon.mayorLastPokeAt.IsZero() {
		t.Error("skipped prompt must not set mayorLastPokeAt")
	}
}

// TestCheckMayorPrompting_Cooldown covers both sides of the cooldown gate:
// a second call right after a poke is suppressed; once the cooldown elapses,
// the next qualifying tick pokes again.
func TestCheckMayorPrompting_Cooldown(t *testing.T) {
	env := setupMayorPromptTest(t, mailStores(
		mailIssue("hq-m1", false), mailIssue("hq-m2", false), mailIssue("hq-m3", false),
	))
	writePaneContent(t, "static mayor pane\n")
	prompts := stubMayorNudge(t)

	env.daemon.checkMayorPrompting()
	if len(*prompts) != 1 {
		t.Fatalf("precondition: expected first nudge, got %v", *prompts)
	}

	// Immediate second tick — inside the 60m cooldown.
	env.daemon.checkMayorPrompting()
	if len(*prompts) != 1 {
		t.Errorf("cooldown must suppress the second nudge, got %v", *prompts)
	}

	// Cooldown elapsed — next qualifying tick pokes again.
	env.daemon.mayorLastPokeAt = time.Now().Add(-61 * time.Minute)
	env.daemon.checkMayorPrompting()
	if len(*prompts) != 2 {
		t.Errorf("expected second nudge after cooldown, got %v", *prompts)
	}
}

// TestCheckMayorPrompting_NudgeErrorKeepsCooldownOpen: a failed nudge must
// not consume the cooldown — the next tick retries.
func TestCheckMayorPrompting_NudgeErrorKeepsCooldownOpen(t *testing.T) {
	env := setupMayorPromptTest(t, mailStores(
		mailIssue("hq-m1", false), mailIssue("hq-m2", false), mailIssue("hq-m3", false),
	))
	writePaneContent(t, "static mayor pane\n")
	stubMayorNudgeErr(t)

	env.daemon.checkMayorPrompting()

	if !env.daemon.mayorLastPokeAt.IsZero() {
		t.Error("failed nudge must not set mayorLastPokeAt")
	}
	if !strings.Contains(env.log(), "Error nudging Mayor") {
		t.Errorf("expected nudge error log, got:\n%s", env.log())
	}

	// With the seam restored, the retry succeeds.
	prompts := stubMayorNudge(t)
	env.daemon.checkMayorPrompting()
	if len(*prompts) != 1 {
		t.Errorf("expected retry nudge after failure, got %v", *prompts)
	}
}

// TestCheckMayorPrompting_UnreadCountErrorSkips: a failed mail count skips
// the prompt rather than nudging on a guessed count.
func TestCheckMayorPrompting_UnreadCountErrorSkips(t *testing.T) {
	env := setupMayorPromptTest(t, map[string]beadsdk.Storage{
		"hq": &mailStorage{err: fmt.Errorf("dolt offline")},
	})
	writePaneContent(t, "static mayor pane\n")
	prompts := stubMayorNudge(t)

	env.daemon.checkMayorPrompting()

	if len(*prompts) != 0 {
		t.Errorf("unread count error must skip the prompt, got %v", *prompts)
	}
	if !strings.Contains(env.log(), "unread mail count failed") {
		t.Errorf("expected count-error log, got:\n%s", env.log())
	}
}

// --- mayorMailUnread (in-process store path) --------------------------------

// TestMayorMailUnread_Store verifies the unread count through the real
// mailbox.Count() path backed by the daemon's in-process hq store: read
// messages are excluded, unread ones counted.
func TestMayorMailUnread_Store(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows — fake tmux requires bash")
	}
	d := &Daemon{
		config: &Config{TownRoot: t.TempDir()},
		logger: log.New(io.Discard, "", 0),
		beadsStores: map[string]beadsdk.Storage{
			"hq": &mailStorage{messages: []*beadsdk.Issue{
				mailIssue("hq-m1", false),
				mailIssue("hq-m2", false),
				mailIssue("hq-m3", false),
				mailIssue("hq-m4", true),
				mailIssue("hq-m5", true),
			}},
		},
	}
	unread, ok := d.mayorMailUnread()
	if !ok {
		t.Fatal("expected ok=true with a working store")
	}
	if unread != 3 {
		t.Errorf("unread = %d, want 3", unread)
	}
}

// TestMayorMailUnread_StoreError verifies the failure path: ok=false so the
// caller skips instead of nudging on a guessed count.
func TestMayorMailUnread_StoreError(t *testing.T) {
	d := &Daemon{
		config: &Config{TownRoot: t.TempDir()},
		logger: log.New(io.Discard, "", 0),
		beadsStores: map[string]beadsdk.Storage{
			"hq": &mailStorage{err: fmt.Errorf("dolt offline")},
		},
	}
	if _, ok := d.mayorMailUnread(); ok {
		t.Error("expected ok=false on store error")
	}
}

// --- Pane-sample isolation (hq-9z6t map change) ------------------------------

// TestProbeDeaconPaneActivity_PerSessionIsolation pins the hq-9z6t change:
// probing the mayor session must not clobber the deacon watchdog's freeze
// count, and vice versa.
func TestProbeDeaconPaneActivity_PerSessionIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping on Windows — fake tmux requires bash")
	}
	d := newProbeEnv(t)
	writePaneContent(t, "static pane content\n")

	// Two quiet probes against the deacon session build a freeze count.
	if v := d.probeDeaconPaneActivity("hq-deacon"); v != paneVerdictQuiet {
		t.Fatalf("precondition: deacon probe 1 = %v", v)
	}
	if v := d.probeDeaconPaneActivity("hq-deacon"); v != paneVerdictQuiet {
		t.Fatalf("precondition: deacon probe 2 = %v", v)
	}
	if got := d.deaconPaneSamples["hq-deacon"].quietCount; got != 2 {
		t.Fatalf("precondition: deacon quietCount = %d, want 2", got)
	}

	// A mayor probe in between must not touch the deacon slot.
	if v := d.probeDeaconPaneActivity(mayorTestSession); v != paneVerdictQuiet {
		t.Fatalf("mayor probe = %v, want Quiet", v)
	}
	if got := d.deaconPaneSamples["hq-deacon"].quietCount; got != 2 {
		t.Errorf("mayor probe clobbered the deacon freeze count: %d, want 2", got)
	}
	if got := d.deaconPaneSamples[mayorTestSession].quietCount; got != 1 {
		t.Errorf("mayor slot quietCount = %d, want 1", got)
	}
}
