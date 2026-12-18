//go:build !windows

package reaper

import (
	"database/sql"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/testutil"
)

// These tests run the reaper's real SQL against the Dolt test container started
// by internal/testutil. Each test gets its own database holding the subset of
// the beads schema the reaper reads (same column names and typed dependency
// columns as beads v1.0.5).

func TestMain(m *testing.M) {
	code := m.Run()
	testutil.TerminateDoltContainer()
	os.Exit(code)
}

var reaperTestDBSeq atomic.Int64

const reaperTestIssueColumns = `
	id VARCHAR(255) PRIMARY KEY,
	title VARCHAR(500) NOT NULL DEFAULT '',
	description TEXT,
	status VARCHAR(32) NOT NULL DEFAULT 'open',
	priority INT NOT NULL DEFAULT 2,
	issue_type VARCHAR(32) NOT NULL DEFAULT 'task',
	assignee VARCHAR(255),
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	closed_at DATETIME,
	external_ref VARCHAR(255),
	ephemeral TINYINT(1) DEFAULT 0,
	wisp_type VARCHAR(32) DEFAULT '',
	pinned TINYINT(1) DEFAULT 0,
	is_template TINYINT(1) DEFAULT 0,
	mol_type VARCHAR(32) DEFAULT '',
	close_reason TEXT,
	defer_until DATETIME`

const reaperTestDependencyColumns = `
	issue_id VARCHAR(255) NOT NULL,
	depends_on_issue_id VARCHAR(255),
	depends_on_wisp_id VARCHAR(255),
	depends_on_external VARCHAR(255),
	type VARCHAR(32) NOT NULL DEFAULT 'blocks'`

// openReaperTestDB creates a fresh database on the Dolt test container and
// returns a connection to it plus its name.
func openReaperTestDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	testutil.RequireDoltContainer(t)
	port, err := strconv.Atoi(testutil.DoltContainerPort())
	if err != nil {
		t.Fatalf("parse Dolt container port: %v", err)
	}

	dbName := fmt.Sprintf("reaper_it_%d_%d", time.Now().UnixNano()%1_000_000, reaperTestDBSeq.Add(1))
	admin, err := sql.Open("mysql", fmt.Sprintf("root@tcp(127.0.0.1:%d)/?parseTime=true", port))
	if err != nil {
		t.Fatalf("open admin connection: %v", err)
	}
	defer admin.Close()
	if _, err := admin.Exec("CREATE DATABASE " + dbName); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		if a, err := sql.Open("mysql", fmt.Sprintf("root@tcp(127.0.0.1:%d)/", port)); err == nil {
			_, _ = a.Exec("DROP DATABASE IF EXISTS " + dbName)
			_ = a.Close()
		}
	})

	db, err := OpenDB("127.0.0.1", port, dbName, 30*time.Second, 30*time.Second)
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	db.SetMaxOpenConns(1) // keep session variables (autocommit) on one connection
	t.Cleanup(func() { _ = db.Close() })

	stmts := []string{
		"CREATE TABLE issues (" + reaperTestIssueColumns + ")",
		"CREATE TABLE wisps (" + reaperTestIssueColumns + ")",
		"CREATE TABLE labels (issue_id VARCHAR(255) NOT NULL, label VARCHAR(255) NOT NULL, PRIMARY KEY (issue_id, label))",
		"CREATE TABLE wisp_labels (issue_id VARCHAR(255) NOT NULL, label VARCHAR(255) NOT NULL, PRIMARY KEY (issue_id, label))",
		"CREATE TABLE dependencies (" + reaperTestDependencyColumns + ")",
		"CREATE TABLE wisp_dependencies (" + reaperTestDependencyColumns + ")",
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("schema %q: %v", s, err)
		}
	}
	if _, err := db.Exec("CALL DOLT_COMMIT('-Am', 'test schema')"); err != nil {
		t.Fatalf("commit schema: %v", err)
	}
	return db, dbName
}

// seedBead describes one row inserted into issues or wisps.
type seedBead struct {
	id          string
	status      string
	priority    int
	issueType   string
	assignee    string
	externalRef string
	ephemeral   int
	pinned      int
	isTemplate  int
	deferUntil  *time.Time
	labels      []string
	age         time.Duration // applied to created_at and updated_at
}

func insertBeads(t *testing.T, db *sql.DB, table string, beads []seedBead) {
	t.Helper()
	labelTable := "labels"
	if table == "wisps" {
		labelTable = "wisp_labels"
	}
	now := time.Now().UTC()
	for _, b := range beads {
		status := b.status
		if status == "" {
			status = "open"
		}
		issueType := b.issueType
		if issueType == "" {
			issueType = "task"
		}
		priority := b.priority
		if priority == 0 {
			priority = 2
		}
		ts := now.Add(-b.age)
		var assignee, extRef, deferUntil interface{}
		if b.assignee != "" {
			assignee = b.assignee
		}
		if b.externalRef != "" {
			extRef = b.externalRef
		}
		if b.deferUntil != nil {
			deferUntil = *b.deferUntil
		}
		q := fmt.Sprintf(`INSERT INTO %s (id, title, description, status, priority, issue_type, assignee,
			created_at, updated_at, external_ref, ephemeral, pinned, is_template, defer_until)
			VALUES (?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, table)
		if _, err := db.Exec(q, b.id, b.id, status, priority, issueType, assignee,
			ts, ts, extRef, b.ephemeral, b.pinned, b.isTemplate, deferUntil); err != nil {
			t.Fatalf("insert %s into %s: %v", b.id, table, err)
		}
		for _, l := range b.labels {
			if _, err := db.Exec(fmt.Sprintf("INSERT INTO %s (issue_id, label) VALUES (?, ?)", labelTable), b.id, l); err != nil {
				t.Fatalf("insert label %s on %s: %v", l, b.id, err)
			}
		}
	}
}

func statusOf(t *testing.T, db *sql.DB, table, id string) string {
	t.Helper()
	var status string
	if err := db.QueryRow(fmt.Sprintf("SELECT status FROM %s WHERE id = ?", table), id).Scan(&status); err != nil {
		t.Fatalf("status of %s in %s: %v", id, table, err)
	}
	return status
}

func closedIDs(entries []ClosedEntry) []string {
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.ID)
	}
	sort.Strings(ids)
	return ids
}

// TestAutoCloseProtectsIdentityAndOwnedBeads: staleness auto-close must only
// close plain, unowned, stale work. Agent beads (gt:agent, type=task), rig and
// role beads, molecules (including patrol molecules), merge requests, and
// issues that are externally tracked, assigned, deferred, pinned or templates
// are never closed, whatever their updated_at.
func TestAutoCloseProtectsIdentityAndOwnedBeads(t *testing.T) {
	db, dbName := openReaperTestDB(t)
	stale := 40 * 24 * time.Hour
	future := time.Now().UTC().Add(72 * time.Hour)
	past := time.Now().UTC().Add(-72 * time.Hour)

	insertBeads(t, db, "issues", []seedBead{
		// Eligible: plain stale work with nothing protecting it.
		{id: "gt-plain", age: stale},
		{id: "gt-defer-past", deferUntil: &past, age: stale},

		// Already protected on main (controls).
		{id: "gt-epic", issueType: "epic", age: stale},
		{id: "gt-convoy", issueType: "convoy", age: stale},
		{id: "gt-keep", labels: []string{"gt:keep"}, age: stale},
		{id: "gt-p1", priority: 1, age: stale},

		// Identity beads.
		{id: "gt-agent-label", labels: []string{"gt:agent", "idle:3"}, age: stale},
		{id: "gt-agent-type", issueType: "agent", age: stale},
		{id: "gt-rig-type", issueType: "rig", age: stale},
		{id: "gt-role-type", issueType: "role", age: stale},

		// Molecules (patrol molecules are long-lived roots).
		{id: "gt-molecule", issueType: "molecule", age: stale},
		{id: "gt-template", isTemplate: 1, age: stale},

		// Merge requests, by type and by label.
		{id: "gt-mr-type", issueType: "merge-request", age: stale},
		{id: "gt-mr-label", labels: []string{"gt:merge-request"}, age: stale},

		// Owned or explicitly parked work.
		{id: "gt-external", externalRef: "gh-1234", age: stale},
		{id: "gt-assigned", status: "in_progress", assignee: "myrig/polecats/alpha", age: stale},
		{id: "gt-defer-future", deferUntil: &future, age: stale},
		{id: "gt-pinned", pinned: 1, age: stale},
	})

	want := []string{"gt-defer-past", "gt-plain"}
	staleAge := 7 * 24 * time.Hour

	scan, err := Scan(db, dbName, 24*time.Hour, staleAge, staleAge, staleAge)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if scan.StaleCandidates != len(want) {
		t.Errorf("Scan StaleCandidates = %d, want %d", scan.StaleCandidates, len(want))
	}

	dry, err := AutoClose(db, dbName, staleAge, true)
	if err != nil {
		t.Fatalf("AutoClose dry-run: %v", err)
	}
	if got := closedIDs(dry.ClosedEntries); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("AutoClose dry-run candidates = %v, want %v", got, want)
	}

	res, err := AutoClose(db, dbName, staleAge, false)
	if err != nil {
		t.Fatalf("AutoClose: %v", err)
	}
	if got := closedIDs(res.ClosedEntries); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("AutoClose closed %v, want %v", got, want)
	}
	for _, id := range want {
		if s := statusOf(t, db, "issues", id); s != "closed" {
			t.Errorf("%s status = %q, want closed", id, s)
		}
	}
	for _, id := range []string{
		"gt-epic", "gt-convoy", "gt-keep", "gt-p1",
		"gt-agent-label", "gt-agent-type", "gt-rig-type", "gt-role-type",
		"gt-molecule", "gt-template", "gt-mr-type", "gt-mr-label",
		"gt-external", "gt-assigned", "gt-defer-future", "gt-pinned",
	} {
		if s := statusOf(t, db, "issues", id); s == "closed" {
			t.Errorf("%s was closed by auto-close, must stay open", id)
		}
	}
}

// TestReapNeverClosesMergeRequestsOrIdentityWisps: the wisp reaper must not
// close open merge requests (ephemeral, type=task, gt:merge-request) or
// identity beads stored as wisps once they are older than max_age, nor
// closed-molecule children carrying those markers. Plain stale wisps are still
// reaped.
func TestReapNeverClosesMergeRequestsOrIdentityWisps(t *testing.T) {
	db, dbName := openReaperTestDB(t)
	old := 48 * time.Hour

	insertBeads(t, db, "wisps", []seedBead{
		{id: "gt-wisp-plain", ephemeral: 1, age: old},
		{id: "gt-wisp-fresh", ephemeral: 1, age: time.Hour},

		{id: "gt-wisp-mr", ephemeral: 1, labels: []string{"gt:merge-request"}, age: old},
		{id: "gt-wisp-mr-type", issueType: "merge-request", ephemeral: 1, age: old},
		{id: "gt-wisp-rig", issueType: "rig", ephemeral: 1, labels: []string{"gt:rig"}, age: old},
		{id: "gt-wisp-rig-label", ephemeral: 1, labels: []string{"gt:rig"}, age: old},
		{id: "gt-wisp-agent", issueType: "agent", ephemeral: 1, age: old},
		{id: "gt-wisp-agent-label", ephemeral: 1, labels: []string{"gt:agent"}, age: old},
		{id: "gt-wisp-role", issueType: "role", ephemeral: 1, age: old},
		{id: "gt-wisp-keep", ephemeral: 1, labels: []string{"gt:keep"}, age: old},

		// Children of a closed molecule are closed immediately (no age check),
		// except protected ones.
		{id: "gt-wisp-mol", issueType: "molecule", status: "closed", ephemeral: 1, age: old},
		{id: "gt-wisp-step", ephemeral: 1, age: time.Hour},
		{id: "gt-wisp-step-mr", ephemeral: 1, labels: []string{"gt:merge-request"}, age: time.Hour},
	})
	for _, child := range []string{"gt-wisp-step", "gt-wisp-step-mr"} {
		if _, err := db.Exec("INSERT INTO wisp_dependencies (issue_id, depends_on_wisp_id, type) VALUES (?, 'gt-wisp-mol', 'parent-child')", child); err != nil {
			t.Fatalf("insert dependency %s: %v", child, err)
		}
	}

	scan, err := Scan(db, dbName, 24*time.Hour, 7*24*time.Hour, 7*24*time.Hour, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if scan.ReapCandidates != 1 || scan.MoleculeStepCandidates != 1 {
		t.Errorf("Scan ReapCandidates/MoleculeStepCandidates = %d/%d, want 1/1", scan.ReapCandidates, scan.MoleculeStepCandidates)
	}

	dry, err := Reap(db, dbName, 24*time.Hour, true)
	if err != nil {
		t.Fatalf("Reap dry-run: %v", err)
	}
	if dry.Reaped != 1 || dry.MoleculeStepsClosed != 1 {
		t.Errorf("Reap dry-run Reaped/MoleculeStepsClosed = %d/%d, want 1/1", dry.Reaped, dry.MoleculeStepsClosed)
	}

	res, err := Reap(db, dbName, 24*time.Hour, false)
	if err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if res.Reaped != 1 || res.MoleculeStepsClosed != 1 {
		t.Errorf("Reap Reaped/MoleculeStepsClosed = %d/%d, want 1/1", res.Reaped, res.MoleculeStepsClosed)
	}
	for _, id := range []string{"gt-wisp-plain", "gt-wisp-step"} {
		if s := statusOf(t, db, "wisps", id); s != "closed" {
			t.Errorf("%s status = %q, want closed", id, s)
		}
	}
	for _, id := range []string{
		"gt-wisp-fresh", "gt-wisp-mr", "gt-wisp-mr-type", "gt-wisp-rig", "gt-wisp-rig-label",
		"gt-wisp-agent", "gt-wisp-agent-label", "gt-wisp-role", "gt-wisp-keep", "gt-wisp-step-mr",
	} {
		if s := statusOf(t, db, "wisps", id); s != "open" {
			t.Errorf("%s status = %q, want open (must never be reaped)", id, s)
		}
	}
}
