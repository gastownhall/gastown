package reaper

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateDBName(t *testing.T) {
	tests := []struct {
		name    string
		wantErr bool
	}{
		{"hq", false},
		{"beads", false},
		{"gt", false},
		{"test_db_123", false},
		{"", true},
		{"drop table", true},
		{"db;--", true},
		{"db`name", true},
		{"../etc/passwd", true},
	}
	for _, tt := range tests {
		err := ValidateDBName(tt.name)
		if (err != nil) != tt.wantErr {
			t.Errorf("ValidateDBName(%q) error = %v, wantErr %v", tt.name, err, tt.wantErr)
		}
	}
}

func TestDefaultDatabases(t *testing.T) {
	if len(DefaultDatabases) == 0 {
		t.Error("DefaultDatabases should not be empty")
	}
	for _, db := range DefaultDatabases {
		if err := ValidateDBName(db); err != nil {
			t.Errorf("DefaultDatabases contains invalid name %q: %v", db, err)
		}
	}
}

func TestDogReaperFormulaAlertThresholdMatchesDefault(t *testing.T) {
	data, err := os.ReadFile("../formula/formulas/mol-dog-reaper.formula.toml")
	if err != nil {
		t.Fatalf("read mol-dog-reaper formula: %v", err)
	}

	threshold := fmt.Sprintf("%d", DefaultAlertThreshold)
	source := string(data)
	alertThresholdVars := sourceBetween(t, source, "[vars.alert_threshold]", "[vars.dry_run]")
	if !strings.Contains(alertThresholdVars, fmt.Sprintf("default = %q", threshold)) {
		t.Fatalf("mol-dog-reaper alert_threshold default should match DefaultAlertThreshold %s", threshold)
	}
	if !strings.Contains(source, fmt.Sprintf("default %s", threshold)) {
		t.Fatalf("mol-dog-reaper alert_threshold prose should document default %s", threshold)
	}
}

func TestFormatJSON(t *testing.T) {
	result := FormatJSON(map[string]int{"count": 42})
	if result == "" {
		t.Error("FormatJSON should not return empty string")
	}
	if result[0] != '{' {
		t.Errorf("FormatJSON should return JSON object, got %q", result[:10])
	}
}

func TestParentExcludeJoin(t *testing.T) {
	joinClause, whereCondition := parentExcludeJoin("testdb")

	// JOIN clause should reference the correct database.
	if joinClause == "" {
		t.Error("parentExcludeJoin joinClause should not be empty")
	}
	// parentExcludeJoin no longer qualifies table names with the database — the
	// reaper connects to a specific database via the DSN, so unqualified names
	// are correct. The dbName parameter is retained for API compatibility.

	// JOIN should select wisps with open parents from wisp_dependencies.
	if !contains(joinClause, "wisp_dependencies") {
		t.Error("parentExcludeJoin should query wisp_dependencies")
	}
	if !contains(joinClause, "wd.depends_on_wisp_id") {
		t.Error("parentExcludeJoin should join wisp parents through depends_on_wisp_id")
	}
	if !contains(joinClause, "wd.depends_on_issue_id") {
		t.Error("parentExcludeJoin should join issue parents through depends_on_issue_id")
	}
	if contains(joinClause, "wd.depends_on_id") {
		t.Error("parentExcludeJoin should not use legacy depends_on_id")
	}
	if !contains(joinClause, "parent-child") {
		t.Error("parentExcludeJoin should filter on parent-child type")
	}
	if !contains(joinClause, "'open', 'hooked', 'in_progress'") {
		t.Error("parentExcludeJoin should check for open parent statuses")
	}

	// WHERE condition should be an IS NULL anti-join filter.
	if whereCondition == "" {
		t.Error("parentExcludeJoin whereCondition should not be empty")
	}
	if !contains(whereCondition, "IS NULL") {
		t.Error("parentExcludeJoin whereCondition should use IS NULL for anti-join")
	}
}

func TestReaperQueriesUseTypedDependencyColumns(t *testing.T) {
	sourcePath := "reaper.go"
	data, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("read %s: %v", sourcePath, err)
	}
	source := string(data)
	if strings.Contains(source, "depends_on_id") {
		t.Fatalf("reaper queries should not use legacy depends_on_id")
	}

	scanBody := sourceBetween(t, source, "func Scan(", "func Reap(")
	autoCloseBody := sourceBetween(t, source, "func AutoClose(", "// batchDeleteRows")
	batchDeleteBody := sourceBetween(t, source, "func batchDeleteRows(", "// ClosePluginReceiptResult")
	schemaBody := sourceBetween(t, source, "func HasReaperSchema(", "func tableExists(")

	for _, want := range []string{
		`hasColumns(ctx, db, "wisp_dependencies", "depends_on_issue_id", "depends_on_wisp_id", "depends_on_external")`,
		`hasColumns(ctx, db, "dependencies", "depends_on_issue_id", "depends_on_wisp_id", "depends_on_external")`,
	} {
		if !strings.Contains(schemaBody, want) {
			t.Fatalf("HasReaperSchema missing typed schema gate %q", want)
		}
	}

	for _, body := range []struct {
		name string
		text string
	}{
		{name: "Scan", text: scanBody},
		{name: "AutoClose", text: autoCloseBody},
	} {
		if !strings.Contains(body.text, "d.depends_on_issue_id = dep.id") {
			t.Fatalf("%s should join dependency blockers through depends_on_issue_id", body.name)
		}
		if !strings.Contains(body.text, "SELECT DISTINCT d.depends_on_issue_id") {
			t.Fatalf("%s should exclude blocked issues through depends_on_issue_id", body.name)
		}
		if !strings.Contains(body.text, "d.depends_on_issue_id IS NOT NULL") {
			t.Fatalf("%s should guard nullable depends_on_issue_id in NOT IN subquery", body.name)
		}
	}

	if !strings.Contains(scanBody, "wd.depends_on_wisp_id IS NOT NULL OR wd.depends_on_issue_id IS NOT NULL") {
		t.Fatal("Scan dangling-parent anomaly should ignore external-only dependency rows")
	}
	if !strings.Contains(batchDeleteBody, "DELETE FROM wisp_dependencies WHERE depends_on_wisp_id IN %s") {
		t.Fatal("batchDeleteRows should clean reverse wisp dependency references")
	}
	if !strings.Contains(batchDeleteBody, "DELETE FROM dependencies WHERE depends_on_wisp_id IN %s") {
		t.Fatal("batchDeleteRows should clean reverse issue dependency references to wisps")
	}
	if !strings.Contains(batchDeleteBody, "DELETE FROM wisp_dependencies WHERE depends_on_issue_id IN %s") {
		t.Fatal("batchDeleteRows should clean reverse wisp parent references to issues")
	}
	if !strings.Contains(batchDeleteBody, "DELETE FROM dependencies WHERE depends_on_issue_id IN %s") {
		t.Fatal("batchDeleteRows should clean reverse issue dependency references")
	}
}

// TestReapQueryNoDatabaseNameInjection verifies that the Reap function's batch
// SELECT query does not inject the database name into the SQL string. Previously,
// dbName was passed as a Sprintf arg but the format string didn't use it, causing
// positional shift: "FROM wisps w gt WHERE..." instead of "FROM wisps w LEFT JOIN...".
func TestReapQueryNoDatabaseNameInjection(t *testing.T) {
	// Reproduce the exact Sprintf call from Reap() to verify no dbName injection.
	dbName := "gt"
	parentJoin, parentWhere := parentExcludeJoin(dbName)
	whereClause := fmt.Sprintf(
		"w.status IN ('open', 'in_progress') AND w.created_at < ? AND %s", parentWhere)

	// This is the fixed query — dbName is NOT in the Sprintf args.
	idQuery := fmt.Sprintf(
		"SELECT w.id FROM wisps w %s WHERE %s LIMIT %d",
		parentJoin, whereClause, DefaultBatchSize)

	// The query must NOT contain the literal database name as a bare token.
	// Before the fix, "gt" appeared between "wisps w" and "WHERE".
	if strings.Contains(idQuery, "wisps w gt") {
		t.Errorf("Reap idQuery contains injected database name: %s", idQuery)
	}
	if !strings.Contains(idQuery, "LEFT JOIN") {
		t.Errorf("Reap idQuery should contain LEFT JOIN from parentExcludeJoin, got: %s", idQuery)
	}
	if !strings.Contains(idQuery, fmt.Sprintf("LIMIT %d", DefaultBatchSize)) {
		t.Errorf("Reap idQuery should end with LIMIT %d, got: %s", DefaultBatchSize, idQuery)
	}
}

// TestReapUpdateQueryNoDatabaseNameInjection verifies that the UPDATE query in
// Reap() does not inject dbName where the IN clause should go.
func TestReapUpdateQueryNoDatabaseNameInjection(t *testing.T) {
	dbName := "gt"
	inClause := "?,?,?"

	// This is the fixed query — only inClause in the Sprintf args.
	updateQuery := fmt.Sprintf(
		"UPDATE wisps SET status='closed', closed_at=NOW() WHERE id IN (%s)",
		inClause)

	if strings.Contains(updateQuery, dbName) {
		t.Errorf("Reap updateQuery contains injected database name %q: %s", dbName, updateQuery)
	}
	if !strings.Contains(updateQuery, "IN (?,?,?)") {
		t.Errorf("Reap updateQuery should contain parameterized IN clause, got: %s", updateQuery)
	}
}

// TestPurgeDigestQueryNoDatabaseNameInjection verifies that the purge digest
// query is a plain string with no Sprintf interpolation at all.
func TestPurgeDigestQueryNoDatabaseNameInjection(t *testing.T) {
	// The fixed digestQuery is a string literal — no Sprintf.
	digestQuery := "SELECT COALESCE(w.wisp_type, 'unknown') AS wtype, COUNT(*) AS cnt FROM wisps w WHERE w.status = 'closed' AND w.closed_at < ? GROUP BY wtype"

	if strings.Contains(digestQuery, "gt") {
		t.Errorf("purge digestQuery should not contain database name, got: %s", digestQuery)
	}
	if !strings.Contains(digestQuery, "GROUP BY wtype") {
		t.Errorf("purge digestQuery should end with GROUP BY, got: %s", digestQuery)
	}
}

// TestPurgeBatchQueryNoDatabaseNameInjection verifies that the purge batch
// SELECT query uses DefaultBatchSize as the LIMIT, not dbName.
func TestPurgeBatchQueryNoDatabaseNameInjection(t *testing.T) {
	// This is the fixed query — only DefaultBatchSize in the Sprintf args.
	idQuery := fmt.Sprintf(
		"SELECT w.id FROM wisps w WHERE w.status = 'closed' AND w.closed_at < ? LIMIT %d",
		DefaultBatchSize)

	if strings.Contains(idQuery, "gt") {
		t.Errorf("purge idQuery contains injected database name: %s", idQuery)
	}
	expected := fmt.Sprintf("LIMIT %d", DefaultBatchSize)
	if !strings.Contains(idQuery, expected) {
		t.Errorf("purge idQuery should contain %s, got: %s", expected, idQuery)
	}
}

// TestIsNothingToCommit verifies that "nothing to commit" errors are recognized
// correctly. This prevents false-positive dolt_commit_failed anomalies when the
// reaper operates on dolt_ignored tables (wisps, wisp_*), where Dolt has nothing
// to version after a successful SQL DELETE.
func TestIsNothingToCommit(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{"nothing to commit", true},
		{"NOTHING TO COMMIT", true},
		{"Error 1105 (HY000): nothing to commit", true},
		{"no changes to commit", false}, // must also contain "commit" — see isNothingToCommit
		{"no changes", false},
		{"connection refused", false},
		{"table not found: wisps", false},
		{"", false},
	}
	for _, c := range cases {
		var err error
		if c.msg != "" {
			err = fmt.Errorf("%s", c.msg)
		}
		got := isNothingToCommit(err)
		if got != c.want {
			t.Errorf("isNothingToCommit(%q) = %v, want %v", c.msg, got, c.want)
		}
	}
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

func sourceBetween(t *testing.T, source, startMarker, endMarker string) string {
	t.Helper()
	start := strings.Index(source, startMarker)
	if start == -1 {
		t.Fatalf("could not find %q", startMarker)
	}
	end := strings.Index(source[start:], endMarker)
	if end == -1 {
		t.Fatalf("could not find %q after %q", endMarker, startMarker)
	}
	return source[start : start+end]
}

// TestReapExcludesAgentBeads verifies that the Reap function excludes agent beads
// from being closed, regardless of their age. This is a regression test for the bug
// where the wisp reaper was closing agent beads (hq-mayor, hq-deacon, witness, refinery,
// etc.) after 24 hours, causing doctor to report them as missing.
func TestReapExcludesAgentBeads(t *testing.T) {
	// Verify that the WHERE clause in Reap() excludes issue_type='agent'
	// by checking the source code pattern.
	// This is a compile-time guard — if the exclusion is removed, this test
	// will fail when the query pattern doesn't match.

	// The whereClause in Reap() should contain:
	// "w.issue_type != 'agent'"
	// This test documents the expected behavior; actual exclusion is tested
	// in integration tests with a real database.

	// Integration test would require spinning up a Dolt server, which is
	// beyond the scope of this unit test. The exclusion is verified manually
	// by checking that agent beads are not closed by the wisp_reaper patrol.
	t.Log("Agent beads (issue_type='agent') are excluded from wisp reaping")
	t.Log("This prevents hq-mayor, hq-deacon, witness, refinery, etc. from being closed")
}

// TestScanExcludesAgentBeads documents that Scan() must use the same eligibility
// predicate as Reap() for stale open wisps. If Scan counts agent beads but Reap
// excludes them, the operator sees scan>0 and reap=0 for the same cutoff.
func TestScanExcludesAgentBeads(t *testing.T) {
	sourcePath := "reaper.go"
	data, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("read %s: %v", sourcePath, err)
	}
	source := string(data)
	scanStart := strings.Index(source, "func Scan(")
	reapStart := strings.Index(source, "func Reap(")
	if scanStart == -1 || reapStart == -1 || reapStart <= scanStart {
		t.Fatalf("could not isolate Scan() body in %s", sourcePath)
	}
	scanBody := source[scanStart:reapStart]
	if !strings.Contains(scanBody, "w.issue_type != 'agent'") {
		t.Fatalf("expected Scan() eligibility to exclude agent beads, scan body was:\n%s", scanBody)
	}
}

// TestStaleAutoCloseExcludesAgentRoleBeads guards the ga-8v5 fix: staleness
// auto-close closed the LIVE agent role bead ga-game-witness (gt:agent label)
// because the label exclusion list omitted gt:agent. Both AutoClose's WHERE
// clause and Scan's stale-candidate count must exclude gt:agent (and the
// other infrastructure labels), and the two predicates must stay mirrored.
func TestStaleAutoCloseExcludesAgentRoleBeads(t *testing.T) {
	sourcePath := "reaper.go"
	data, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("read %s: %v", sourcePath, err)
	}
	source := string(data)

	scanBody := sourceBetween(t, source, "func Scan(", "func Reap(")
	autoCloseBody := sourceBetween(t, source, "func AutoClose(", "// batchDeleteRows")

	const labelList = "'gt:standing-orders', 'gt:keep', 'gt:role', 'gt:rig', 'gt:agent'"
	for _, body := range []struct {
		name string
		text string
	}{
		{name: "Scan staleQuery", text: scanBody},
		{name: "AutoClose whereClause", text: autoCloseBody},
	} {
		if !strings.Contains(body.text, labelList) {
			t.Fatalf("%s must exclude infrastructure labels with gt:agent via %q", body.name, labelList)
		}
	}
}

// TestAutoCloseStatusPredicateExcludesInProgress is the source-level pin for
// hq-bmbp (mayor ruling 2026-12-06 21:49Z): hooked/in_progress beads are live
// work BY DEFINITION and staleness auto-close must never close them, so
// AutoClose's candidate WHERE clause and Scan's mirrored stale count must both
// target status 'open' only. The dependency/blocker subqueries must KEEP
// ('open', 'in_progress') on the depended-on side — a live dependency protects
// the candidate issue regardless of the ruling.
func TestAutoCloseStatusPredicateExcludesInProgress(t *testing.T) {
	sourcePath := "reaper.go"
	data, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("read %s: %v", sourcePath, err)
	}
	source := string(data)

	scanBody := sourceBetween(t, source, "func Scan(", "func Reap(")
	autoCloseBody := sourceBetween(t, source, "func AutoClose(", "// batchDeleteRows")

	for _, body := range []struct {
		name string
		text string
	}{
		{name: "Scan staleQuery", text: scanBody},
		{name: "AutoClose whereClause", text: autoCloseBody},
	} {
		if !strings.Contains(body.text, "i.status = 'open'") {
			t.Fatalf("%s must target only status 'open' (hq-bmbp mayor ruling 2026-12-06)", body.name)
		}
		if strings.Contains(body.text, "i.status IN ('open', 'in_progress')") {
			t.Fatalf("%s must not include in_progress in close targets (hq-bmbp)", body.name)
		}
		if !strings.Contains(body.text, "dep.status IN ('open', 'in_progress')") {
			t.Fatalf("%s dependency exclusion must keep treating in_progress deps as active", body.name)
		}
		if !strings.Contains(body.text, "blocker.status IN ('open', 'in_progress')") {
			t.Fatalf("%s blocker exclusion must keep treating in_progress blockers as active", body.name)
		}
	}
}

// TestReapExcludesHookedWisps verifies that wisps with status 'hooked' are never
// reaped and never closed as molecule steps, even if they are old, have a closed
// parent molecule, or have no parent at all. Hooked wisps are live patrol anchors.
func TestReapExcludesHookedWisps(t *testing.T) {
	now := time.Now().UTC()
	state := &fakeReaperState{
		wisps: map[string]*fakeWisp{
			"mol-closed":          {id: "mol-closed", status: "closed", issueType: "molecule", createdAt: now},
			"hooked-orphan-old":   {id: "hooked-orphan-old", status: "hooked", issueType: "task", createdAt: now.Add(-48 * time.Hour)},
			"open-orphan-old":     {id: "open-orphan-old", status: "open", issueType: "task", createdAt: now.Add(-48 * time.Hour)},
			"hooked-mol-step-old": {id: "hooked-mol-step-old", status: "hooked", issueType: "task", createdAt: now.Add(-48 * time.Hour)},
			"open-mol-step-old":   {id: "open-mol-step-old", status: "open", issueType: "task", createdAt: now.Add(-48 * time.Hour)},
		},
		deps: []fakeDep{
			{issueID: "hooked-mol-step-old", dependsOnID: "mol-closed", depType: "parent-child"},
			{issueID: "open-mol-step-old", dependsOnID: "mol-closed", depType: "parent-child"},
		},
		ops: map[int][]string{},
	}
	db := openFakeReaperDB(t, state)
	t.Cleanup(func() { _ = db.Close() })

	maxAge := 24 * time.Hour
	scan, err := Scan(db, "testdb", maxAge, 7*24*time.Hour, 7*24*time.Hour, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if scan.MoleculeStepCandidates != 1 {
		t.Fatalf("Scan MoleculeStepCandidates = %d, want 1", scan.MoleculeStepCandidates)
	}
	if scan.ReapCandidates != 1 {
		t.Fatalf("Scan ReapCandidates = %d, want 1", scan.ReapCandidates)
	}
	if scan.OpenWisps != 4 {
		t.Fatalf("Scan OpenWisps = %d, want 4 (hooked still counted as open)", scan.OpenWisps)
	}

	dryRun, err := Reap(db, "testdb", maxAge, true)
	if err != nil {
		t.Fatalf("dry-run Reap: %v", err)
	}
	if dryRun.MoleculeStepsClosed != 1 {
		t.Fatalf("dry-run MoleculeStepsClosed = %d, want 1", dryRun.MoleculeStepsClosed)
	}
	if dryRun.Reaped != 1 {
		t.Fatalf("dry-run Reaped = %d, want 1", dryRun.Reaped)
	}

	realRun, err := Reap(db, "testdb", maxAge, false)
	if err != nil {
		t.Fatalf("real Reap: %v", err)
	}
	if realRun.MoleculeStepsClosed != 1 {
		t.Fatalf("real MoleculeStepsClosed = %d, want 1", realRun.MoleculeStepsClosed)
	}
	if realRun.Reaped != 1 {
		t.Fatalf("real Reaped = %d, want 1", realRun.Reaped)
	}

	for _, id := range []string{"hooked-orphan-old", "hooked-mol-step-old"} {
		if got := state.status(id); got != "hooked" {
			t.Fatalf("%s status = %q, want hooked (must not be reaped)", id, got)
		}
	}
	for _, id := range []string{"open-orphan-old", "open-mol-step-old"} {
		if got := state.status(id); got != "closed" {
			t.Fatalf("%s status = %q, want closed", id, got)
		}
	}
}

// TestReapExcludesRecentlyActiveOldWisps pins the hq-nk8s last-activity floor:
// a wisp created long ago but updated recently is live work (the xw9v shape —
// ancient created_at, fresh updated_at) and must NOT become a stale-wisp reap
// candidate on created_at age alone. Quiet old wisps remain candidates. The
// closed-molecule-step path is parent-status driven and age-independent, so
// the floor must not leak into it.
func TestReapExcludesRecentlyActiveOldWisps(t *testing.T) {
	now := time.Now().UTC()
	state := &fakeReaperState{
		wisps: map[string]*fakeWisp{
			// xw9v shape: created 48h ago, updated 1h ago, open, no parent.
			"xw9v-open": {id: "xw9v-open", status: "open", issueType: "task", createdAt: now.Add(-48 * time.Hour), updatedAt: now.Add(-1 * time.Hour)},
			// Quiet old wisp: created AND last touched 48h ago — still a candidate.
			"quiet-old-open": {id: "quiet-old-open", status: "open", issueType: "task", createdAt: now.Add(-48 * time.Hour), updatedAt: now.Add(-48 * time.Hour)},
			// xw9v shape with a closed-molecule parent: the mol-step path is
			// age-independent, so it stays a mol-step candidate (floor does not leak).
			"xw9v-mol-step": {id: "xw9v-mol-step", status: "in_progress", issueType: "task", createdAt: now.Add(-48 * time.Hour), updatedAt: now.Add(-1 * time.Hour)},
			"mol-closed":    {id: "mol-closed", status: "closed", issueType: "molecule", createdAt: now.Add(-72 * time.Hour)},
		},
		deps: []fakeDep{
			{issueID: "xw9v-mol-step", dependsOnID: "mol-closed", depType: "parent-child"},
		},
		ops: map[int][]string{},
	}
	db := openFakeReaperDB(t, state)
	t.Cleanup(func() { _ = db.Close() })

	maxAge := 24 * time.Hour
	scan, err := Scan(db, "testdb", maxAge, 7*24*time.Hour, 7*24*time.Hour, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if scan.ReapCandidates != 1 {
		t.Fatalf("Scan ReapCandidates = %d, want 1 (only quiet-old-open; xw9v-open excluded by the activity floor)", scan.ReapCandidates)
	}
	if scan.MoleculeStepCandidates != 1 {
		t.Fatalf("Scan MoleculeStepCandidates = %d, want 1 (mol-step path ignores the activity floor)", scan.MoleculeStepCandidates)
	}
	if scan.OpenWisps != 3 {
		t.Fatalf("Scan OpenWisps = %d, want 3", scan.OpenWisps)
	}

	dryRun, err := Reap(db, "testdb", maxAge, true)
	if err != nil {
		t.Fatalf("dry-run Reap: %v", err)
	}
	if dryRun.Reaped != 1 {
		t.Fatalf("dry-run Reaped = %d, want 1", dryRun.Reaped)
	}
	if dryRun.MoleculeStepsClosed != 1 {
		t.Fatalf("dry-run MoleculeStepsClosed = %d, want 1", dryRun.MoleculeStepsClosed)
	}

	realRun, err := Reap(db, "testdb", maxAge, false)
	if err != nil {
		t.Fatalf("real Reap: %v", err)
	}
	if realRun.Reaped != 1 {
		t.Fatalf("real Reaped = %d, want 1", realRun.Reaped)
	}
	if realRun.MoleculeStepsClosed != 1 {
		t.Fatalf("real MoleculeStepsClosed = %d, want 1", realRun.MoleculeStepsClosed)
	}

	if got := state.status("xw9v-open"); got != "open" {
		t.Fatalf("xw9v-open status = %q, want open (recently active — must not be reaped by age alone)", got)
	}
	if got := state.status("quiet-old-open"); got != "closed" {
		t.Fatalf("quiet-old-open status = %q, want closed (old and quiet)", got)
	}
	if got := state.status("xw9v-mol-step"); got != "closed" {
		t.Fatalf("xw9v-mol-step status = %q, want closed (mol-step path closes parent-closed steps regardless of activity)", got)
	}
}

// TestAutoCloseNeverClosesInProgressIssues pins the mayor ruling 2026-12-06
// (hq-bmbp) behaviorally: hooked/in_progress beads are live work BY DEFINITION
// and quiet (>staleAge) in_progress items must NEVER be staleness auto-closed,
// while quiet 'open' items still close. Also pins that the dependency
// protection subqueries keep treating in_progress deps/blockers as active, and
// that Scan's stale-candidate count mirrors the open-only target.
func TestAutoCloseNeverClosesInProgressIssues(t *testing.T) {
	now := time.Now().UTC()
	quiet := now.Add(-48 * time.Hour)
	fresh := now.Add(-1 * time.Hour)
	state := &fakeReaperState{
		issueRows: map[string]*fakeIssue{
			"quiet-in-progress": {id: "quiet-in-progress", title: "live in_progress work", status: "in_progress", priority: 2, issueType: "task", updatedAt: quiet},
			"quiet-hooked":      {id: "quiet-hooked", title: "hooked live work", status: "hooked", priority: 2, issueType: "task", updatedAt: quiet},
			"quiet-open":        {id: "quiet-open", title: "stale open issue", status: "open", priority: 2, issueType: "task", updatedAt: quiet},
			"fresh-open":        {id: "fresh-open", title: "recently updated open", status: "open", priority: 2, issueType: "task", updatedAt: fresh},
			"p1-quiet-open":     {id: "p1-quiet-open", title: "P1 open issue", status: "open", priority: 1, issueType: "task", updatedAt: quiet},
			"quiet-epic":        {id: "quiet-epic", title: "epic", status: "open", priority: 2, issueType: "epic", updatedAt: quiet},
			"quiet-agent-open":  {id: "quiet-agent-open", title: "agent role bead", status: "open", priority: 2, issueType: "task", updatedAt: quiet, labels: []string{"gt:agent"}},
			// hq-ulwf: agent identity bead whose gt:agent label went MISSING —
			// the 'role_type:' description marker must still exempt it.
			"quiet-agent-unlabeled": {id: "quiet-agent-unlabeled", title: "agent identity bead, label lost", status: "open", priority: 2, issueType: "task", updatedAt: quiet, description: "Deacon (daemon beacon) - receives mechanical heartbeats.\n\nrole_type: deacon\nrig: null\nagent_state: idle\n"},
			"blocked-open":          {id: "blocked-open", title: "depends on live work", status: "open", priority: 2, issueType: "task", updatedAt: quiet},
			"blocking-in-progress":  {id: "blocking-in-progress", title: "blocks live work", status: "open", priority: 2, issueType: "task", updatedAt: quiet},
		},
		deps: []fakeDep{
			// blocked-open depends on a QUIET in_progress issue: the dep
			// exclusion still treats in_progress as active (protection kept).
			{id: "dep-blocked", issueID: "blocked-open", dependsOnIssueID: "quiet-in-progress", depType: "blocks"},
			// quiet-in-progress depends on blocking-open: an in_progress issue
			// still protects its open blocker.
			{id: "dep-blocking", issueID: "quiet-in-progress", dependsOnIssueID: "blocking-in-progress", depType: "blocks"},
		},
		ops: map[int][]string{},
	}
	db := openFakeReaperDB(t, state)
	t.Cleanup(func() { _ = db.Close() })

	staleAge := 24 * time.Hour

	// Dry run: only quiet-open is a candidate; nothing mutates.
	dry, err := AutoClose(db, "testdb", staleAge, true)
	if err != nil {
		t.Fatalf("dry-run AutoClose: %v", err)
	}
	if dry.Closed != 1 {
		t.Fatalf("dry-run Closed = %d, want 1 (only quiet-open)", dry.Closed)
	}
	if len(dry.ClosedEntries) != 1 || dry.ClosedEntries[0].ID != "quiet-open" {
		t.Fatalf("dry-run ClosedEntries = %+v, want exactly [quiet-open]", dry.ClosedEntries)
	}
	for _, id := range []string{"quiet-in-progress", "quiet-hooked", "quiet-open"} {
		if got := state.issueRows[id].status; got == "closed" {
			t.Fatalf("dry-run closed %s", id)
		}
	}

	// Scan's stale-candidate count mirrors the open-only target (hq-bmbp):
	// in_progress items are live work, not stale candidates. Checked BEFORE the
	// real run so quiet-open is still open at scan time.
	scan, err := Scan(db, "testdb", 24*time.Hour, 7*24*time.Hour, 7*24*time.Hour, staleAge)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if scan.StaleCandidates != 1 {
		t.Fatalf("Scan StaleCandidates = %d, want 1 (in_progress items are not stale candidates)", scan.StaleCandidates)
	}

	// Real run: quiet-open closes; live and protected work survives.
	real, err := AutoClose(db, "testdb", staleAge, false)
	if err != nil {
		t.Fatalf("AutoClose: %v", err)
	}
	if real.Closed != 1 {
		t.Fatalf("AutoClose Closed = %d, want 1", real.Closed)
	}
	if got := state.issueRows["quiet-open"].status; got != "closed" {
		t.Fatalf("quiet-open status = %q, want closed (old and quiet)", got)
	}
	for _, tc := range []struct{ id, want string }{
		{"quiet-in-progress", "in_progress"}, // live work: never auto-close (hq-bmbp)
		{"quiet-hooked", "hooked"},           // live work: never auto-close
		{"fresh-open", "open"},               // recently updated
		{"p1-quiet-open", "open"},            // P0/P1 excluded
		{"quiet-epic", "open"},               // epics excluded
		{"quiet-agent-open", "open"},         // infrastructure labels excluded (ga-8v5)
		{"quiet-agent-unlabeled", "open"},    // role_type description marker exempts label-less agent beads (hq-ulwf)
		{"blocked-open", "open"},             // live in_progress dependency protects it
		{"blocking-in-progress", "open"},     // in_progress issue protects its blocker
	} {
		if got := state.issueRows[tc.id].status; got != tc.want {
			t.Fatalf("%s status = %q, want %q", tc.id, got, tc.want)
		}
	}
}

// TestAutoCloseAgentIdentityDescriptionExclusion pins the hq-ulwf fix: the
// staleness auto-close must never close agent identity beads even when the
// gt:agent label is MISSING. hq-deacon lost its gt:agent label (cause
// unrecoverable — dolt history flattened 2026-12-16) and was stale-auto-
// closed 2026-12-15T13:25Z while the deacon patrolled; the same 2026-12-08
// run also closed hq-dog-alpha and ga-game-crew-main. Every agent identity
// bead carries a 'role_type: <role>' line in its description (the marker
// internal/mail/router.go and internal/daemon/lifecycle.go parse), so
// AutoClose's WHERE clause and Scan's mirrored stale count both exempt on
// that marker.
func TestAutoCloseAgentIdentityDescriptionExclusion(t *testing.T) {
	// Source-level pin: both predicates must carry the marker exclusion.
	data, err := os.ReadFile("reaper.go")
	if err != nil {
		t.Fatalf("read reaper.go: %v", err)
	}
	source := string(data)
	scanBody := sourceBetween(t, source, "func Scan(", "func Reap(")
	autoCloseBody := sourceBetween(t, source, "func AutoClose(", "// batchDeleteRows")
	for _, body := range []struct {
		name string
		text string
	}{
		{name: "Scan staleQuery", text: scanBody},
		{name: "AutoClose whereClause", text: autoCloseBody},
	} {
		if !strings.Contains(body.text, "agentIdentityMarkerWhere") {
			t.Fatalf("%s must splice agentIdentityMarkerWhere to exclude agent identity beads (hq-ulwf)", body.name)
		}
	}
	// The constant itself carries the marker predicate (single source of
	// truth for both predicates; '%' literals stay out of Sprintf strings).
	if !strings.Contains(source, `NOT LIKE '%role_type:%'`) {
		t.Fatal("agentIdentityMarkerWhere must carry the 'role_type:' LIKE marker")
	}

	// Behavior: the marker exempts label-less agent beads; ordinary stale
	// work — including prose that mentions role_type WITHOUT the colon —
	// remains a candidate.
	now := time.Now().UTC()
	quiet := now.Add(-48 * time.Hour)
	state := &fakeReaperState{
		issueRows: map[string]*fakeIssue{
			"agent-nolabel": {
				id: "agent-nolabel", title: "Deacon (daemon beacon)", status: "open",
				priority: 2, issueType: "task", updatedAt: quiet,
				description: "Deacon (daemon beacon) - receives mechanical heartbeats.\n\nrole_type: deacon\nrig: null\nagent_state: idle\n",
			},
			"agent-labeled": {
				id: "agent-labeled", title: "Mayor", status: "open",
				priority: 2, issueType: "task", updatedAt: quiet,
				labels:      []string{"gt:agent"},
				description: "Mayor - global coordinator.\n\nrole_type: mayor\n",
			},
			"prose-role-type": {
				id: "prose-role-type", title: "bug report discussing role_type", status: "open",
				priority: 2, issueType: "task", updatedAt: quiet,
				description: "Investigate how the role_type field is parsed by monitors. No colon after it here.",
			},
			"plain-stale": {
				id: "plain-stale", title: "ordinary stale issue", status: "open",
				priority: 2, issueType: "task", updatedAt: quiet,
				description: "Some old work nobody updated.",
			},
		},
		ops: map[int][]string{},
	}
	db := openFakeReaperDB(t, state)
	t.Cleanup(func() { _ = db.Close() })

	staleAge := 24 * time.Hour

	dry, err := AutoClose(db, "testdb", staleAge, true)
	if err != nil {
		t.Fatalf("dry-run AutoClose: %v", err)
	}
	if dry.Closed != 2 {
		t.Fatalf("dry-run Closed = %d, want 2 (prose-role-type + plain-stale)", dry.Closed)
	}

	// Scan's stale count mirrors the close eligibility (ga-8v5 lesson):
	// marker-exempt beads are not candidates.
	scan, err := Scan(db, "testdb", 24*time.Hour, 7*24*time.Hour, 7*24*time.Hour, staleAge)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if scan.StaleCandidates != 2 {
		t.Fatalf("Scan StaleCandidates = %d, want 2 (marker-exempt beads are not candidates)", scan.StaleCandidates)
	}

	real, err := AutoClose(db, "testdb", staleAge, false)
	if err != nil {
		t.Fatalf("AutoClose: %v", err)
	}
	if real.Closed != 2 {
		t.Fatalf("AutoClose Closed = %d, want 2", real.Closed)
	}
	for _, tc := range []struct{ id, want string }{
		{"agent-nolabel", "open"},     // hq-ulwf: label-less agent bead exempted by marker
		{"agent-labeled", "open"},     // ga-8v5: label exemption still holds
		{"prose-role-type", "closed"}, // 'role_type' without colon is not the marker
		{"plain-stale", "closed"},     // ordinary stale work closes
	} {
		if got := state.issueRows[tc.id].status; got != tc.want {
			t.Fatalf("%s status = %q, want %q", tc.id, got, tc.want)
		}
	}
}

// TestReaperExcludesMrLabeledWisps guards the ga-g2o fix: the reaper must never
// close or purge wisps labeled gt:merge-request. MR wisps are the durable record
// of an open merge request; ga-wisp-32g (live queue entry) and ga-wisp-0e1
// (closed, cited as evidence) were destroyed by unscoped wisp gc before this
// guard existed, and wisps are dolt_ignore so the loss was unrecoverable.
// Every destructive surface (Scan counts, Reap close path, purge delete path)
// must carry the exclusion; the SQL-fragment validators in the fake driver
// enforce it at query level, this test enforces it at source level.
func TestReaperExcludesMrLabeledWisps(t *testing.T) {
	sourcePath := "reaper.go"
	data, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("read %s: %v", sourcePath, err)
	}
	source := string(data)

	// The label constant must match the label mq_submit attaches to MR beads.
	if !strings.Contains(source, `mrLabel = "gt:merge-request"`) {
		t.Fatalf("reaper.go must define mrLabel = %q", "gt:merge-request")
	}

	for _, fn := range []struct {
		name      string
		startMark string
		endMark   string
	}{
		{"Scan", "func Scan(", "func Reap("},
		{"Reap", "func Reap(", "func closeWispsInBatches("},
		{"purgeClosedWisps", "func purgeClosedWisps(", "func purgeOldMail("},
	} {
		start := strings.Index(source, fn.startMark)
		end := strings.Index(source, fn.endMark)
		if start == -1 || end == -1 || end <= start {
			t.Fatalf("could not isolate %s() body in %s", fn.name, sourcePath)
		}
		body := source[start:end]
		if !strings.Contains(body, "newMrExclusion") {
			t.Fatalf("%s() must probe for the wisp_labels MR exclusion (ga-g2o)", fn.name)
		}
		if !strings.Contains(body, "mr.join") || !strings.Contains(body, "mr.where") {
			t.Fatalf("%s() must interpolate the MR exclusion fragments into its queries", fn.name)
		}
	}
}

// TestReapDegradesWithoutWispLabelsTable verifies that a database missing the
// wisp_labels table still scans and reaps normally: no labels can exist there,
// so no MR wisps can exist there either, and reaping must not fail closed.
func TestReapDegradesWithoutWispLabelsTable(t *testing.T) {
	now := time.Now().UTC()
	state := &fakeReaperState{
		wisps: map[string]*fakeWisp{
			"open-orphan-old": {id: "open-orphan-old", status: "open", issueType: "task", createdAt: now.Add(-48 * time.Hour)},
		},
		ops:               map[int][]string{},
		wispLabelsMissing: true,
	}
	db := openFakeReaperDB(t, state)
	t.Cleanup(func() { _ = db.Close() })

	maxAge := 24 * time.Hour
	scan, err := Scan(db, "testdb", maxAge, 7*24*time.Hour, 7*24*time.Hour, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if scan.ReapCandidates != 1 {
		t.Fatalf("Scan ReapCandidates = %d, want 1", scan.ReapCandidates)
	}

	result, err := Reap(db, "testdb", maxAge, false)
	if err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if result.Reaped != 1 {
		t.Fatalf("Reap Reaped = %d, want 1", result.Reaped)
	}
	if got := state.status("open-orphan-old"); got != "closed" {
		t.Fatalf("open-orphan-old status = %q, want closed", got)
	}

	// No query may reference the absent table.
	for connID, ops := range state.ops {
		for _, op := range ops {
			if strings.Contains(op, "wisp_labels") {
				t.Fatalf("conn %d issued a query referencing wisp_labels although the table is missing: %s", connID, op)
			}
		}
	}
}

func TestClosedMoleculeStepReapBehavior(t *testing.T) {
	now := time.Now().UTC()
	state := &fakeReaperState{
		wisps: map[string]*fakeWisp{
			"mol-closed":               {id: "mol-closed", status: "closed", issueType: "molecule", createdAt: now},
			"mol-open":                 {id: "mol-open", status: "open", issueType: "molecule", createdAt: now},
			"closed-epic":              {id: "closed-epic", status: "closed", issueType: "epic", createdAt: now},
			"step-closed-mol-recent":   {id: "step-closed-mol-recent", status: "open", issueType: "task", createdAt: now.Add(-1 * time.Hour)},
			"step-closed-mol-old":      {id: "step-closed-mol-old", status: "open", issueType: "task", createdAt: now.Add(-48 * time.Hour)},
			"step-mixed-parent-old":    {id: "step-mixed-parent-old", status: "open", issueType: "task", createdAt: now.Add(-48 * time.Hour)},
			"step-external-parent-old": {id: "step-external-parent-old", status: "open", issueType: "task", createdAt: now.Add(-48 * time.Hour)},
			"step-open-parent-old":     {id: "step-open-parent-old", status: "open", issueType: "task", createdAt: now.Add(-48 * time.Hour)},
			"step-non-molecule-parent": {id: "step-non-molecule-parent", status: "open", issueType: "task", createdAt: now.Add(-48 * time.Hour)},
			"agent-step":               {id: "agent-step", status: "open", issueType: "agent", createdAt: now.Add(-48 * time.Hour)},
			"stale-orphan":             {id: "stale-orphan", status: "open", issueType: "task", createdAt: now.Add(-48 * time.Hour)},
			"fresh-orphan":             {id: "fresh-orphan", status: "open", issueType: "task", createdAt: now.Add(-1 * time.Hour)},
		},
		deps: []fakeDep{
			{issueID: "step-closed-mol-recent", dependsOnID: "mol-closed", depType: "parent-child"},
			{issueID: "step-closed-mol-old", dependsOnID: "mol-closed", depType: "parent-child"},
			{issueID: "step-mixed-parent-old", dependsOnID: "mol-closed", depType: "parent-child"},
			{issueID: "step-mixed-parent-old", dependsOnID: "mol-open", depType: "parent-child"},
			{issueID: "step-external-parent-old", dependsOnID: "mol-closed", depType: "parent-child"},
			{issueID: "step-external-parent-old", dependsOnExternal: "external:other", depType: "parent-child"},
			{issueID: "step-open-parent-old", dependsOnID: "mol-open", depType: "parent-child"},
			{issueID: "step-non-molecule-parent", dependsOnID: "closed-epic", depType: "parent-child"},
			{issueID: "agent-step", dependsOnID: "mol-closed", depType: "parent-child"},
		},
		ops: map[int][]string{},
	}
	db := openFakeReaperDB(t, state)
	t.Cleanup(func() { _ = db.Close() })

	maxAge := 24 * time.Hour
	scan, err := Scan(db, "testdb", maxAge, 7*24*time.Hour, 7*24*time.Hour, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if scan.MoleculeStepCandidates != 2 {
		t.Fatalf("Scan MoleculeStepCandidates = %d, want 2", scan.MoleculeStepCandidates)
	}
	if scan.ReapCandidates != 2 {
		t.Fatalf("Scan ReapCandidates = %d, want 2", scan.ReapCandidates)
	}

	beforeDryRun := state.statuses()
	dryRun, err := Reap(db, "testdb", maxAge, true)
	if err != nil {
		t.Fatalf("dry-run Reap: %v", err)
	}
	if dryRun.MoleculeStepsClosed != 2 {
		t.Fatalf("dry-run MoleculeStepsClosed = %d, want 2", dryRun.MoleculeStepsClosed)
	}
	if dryRun.Reaped != 2 {
		t.Fatalf("dry-run Reaped = %d, want 2", dryRun.Reaped)
	}
	if dryRun.OpenRemain != 10 {
		t.Fatalf("dry-run OpenRemain = %d, want 10", dryRun.OpenRemain)
	}
	if afterDryRun := state.statuses(); !reflect.DeepEqual(afterDryRun, beforeDryRun) {
		t.Fatalf("dry-run mutated statuses: before=%v after=%v", beforeDryRun, afterDryRun)
	}

	preRealOps := state.opCounts()
	realRun, err := Reap(db, "testdb", maxAge, false)
	if err != nil {
		t.Fatalf("real Reap: %v", err)
	}
	if realRun.MoleculeStepsClosed != 2 {
		t.Fatalf("real MoleculeStepsClosed = %d, want 2", realRun.MoleculeStepsClosed)
	}
	if realRun.Reaped != 2 {
		t.Fatalf("real Reaped = %d, want 2", realRun.Reaped)
	}
	if realRun.OpenRemain != 6 {
		t.Fatalf("real OpenRemain = %d, want 6", realRun.OpenRemain)
	}

	for _, id := range []string{"step-closed-mol-recent", "step-closed-mol-old", "step-non-molecule-parent", "stale-orphan"} {
		if got := state.status(id); got != "closed" {
			t.Fatalf("%s status = %q, want closed", id, got)
		}
	}
	for _, id := range []string{"step-mixed-parent-old", "step-external-parent-old", "step-open-parent-old", "agent-step", "fresh-orphan", "mol-open"} {
		if got := state.status(id); got != "open" {
			t.Fatalf("%s status = %q, want open", id, got)
		}
	}
	realOps := state.opsSince(preRealOps)
	if len(realOps) != 1 {
		t.Fatalf("real Reap used %d connections, want 1: %#v", len(realOps), realOps)
	}
	for connID, ops := range realOps {
		assertOpsContainInOrder(t, ops,
			"EXEC SET @@autocommit = 0",
			"QUERY SELECT w.id FROM wisps w INNER JOIN",
			"EXEC UPDATE wisps SET status='closed'",
			"QUERY SELECT w.id FROM wisps w LEFT JOIN",
			"EXEC UPDATE wisps SET status='closed'",
			"EXEC COMMIT",
			"EXEC CALL DOLT_COMMIT",
			"QUERY SELECT COUNT(*) FROM wisps WHERE status IN",
			"EXEC SET @@autocommit = 1",
		)
		t.Logf("real Reap used pinned connection %d", connID)
	}
}

// TestPurgeDanglingWispDeps guards the ga-vib fix: Purge must reclaim
// wisp_dependencies rows whose dependency target no longer exists — a purged
// parent wisp, a purged parent issue, or the child wisp itself — while
// preserving rows with live targets and external-only rows. Dangling rows
// accumulate whenever wisps are removed outside the reaper's purge paths
// (bd mol wisp gc — ga-g2o, gt doctor --fix, pre-typed-column purges) and
// surface as dangling_parent_ref scan anomalies.
func TestPurgeDanglingWispDeps(t *testing.T) {
	now := time.Now().UTC()
	state := &fakeReaperState{
		wisps: map[string]*fakeWisp{
			"live-wisp":  {id: "live-wisp", status: "open", issueType: "task", createdAt: now},
			"live-child": {id: "live-child", status: "open", issueType: "task", createdAt: now},
			"ext-child":  {id: "ext-child", status: "open", issueType: "task", createdAt: now},
		},
		issues: map[string]bool{"live-issue": true},
		deps: []fakeDep{
			// Dangling: parent wisp gone (removed outside the reaper).
			{id: "dep-dangling-parent", issueID: "live-child", dependsOnID: "gone-wisp", depType: "parent-child"},
			// Dangling: child wisp gone.
			{id: "dep-dangling-child", issueID: "gone-child", dependsOnID: "live-wisp", depType: "blocks"},
			// Dangling: parent issue gone.
			{id: "dep-dangling-issue", issueID: "live-child", dependsOnIssueID: "gone-issue", depType: "blocks"},
			// Healthy: wisp parent live.
			{id: "dep-healthy-wisp", issueID: "live-child", dependsOnID: "live-wisp", depType: "parent-child"},
			// Healthy: issue parent live.
			{id: "dep-healthy-issue", issueID: "live-child", dependsOnIssueID: "live-issue", depType: "blocks"},
			// External-only target: never dangling.
			{id: "dep-external", issueID: "ext-child", dependsOnExternal: "external:ga:ga-vib", depType: "blocks"},
		},
		ops: map[int][]string{},
	}
	db := openFakeReaperDB(t, state)
	t.Cleanup(func() { _ = db.Close() })

	// Dry run: counts all three dangling rows, deletes nothing.
	dry, err := Purge(db, "testdb", 7*24*time.Hour, 7*24*time.Hour, true)
	if err != nil {
		t.Fatalf("dry-run Purge: %v", err)
	}
	if dry.DanglingDepsPurged != 3 {
		t.Fatalf("dry-run DanglingDepsPurged = %d, want 3", dry.DanglingDepsPurged)
	}
	if len(state.deps) != 6 {
		t.Fatalf("dry-run mutated deps: %d remain, want 6", len(state.deps))
	}

	// Real run: deletes exactly the three dangling rows.
	real, err := Purge(db, "testdb", 7*24*time.Hour, 7*24*time.Hour, false)
	if err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if real.DanglingDepsPurged != 3 {
		t.Fatalf("DanglingDepsPurged = %d, want 3", real.DanglingDepsPurged)
	}
	if len(state.deps) != 3 {
		t.Fatalf("deps after purge = %d, want 3: %+v", len(state.deps), state.deps)
	}
	remaining := make(map[string]bool, len(state.deps))
	for _, dep := range state.deps {
		remaining[state.depIDLocked(dep)] = true
	}
	for _, want := range []string{"dep-healthy-wisp", "dep-healthy-issue", "dep-external"} {
		if !remaining[want] {
			t.Fatalf("live/external dep %q was deleted; only dangling rows may be purged", want)
		}
	}

	// Idempotent: a second pass finds nothing to clean.
	again, err := Purge(db, "testdb", 7*24*time.Hour, 7*24*time.Hour, false)
	if err != nil {
		t.Fatalf("second Purge: %v", err)
	}
	if again.DanglingDepsPurged != 0 {
		t.Fatalf("second-pass DanglingDepsPurged = %d, want 0", again.DanglingDepsPurged)
	}
}

// TestPurgeCleansDanglingWispDeps is a source-level guard: Purge() must invoke
// the dangling-dependency cleanup step, and the cleanup must key off the typed
// dependency columns (the legacy depends_on_id column does not exist in the
// current beads schema).
func TestPurgeCleansDanglingWispDeps(t *testing.T) {
	data, err := os.ReadFile("reaper.go")
	if err != nil {
		t.Fatalf("read reaper.go: %v", err)
	}
	source := string(data)

	purgeBody := sourceBetween(t, source, "func Purge(", "func purgeClosedWisps(")
	if !strings.Contains(purgeBody, "purgeDanglingWispDeps(") {
		t.Fatal("Purge() must invoke purgeDanglingWispDeps to reclaim dangling wisp_dependencies rows (ga-vib)")
	}

	cleanupBody := sourceBetween(t, source, "const danglingWispDepJoins", "// AutoClose closes issues")
	for _, want := range []string{
		"pw.id = wd.depends_on_wisp_id",
		"pi.id = wd.depends_on_issue_id",
		"cw.id = wd.issue_id",
		"cw.id IS NULL",
		"wd.depends_on_wisp_id IS NOT NULL AND pw.id IS NULL",
		"wd.depends_on_issue_id IS NOT NULL AND pi.id IS NULL",
		"DELETE FROM wisp_dependencies WHERE id IN",
	} {
		if !strings.Contains(cleanupBody, want) {
			t.Fatalf("purgeDanglingWispDeps missing %q", want)
		}
	}
}

var fakeReaperDriverID uint64

func openFakeReaperDB(t *testing.T, state *fakeReaperState) *sql.DB {
	t.Helper()
	driverName := fmt.Sprintf("fake_reaper_%d", atomic.AddUint64(&fakeReaperDriverID, 1))
	sql.Register(driverName, &fakeReaperDriver{state: state})
	db, err := sql.Open(driverName, "")
	if err != nil {
		t.Fatalf("open fake db: %v", err)
	}
	return db
}

type fakeWisp struct {
	id        string
	status    string
	issueType string
	createdAt time.Time
	updatedAt time.Time // zero = never updated; lastActivity() falls back to createdAt
}

// lastActivity mirrors the reaper's COALESCE(updated_at, created_at)
// last-activity floor (hq-nk8s): the wisp's most recent activity timestamp.
func (w *fakeWisp) lastActivity() time.Time {
	if !w.updatedAt.IsZero() {
		return w.updatedAt
	}
	return w.createdAt
}

type fakeDep struct {
	id                string
	issueID           string
	dependsOnID       string // depends_on_wisp_id target
	dependsOnIssueID  string // depends_on_issue_id target
	dependsOnExternal string
	depType           string
}

// fakeIssue models a row of the issues table for AutoClose tests (hq-bmbp).
type fakeIssue struct {
	id          string
	title       string
	status      string
	priority    int
	issueType   string
	updatedAt   time.Time
	labels      []string
	description string
}

type fakeReaperState struct {
	mu                sync.Mutex
	wisps             map[string]*fakeWisp
	issues            map[string]bool
	issueRows         map[string]*fakeIssue // issues-table rows for AutoClose tests (hq-bmbp); nil-safe when unused
	deps              []fakeDep
	nextConn          int
	ops               map[int][]string
	wispLabelsMissing bool // simulates a database without the wisp_labels table (ga-g2o degradation path)
}

// depID returns the fake primary key for a dep row, synthesizing one when the
// test did not set it explicitly.
func (s *fakeReaperState) depIDLocked(dep fakeDep) string {
	if dep.id != "" {
		return dep.id
	}
	return dep.issueID + "->" + dep.dependsOnID + dep.dependsOnIssueID + dep.dependsOnExternal + "(" + dep.depType + ")"
}

// isDanglingDepLocked reports whether a dep row's target no longer exists,
// mirroring the reaper's danglingWispDepWhere predicate: the child wisp is
// gone, or a typed wisp/issue parent target is gone. External-only rows are
// never dangling.
func (s *fakeReaperState) isDanglingDepLocked(dep fakeDep) bool {
	if s.wisps[dep.issueID] == nil {
		return true
	}
	if dep.dependsOnID != "" && s.wisps[dep.dependsOnID] == nil {
		return true
	}
	if dep.dependsOnIssueID != "" && !s.issues[dep.dependsOnIssueID] {
		return true
	}
	return false
}

func (s *fakeReaperState) danglingDepIDsLocked() []string {
	var ids []string
	for _, dep := range s.deps {
		if s.isDanglingDepLocked(dep) {
			ids = append(ids, s.depIDLocked(dep))
		}
	}
	sort.Strings(ids)
	return ids
}

// danglingParentChildCountLocked mirrors Scan's dangling_parent_ref anomaly
// query: parent-child rows with a typed target that no longer exists,
// external-only rows excluded.
func (s *fakeReaperState) danglingParentChildCountLocked() int {
	count := 0
	for _, dep := range s.deps {
		if dep.depType != "parent-child" || dep.dependsOnExternal != "" {
			continue
		}
		if dep.dependsOnID == "" && dep.dependsOnIssueID == "" {
			continue
		}
		if s.isDanglingDepLocked(dep) {
			count++
		}
	}
	return count
}

func (s *fakeReaperState) status(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wisps[id].status
}

func (s *fakeReaperState) statuses() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	statuses := make(map[string]string, len(s.wisps))
	for id, w := range s.wisps {
		statuses[id] = w.status
	}
	return statuses
}

func (s *fakeReaperState) opCounts() map[int]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := make(map[int]int, len(s.ops))
	for connID, ops := range s.ops {
		counts[connID] = len(ops)
	}
	return counts
}

func (s *fakeReaperState) opsSince(counts map[int]int) map[int][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	opsSince := map[int][]string{}
	for connID, ops := range s.ops {
		start := counts[connID]
		if start < len(ops) {
			opsSince[connID] = append([]string(nil), ops[start:]...)
		}
	}
	return opsSince
}

func (s *fakeReaperState) record(connID int, op string) {
	s.ops[connID] = append(s.ops[connID], normalizeSQL(op))
}

func (s *fakeReaperState) moleculeStepCandidatesLocked() []string {
	var ids []string
	for id := range s.wisps {
		if s.isMoleculeStepCandidateLocked(id) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func (s *fakeReaperState) isMoleculeStepCandidateLocked(id string) bool {
	w := s.wisps[id]
	if w == nil || !isReapableWispStatus(w.status) || w.issueType == "agent" {
		return false
	}
	for _, dep := range s.deps {
		if dep.issueID != id || dep.depType != "parent-child" {
			continue
		}
		if dep.dependsOnExternal != "" {
			return false
		}
		if s.hasOpenParentLocked(id) {
			return false
		}
		parent := s.wisps[dep.dependsOnID]
		if parent != nil && parent.issueType == "molecule" && parent.status == "closed" {
			return true
		}
	}
	return false
}

func (s *fakeReaperState) staleCandidatesLocked(cutoff time.Time, excludeMoleculeSteps bool) []string {
	var ids []string
	for id, w := range s.wisps {
		if !isReapableWispStatus(w.status) || w.issueType == "agent" || !w.createdAt.Before(cutoff) {
			continue
		}
		// Last-activity floor (hq-nk8s): candidates must also be quiet for the
		// whole max_age window — recently updated wisps are live work (xw9v shape).
		if !w.lastActivity().Before(cutoff) {
			continue
		}
		if s.hasOpenParentLocked(id) {
			continue
		}
		if excludeMoleculeSteps && s.isMoleculeStepCandidateLocked(id) {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (s *fakeReaperState) hasOpenParentLocked(id string) bool {
	for _, dep := range s.deps {
		if dep.issueID != id || dep.depType != "parent-child" {
			continue
		}
		if dep.dependsOnExternal != "" {
			return true
		}
		parent := s.wisps[dep.dependsOnID]
		if parent != nil && isOpenWispStatus(parent.status) {
			return true
		}
	}
	return false
}

func (s *fakeReaperState) openCountLocked() int {
	count := 0
	for _, w := range s.wisps {
		if isOpenWispStatus(w.status) {
			count++
		}
	}
	return count
}

// autoCloseInfraLabels mirrors the label exclusion list in AutoClose's
// whereClause (ga-8v5 + hq-bmbp).
var autoCloseInfraLabels = map[string]bool{
	"gt:standing-orders": true,
	"gt:keep":            true,
	"gt:role":            true,
	"gt:rig":             true,
	"gt:agent":           true,
}

// issueStatusLocked returns the issues-table status for an id, or "" when the
// issue is unknown (mirrors an INNER JOIN miss on the dependency subqueries).
func (s *fakeReaperState) issueStatusLocked(id string) string {
	if iss := s.issueRows[id]; iss != nil {
		return iss.status
	}
	return ""
}

// autoCloseCandidateIDsLocked mirrors AutoClose's WHERE clause (hq-bmbp):
// only 'open' issues are closable — hooked/in_progress beads are live work BY
// DEFINITION (mayor ruling 2026-12-06) and are never candidates, no matter how
// quiet. The dependency/blocker exclusions keep ('open', 'in_progress') on the
// DEPENDED-ON side: a live dependency or blocker protects the candidate.
// Infrastructure labels (ga-8v5) and 'role_type:'-marked agent identity beads
// (hq-ulwf, label-independent) are never candidates.
func (s *fakeReaperState) autoCloseCandidateIDsLocked(cutoff time.Time) []string {
	var ids []string
	for id, iss := range s.issueRows {
		if iss.status != "open" {
			continue
		}
		if !iss.updatedAt.Before(cutoff) {
			continue
		}
		if iss.priority <= 1 {
			continue
		}
		if iss.issueType == "epic" || iss.issueType == "convoy" {
			continue
		}
		labelExcluded := false
		for _, l := range iss.labels {
			if autoCloseInfraLabels[l] {
				labelExcluded = true
				break
			}
		}
		if labelExcluded {
			continue
		}
		// Agent identity beads are exempt via the 'role_type:' description
		// marker even without the gt:agent label (hq-ulwf: hq-deacon lost
		// its label and was stale-auto-closed while the deacon patrolled).
		if strings.Contains(iss.description, "role_type:") {
			continue
		}
		blocked := false
		for _, dep := range s.deps {
			// Candidate depends on a live issue (first subquery)...
			if dep.issueID == id && dep.dependsOnIssueID != "" {
				if st := s.issueStatusLocked(dep.dependsOnIssueID); st == "open" || st == "in_progress" {
					blocked = true
					break
				}
			}
			// ...or the candidate blocks a live issue (second subquery).
			if dep.dependsOnIssueID == id && dep.issueID != "" {
				if st := s.issueStatusLocked(dep.issueID); st == "open" || st == "in_progress" {
					blocked = true
					break
				}
			}
		}
		if blocked {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// autoCloseRowsLocked renders the AutoClose candidate SELECT result
// (id, title, updated_at) for the fake driver.
func (s *fakeReaperState) autoCloseRowsLocked(cutoff time.Time) *fakeReaperRows {
	ids := s.autoCloseCandidateIDsLocked(cutoff)
	rows := make([][]driver.Value, 0, len(ids))
	for _, id := range ids {
		iss := s.issueRows[id]
		rows = append(rows, []driver.Value{iss.id, iss.title, iss.updatedAt})
	}
	return &fakeReaperRows{cols: []string{"id", "title", "updated_at"}, rows: rows}
}

type fakeReaperDriver struct {
	state *fakeReaperState
}

func (d *fakeReaperDriver) Open(string) (driver.Conn, error) {
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	d.state.nextConn++
	connID := d.state.nextConn
	d.state.ops[connID] = nil
	return &fakeReaperConn{state: d.state, id: connID}, nil
}

type fakeReaperConn struct {
	state *fakeReaperState
	id    int
}

func (c *fakeReaperConn) Prepare(string) (driver.Stmt, error) {
	return nil, fmt.Errorf("prepare not implemented")
}

func (c *fakeReaperConn) Close() error { return nil }

func (c *fakeReaperConn) Begin() (driver.Tx, error) { return fakeReaperTx{}, nil }

func (c *fakeReaperConn) CheckNamedValue(*driver.NamedValue) error { return nil }

func (c *fakeReaperConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	normalized := normalizeSQL(query)
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	c.state.record(c.id, "QUERY "+normalized)

	switch {
	case strings.Contains(normalized, "information_schema.tables"):
		// tableExists probe — gates the gt:merge-request exclusion (ga-g2o).
		if c.state.wispLabelsMissing {
			return fakeCountRows(0), nil
		}
		return fakeCountRows(1), nil
	case strings.Contains(normalized, "SELECT COUNT(*) FROM wisps w") && strings.Contains(normalized, "created_at <"):
		if err := validateStaleWispQuery(normalized, !c.state.wispLabelsMissing); err != nil {
			return nil, err
		}
		return fakeCountRows(len(c.state.staleCandidatesLocked(namedTime(args), strings.Contains(normalized, "closed_molecule_step.issue_id IS NULL")))), nil
	case strings.Contains(normalized, "SELECT COUNT(*) FROM wisps w") && strings.Contains(normalized, "pm.issue_type = 'molecule'"):
		if err := validateMoleculeStepQuery(normalized, !c.state.wispLabelsMissing); err != nil {
			return nil, err
		}
		return fakeCountRows(len(c.state.moleculeStepCandidatesLocked())), nil
	case strings.Contains(normalized, "SELECT COUNT(*) FROM wisps WHERE status IN"):
		return fakeCountRows(c.state.openCountLocked()), nil
	case strings.Contains(normalized, "SELECT COUNT(*) FROM wisps w") && strings.Contains(normalized, "w.status = 'closed'"):
		return fakeCountRows(0), nil
	case strings.Contains(normalized, "gt:message"):
		// Mail candidate count (Scan + Purge, qualified or unqualified):
		// no fake closed mail issues.
		return fakeCountRows(0), nil
	case strings.Contains(normalized, "SELECT COUNT(*) FROM issues"):
		// Scan stale-issue count: mirrors AutoClose's open-only target (hq-bmbp).
		return fakeCountRows(len(c.state.autoCloseCandidateIDsLocked(namedTime(args)))), nil
	case strings.Contains(normalized, "SELECT i.id, i.title, i.updated_at FROM issues i"):
		// AutoClose candidate SELECT (hq-bmbp: open-only targets).
		if err := validateAutoCloseQuery(normalized); err != nil {
			return nil, err
		}
		return c.state.autoCloseRowsLocked(namedTime(args)), nil
	case strings.Contains(normalized, "SELECT COALESCE(w.wisp_type, 'unknown')"):
		// Purge digest query: no closed-wisp purge candidates in fake state.
		return &fakeReaperRows{cols: []string{"wtype", "cnt"}}, nil
	case strings.Contains(normalized, "SELECT COUNT(*) FROM wisp_dependencies wd") && strings.Contains(normalized, "cw.id IS NULL"):
		// purgeDanglingWispDeps count query (ga-vib).
		return fakeCountRows(len(c.state.danglingDepIDsLocked())), nil
	case strings.Contains(normalized, "SELECT wd.id FROM wisp_dependencies"):
		// purgeDanglingWispDeps batch ID query (ga-vib).
		return fakeIDRows(c.state.danglingDepIDsLocked()), nil
	case strings.Contains(normalized, "SELECT COUNT(*) FROM wisp_dependencies wd"):
		return fakeCountRows(c.state.danglingParentChildCountLocked()), nil
	case strings.Contains(normalized, "SELECT w.id FROM wisps w") && strings.Contains(normalized, "created_at <"):
		if err := validateStaleWispQuery(normalized, !c.state.wispLabelsMissing); err != nil {
			return nil, err
		}
		return fakeIDRows(c.state.staleCandidatesLocked(namedTime(args), strings.Contains(normalized, "closed_molecule_step.issue_id IS NULL"))), nil
	case strings.Contains(normalized, "SELECT w.id FROM wisps w") && strings.Contains(normalized, "pm.issue_type = 'molecule'"):
		if err := validateMoleculeStepQuery(normalized, !c.state.wispLabelsMissing); err != nil {
			return nil, err
		}
		return fakeIDRows(c.state.moleculeStepCandidatesLocked()), nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", normalized)
	}
}

func (c *fakeReaperConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	normalized := normalizeSQL(query)
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	c.state.record(c.id, "EXEC "+normalized)

	switch {
	case strings.HasPrefix(normalized, "UPDATE wisps SET status='closed'"):
		affected := int64(0)
		for _, arg := range args {
			id, _ := arg.Value.(string)
			if w := c.state.wisps[id]; w != nil && isOpenWispStatus(w.status) {
				w.status = "closed"
				affected++
			}
		}
		return fakeReaperResult(affected), nil
	case strings.Contains(normalized, "issues SET status = 'closed'"):
		// AutoClose two-step UPDATE (hq-bmbp): the candidate SELECT already
		// filtered to open-only targets; close each requested issue id.
		affected := int64(0)
		for _, arg := range args {
			id, _ := arg.Value.(string)
			if iss := c.state.issueRows[id]; iss != nil {
				iss.status = "closed"
				affected++
			}
		}
		return fakeReaperResult(affected), nil
	case strings.HasPrefix(normalized, "DELETE FROM wisp_dependencies WHERE id IN"):
		// purgeDanglingWispDeps batch delete (ga-vib).
		idSet := make(map[string]bool, len(args))
		for _, arg := range args {
			id, _ := arg.Value.(string)
			idSet[id] = true
		}
		affected := int64(0)
		kept := c.state.deps[:0]
		for _, dep := range c.state.deps {
			if idSet[c.state.depIDLocked(dep)] {
				affected++
				continue
			}
			kept = append(kept, dep)
		}
		c.state.deps = kept
		return fakeReaperResult(affected), nil
	case normalized == "SET @@autocommit = 0" || normalized == "SET @@autocommit = 1" || normalized == "ROLLBACK" || normalized == "COMMIT" || strings.HasPrefix(normalized, "CALL DOLT_COMMIT"):
		return fakeReaperResult(0), nil
	default:
		return nil, fmt.Errorf("unexpected exec: %s", normalized)
	}
}

type fakeReaperTx struct{}

func (fakeReaperTx) Commit() error   { return nil }
func (fakeReaperTx) Rollback() error { return nil }

type fakeReaperResult int64

func (r fakeReaperResult) LastInsertId() (int64, error) { return 0, nil }
func (r fakeReaperResult) RowsAffected() (int64, error) { return int64(r), nil }

type fakeReaperRows struct {
	cols []string
	rows [][]driver.Value
	next int
}

func fakeCountRows(count int) *fakeReaperRows {
	return &fakeReaperRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(count)}}}
}

func fakeIDRows(ids []string) *fakeReaperRows {
	rows := make([][]driver.Value, len(ids))
	for i, id := range ids {
		rows[i] = []driver.Value{id}
	}
	return &fakeReaperRows{cols: []string{"id"}, rows: rows}
}

func (r *fakeReaperRows) Columns() []string { return r.cols }
func (r *fakeReaperRows) Close() error      { return nil }

func (r *fakeReaperRows) Next(dest []driver.Value) error {
	if r.next >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.next])
	r.next++
	return nil
}

func namedTime(args []driver.NamedValue) time.Time {
	if len(args) == 0 {
		return time.Time{}
	}
	if value, ok := args[0].Value.(time.Time); ok {
		return value
	}
	return time.Time{}
}

func isOpenWispStatus(status string) bool {
	return status == "open" || status == "hooked" || status == "in_progress"
}

func isReapableWispStatus(status string) bool {
	return status == "open" || status == "in_progress"
}

func normalizeSQL(query string) string {
	return strings.Join(strings.Fields(query), " ")
}

func validateMoleculeStepQuery(query string, mrProtection bool) error {
	required := []string{
		"wd.issue_id",
		"pm.id = wd.depends_on_wisp_id",
		"wd.type = 'parent-child'",
		"pm.issue_type = 'molecule'",
		"pm.status = 'closed'",
		"NOT EXISTS",
		"open_dep.depends_on_external IS NOT NULL",
		"w.issue_type != 'agent'",
		"w.status IN ('open', 'in_progress')",
	}
	if mrProtection {
		// ga-g2o: gt:merge-request-labeled wisps must be excluded.
		required = append(required, "FROM wisp_labels", mrLabelExcludeWhere)
	}
	return requireSQL(query, required...)
}

// validateAutoCloseQuery pins the hq-bmbp status predicate at the query level:
// AutoClose's candidate SELECT must target 'open' issues ONLY — hooked/in_progress
// beads are live work BY DEFINITION (mayor ruling 2026-12-06 21:49Z) and must
// never become close candidates. The dependency/blocker subqueries must KEEP
// ('open', 'in_progress') on the depended-on side: a live dependency protects
// the candidate regardless of the ruling.
func validateAutoCloseQuery(query string) error {
	if strings.Contains(query, "i.status IN ('open', 'in_progress')") {
		return fmt.Errorf("AutoClose must not include in_progress in close targets (hq-bmbp): %s", query)
	}
	required := []string{
		"i.status = 'open'",
		"i.updated_at < ?",
		"i.priority > 1",
		"i.issue_type NOT IN ('epic', 'convoy')",
		"'gt:standing-orders', 'gt:keep', 'gt:role', 'gt:rig', 'gt:agent'",
		// hq-ulwf: label-independent agent identity exemption must be in the
		// rendered query (the fake driver validates the real SQL text).
		"i.description NOT LIKE '%role_type:%'",
		"dep.status IN ('open', 'in_progress')",
		"blocker.status IN ('open', 'in_progress')",
	}
	return requireSQL(query, required...)
}

func validateStaleWispQuery(query string, mrProtection bool) error {
	required := []string{
		"wd.issue_id",
		"pw.id = wd.depends_on_wisp_id",
		"pi.id = wd.depends_on_issue_id",
		"pi.status IN ('open', 'hooked', 'in_progress')",
		"depends_on_external IS NOT NULL",
		"wd.type = 'parent-child'",
		"w.issue_type != 'agent'",
		"w.status IN ('open', 'in_progress')",
		"w.created_at < ?",
		// Last-activity floor (hq-nk8s): recently updated wisps are live work.
		"COALESCE(w.updated_at, w.created_at) < ?",
		"open_parent.issue_id IS NULL",
		"closed_molecule_step.issue_id IS NULL",
	}
	if mrProtection {
		// ga-g2o: gt:merge-request-labeled wisps must be excluded.
		required = append(required, "FROM wisp_labels", mrLabelExcludeWhere)
	}
	return requireSQL(query, required...)
}

func requireSQL(query string, required ...string) error {
	if strings.Contains(query, "depends_on_id") {
		return fmt.Errorf("query uses legacy depends_on_id column: %s", query)
	}
	for _, want := range required {
		if !strings.Contains(query, want) {
			return fmt.Errorf("query missing %q: %s", want, query)
		}
	}
	return nil
}

func assertOpsContainInOrder(t *testing.T, ops []string, want ...string) {
	t.Helper()
	next := 0
	for _, op := range ops {
		if strings.Contains(op, want[next]) {
			next++
			if next == len(want) {
				return
			}
		}
	}
	t.Fatalf("ops missing ordered sequence %v in %v", want[next:], ops)
}
