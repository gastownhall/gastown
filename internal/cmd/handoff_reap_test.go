package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/opencode"
)

// fakeServeClient records calls and returns scripted results.
type fakeServeClient struct {
	sess         *opencode.SessionInfo
	getErr       error
	interruptErr error
	deleteErr    error
	gotIDs       []string
	interruptIDs []string
	deleteIDs    []string
}

func (f *fakeServeClient) GetSession(_ context.Context, id string) (*opencode.SessionInfo, error) {
	f.gotIDs = append(f.gotIDs, id)
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.sess, nil
}

func (f *fakeServeClient) InterruptSession(_ context.Context, id string) error {
	f.interruptIDs = append(f.interruptIDs, id)
	return f.interruptErr
}

func (f *fakeServeClient) DeleteSession(_ context.Context, id string) error {
	f.deleteIDs = append(f.deleteIDs, id)
	return f.deleteErr
}

func withFakeClient(t *testing.T, f *fakeServeClient) {
	t.Helper()
	orig := newReapClient
	newReapClient = func() (sessionDeleter, error) { return f, nil }
	t.Cleanup(func() { newReapClient = orig })
}

func writeTestRecord(t *testing.T, dir string, rec predecessorRecord) string {
	t.Helper()
	path := filepath.Join(dir, constants.FilePredecessorSession)
	if err := writePredecessorRecord(path, rec); err != nil {
		t.Fatalf("writePredecessorRecord: %v", err)
	}
	return path
}

func testSession(dir string) *opencode.SessionInfo {
	s := &opencode.SessionInfo{ID: "ses_pred"}
	s.Location.Directory = dir
	return s
}

func TestParseProcStartTicksSynthetic(t *testing.T) {
	// Field 22 (starttime) sits at index 19 after the closing paren of comm.
	stat := "1234 (opencode frontend) S 1 1234 0 0 -1 4194304 100 0 0 0 5 3 0 0 20 0 8 0 987654 999"
	got, ok := parseProcStartTicks([]byte(stat))
	if !ok {
		t.Fatal("parseProcStartTicks: not ok")
	}
	if got != 987654 {
		t.Errorf("starttime = %d, want 987654", got)
	}

	// comm containing spaces and parens: parse after the LAST ')'.
	stat2 := "1 (weird ) name) S 1 1 0 0 -1 0 0 0 0 0 1 1 0 0 20 0 1 0 424242 1"
	got2, ok2 := parseProcStartTicks([]byte(stat2))
	if !ok2 || got2 != 424242 {
		t.Errorf("paren-comm parse = (%d, %v), want (424242, true)", got2, ok2)
	}

	if _, ok := parseProcStartTicks([]byte("garbage")); ok {
		t.Error("expected failure on garbage input")
	}
}

func TestParseProcStartTicksRealProcess(t *testing.T) {
	data, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Skipf("no /proc: %v", err)
	}
	got, ok := parseProcStartTicks(data)
	if !ok || got == 0 {
		t.Errorf("parseProcStartTicks(/proc/self/stat) = (%d, %v), want ok", got, ok)
	}
	if processStartTicks(os.Getpid()) != got {
		t.Error("processStartTicks disagrees with parseProcStartTicks")
	}
}

func TestFrontendLiveness(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no procfs")
	}
	self := os.Getpid()
	selfStart := processStartTicks(self)
	if selfStart == 0 {
		t.Fatal("could not read own start ticks")
	}

	cases := []struct {
		name  string
		pid   int
		start uint64
		want  string
	}{
		{"no pid recorded", 0, 0, "unknown"},
		{"negative pid", -1, 0, "unknown"},
		{"self alive matching ticks", self, selfStart, "alive"},
		{"self alive no recorded ticks", self, 0, "alive"},
		{"pid reused (ticks mismatch)", self, selfStart + 999999, "dead"},
		{"pid never existed", definitelyDeadPID, 0, "dead"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := frontendLiveness(tc.pid, tc.start); got != tc.want {
				t.Errorf("frontendLiveness(%d, %d) = %q, want %q", tc.pid, tc.start, got, tc.want)
			}
		})
	}
}

func TestCollectPredecessorRecordNoSessionID(t *testing.T) {
	t.Setenv("OPENCODE_SESSION_ID", "")
	rec, ok := collectPredecessorRecord(nil, "%1", "hq-deacon", "deacon", "/gt/deacon")
	if ok {
		t.Error("expected ok=false when OPENCODE_SESSION_ID is unset")
	}
	if rec.SessionID != "" {
		t.Errorf("expected empty record, got %+v", rec)
	}
}

func TestCollectPredecessorRecordWritesIdentity(t *testing.T) {
	t.Setenv("OPENCODE_SESSION_ID", "ses_abc123")
	rec, ok := collectPredecessorRecord(nil, "%1", "hq-deacon", "deacon", "/gt/deacon")
	if !ok {
		t.Fatal("expected ok=true")
	}
	if rec.SessionID != "ses_abc123" || rec.Directory != "/gt/deacon" ||
		rec.Role != "deacon" || rec.SessionName != "hq-deacon" || rec.RecordedAt == 0 {
		t.Errorf("unexpected record: %+v", rec)
	}
}

func TestWritePredecessorRecordRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", constants.FilePredecessorSession)
	rec := predecessorRecord{
		SessionID:  "ses_rt",
		Directory:  dir,
		PanePID:    4242,
		PaneStart:  777,
		RecordedAt: time.Now().Unix(),
	}
	if err := writePredecessorRecord(path, rec); err != nil {
		t.Fatalf("writePredecessorRecord: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var got predecessorRecord
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got != rec {
		t.Errorf("round trip = %+v, want %+v", got, rec)
	}
}

func TestSameDirectory(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	_ = os.MkdirAll(sub, 0755)

	if !sameDirectory(dir, dir) {
		t.Error("identical dirs should match")
	}
	if !sameDirectory(dir, dir+"/") {
		t.Error("trailing slash should match after Clean")
	}
	if !sameDirectory(dir, filepath.Clean(dir+"/./")) {
		t.Error("cleaned path should match")
	}
	if sameDirectory(dir, sub) {
		t.Error("different dirs should not match")
	}
	if sameDirectory("", sub) || sameDirectory(dir, "") {
		t.Error("empty dir should not match")
	}
}

func TestReapPredecessorRecord(t *testing.T) {
	type scenario struct {
		name        string
		record      predecessorRecord
		setup       func(t *testing.T, dir string, rec *predecessorRecord)
		client      *fakeServeClient
		dryRun      bool
		wantAction  string // substring match
		wantDeleted bool   // record file removed
		wantGet     int    // GetSession call count
		wantDelete  int    // DeleteSession call count
	}

	now := time.Now().Unix()
	base := predecessorRecord{
		SessionID:  "ses_pred",
		PanePID:    definitelyDeadPID,
		RecordedAt: now,
	}

	scenarios := []scenario{
		{
			name:        "no record file",
			record:      base,
			wantAction:  "no-record",
			wantDeleted: true, // file never existed; "gone" after the call
		},
		{
			name:        "invalid json removed",
			setup:       nil,
			client:      &fakeServeClient{},
			wantAction:  "invalid-record",
			wantDeleted: true,
		},
		{
			name: "stale record discarded un-deleted",
			record: predecessorRecord{
				SessionID:  "ses_old",
				PanePID:    definitelyDeadPID,
				RecordedAt: now - int64((48 * time.Hour).Seconds()),
			},
			wantAction:  "stale-record",
			wantDeleted: true,
		},
		{
			name:        "empty session id removed",
			record:      predecessorRecord{RecordedAt: now},
			wantAction:  "empty-record",
			wantDeleted: true,
		},
		{
			name: "self session never deleted",
			record: predecessorRecord{
				SessionID:  "ses_self",
				PanePID:    definitelyDeadPID,
				RecordedAt: now,
			},
			setup: func(t *testing.T, dir string, rec *predecessorRecord) {
				t.Setenv("OPENCODE_SESSION_ID", "ses_self")
			},
			client:      &fakeServeClient{},
			wantAction:  "self-session",
			wantDeleted: true,
		},
		{
			name: "frontend alive keeps session",
			record: predecessorRecord{
				SessionID:  "ses_alive",
				PanePID:    os.Getpid(),
				PaneStart:  processStartTicks(os.Getpid()),
				RecordedAt: now,
			},
			client:      &fakeServeClient{},
			wantAction:  "frontend-alive",
			wantDeleted: true,
		},
		{
			name: "frontend unknown keeps record",
			record: predecessorRecord{
				SessionID:  "ses_unknown",
				PanePID:    0,
				RecordedAt: now,
			},
			client:      &fakeServeClient{},
			wantAction:  "frontend-unknown",
			wantDeleted: false,
		},
		{
			name:   "dead frontend already gone",
			record: base,
			client: &fakeServeClient{getErr: opencode.ErrNotFound},
			setup: func(t *testing.T, dir string, rec *predecessorRecord) {
				rec.Directory = dir
			},
			wantAction:  "already-gone",
			wantDeleted: true,
			wantGet:     1,
		},
		{
			name:   "dead frontend deleted after interrupt",
			record: base,
			client: &fakeServeClient{
				interruptErr: errors.New("interrupt boom"), // best-effort; delete still proceeds
			},
			setup: func(t *testing.T, dir string, rec *predecessorRecord) {
				rec.Directory = dir
			},
			// client session directory set per-test below (needs dir)
			wantAction:  "deleted ses_pred",
			wantDeleted: true,
			wantGet:     1,
			wantDelete:  1,
		},
		{
			name:   "directory mismatch refuses delete",
			record: base,
			setup: func(t *testing.T, dir string, rec *predecessorRecord) {
				rec.Directory = dir
			},
			client: &fakeServeClient{
				sess: func() *opencode.SessionInfo {
					s := &opencode.SessionInfo{ID: "ses_pred"}
					s.Location.Directory = "/somewhere/else"
					return s
				}(),
			},
			wantAction:  "directory-mismatch",
			wantDeleted: true,
			wantGet:     1,
		},
		{
			name:   "verify failure keeps record",
			record: base,
			setup: func(t *testing.T, dir string, rec *predecessorRecord) {
				rec.Directory = dir
			},
			client:      &fakeServeClient{getErr: errors.New("serve hiccup")},
			wantAction:  "verify-failed",
			wantDeleted: false,
			wantGet:     1,
		},
		{
			name:   "delete failure keeps record",
			record: base,
			setup: func(t *testing.T, dir string, rec *predecessorRecord) {
				rec.Directory = dir
			},
			client: &fakeServeClient{
				sess:      testSession("/placeholder"),
				deleteErr: errors.New("delete boom"),
			},
			wantAction:  "delete-failed",
			wantDeleted: false,
			wantGet:     1,
			wantDelete:  1,
		},
		{
			name:        "dry run does not touch serve",
			record:      base,
			setup:       nil,
			client:      &fakeServeClient{},
			dryRun:      true,
			wantAction:  "dry-run",
			wantDeleted: false,
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			dir := t.TempDir()
			rec := sc.record
			if sc.setup != nil {
				sc.setup(t, dir, &rec)
			}

			var path string
			if sc.name == "invalid json removed" {
				path = filepath.Join(dir, constants.FilePredecessorSession)
				_ = os.WriteFile(path, []byte("{not json"), 0644)
			} else if sc.name != "no record file" {
				path = writeTestRecord(t, dir, rec)
			} else {
				path = filepath.Join(dir, constants.FilePredecessorSession) // does not exist
			}

			// The "deleted after interrupt" scenario needs the fake session
			// directory to match the record directory; patch it here.
			if sc.name == "dead frontend deleted after interrupt" {
				sess := testSession(dir)
				sc.client.sess = sess
			}
			// "delete failure" scenario: session dir must match record dir.
			if sc.name == "delete failure keeps record" {
				sc.client.sess = testSession(dir)
			}

			if sc.client != nil {
				withFakeClient(t, sc.client)
			}

			var log strings.Builder
			action, err := reapPredecessorRecord(path, sc.dryRun, &log)
			if err != nil {
				t.Fatalf("reapPredecessorRecord returned error: %v", err)
			}
			if !strings.Contains(action, sc.wantAction) {
				t.Errorf("action = %q, want containing %q", action, sc.wantAction)
			}

			_, statErr := os.Stat(path)
			recordGone := os.IsNotExist(statErr)
			if recordGone != sc.wantDeleted {
				t.Errorf("record file removed = %v, want %v (action %q)", recordGone, sc.wantDeleted, action)
			}
			if sc.client != nil {
				if len(sc.client.gotIDs) != sc.wantGet {
					t.Errorf("GetSession calls = %d, want %d", len(sc.client.gotIDs), sc.wantGet)
				}
				if len(sc.client.deleteIDs) != sc.wantDelete {
					t.Errorf("DeleteSession calls = %d, want %d", len(sc.client.deleteIDs), sc.wantDelete)
				}
			}
		})
	}
}

func TestReapPredecessorRecordWritesAuditLog(t *testing.T) {
	dir := t.TempDir()
	rec := predecessorRecord{
		SessionID:  "ses_audit",
		Directory:  dir,
		PanePID:    definitelyDeadPID,
		RecordedAt: time.Now().Unix(),
	}
	path := writeTestRecord(t, dir, rec)
	withFakeClient(t, &fakeServeClient{
		sess: func() *opencode.SessionInfo {
			s := &opencode.SessionInfo{ID: "ses_audit"}
			s.Location.Directory = dir
			return s
		}(),
	})

	action, err := reapPredecessorRecord(path, false, os.Stderr)
	if err != nil {
		t.Fatalf("reap: %v", err)
	}
	if !strings.Contains(action, "deleted") {
		t.Fatalf("action = %q", action)
	}
	logPath := filepath.Join(dir, constants.FileHandoffReapLog)
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("audit log missing: %v", err)
	}
	if !strings.Contains(string(data), "ses_audit") {
		t.Errorf("audit log does not mention session: %s", data)
	}
}

func TestHandoffReapCmdRequiresFile(t *testing.T) {
	handoffReapFile = ""
	handoffReapDryRun = false
	if err := runHandoffReap(nil, nil); err == nil {
		t.Error("expected error when --file is empty")
	}
}

func TestHandoffReapCmdMissingFileIsNoOp(t *testing.T) {
	dir := t.TempDir()
	handoffReapFile = filepath.Join(dir, "does-not-exist.json")
	handoffReapDryRun = false
	// runHandoffReap prints to stderr; best-effort contract => nil error.
	if err := runHandoffReap(nil, nil); err != nil {
		t.Errorf("missing record should be a no-op, got %v", err)
	}
}

func TestBuildRestartCommandIncludesReapPreamble(t *testing.T) {
	setupHandoffTestRegistry(t)

	origCwd, _ := os.Getwd()
	origGTAgent := os.Getenv("GT_AGENT")
	origTownRoot := os.Getenv("GT_TOWN_ROOT")
	origRoot := os.Getenv("GT_ROOT")

	townRoot := t.TempDir()
	t.Cleanup(func() {
		_ = os.Chdir(origCwd)
		_ = os.Setenv("GT_AGENT", origGTAgent)
		_ = os.Setenv("GT_TOWN_ROOT", origTownRoot)
		_ = os.Setenv("GT_ROOT", origRoot)
	})
	rigPath := filepath.Join(townRoot, "gastown")
	witnessDir := filepath.Join(rigPath, "witness")
	if err := os.MkdirAll(filepath.Join(townRoot, "mayor"), 0755); err != nil {
		t.Fatalf("mkdir mayor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(townRoot, "mayor", "town.json"), []byte(`{"name":"gastown"}`), 0644); err != nil {
		t.Fatalf("write town.json: %v", err)
	}
	if err := os.MkdirAll(witnessDir, 0755); err != nil {
		t.Fatalf("mkdir witness: %v", err)
	}
	townSettings := config.NewTownSettings()
	townSettings.DefaultAgent = "claude"
	if err := config.SaveTownSettings(config.TownSettingsPath(townRoot), townSettings); err != nil {
		t.Fatalf("SaveTownSettings: %v", err)
	}
	if err := config.SaveRigSettings(config.RigSettingsPath(rigPath), config.NewRigSettings()); err != nil {
		t.Fatalf("SaveRigSettings: %v", err)
	}

	_ = os.Setenv("GT_AGENT", "")
	_ = os.Setenv("GT_TOWN_ROOT", "")
	_ = os.Setenv("GT_ROOT", "")
	if err := os.Chdir(witnessDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}

	cmd, err := buildRestartCommand("gt-witness")
	if err != nil {
		t.Fatalf("buildRestartCommand: %v", err)
	}

	workDir, err := sessionWorkDir("gt-witness", townRoot)
	if err != nil {
		t.Fatalf("sessionWorkDir: %v", err)
	}
	recordPath := filepath.Join(workDir, constants.DirRuntime, constants.FilePredecessorSession)

	if !strings.Contains(cmd, "handoff-reap --file '"+recordPath+"'") {
		t.Errorf("restart command missing reap preamble for %q:\n%s", recordPath, cmd)
	}
	reapIdx := strings.Index(cmd, "handoff-reap")
	execIdx := strings.Index(cmd, "exec ")
	if reapIdx < 0 || execIdx < 0 || reapIdx > execIdx {
		t.Errorf("preamble must run before exec (reap=%d, exec=%d):\n%s", reapIdx, execIdx, cmd)
	}
	// Preamble must never block the runtime: output discarded, best-effort.
	if !strings.Contains(cmd, "handoff-reap --file '"+recordPath+"' >/dev/null 2>&1; ") {
		t.Errorf("preamble not best-effort shaped:\n%s", cmd)
	}
}
