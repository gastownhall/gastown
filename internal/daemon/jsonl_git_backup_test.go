package daemon

import (
	"encoding/json"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestGitChildEnv_ForwardsExisting(t *testing.T) {
	t.Setenv("HOME", "/tmp/fake-home")
	t.Setenv("USER", "fakeuser")
	t.Setenv("LOGNAME", "fakeuser")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/fake-agent.sock")

	got := envMap(gitChildEnv())
	if got["HOME"] != "/tmp/fake-home" {
		t.Errorf("HOME: got %q, want /tmp/fake-home", got["HOME"])
	}
	if got["USER"] != "fakeuser" {
		t.Errorf("USER: got %q, want fakeuser", got["USER"])
	}
	if got["LOGNAME"] != "fakeuser" {
		t.Errorf("LOGNAME: got %q, want fakeuser", got["LOGNAME"])
	}
	if got["SSH_AUTH_SOCK"] != "/tmp/fake-agent.sock" {
		t.Errorf("SSH_AUTH_SOCK: got %q, want /tmp/fake-agent.sock", got["SSH_AUTH_SOCK"])
	}
}

func TestGitChildEnv_RecoversMissingIdentity(t *testing.T) {
	// Simulate a daemon child that lost USER/LOGNAME (the gh#zt1w failure mode).
	// HOME stays set so user.Current() succeeds without needing getpwuid.
	t.Setenv("HOME", "/tmp/fake-home")
	os.Unsetenv("USER")
	os.Unsetenv("LOGNAME")

	got := envMap(gitChildEnv())
	if got["USER"] == "" {
		t.Error("USER should have been recovered, got empty")
	}
	if got["LOGNAME"] == "" {
		t.Error("LOGNAME should have been recovered, got empty")
	}
	if got["USER"] != got["LOGNAME"] {
		t.Errorf("USER (%q) should match LOGNAME (%q)", got["USER"], got["LOGNAME"])
	}
}

func envMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if eq := strings.IndexByte(kv, '='); eq > 0 {
			m[kv[:eq]] = kv[eq+1:]
		}
	}
	return m
}

func TestIsTestPollution(t *testing.T) {
	tests := []struct {
		name     string
		record   map[string]interface{}
		expected bool
	}{
		{
			name:     "normal issue",
			record:   map[string]interface{}{"id": "gt-abc1", "title": "Fix login bug"},
			expected: false,
		},
		{
			name:     "title starts with Test Issue",
			record:   map[string]interface{}{"id": "gt-xyz2", "title": "Test Issue for validation"},
			expected: true,
		},
		{
			name:     "title starts with test issue lowercase",
			record:   map[string]interface{}{"id": "gt-xyz2", "title": "test issue for validation"},
			expected: true,
		},
		{
			name:     "short test id bd-1",
			record:   map[string]interface{}{"id": "bd-1", "title": "Something"},
			expected: true,
		},
		{
			name:     "short test id bd-99",
			record:   map[string]interface{}{"id": "bd-99", "title": "Something"},
			expected: true,
		},
		{
			name:     "test-style id bd-abc12",
			record:   map[string]interface{}{"id": "bd-abc12", "title": "Something"},
			expected: true,
		},
		{
			name:     "testdb prefix id",
			record:   map[string]interface{}{"id": "testdb_foo", "title": "Something"},
			expected: true,
		},
		{
			name:     "beads_t prefix id",
			record:   map[string]interface{}{"id": "beads_t123", "title": "Something"},
			expected: true,
		},
		{
			name:     "beads_pt prefix id",
			record:   map[string]interface{}{"id": "beads_pt456", "title": "Something"},
			expected: true,
		},
		{
			name:     "doctest prefix id",
			record:   map[string]interface{}{"id": "doctest_foo", "title": "Something"},
			expected: true,
		},
		{
			name:     "title starts with test_",
			record:   map[string]interface{}{"id": "gt-ok1", "title": "test_something"},
			expected: true,
		},
		{
			name:     "title starts with test space",
			record:   map[string]interface{}{"id": "gt-ok1", "title": "test something"},
			expected: true,
		},
		{
			name:     "normal id with test in middle",
			record:   map[string]interface{}{"id": "gt-test1", "title": "Normal title"},
			expected: false,
		},
		{
			name:     "longer legitimate id bd-abcde12",
			record:   map[string]interface{}{"id": "bd-abcde12", "title": "Something"},
			expected: true,
		},
		{
			name:     "legitimate bd id bd-abcdef",
			record:   map[string]interface{}{"id": "bd-abcdef", "title": "Something"},
			expected: false,
		},
		{
			name:     "empty record",
			record:   map[string]interface{}{},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isTestPollution(tt.record)
			if got != tt.expected {
				t.Errorf("isTestPollution(%v) = %v, want %v", tt.record, got, tt.expected)
			}
		})
	}
}

func TestFilterTestPollution(t *testing.T) {
	// Build JSONL with mix of good and bad records.
	good1, _ := json.Marshal(map[string]interface{}{"id": "gt-abc1", "title": "Fix bug"})
	good2, _ := json.Marshal(map[string]interface{}{"id": "gt-def2", "title": "Add feature"})
	bad1, _ := json.Marshal(map[string]interface{}{"id": "bd-1", "title": "test thing"})
	bad2, _ := json.Marshal(map[string]interface{}{"id": "gt-xyz3", "title": "Test Issue 42"})

	input := string(good1) + "\n" + string(bad1) + "\n" + string(good2) + "\n" + string(bad2) + "\n"

	filtered, removed := filterTestPollution([]byte(input))

	if removed != 2 {
		t.Errorf("expected 2 removed, got %d", removed)
	}

	// Verify only good records remain.
	lines := splitNonEmpty(string(filtered))
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines after filter, got %d: %v", len(lines), lines)
	}

	// Verify the good records are preserved.
	for _, line := range lines {
		var rec map[string]interface{}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("failed to parse filtered line: %v", err)
		}
		if isTestPollution(rec) {
			t.Errorf("test pollution record survived filtering: %v", rec)
		}
	}
}

func TestFilterTestPollution_NoRemoval(t *testing.T) {
	good1, _ := json.Marshal(map[string]interface{}{"id": "gt-abc1", "title": "Fix bug"})
	good2, _ := json.Marshal(map[string]interface{}{"id": "gt-def2", "title": "Add feature"})
	input := string(good1) + "\n" + string(good2) + "\n"

	filtered, removed := filterTestPollution([]byte(input))

	if removed != 0 {
		t.Errorf("expected 0 removed, got %d", removed)
	}

	lines := splitNonEmpty(string(filtered))
	if len(lines) != 2 {
		t.Errorf("expected 2 lines, got %d", len(lines))
	}
}

func TestFilterTestPollution_EmptyInput(t *testing.T) {
	filtered, removed := filterTestPollution([]byte(""))
	if removed != 0 {
		t.Errorf("expected 0 removed, got %d", removed)
	}
	if len(filtered) != 0 {
		t.Errorf("expected empty output, got %q", filtered)
	}
}

func TestSplitJSONLLines(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{"empty", "", nil},
		{"single line no trailing newline", `{"a":1}`, []string{`{"a":1}`}},
		{"trailing newline", "{\"a\":1}\n", []string{"{\"a\":1}"}},
		{"blank line is an empty token", "{\"a\":1}\n\n{\"b\":2}\n", []string{"{\"a\":1}", "", "{\"b\":2}"}},
		{"only newline", "\n", []string{""}},
		{"crlf stripped like ScanLines", "{\"a\":1}\r\n", []string{"{\"a\":1}"}},
		{"large line survives verbatim", strings.Repeat("x", 2*1024*1024), []string{strings.Repeat("x", 2 * 1024 * 1024)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitJSONLLines([]byte(tt.input))
			gotStrs := make([]string, len(got))
			for i, g := range got {
				gotStrs[i] = string(g)
			}
			if len(gotStrs) != len(tt.want) {
				t.Fatalf("splitJSONLLines(%q...) = %d lines, want %d", tt.input[:min(len(tt.input), 32)], len(gotStrs), len(tt.want))
			}
			for i := range tt.want {
				if gotStrs[i] != tt.want[i] {
					t.Errorf("line %d: got %q (len %d), want %q (len %d)", i, gotStrs[i][:min(len(gotStrs[i]), 32)], len(gotStrs[i]), tt.want[i][:min(len(tt.want[i]), 32)], len(tt.want[i]))
				}
			}
		})
	}
}

// TestFilterTestPollution_LargeLineNoRecordLoss pins the hq-eokm regression:
// filterTestPollution used a bufio.Scanner with a 1MB token cap and no
// scanner.Err() check, so any JSONL line crossing 1MB killed the scan mid-file
// and SILENTLY dropped the remainder of the export. The ga-10d record (notes
// field 531KB and growing monotonically) is the trigger; any future record
// crossing 1MB would fire the same loss.
func TestFilterTestPollution_LargeLineNoRecordLoss(t *testing.T) {
	// >1MB line — well past the old scanner cap.
	bigRec, err := json.Marshal(map[string]interface{}{
		"id":    "ga-10d",
		"title": "GTM act-of-record",
		"notes": strings.Repeat("x", 1200*1024),
	})
	if err != nil {
		t.Fatalf("marshaling large fixture: %v", err)
	}
	if len(bigRec) <= 1024*1024 {
		t.Fatalf("fixture must exceed the old 1MB scanner cap: %d bytes", len(bigRec))
	}

	goodBefore, _ := json.Marshal(map[string]interface{}{"id": "gt-aaa1", "title": "Before"})
	polluted, _ := json.Marshal(map[string]interface{}{"id": "bd-1", "title": "test thing"})
	goodAfter, _ := json.Marshal(map[string]interface{}{"id": "gt-zzz9", "title": "After"})

	var input []byte
	for _, rec := range [][]byte{goodBefore, bigRec, polluted, goodAfter} {
		input = append(input, rec...)
		input = append(input, '\n')
	}

	filtered, removed := filterTestPollution(input)

	if removed != 1 {
		t.Errorf("expected exactly 1 pollution record removed, got %d", removed)
	}
	lines := splitNonEmpty(string(filtered))
	if len(lines) != 3 {
		t.Fatalf("expected 3 surviving records, got %d (records after the >1MB line silently dropped?)", len(lines))
	}
	if lines[0] != string(goodBefore) {
		t.Errorf("record before the large line not preserved byte-identical:\n got %q\nwant %q", lines[0], string(goodBefore))
	}
	if lines[1] != string(bigRec) {
		t.Errorf("the >1MB record itself not preserved byte-identical (len got %d, want %d)", len(lines[1]), len(bigRec))
	}
	if lines[2] != string(goodAfter) {
		t.Errorf("record AFTER the >1MB line not preserved byte-identical (silent drop regression):\n got %q\nwant %q", lines[2], string(goodAfter))
	}
}

// TestFilterTestPollution_Ga10DScaleByteIdentical covers the hq-eokm acceptance
// criterion: a ga-10d-scale record (>=531,928 bytes — the real
// game/issues.jsonl line 13 shape) survives filtering byte-identical.
func TestFilterTestPollution_Ga10DScaleByteIdentical(t *testing.T) {
	big := ga10DScaleRecord(t)
	good, _ := json.Marshal(map[string]interface{}{"id": "gt-abc1", "title": "Fix bug"})
	polluted, _ := json.Marshal(map[string]interface{}{"id": "bd-99", "title": "test thing"})

	var input []byte
	for _, rec := range [][]byte{good, polluted, big, good} {
		input = append(input, rec...)
		input = append(input, '\n')
	}

	filtered, removed := filterTestPollution(input)
	if removed != 1 {
		t.Errorf("expected exactly 1 pollution record removed, got %d", removed)
	}
	lines := splitNonEmpty(string(filtered))
	if len(lines) != 3 {
		t.Fatalf("expected 3 surviving records, got %d", len(lines))
	}
	if lines[1] != string(big) {
		t.Errorf("ga-10d-scale record not preserved byte-identical (len got %d, want %d)", len(lines[1]), len(big))
	}
	if lines[0] != string(good) || lines[2] != string(good) {
		t.Errorf("surrounding records not preserved byte-identical")
	}
}

// TestVerifyNoPollution_LargeLineFullScan pins the hq-eokm regression for
// verifyNoPollution: the old 1MB-capped scanner stopped at a >1MB line and
// silently skipped verification of the remainder — pollution records after the
// large line went undetected (and unlogged).
func TestVerifyNoPollution_LargeLineFullScan(t *testing.T) {
	gitRepo := t.TempDir()
	dbDir := filepath.Join(gitRepo, "testdb")
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		t.Fatal(err)
	}

	bigRec, err := json.Marshal(map[string]interface{}{
		"id":    "ga-10d",
		"title": "GTM act-of-record",
		"notes": strings.Repeat("x", 1200*1024),
	})
	if err != nil {
		t.Fatalf("marshaling large fixture: %v", err)
	}
	if len(bigRec) <= 1024*1024 {
		t.Fatalf("fixture must exceed the old 1MB scanner cap: %d bytes", len(bigRec))
	}
	polluted1, _ := json.Marshal(map[string]interface{}{"id": "bd-1", "title": "test thing"})
	polluted2, _ := json.Marshal(map[string]interface{}{"id": "gt-xyz3", "title": "Test Issue 42"})
	clean, _ := json.Marshal(map[string]interface{}{"id": "gt-abc1", "title": "Fix bug"})

	var content []byte
	for _, rec := range [][]byte{bigRec, clean, polluted1, polluted2} {
		content = append(content, rec...)
		content = append(content, '\n')
	}
	if err := os.WriteFile(filepath.Join(dbDir, "issues.jsonl"), content, 0644); err != nil {
		t.Fatalf("writing fixture: %v", err)
	}

	d := &Daemon{logger: log.New(io.Discard, "", 0)}
	total := d.verifyNoPollution(gitRepo, []string{"testdb"})
	if total != 2 {
		t.Errorf("expected BOTH pollution records after the >1MB line to be detected, got %d (silent skip regression)", total)
	}
}

func TestSpikeThreshold(t *testing.T) {
	// nil config → default
	if got := spikeThreshold(nil); got != defaultSpikeThreshold {
		t.Errorf("expected %v, got %v", defaultSpikeThreshold, got)
	}

	// nil SpikeThreshold → default
	config := &JsonlGitBackupConfig{}
	if got := spikeThreshold(config); got != defaultSpikeThreshold {
		t.Errorf("expected %v, got %v", defaultSpikeThreshold, got)
	}

	// custom threshold
	threshold := 0.10
	config.SpikeThreshold = &threshold
	if got := spikeThreshold(config); got != 0.10 {
		t.Errorf("expected 0.10, got %v", got)
	}

	// invalid threshold (> 1.0) → default
	invalid := 1.5
	config.SpikeThreshold = &invalid
	if got := spikeThreshold(config); got != defaultSpikeThreshold {
		t.Errorf("expected default for invalid threshold, got %v", got)
	}

	// zero threshold → default
	zero := 0.0
	config.SpikeThreshold = &zero
	if got := spikeThreshold(config); got != defaultSpikeThreshold {
		t.Errorf("expected default for zero threshold, got %v", got)
	}
}

func TestFormatSpikeReport(t *testing.T) {
	spikes := []spikeInfo{
		{DB: "prod_beads", File: "prod_beads/issues.jsonl", Previous: 100, Current: 150, Delta: 0.50},
		{DB: "dev_beads", File: "dev_beads/issues.jsonl", Previous: 200, Current: 50, Delta: 0.75},
	}
	report := formatSpikeReport(spikes)
	if report == "" {
		t.Fatal("expected non-empty report")
	}
	// Verify it mentions both databases.
	if got := report; !contains(got, "prod_beads") || !contains(got, "dev_beads") {
		t.Errorf("report should mention both databases: %s", got)
	}
	if !contains(report, "JUMP") {
		t.Errorf("report should mention JUMP for increase: %s", report)
	}
	if !contains(report, "DROP") {
		t.Errorf("report should mention DROP for decrease: %s", report)
	}
}

func TestVerifyExportCounts_FirstExport(t *testing.T) {
	// Set up a git repo with no prior commits containing our file.
	gitRepo := t.TempDir()
	initGitRepo(t, gitRepo)

	d := &Daemon{logger: log.New(io.Discard, "", 0)}

	counts := map[string]int{"testdb": 100}
	spikes := d.verifyExportCounts(gitRepo, []string{"testdb"}, counts, 0.20)
	if len(spikes) != 0 {
		t.Errorf("expected no spikes on first export, got %v", spikes)
	}
}

func TestVerifyExportCounts_WithinThreshold(t *testing.T) {
	gitRepo := t.TempDir()
	initGitRepo(t, gitRepo)

	// Create a baseline: 100 lines in testdb/issues.jsonl
	dbDir := filepath.Join(gitRepo, "testdb")
	os.MkdirAll(dbDir, 0755)
	writeNLines(t, filepath.Join(dbDir, "issues.jsonl"), 100)
	commitAll(t, gitRepo, "baseline")

	d := &Daemon{logger: log.New(io.Discard, "", 0)}

	// 130 records = 30% increase. With 0.20 threshold and 2x asymmetric
	// multiplier for increases, effective threshold is 0.40, so 30% is fine.
	counts := map[string]int{"testdb": 130}
	spikes := d.verifyExportCounts(gitRepo, []string{"testdb"}, counts, 0.20)
	if len(spikes) != 0 {
		t.Errorf("expected no spikes for 30%% increase (effective threshold 40%%), got %v", spikes)
	}
}

func TestVerifyExportCounts_ExceedsThreshold(t *testing.T) {
	gitRepo := t.TempDir()
	initGitRepo(t, gitRepo)

	// Create baseline: 100 lines
	dbDir := filepath.Join(gitRepo, "testdb")
	os.MkdirAll(dbDir, 0755)
	writeNLines(t, filepath.Join(dbDir, "issues.jsonl"), 100)
	commitAll(t, gitRepo, "baseline")

	d := &Daemon{logger: log.New(io.Discard, "", 0)}

	// 200 records = 100% jump. Even with 2x asymmetric multiplier (effective
	// threshold 0.40), 100% exceeds it.
	counts := map[string]int{"testdb": 200}
	spikes := d.verifyExportCounts(gitRepo, []string{"testdb"}, counts, 0.20)
	if len(spikes) != 1 {
		t.Fatalf("expected 1 spike, got %d", len(spikes))
	}
	if spikes[0].DB != "testdb" {
		t.Errorf("expected spike for testdb, got %s", spikes[0].DB)
	}
	if spikes[0].Previous != 100 || spikes[0].Current != 200 {
		t.Errorf("expected 100→200, got %d→%d", spikes[0].Previous, spikes[0].Current)
	}
}

func TestVerifyExportCounts_Drop(t *testing.T) {
	gitRepo := t.TempDir()
	initGitRepo(t, gitRepo)

	dbDir := filepath.Join(gitRepo, "testdb")
	os.MkdirAll(dbDir, 0755)
	writeNLines(t, filepath.Join(dbDir, "issues.jsonl"), 100)
	commitAll(t, gitRepo, "baseline")

	d := &Daemon{logger: log.New(io.Discard, "", 0)}

	// 60 records = 40% drop. Drops use the base threshold (no 2x multiplier)
	// because losing data is more suspicious than gaining it.
	counts := map[string]int{"testdb": 60}
	spikes := d.verifyExportCounts(gitRepo, []string{"testdb"}, counts, 0.20)
	if len(spikes) != 1 {
		t.Fatalf("expected 1 spike for drop, got %d", len(spikes))
	}
	if spikes[0].Delta < 0.3 {
		t.Errorf("expected delta > 0.3, got %f", spikes[0].Delta)
	}
}

func TestVerifyExportCounts_SmallAbsoluteChangeIgnored(t *testing.T) {
	gitRepo := t.TempDir()
	initGitRepo(t, gitRepo)

	// Small database: 10 records
	dbDir := filepath.Join(gitRepo, "testdb")
	os.MkdirAll(dbDir, 0755)
	writeNLines(t, filepath.Join(dbDir, "issues.jsonl"), 10)
	commitAll(t, gitRepo, "baseline")

	d := &Daemon{logger: log.New(io.Discard, "", 0)}

	// 5 records = 50% drop, but only 5 records absolute change.
	// Below minAbsoluteDelta (20), so should NOT spike.
	counts := map[string]int{"testdb": 5}
	spikes := d.verifyExportCounts(gitRepo, []string{"testdb"}, counts, 0.20)
	if len(spikes) != 0 {
		t.Errorf("expected no spikes for small absolute change (<20 records), got %v", spikes)
	}
}

func TestVerifyExportCounts_AsymmetricThreshold(t *testing.T) {
	gitRepo := t.TempDir()
	initGitRepo(t, gitRepo)

	dbDir := filepath.Join(gitRepo, "testdb")
	os.MkdirAll(dbDir, 0755)
	writeNLines(t, filepath.Join(dbDir, "issues.jsonl"), 100)
	commitAll(t, gitRepo, "baseline")

	d := &Daemon{logger: log.New(io.Discard, "", 0)}

	// 70 records = 30% drop at 0.20 threshold → should spike (drops use base threshold)
	counts := map[string]int{"testdb": 70}
	spikes := d.verifyExportCounts(gitRepo, []string{"testdb"}, counts, 0.20)
	if len(spikes) != 1 {
		t.Fatalf("expected 1 spike for 30%% drop at 20%% threshold, got %d", len(spikes))
	}

	// 130 records = 30% increase at 0.20 threshold → should NOT spike (increases use 2x = 0.40)
	counts = map[string]int{"testdb": 130}
	spikes = d.verifyExportCounts(gitRepo, []string{"testdb"}, counts, 0.20)
	if len(spikes) != 0 {
		t.Errorf("expected no spike for 30%% increase at 40%% effective threshold, got %v", spikes)
	}
}

func TestVerifyExportCounts_SpikeBaselineRecovery(t *testing.T) {
	gitRepo := t.TempDir()
	initGitRepo(t, gitRepo)

	// Create baseline: 1000 lines in testdb/issues.jsonl
	dbDir := filepath.Join(gitRepo, "testdb")
	os.MkdirAll(dbDir, 0755)
	writeNLines(t, filepath.Join(dbDir, "issues.jsonl"), 1000)
	commitAll(t, gitRepo, "baseline")

	d := &Daemon{logger: log.New(io.Discard, "", 0)}

	// First run: 400 records = 60% drop → should spike and save baseline.
	counts := map[string]int{"testdb": 400}
	spikes := d.verifyExportCounts(gitRepo, []string{"testdb"}, counts, 0.50)
	if len(spikes) != 1 {
		t.Fatalf("expected 1 spike on first detection, got %d", len(spikes))
	}

	// Verify spike baseline was saved.
	sb := loadSpikeBaseline(gitRepo)
	if sb == nil {
		t.Fatal("expected spike baseline to be saved after spike detection")
	}
	if sb.Counts["testdb"] != 400 {
		t.Errorf("expected baseline count 400, got %d", sb.Counts["testdb"])
	}

	// Second run: same count (400) → stable vs spike baseline → should NOT spike.
	counts = map[string]int{"testdb": 400}
	spikes = d.verifyExportCounts(gitRepo, []string{"testdb"}, counts, 0.50)
	if len(spikes) != 0 {
		t.Errorf("expected no spikes on second run (stable vs baseline), got %v", spikes)
	}
}

func TestVerifyExportCounts_SpikeBaselineUnstable(t *testing.T) {
	gitRepo := t.TempDir()
	initGitRepo(t, gitRepo)

	dbDir := filepath.Join(gitRepo, "testdb")
	os.MkdirAll(dbDir, 0755)
	writeNLines(t, filepath.Join(dbDir, "issues.jsonl"), 1000)
	commitAll(t, gitRepo, "baseline")

	d := &Daemon{logger: log.New(io.Discard, "", 0)}

	// First run: 400 records = 60% drop → spikes and saves baseline at 400.
	counts := map[string]int{"testdb": 400}
	spikes := d.verifyExportCounts(gitRepo, []string{"testdb"}, counts, 0.50)
	if len(spikes) != 1 {
		t.Fatalf("expected 1 spike, got %d", len(spikes))
	}

	// Second run: 100 records = still a spike vs HEAD, AND unstable vs baseline
	// (400 → 100 = 75% drop, exceeds threshold). Should still spike.
	counts = map[string]int{"testdb": 100}
	spikes = d.verifyExportCounts(gitRepo, []string{"testdb"}, counts, 0.50)
	if len(spikes) != 1 {
		t.Errorf("expected 1 spike for unstable count vs baseline, got %d", len(spikes))
	}
}

// ga10DScaleRecord builds a single JSONL line of at least 531,928 bytes — the
// size of the real game/issues.jsonl line 13 (the ga-10d record whose unbounded
// notes field truncated the spike detector's HEAD count, hq-lpkd).
func ga10DScaleRecord(t *testing.T) []byte {
	t.Helper()
	rec, err := json.Marshal(map[string]interface{}{
		"id":    "ga-10d",
		"title": "GTM act-of-record",
		"notes": strings.Repeat("x", 531928),
	})
	if err != nil {
		t.Fatalf("marshaling ga-10d fixture: %v", err)
	}
	if len(rec) < 531928 {
		t.Fatalf("ga-10d fixture line too small: %d bytes", len(rec))
	}
	return rec
}

// writeLargeLineIssuesFile writes n lines where line idxBig is a ga-10d-scale
// (>531KB) record, mirroring the real game/issues.jsonl shape.
func writeLargeLineIssuesFile(t *testing.T, dir string, n, idxBig int) {
	t.Helper()
	var content []byte
	big := ga10DScaleRecord(t)
	for i := 0; i < n; i++ {
		if i == idxBig {
			content = append(content, big...)
		} else {
			content = append(content, []byte(`{"id":"rec-`+itoa(i)+`","title":"Record `+itoa(i)+`"}`)...)
		}
		content = append(content, '\n')
	}
	if err := os.WriteFile(filepath.Join(dir, "issues.jsonl"), content, 0644); err != nil {
		t.Fatalf("writing fixture: %v", err)
	}
}

func TestPreviousCommitLineCount_LargeLines(t *testing.T) {
	gitRepo := t.TempDir()
	initGitRepo(t, gitRepo)

	dbDir := filepath.Join(gitRepo, "testdb")
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		t.Fatal(err)
	}
	// 160 lines with a >64KB record at line 13 — the exact shape that made the
	// old bufio.Scanner (default 64KB token limit, Err unchecked) return 12
	// instead of 160 and false-halt the export (hq-lpkd).
	writeLargeLineIssuesFile(t, dbDir, 160, 12)
	commitAll(t, gitRepo, "baseline with large record")

	got, err := previousCommitLineCount(gitRepo, "testdb/issues.jsonl")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 160 {
		t.Errorf("expected exact count 160 with >64KB line, got %d (truncation regression)", got)
	}
}

func TestPreviousCommitLineCount_EdgeCases(t *testing.T) {
	gitRepo := t.TempDir()
	initGitRepo(t, gitRepo)

	dbDir := filepath.Join(gitRepo, "testdb")
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Final line without trailing newline still counts as one line.
	if err := os.WriteFile(filepath.Join(dbDir, "issues.jsonl"), []byte("{\"id\":\"a\"}\n{\"id\":\"b\"}"), 0644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, gitRepo, "no trailing newline")
	got, err := previousCommitLineCount(gitRepo, "testdb/issues.jsonl")
	if err != nil || got != 2 {
		t.Errorf("trailing partial line: expected 2, got %d (err %v)", got, err)
	}

	// Empty file → 0 lines (caller treats as first export).
	if err := os.WriteFile(filepath.Join(dbDir, "issues.jsonl"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, gitRepo, "empty file")
	got, err = previousCommitLineCount(gitRepo, "testdb/issues.jsonl")
	if err != nil || got != 0 {
		t.Errorf("empty file: expected 0, got %d (err %v)", got, err)
	}

	// File missing from HEAD → 0, nil (first export, no baseline).
	got, err = previousCommitLineCount(gitRepo, "testdb/missing.jsonl")
	if err != nil || got != 0 {
		t.Errorf("missing file: expected 0, got %d (err %v)", got, err)
	}
}

// TestVerifyExportCounts_NoFalseSpikeLargeLines pins the hq-lpkd regression:
// a legitimate HEAD containing >64KB lines must not trigger the spike detector.
// Before the fix, previousCommitLineCount truncated the HEAD count (12 instead
// of 160), producing a bogus 1233% jump that halted the export and mailed a
// HIGH escalation every ~30min.
func TestVerifyExportCounts_NoFalseSpikeLargeLines(t *testing.T) {
	gitRepo := t.TempDir()
	initGitRepo(t, gitRepo)

	dbDir := filepath.Join(gitRepo, "testdb")
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeLargeLineIssuesFile(t, dbDir, 160, 12)
	commitAll(t, gitRepo, "baseline with large record")

	d := &Daemon{logger: log.New(io.Discard, "", 0)}

	// Current export matches HEAD exactly (160 lines) — zero change.
	counts := map[string]int{"testdb": 160}
	spikes := d.verifyExportCounts(gitRepo, []string{"testdb"}, counts, 0.20)
	if len(spikes) != 0 {
		t.Errorf("expected no spike for unchanged 160-line count with >64KB line, got %v (HEAD count truncated?)", spikes)
	}
}

func TestSpikeBaselineSaveLoadRemove(t *testing.T) {
	dir := t.TempDir()

	// No baseline file → nil.
	if sb := loadSpikeBaseline(dir); sb != nil {
		t.Errorf("expected nil, got %+v", sb)
	}

	// Save and load.
	counts := map[string]int{"db1": 100, "db2": 200}
	if err := saveSpikeBaseline(dir, counts); err != nil {
		t.Fatalf("save failed: %v", err)
	}
	sb := loadSpikeBaseline(dir)
	if sb == nil {
		t.Fatal("expected non-nil after save")
	}
	if sb.Counts["db1"] != 100 || sb.Counts["db2"] != 200 {
		t.Errorf("unexpected counts: %v", sb.Counts)
	}

	// Remove.
	removeSpikeBaseline(dir)
	if sb := loadSpikeBaseline(dir); sb != nil {
		t.Errorf("expected nil after remove, got %+v", sb)
	}
}

func TestCountFileLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.jsonl")

	writeNLines(t, path, 42)

	got, err := countFileLines(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 42 {
		t.Errorf("expected 42 lines, got %d", got)
	}
}

func TestCountFileLines_Empty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "empty.jsonl")
	os.WriteFile(path, []byte(""), 0644)

	got, err := countFileLines(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 0 {
		t.Errorf("expected 0 lines, got %d", got)
	}
}

func TestParseLineCount(t *testing.T) {
	tests := []struct {
		input    string
		expected int
		wantErr  bool
	}{
		{"42", 42, false},
		{"  42 filename.jsonl", 42, false},
		{"  0", 0, false},
		{"", 0, true},
		{"abc", 0, true},
	}
	for _, tt := range tests {
		got, err := parseLineCount(tt.input)
		if (err != nil) != tt.wantErr {
			t.Errorf("parseLineCount(%q): error = %v, wantErr %v", tt.input, err, tt.wantErr)
		}
		if got != tt.expected {
			t.Errorf("parseLineCount(%q) = %d, want %d", tt.input, got, tt.expected)
		}
	}
}

func TestInitGitArchiveRepo(t *testing.T) {
	// Nested missing parents must be created; the repo must be a usable git
	// repository pinned to the main branch (hq-djyx archive-path init).
	gitRepo := filepath.Join(t.TempDir(), "archive", "git")

	if err := initGitArchiveRepo(gitRepo); err != nil {
		t.Fatalf("initGitArchiveRepo: %v", err)
	}

	if _, err := os.Stat(filepath.Join(gitRepo, ".git")); err != nil {
		t.Fatalf(".git not created in %s: %v", gitRepo, err)
	}

	// Unborn HEAD resolves to the initial branch via symbolic-ref.
	out, err := exec.Command("git", "-C", gitRepo, "symbolic-ref", "--short", "HEAD").Output()
	if err != nil {
		t.Fatalf("symbolic-ref in initialized repo: %v", err)
	}
	if branch := strings.TrimSpace(string(out)); branch != "main" {
		t.Errorf("initial branch = %q, want main", branch)
	}
}

func TestIsJsonlBackupDBName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"hq", true},
		{"game", true},
		{"beads", true},
		{"gastown", true},
		{"information_schema", false},
		{"mysql", false},
		{"performance_schema", false},
		{"dolt_cluster", false},
		{"testdb_foo", false},
		{"beads_t123", false},
		{"beads_pt456", false},
		{"doctest_foo", false},
		{"offlinebrew-abc", false},
		{"bad name", false},
		{"bad;name", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isJsonlBackupDBName(tt.name); got != tt.want {
			t.Errorf("isJsonlBackupDBName(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestDiscoverJsonlBackupDatabases_DataDirFallback(t *testing.T) {
	// No dolt server manager configured → fallback to data-dir listing.
	d := &Daemon{logger: log.New(io.Discard, "", 0)}
	dataDir := t.TempDir()

	// Real databases (have .dolt).
	for _, db := range []string{"game", "hq", "beads"} {
		if err := os.MkdirAll(filepath.Join(dataDir, db, ".dolt"), 0755); err != nil {
			t.Fatalf("mkdir %s: %v", db, err)
		}
	}
	// Test-pollution database (must be excluded).
	if err := os.MkdirAll(filepath.Join(dataDir, "testdb_leak", ".dolt"), 0755); err != nil {
		t.Fatalf("mkdir testdb_leak: %v", err)
	}
	// Directory without .dolt (not a real database — must be excluded).
	if err := os.MkdirAll(filepath.Join(dataDir, "notadb"), 0755); err != nil {
		t.Fatalf("mkdir notadb: %v", err)
	}
	// Hidden directory (must be excluded).
	if err := os.MkdirAll(filepath.Join(dataDir, ".hidden", ".dolt"), 0755); err != nil {
		t.Fatalf("mkdir .hidden: %v", err)
	}
	// Stray file (must be excluded).
	if err := os.WriteFile(filepath.Join(dataDir, "config.yaml"), []byte("x"), 0644); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}

	got := d.discoverJsonlBackupDatabases(dataDir)
	want := []string{"beads", "game", "hq"}
	if len(got) != len(want) {
		t.Fatalf("discoverJsonlBackupDatabases = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("discoverJsonlBackupDatabases[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestDiscoverJsonlBackupDatabases_MissingDataDir(t *testing.T) {
	d := &Daemon{logger: log.New(io.Discard, "", 0)}
	got := d.discoverJsonlBackupDatabases(filepath.Join(t.TempDir(), "nonexistent"))
	if len(got) != 0 {
		t.Errorf("discoverJsonlBackupDatabases on missing data dir = %v, want empty", got)
	}
}

// --- helpers ---

func splitNonEmpty(s string) []string {
	var result []string
	for _, line := range splitLines(s) {
		if line != "" {
			result = append(result, line)
		}
	}
	return result
}

func splitLines(s string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsHelper(s, substr))
}

func containsHelper(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	cmds := [][]string{
		{"git", "init"},
		{"git", "config", "user.email", "test@test.com"},
		{"git", "config", "user.name", "Test"},
	}
	for _, args := range cmds {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init failed: %v: %s", err, out)
		}
	}
	// Need at least one commit for HEAD to exist.
	readme := filepath.Join(dir, "README")
	os.WriteFile(readme, []byte("init\n"), 0644)
	commitAll(t, dir, "init")
}

func commitAll(t *testing.T, dir, msg string) {
	t.Helper()
	cmds := [][]string{
		{"git", "add", "-A"},
		{"git", "commit", "-m", msg, "--author=Test <test@test.com>"},
	}
	for _, args := range cmds {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v: %s", args, err, out)
		}
	}
}

func writeNLines(t *testing.T, path string, n int) {
	t.Helper()
	var buf []byte
	for i := 0; i < n; i++ {
		line, _ := json.Marshal(map[string]interface{}{"id": "rec-" + itoa(i), "title": "Record " + itoa(i)})
		buf = append(buf, line...)
		buf = append(buf, '\n')
	}
	if err := os.WriteFile(path, buf, 0644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

func itoa(i int) string {
	return strconv.Itoa(i)
}
