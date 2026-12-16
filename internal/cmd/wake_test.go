package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/beads"
)

// stubBdEnv writes a stub 'bd' executable covering the subcommands the
// wake helpers use (version probe, show, list, create, update, comments)
// and returns the env setup: STUB_BD_LOG (call+body log), STUB_BD_SHOW_JSON
// and STUB_BD_LIST_JSON fixture files. POSIX only.
func stubBdEnv(t *testing.T) (logPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	dir := t.TempDir()
	logPath = filepath.Join(dir, "bd.log")
	showPath := filepath.Join(dir, "show.json")
	listPath := filepath.Join(dir, "list.json")
	if err := os.WriteFile(showPath, []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(listPath, []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"LOG=\"" + logPath + "\"\n" +
		"echo \"CALL: $* [BEADS_DIR=$BEADS_DIR]\" >> \"$LOG\"\n" +
		"cmd=\"\"\n" +
		"for a in \"$@\"; do\n" +
		"  case \"$a\" in -*) ;; *) cmd=\"$a\"; break ;; esac\n" +
		"done\n" +
		"case \"$cmd\" in\n" +
		"  version) echo \"bd version 1.0.5 (stub)\"; exit 0 ;;\n" +
		"  show) cat \"$STUB_BD_SHOW_JSON\"; exit 0 ;;\n" +
		"  list) cat \"$STUB_BD_LIST_JSON\"; exit 0 ;;\n" +
		"  create) echo '{\"id\":\"ga-status-new\",\"title\":\"WAKE: stub\",\"status\":\"open\"}'; exit 0 ;;\n" +
		"  update)\n" +
		"    body=$(cat)\n" +
		"    echo \"UPDATE: $cmd $*\" >> \"$LOG\"\n" +
		"    echo \"UPDATE-BODY: $body\" >> \"$LOG\"\n" +
		"    exit 0 ;;\n" +
		"  comments)\n" +
		"    echo \"COMMENT: $*\" >> \"$LOG\"\n" +
		"    exit 0 ;;\n" +
		"  *) exit 0 ;;\n" +
		"esac\n"
	scriptPath := filepath.Join(dir, "bd")
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("STUB_BD_LOG", logPath)
	t.Setenv("STUB_BD_SHOW_JSON", showPath)
	t.Setenv("STUB_BD_LIST_JSON", listPath)
	return logPath
}

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fixturePath(t *testing.T, name string) string {
	t.Helper()
	// Fixtures live next to the stub log dir; derive from the env the stub set.
	log := os.Getenv("STUB_BD_LOG")
	return filepath.Join(filepath.Dir(log), name)
}

func readLog(t *testing.T, logPath string) string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		return ""
	}
	return string(data)
}

const deadlineRowJSON = `[{"id":"ga-dl-1","title":"deadline work","description":"expected-action-by: 2026-12-17T23:00:00Z\n\nbody","status":"open","assignee":"deacon/dogs/alpha"}]`

const completeContractRowJSON = `[{"id":"ga-dl-2","title":"registered","description":"expected-action-by: 2026-12-17T23:00:00Z\nwake-requested: 2026-12-17T23:00:00Z\nresumer-triple: (agent=deacon, time=2026-12-17T23:00:00Z, mechanism=gt sling re-dispatch)\nstatus-bead: ga-st-1","status":"open","assignee":"deacon/dogs/alpha"}]`

func TestMissingContractParts(t *testing.T) {
	full := &beads.WakeFields{
		WakeRequested:    "x",
		StatusBead:       "y",
		ResumerAgent:     "deacon",
		ResumerTime:      "t",
		ResumerMechanism: "m",
	}
	if got := missingContractParts(full); !strings.Contains(got, "nothing") {
		t.Errorf("full contract: got %q", got)
	}
	empty := &beads.WakeFields{}
	got := missingContractParts(empty)
	for _, want := range []string{"wake-requested", "status-bead", "resumer-triple"} {
		if !strings.Contains(got, want) {
			t.Errorf("empty contract missing %q in %q", want, got)
		}
	}
}

func TestIsSelfAddress(t *testing.T) {
	cands := []string{"deacon/dogs/alpha", "deacon/"}
	if !isSelfAddress("deacon/dogs/alpha", cands) {
		t.Error("exact match should be self")
	}
	if !isSelfAddress("deacon", []string{"deacon/"}) {
		t.Error("trailing-slash variant should be self")
	}
	if isSelfAddress("deacon/dogs/bravo", cands) {
		t.Error("different dog should not be self")
	}
}

func TestCheckStopDeadlineContract_ViolationBlocks(t *testing.T) {
	log := stubBdEnv(t)
	townRoot := t.TempDir()
	writeFixture(t, fixturePath(t, "list.json"), deadlineRowJSON)

	reason := checkStopDeadlineContract(townRoot, "deacon/dogs/alpha")
	if reason == "" {
		t.Fatal("expected a block reason for unregistered deadline-bearing work")
	}
	if !strings.Contains(reason, "ga-dl-1") {
		t.Errorf("reason should name the bead: %q", reason)
	}
	if !strings.Contains(reason, "gt wake") {
		t.Errorf("reason should carry remediation: %q", reason)
	}
	if !strings.Contains(reason, "Completion contract") {
		t.Errorf("reason should cite the contract: %q", reason)
	}
	_ = log
}

func TestCheckStopDeadlineContract_CompleteAllows(t *testing.T) {
	stubBdEnv(t)
	townRoot := t.TempDir()
	writeFixture(t, fixturePath(t, "list.json"), completeContractRowJSON)

	reason := checkStopDeadlineContract(townRoot, "deacon/dogs/alpha")
	if reason != "" {
		t.Fatalf("expected allow, got reason: %q", reason)
	}
}

func TestCheckStopDeadlineContract_NonDeadlineIgnored(t *testing.T) {
	stubBdEnv(t)
	townRoot := t.TempDir()
	writeFixture(t, fixturePath(t, "list.json"),
		`[{"id":"ga-x","title":"ordinary work","description":"no deadline here","status":"open","assignee":"deacon/dogs/alpha"}]`)
	reason := checkStopDeadlineContract(townRoot, "deacon/dogs/alpha")
	if reason != "" {
		t.Fatalf("non-deadline work must never block the turn: %q", reason)
	}
}

func TestCheckStopDeadlineContract_StoreErrorAllows(t *testing.T) {
	stubBdEnv(t)
	townRoot := t.TempDir()
	// Invalid JSON fixture -> parse failure -> best-effort allow.
	writeFixture(t, fixturePath(t, "list.json"), "not json")
	reason := checkStopDeadlineContract(townRoot, "deacon/dogs/alpha")
	if reason != "" {
		t.Fatalf("store errors must not block turns: %q", reason)
	}
}

func TestRegisterKilledTurnResume_RegistersTriple(t *testing.T) {
	log := stubBdEnv(t)
	townRoot := t.TempDir()
	writeFixture(t, fixturePath(t, "list.json"), deadlineRowJSON)

	ids := registerKilledTurnResume(townRoot, "deacon/dogs/alpha", "deacon")
	if len(ids) != 1 || ids[0] != "ga-dl-1" {
		t.Fatalf("expected registration of ga-dl-1, got %v", ids)
	}
	logData := readLog(t, log)
	if !strings.Contains(logData, "update ga-dl-1 --body-file") {
		t.Errorf("expected update call for ga-dl-1:\n%s", logData)
	}
	if !strings.Contains(logData, "resumer-triple: (agent=deacon,") {
		t.Errorf("expected resumer triple in update body:\n%s", logData)
	}
	if !strings.Contains(logData, "mechanism=gt sling re-dispatch") {
		t.Errorf("expected mechanism in update body:\n%s", logData)
	}
	if !strings.Contains(logData, "expected-action-by: 2026-12-17T23:00:00Z") {
		t.Errorf("deadline marker must be preserved:\n%s", logData)
	}
}

func TestRegisterKilledTurnResume_SkipsExternalResumer(t *testing.T) {
	log := stubBdEnv(t)
	townRoot := t.TempDir()
	writeFixture(t, fixturePath(t, "list.json"),
		`[{"id":"ga-dl-3","title":"already covered","description":"expected-action-by: 2026-12-17T23:00:00Z\nresumer-triple: (agent=deacon, time=2026-12-17T23:00:00Z, mechanism=gt sling re-dispatch)","status":"open","assignee":"deacon/dogs/alpha"}]`)

	ids := registerKilledTurnResume(townRoot, "deacon/dogs/alpha", "deacon")
	if len(ids) != 0 {
		t.Fatalf("external resumer already registered, expected no-op, got %v", ids)
	}
	if strings.Contains(readLog(t, log), "UPDATE:") {
		t.Errorf("no update expected:\n%s", readLog(t, log))
	}
}

func TestRegisterKilledTurnResume_ReplacesSelfResumer(t *testing.T) {
	log := stubBdEnv(t)
	townRoot := t.TempDir()
	writeFixture(t, fixturePath(t, "list.json"),
		`[{"id":"ga-dl-4","title":"self-resume","description":"expected-action-by: 2026-12-17T23:00:00Z\nresumer-triple: (agent=deacon/dogs/alpha, time=2026-12-17T23:00:00Z, mechanism=self)","status":"open","assignee":"deacon/dogs/alpha"}]`)

	ids := registerKilledTurnResume(townRoot, "deacon/dogs/alpha", "deacon")
	if len(ids) != 1 {
		t.Fatalf("self-resume must be replaced by external resumer, got %v", ids)
	}
	if !strings.Contains(readLog(t, log), "agent=deacon,") {
		t.Errorf("expected external resumer registered:\n%s", readLog(t, log))
	}
}

func TestCheckStoppedStateDeadlineWork_NamesViolation(t *testing.T) {
	log := stubBdEnv(t)
	townRoot := t.TempDir()
	writeFixture(t, fixturePath(t, "list.json"), deadlineRowJSON)

	violations := checkStoppedStateDeadlineWork(townRoot, "deacon/dogs/alpha")
	if len(violations) != 1 || violations[0] != "ga-dl-1" {
		t.Fatalf("expected violation on ga-dl-1, got %v", violations)
	}
	logData := readLog(t, log)
	if !strings.Contains(logData, "STOPPED-STATE WAKE GAP") {
		t.Errorf("expected violation named on the bead:\n%s", logData)
	}
	if !strings.Contains(logData, "gt wake ga-dl-1") {
		t.Errorf("expected remediation in the bead comment:\n%s", logData)
	}
}

func TestCheckStoppedStateDeadlineWork_CoveredAllows(t *testing.T) {
	log := stubBdEnv(t)
	townRoot := t.TempDir()
	writeFixture(t, fixturePath(t, "list.json"),
		`[{"id":"ga-dl-5","title":"covered","description":"expected-action-by: 2026-12-17T23:00:00Z\nresumer-triple: (agent=deacon, time=2026-12-17T23:00:00Z, mechanism=gt sling re-dispatch)","status":"open","assignee":"deacon/dogs/alpha"}]`)

	violations := checkStoppedStateDeadlineWork(townRoot, "deacon/dogs/alpha")
	if len(violations) != 0 {
		t.Fatalf("external resumer covers the stopped state, got %v", violations)
	}
	if strings.Contains(readLog(t, log), "STOPPED-STATE") {
		t.Errorf("no violation expected:\n%s", readLog(t, log))
	}
}

func TestCreateWakeStatusBead_CarriesCrossRowReference(t *testing.T) {
	log := stubBdEnv(t)
	townRoot := t.TempDir()
	b := beads.New(townRoot)
	item := &beads.Issue{ID: "ga-dl-9", Title: "deadline work"}
	fields := &beads.WakeFields{
		ResumerAgent:     "deacon",
		ResumerTime:      "2026-12-17T23:00:00Z",
		ResumerMechanism: "gt sling re-dispatch",
	}
	created, err := createWakeStatusBead(townRoot, b, item, fields, "turn ended mid-plan")
	if err != nil {
		t.Fatalf("createWakeStatusBead: %v", err)
	}
	if created == nil || created.ID != "ga-status-new" {
		t.Fatalf("unexpected created bead: %+v", created)
	}
	logData := readLog(t, log)
	if !strings.Contains(logData, "wake-for: ga-dl-9") {
		t.Errorf("status bead must carry the cross-row wake reference:\n%s", logData)
	}
	if !strings.Contains(logData, "resumer-triple: (agent=deacon, time=2026-12-17T23:00:00Z, mechanism=gt sling re-dispatch)") {
		t.Errorf("status bead must carry the triple:\n%s", logData)
	}
	if !strings.Contains(logData, "--assignee=deacon") {
		t.Errorf("status bead assignee must be the resumer:\n%s", logData)
	}
}
func TestRoutedBeadsDirs_Enumerates(t *testing.T) {
	townRoot := t.TempDir()
	if got := beads.RoutedBeadsDirs(""); got != nil {
		t.Errorf("empty townRoot should yield nil, got %v", got)
	}
	// No routes file: town store only.
	townBeads := filepath.Join(townRoot, ".beads")
	if err := os.MkdirAll(townBeads, 0o755); err != nil {
		t.Fatal(err)
	}
	got := beads.RoutedBeadsDirs(townRoot)
	if len(got) != 1 || got[0] != townBeads {
		t.Fatalf("expected [town], got %v", got)
	}
	// Routes: one existing rig store, one missing, one duplicate-of-town.
	rigA := filepath.Join(townRoot, "riga")
	if err := os.MkdirAll(filepath.Join(rigA, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	routes := "{\"prefix\":\"hq-\",\"path\":\".\"}\n" +
		"{\"prefix\":\"ra-\",\"path\":\"riga\"}\n" +
		"{\"prefix\":\"rx-\",\"path\":\"rigx\"}\n"
	if err := os.WriteFile(filepath.Join(townBeads, "routes.jsonl"), []byte(routes), 0o644); err != nil {
		t.Fatal(err)
	}
	got = beads.RoutedBeadsDirs(townRoot)
	if len(got) != 2 {
		t.Fatalf("expected [town, riga] (rigx missing), got %v", got)
	}
	if got[0] != townBeads || got[1] != filepath.Join(rigA, ".beads") {
		t.Fatalf("unexpected order/content: %v", got)
	}
}

func TestListDeadlineBearingAllStores_DedupesAcrossStores(t *testing.T) {
	stubBdEnv(t)
	townRoot := t.TempDir()
	townBeads := filepath.Join(townRoot, ".beads")
	rigBeads := filepath.Join(townRoot, "gamerig", ".beads")
	if err := os.MkdirAll(townBeads, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rigBeads, 0o755); err != nil {
		t.Fatal(err)
	}
	routes := "{\"prefix\":\"ga-\",\"path\":\"gamerig\"}\n"
	if err := os.WriteFile(filepath.Join(townBeads, "routes.jsonl"), []byte(routes), 0o644); err != nil {
		t.Fatal(err)
	}
	// The stub returns the same fixture for every store query; the census
	// must dedupe rows by ID across stores.
	writeFixture(t, fixturePath(t, "list.json"), deadlineRowJSON)

	rows, err := beads.ListDeadlineBearingByAssigneeAllStores(townRoot, "deacon/dogs/alpha")
	if err != nil {
		t.Fatalf("all-stores census: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != "ga-dl-1" {
		t.Fatalf("expected exactly one deduped row, got %d: %+v", len(rows), rows)
	}
}

func TestCreateWakeStatusBead_CreatesInItemStore(t *testing.T) {
	log := stubBdEnv(t)
	townRoot := t.TempDir()
	townBeads := filepath.Join(townRoot, ".beads")
	rigBeads := filepath.Join(townRoot, "gamerig", ".beads")
	if err := os.MkdirAll(townBeads, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rigBeads, 0o755); err != nil {
		t.Fatal(err)
	}
	routes := "{\"prefix\":\"ga-\",\"path\":\"gamerig\"}\n"
	if err := os.WriteFile(filepath.Join(townBeads, "routes.jsonl"), []byte(routes), 0o644); err != nil {
		t.Fatal(err)
	}

	b := beads.New(townRoot)
	item := &beads.Issue{ID: "ga-dl-9", Title: "deadline work"}
	fields := &beads.WakeFields{
		ResumerAgent:     "deacon",
		ResumerTime:      "2026-12-17T23:00:00Z",
		ResumerMechanism: "gt sling re-dispatch",
	}
	created, err := createWakeStatusBead(townRoot, b, item, fields, "")
	if err != nil {
		t.Fatalf("createWakeStatusBead: %v", err)
	}
	if created == nil {
		t.Fatal("nil created bead")
	}
	// The status bead must be created in the ITEM's store (gamerig), not the
	// town store — the per-rig wake-gap audit cannot see cross-store rows.
	// (The [BEADS_DIR=...] marker trails the whole call line, which spans
	// multiple lines because the description contains newlines.)
	logData := readLog(t, log)
	foundCreateInItemStore := false
	for _, chunk := range strings.Split(logData, "CALL: ") {
		if strings.Contains(chunk, "create --json") &&
			strings.Contains(chunk, "BEADS_DIR="+rigBeads+"]") {
			foundCreateInItemStore = true
			break
		}
	}
	if !foundCreateInItemStore {
		t.Errorf("status bead not created in item store %s:\n%s", rigBeads, logData)
	}
}
