package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/reaper"
)

func TestWispReaperInterval(t *testing.T) {
	// Default (now 1h after Dog-driven refactor)
	if got := wispReaperInterval(nil); got != defaultWispReaperInterval {
		t.Errorf("expected default %v, got %v", defaultWispReaperInterval, got)
	}

	// Custom
	config := &DaemonPatrolConfig{
		Patrols: &PatrolsConfig{
			WispReaper: &WispReaperConfig{
				Enabled:     true,
				IntervalStr: "2h",
			},
		},
	}
	if got := wispReaperInterval(config); got != 2*time.Hour {
		t.Errorf("expected 2h, got %v", got)
	}

	// Invalid falls back to default
	config.Patrols.WispReaper.IntervalStr = "nope"
	if got := wispReaperInterval(config); got != defaultWispReaperInterval {
		t.Errorf("expected default for invalid, got %v", got)
	}
}

func TestWispReaperMaxAge(t *testing.T) {
	if got := wispReaperMaxAge(nil); got != defaultWispMaxAge {
		t.Errorf("expected default %v, got %v", defaultWispMaxAge, got)
	}

	config := &DaemonPatrolConfig{
		Patrols: &PatrolsConfig{
			WispReaper: &WispReaperConfig{
				Enabled:   true,
				MaxAgeStr: "48h",
			},
		},
	}
	if got := wispReaperMaxAge(config); got != 48*time.Hour {
		t.Errorf("expected 48h, got %v", got)
	}
}

func TestWispDeleteAge(t *testing.T) {
	if got := wispDeleteAge(nil); got != defaultWispDeleteAge {
		t.Errorf("expected default %v, got %v", defaultWispDeleteAge, got)
	}

	config := &DaemonPatrolConfig{
		Patrols: &PatrolsConfig{
			WispReaper: &WispReaperConfig{
				Enabled:      true,
				DeleteAgeStr: "336h",
			},
		},
	}
	if got := wispDeleteAge(config); got != 14*24*time.Hour {
		t.Errorf("expected 336h, got %v", got)
	}
}

func TestDefaultReaperIntervalIsOneHour(t *testing.T) {
	// Verify the default changed from 30m to 1h per issue gt-caf7.
	if defaultWispReaperInterval != 1*time.Hour {
		t.Errorf("expected default interval 1h, got %v", defaultWispReaperInterval)
	}
}

func TestDispatchReaperDogUsesDogPoolSling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses Unix shell script mock")
	}

	townRoot := t.TempDir()
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "gt-args.log")
	fakeGT := filepath.Join(binDir, "gt")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\n", logPath)
	if err := os.WriteFile(fakeGT, []byte(script), 0755); err != nil {
		t.Fatalf("write fake gt: %v", err)
	}

	d := &Daemon{
		config: &Config{TownRoot: townRoot},
		gtPath: fakeGT,
	}
	if err := d.dispatchReaperDog(map[string]string{"max_age": "1h"}); err != nil {
		t.Fatalf("dispatchReaperDog() error = %v", err)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read gt args log: %v", err)
	}
	args := strings.Split(strings.TrimSpace(string(data)), "\n")
	wantPrefix := []string{"sling", constants.MolDogReaper, "deacon/dogs"}
	if len(args) < len(wantPrefix) {
		t.Fatalf("gt args = %v, want prefix %v", args, wantPrefix)
	}
	for i, want := range wantPrefix {
		if args[i] != want {
			t.Fatalf("gt arg %d = %q, want %q (all args: %v)", i, args[i], want, args)
		}
	}
}

func TestDoltServerHostIgnoresStaleBeadsHost(t *testing.T) {
	t.Setenv("GT_DOLT_HOST", "")
	t.Setenv("BEADS_DOLT_SERVER_HOST", "stale-host")

	d := &Daemon{config: &Config{TownRoot: t.TempDir()}}
	if got := d.doltServerHost(); got != "127.0.0.1" {
		t.Fatalf("doltServerHost() = %q, want default localhost", got)
	}
}

// TestScanGateCandidateHelpers guards the hq-bord dispatch gate's work
// taxonomy: heavy work (reap/purge/mail) justifies a Dog session; mechanical
// closes (molecule steps / stale issues) do not; open-wisp counts alone are
// never work.
func TestScanGateCandidateHelpers(t *testing.T) {
	full := &reaper.ScanResult{
		ReapCandidates:         2,
		MoleculeStepCandidates: 3,
		PurgeCandidates:        4,
		MailCandidates:         5,
		StaleCandidates:        6,
		OpenWisps:              50,
	}
	if got := scanHeavyCandidates(full); got != 11 {
		t.Errorf("scanHeavyCandidates(full) = %d, want 11 (reap 2 + purge 4 + mail 5)", got)
	}
	if got := scanMechCandidates(full); got != 9 {
		t.Errorf("scanMechCandidates(full) = %d, want 9 (mol-step 3 + stale 6)", got)
	}

	// Open wisps alone are not work: they are inside their age windows, so a
	// dispatched cycle would find nothing to do (hq-bord zero-candidate case).
	openOnly := &reaper.ScanResult{OpenWisps: 120}
	if got := scanHeavyCandidates(openOnly); got != 0 {
		t.Errorf("scanHeavyCandidates(open-only) = %d, want 0", got)
	}
	if got := scanMechCandidates(openOnly); got != 0 {
		t.Errorf("scanMechCandidates(open-only) = %d, want 0", got)
	}

	if got := scanHeavyCandidates(nil); got != 0 {
		t.Errorf("scanHeavyCandidates(nil) = %d, want 0", got)
	}
	if got := scanMechCandidates(nil); got != 0 {
		t.Errorf("scanMechCandidates(nil) = %d, want 0", got)
	}
}

// TestReaperGateDecide covers the hq-bord gate verdicts: skip on zero
// candidates, inline-only for mechanical work, Dog dispatch for heavy work,
// and fail open on scan error.
func TestReaperGateDecide(t *testing.T) {
	zero := reaperGateScan{Databases: 4, OpenWisps: 10}
	// Live-data shape (2026-12-14): mol-steps re-accumulate every cycle while
	// reap/purge/mail/stale sit at 0. These must never burn a Dog session.
	mechOnly := reaperGateScan{Databases: 4, MolStepCandidates: 16, StaleCandidates: 2, TotalCandidates: 18, OpenWisps: 53}
	heavy := reaperGateScan{Databases: 4, HeavyCandidates: 3, MolStepCandidates: 16, TotalCandidates: 19, OpenWisps: 53}

	if got := reaperGateDecide(zero, nil); got != gateSkipCycle {
		t.Errorf("zero candidates with clean scan: got %v, want gateSkipCycle", got)
	}
	if got := reaperGateDecide(mechOnly, nil); got != gateInlineOnly {
		t.Errorf("mechanical work only: got %v, want gateInlineOnly (no Dog session)", got)
	}
	if got := reaperGateDecide(heavy, nil); got != gateDispatchDog {
		t.Errorf("heavy work present: got %v, want gateDispatchDog", got)
	}
	// Fail open: a transient scan error must never suppress cleanup, even if
	// the partial gate result looks empty.
	if got := reaperGateDecide(zero, fmt.Errorf("dolt down")); got != gateDispatchDog {
		t.Errorf("scan error: got %v, want gateDispatchDog (fail open)", got)
	}
	if got := reaperGateDecide(mechOnly, fmt.Errorf("partial")); got != gateDispatchDog {
		t.Errorf("scan error with mechanical work: got %v, want gateDispatchDog (fail open)", got)
	}
}

// TestReapWispsGateRunsBeforePour guards the hq-bord gate placement: the
// dispatch-gate scan must run before the molecule is poured, so a skipped
// cycle leaves no formula wisp behind, and the inline-only verdict must be
// routed to the inline path instead of Dog dispatch. Source-level guard in
// the style of the reaper package's compile-time checks.
func TestReapWispsGateRunsBeforePour(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("source-path guard uses forward slashes")
	}
	data, err := os.ReadFile("wisp_reaper.go")
	if err != nil {
		t.Fatalf("read wisp_reaper.go: %v", err)
	}
	source := string(data)
	start := strings.Index(source, "func (d *Daemon) reapWisps()")
	if start == -1 {
		t.Fatal("could not find reapWisps() in source")
	}
	end := strings.Index(source[start:], "func (d *Daemon) dispatchReaperDog(")
	if end == -1 {
		t.Fatal("could not find dispatchReaperDog() after reapWisps()")
	}
	body := source[start : start+end]

	gateIdx := strings.Index(body, "reaperGateScan(")
	pourIdx := strings.Index(body, "pourDogMolecule(")
	if gateIdx == -1 {
		t.Fatal("reapWisps() no longer runs the dispatch-gate scan (hq-bord regression)")
	}
	if pourIdx == -1 || gateIdx > pourIdx {
		t.Fatal("dispatch-gate scan must run before pourDogMolecule so skipped cycles leave no wisp")
	}

	// The mechanical-work-only verdict must run the inline cycle, not dispatch
	// a Dog (hq-bord: mol-step-only cycles were burning Dog sessions).
	inlineIdx := strings.Index(body, "decision == gateInlineOnly")
	runInlineIdx := strings.Index(body, "d.reapWispsInline(")
	dispatchIdx := strings.Index(body, "d.dispatchReaperDog(")
	if inlineIdx == -1 || runInlineIdx == -1 {
		t.Fatal("reapWisps() no longer routes gateInlineOnly to the inline path (hq-bord regression)")
	}
	if runInlineIdx < inlineIdx {
		t.Fatal("inline-only branch must call reapWispsInline after evaluating the verdict")
	}
	if dispatchIdx != -1 && inlineIdx > dispatchIdx {
		t.Fatal("gateInlineOnly branch must precede Dog dispatch so mechanical-only cycles never dispatch")
	}
}

func TestDoltServerHostUsesConfiguredTownHost(t *testing.T) {
	t.Setenv("GT_DOLT_IGNORE_CONFIG", "")
	t.Setenv("GT_DOLT_HOST", "")
	t.Setenv("BEADS_DOLT_SERVER_HOST", "stale-host")
	townRoot := t.TempDir()
	doltDataDir := filepath.Join(townRoot, ".dolt-data")
	if err := os.MkdirAll(doltDataDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(doltDataDir, "config.yaml"), []byte("listener:\n  host: 127.0.0.2\n  port: 5507\n"), 0644); err != nil {
		t.Fatal(err)
	}

	d := &Daemon{config: &Config{TownRoot: townRoot}}
	if got := d.doltServerHost(); got != "127.0.0.2" {
		t.Fatalf("doltServerHost() = %q, want configured host", got)
	}
}
