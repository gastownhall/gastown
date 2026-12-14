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

// TestScanCandidatesSumsAllWorkCounters guards the hq-bord dispatch gate's
// work definition: every candidate counter that a reaper cycle would act on
// counts, open-wisp counts alone do not.
func TestScanCandidatesSumsAllWorkCounters(t *testing.T) {
	full := &reaper.ScanResult{
		ReapCandidates:         2,
		MoleculeStepCandidates: 3,
		PurgeCandidates:        4,
		MailCandidates:         5,
		StaleCandidates:        6,
		OpenWisps:              50,
	}
	if got := scanCandidates(full); got != 20 {
		t.Errorf("scanCandidates(full) = %d, want 20", got)
	}

	// Open wisps alone are not work: they are inside their age windows, so a
	// dispatched cycle would find nothing to do (hq-bord zero-candidate case).
	openOnly := &reaper.ScanResult{OpenWisps: 120}
	if got := scanCandidates(openOnly); got != 0 {
		t.Errorf("scanCandidates(open-only) = %d, want 0", got)
	}

	if got := scanCandidates(nil); got != 0 {
		t.Errorf("scanCandidates(nil) = %d, want 0", got)
	}
}

// TestReaperGateAllowsDispatch covers the hq-bord gate decision: dispatch only
// when candidates exist; skip on zero; fail open on scan error.
func TestReaperGateAllowsDispatch(t *testing.T) {
	zero := reaperGateScan{Databases: 4, TotalCandidates: 0, OpenWisps: 10}
	works := reaperGateScan{Databases: 4, TotalCandidates: 1, OpenWisps: 10}

	if reaperGateAllowsDispatch(zero, nil) {
		t.Error("zero candidates with clean scan must skip the cycle")
	}
	if !reaperGateAllowsDispatch(works, nil) {
		t.Error("nonzero candidates must dispatch")
	}
	// Fail open: a transient scan error must never suppress cleanup, even if
	// the partial gate result looks empty.
	if !reaperGateAllowsDispatch(zero, fmt.Errorf("dolt down")) {
		t.Error("scan error must fail open (dispatch anyway)")
	}
	if !reaperGateAllowsDispatch(reaperGateScan{}, fmt.Errorf("partial")) {
		t.Error("scan error with empty gate must fail open (dispatch anyway)")
	}
}

// TestReapWispsGateRunsBeforePour guards the hq-bord gate placement: the
// dispatch-gate scan must run before the molecule is poured, so a skipped
// cycle leaves no formula wisp behind. Source-level guard in the style of
// the reaper package's compile-time checks.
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
