package cmd

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/humanwait"
)

// writeHumanwaitState writes a push-path state file into a temp town and
// returns the town root.
func writeHumanwaitState(t *testing.T, items map[string]*humanwait.StateItem, cycle int) string {
	t.Helper()
	townRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(townRoot, "mayor"), 0o755); err != nil {
		t.Fatal(err)
	}
	st := &humanwait.State{
		Version: humanwait.StateVersion,
		Cycle:   cycle,
		Items:   items,
	}
	if err := humanwait.SaveState(humanwait.StatePath(townRoot), st); err != nil {
		t.Fatal(err)
	}
	return townRoot
}

func TestOutputHumanWaitMarker_PrintsWhenQueueNonEmpty(t *testing.T) {
	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)
	townRoot := writeHumanwaitState(t, map[string]*humanwait.StateItem{
		"hq/hq-3xd": {FirstSeen: now.Add(-9 * 24 * time.Hour), Title: "gt beads store missing"},
	}, 5)

	// Capture stdout.
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w

	outputHumanWaitMarker(RoleContext{TownRoot: townRoot})

	w.Close()
	os.Stdout = old
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatal(err)
	}
	out := buf.String()

	if !strings.Contains(out, "HUMANWAIT:") {
		t.Fatalf("marker not printed, got %q", out)
	}
	if !strings.Contains(out, "1 bead(s) blocked on human") {
		t.Errorf("marker missing count: %q", out)
	}
	if !strings.Contains(out, "[hq-3xd]") {
		t.Errorf("marker missing correlation id: %q", out)
	}
	if !strings.Contains(out, "1 stale") {
		t.Errorf("marker missing stale note (item is 9d old): %q", out)
	}
	// One line only (digest-collapse: no chatter).
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 1 {
		t.Errorf("marker must be a single line, got %d: %q", len(lines), out)
	}
}

func TestOutputHumanWaitMarker_SilentWhenEmpty(t *testing.T) {
	townRoot := writeHumanwaitState(t, map[string]*humanwait.StateItem{}, 0)

	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w

	outputHumanWaitMarker(RoleContext{TownRoot: townRoot})

	w.Close()
	os.Stdout = old
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Errorf("empty queue must print nothing, got %q", buf.String())
	}
}

func TestOutputHumanWaitMarker_SilentWhenNoStateFile(t *testing.T) {
	townRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(townRoot, "mayor"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w

	outputHumanWaitMarker(RoleContext{TownRoot: townRoot})

	w.Close()
	os.Stdout = old
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Errorf("missing state file must print nothing, got %q", buf.String())
	}
}

func TestRunHumanwaitMarker_EndToEnd(t *testing.T) {
	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)
	townRoot := writeHumanwaitState(t, map[string]*humanwait.StateItem{
		"hq/hq-aaa":  {FirstSeen: now.Add(-3 * time.Hour), Title: "needs human review"},
		"game/ga-bb": {FirstSeen: now.Add(-72 * time.Hour), Title: "needs human decision"},
	}, 2)

	// Leave any real workspace (the repo lives under /gt) so workspace
	// detection falls through to GT_TOWN_ROOT.
	t.Chdir(t.TempDir())
	t.Setenv("GT_TOWN_ROOT", townRoot)
	t.Setenv("GT_ROOT", "")

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	if err := runHumanwaitMarker(cmd, nil); err != nil {
		t.Fatalf("marker command failed: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "2 bead(s) blocked on human") {
		t.Errorf("marker missing count: %q", got)
	}
	if !strings.Contains(got, "1 stale") {
		t.Errorf("marker missing stale note: %q", got)
	}
	// Oldest first: ga-bb (72h, stale) leads and is named in the marker.
	if !strings.Contains(got, "oldest [ga-bb]") {
		t.Errorf("oldest item should lead the marker: %q", got)
	}
}

func TestRunHumanwaitMarker_EmptyQueueSilent(t *testing.T) {
	townRoot := writeHumanwaitState(t, map[string]*humanwait.StateItem{}, 0)
	t.Chdir(t.TempDir())
	t.Setenv("GT_TOWN_ROOT", townRoot)
	t.Setenv("GT_ROOT", "")

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	if err := runHumanwaitMarker(cmd, nil); err != nil {
		t.Fatalf("marker command failed: %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("empty queue must print nothing, got %q", out.String())
	}
}

func TestRunHumanwaitDigest_NoStores(t *testing.T) {
	// Dry-run against a town with no stores: must fail cleanly with a
	// workspace error, not panic. (Real scan requires bd; the JSON shape is
	// covered by internal/humanwait tests.)
	townRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(townRoot, "mayor"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Leave any real workspace (the repo lives under /gt) so workspace
	// detection falls through to GT_TOWN_ROOT.
	t.Chdir(t.TempDir())
	t.Setenv("GT_TOWN_ROOT", townRoot)
	t.Setenv("GT_ROOT", "")

	cmd := &cobra.Command{}
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	humanwaitDigestDryRun = true
	defer func() { humanwaitDigestDryRun = false }()
	err := runHumanwaitDigest(cmd, nil)
	if err == nil {
		t.Fatal("digest with no stores should error")
	}
	if !strings.Contains(err.Error(), "no beads stores") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestHumanwaitCmdRegistration(t *testing.T) {
	// The command group and its subcommands must be registered on rootCmd.
	sub := map[string]bool{}
	for _, c := range humanwaitCmd.Commands() {
		sub[c.Name()] = true
	}
	for _, want := range []string{"digest", "list", "marker", "mark", "unmark"} {
		if !sub[want] {
			t.Errorf("subcommand %q not registered", want)
		}
	}
	found := false
	for _, c := range rootCmd.Commands() {
		if c == humanwaitCmd {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("humanwait not registered on rootCmd")
	}
}

func TestStateFileRoundTripViaCLI(t *testing.T) {
	// digest --dry-run must NOT write the state file; a subsequent marker
	// read sees nothing. This guards the dry-run contract used by operators.
	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)
	townRoot := writeHumanwaitState(t, map[string]*humanwait.StateItem{
		"hq/hq-aaa": {FirstSeen: now.Add(-time.Hour)},
	}, 1)
	// Leave any real workspace (the repo lives under /gt) so workspace
	// detection falls through to GT_TOWN_ROOT.
	t.Chdir(t.TempDir())
	t.Setenv("GT_TOWN_ROOT", townRoot)
	t.Setenv("GT_ROOT", "")

	statePath := humanwait.StatePath(townRoot)
	before, err := os.ReadFile(statePath) //nolint:gosec // test
	if err != nil {
		t.Fatal(err)
	}

	// Dry-run digest fails (no stores) but must not touch state.
	humanwaitDigestDryRun = true
	cmd := &cobra.Command{}
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	_ = runHumanwaitDigest(cmd, nil) // error expected (no stores); state must be untouched
	humanwaitDigestDryRun = false

	after, err := os.ReadFile(statePath) //nolint:gosec // test
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("dry-run modified the state file")
	}

	// Marker still reflects the seeded state.
	cmd2 := &cobra.Command{}
	var out bytes.Buffer
	cmd2.SetOut(&out)
	cmd2.SetErr(io.Discard)
	if err := runHumanwaitMarker(cmd2, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "hq-aaa") {
		t.Errorf("marker lost seeded item: %q", out.String())
	}
}
