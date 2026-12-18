package orphanreap

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/opencode"
)

// definitelyDeadPID is a PID that can never exist on Linux (above any
// pid_max) — used to force the "dead" liveness branch without racing real
// processes.
const definitelyDeadPID = 2147483647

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

func fixedClient(c SessionDeleter) func() (SessionDeleter, error) {
	return func() (SessionDeleter, error) { return c, nil }
}

func writeTestRecord(t *testing.T, dir string, rec Record) string {
	t.Helper()
	path := filepath.Join(dir, constants.FilePredecessorSession)
	if err := WriteRecord(path, rec); err != nil {
		t.Fatalf("WriteRecord: %v", err)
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
	got, ok := ParseProcStartTicks([]byte(stat))
	if !ok {
		t.Fatal("ParseProcStartTicks: not ok")
	}
	if got != 987654 {
		t.Errorf("starttime = %d, want 987654", got)
	}

	// comm containing spaces and parens: parse after the LAST ')'.
	stat2 := []byte("1 (weird ) name) S 1 1 0 0 -1 0 0 0 0 0 1 1 0 0 20 0 1 0 424242 1")
	got2, ok2 := ParseProcStartTicks(stat2)
	if !ok2 || got2 != 424242 {
		t.Errorf("paren-comm parse = (%d, %v), want (424242, true)", got2, ok2)
	}

	if _, ok := ParseProcStartTicks([]byte("garbage")); ok {
		t.Error("expected failure on garbage input")
	}
}

func TestParseProcStartTicksRealProcess(t *testing.T) {
	data, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Skipf("no /proc: %v", err)
	}
	got, ok := ParseProcStartTicks(data)
	if !ok || got == 0 {
		t.Errorf("ParseProcStartTicks(/proc/self/stat) = (%d, %v), want ok", got, ok)
	}
	if ProcessStartTicks(os.Getpid()) != got {
		t.Error("ProcessStartTicks disagrees with ParseProcStartTicks")
	}
}

func TestProcessStartEpochRealProcess(t *testing.T) {
	if _, err := os.Stat("/proc/stat"); err != nil {
		t.Skip("no procfs")
	}
	// The test binary started seconds ago; the epoch conversion must land
	// within a generous window of now.
	start, ok := ProcessStartEpoch(os.Getpid())
	if !ok {
		t.Fatal("ProcessStartEpoch(self): not ok")
	}
	delta := time.Since(start)
	if delta < 0 || delta > 10*time.Minute {
		t.Errorf("ProcessStartEpoch(self) delta = %s, want 0..10m", delta)
	}
	if _, ok := ProcessStartEpoch(definitelyDeadPID); ok {
		t.Error("ProcessStartEpoch(dead pid): expected ok=false")
	}
}

func TestFrontendLiveness(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no procfs")
	}
	self := os.Getpid()
	selfStart := ProcessStartTicks(self)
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
			if got := FrontendLiveness(tc.pid, tc.start); got != tc.want {
				t.Errorf("FrontendLiveness(%d, %d) = %q, want %q", tc.pid, tc.start, got, tc.want)
			}
		})
	}
}

func TestWriteRecordRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", constants.FilePredecessorSession)
	rec := Record{
		SessionID:  "ses_rt",
		Directory:  dir,
		PanePID:    4242,
		PaneStart:  777,
		RecordedAt: time.Now().Unix(),
	}
	if err := WriteRecord(path, rec); err != nil {
		t.Fatalf("WriteRecord: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var got Record
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got != rec {
		t.Errorf("round trip = %+v, want %+v", got, rec)
	}
}

func TestRecordPathIn(t *testing.T) {
	p := RecordPathIn("/gt/deacon")
	if !strings.HasSuffix(p, filepath.Join(".runtime", "predecessor-session.json")) {
		t.Errorf("RecordPathIn = %q", p)
	}
}

func TestSameDirectory(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	_ = os.MkdirAll(sub, 0755)

	if !SameDirectory(dir, dir) {
		t.Error("identical dirs should match")
	}
	if !SameDirectory(dir, dir+"/") {
		t.Error("trailing slash should match after Clean")
	}
	if !SameDirectory(dir, filepath.Clean(dir+"/./")) {
		t.Error("cleaned path should match")
	}
	if SameDirectory(dir, sub) {
		t.Error("different dirs should not match")
	}
	if SameDirectory("", sub) || SameDirectory(dir, "") {
		t.Error("empty dir should not match")
	}
}

func TestReap(t *testing.T) {
	type scenario struct {
		name           string
		record         Record
		setup          func(t *testing.T, dir string, rec *Record)
		client         *fakeServeClient
		dryRun         bool
		currentSession string // caller's own session id (self-session gate)
		wantAction     string // substring match
		wantDeleted    bool   // record file removed
		wantGet        int    // GetSession call count
		wantDelete     int    // DeleteSession call count
	}

	now := time.Now().Unix()
	base := Record{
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
			record: Record{
				SessionID:  "ses_old",
				PanePID:    definitelyDeadPID,
				RecordedAt: now - int64((48 * time.Hour).Seconds()),
			},
			wantAction:  "stale-record",
			wantDeleted: true,
		},
		{
			name:        "empty session id removed",
			record:      Record{RecordedAt: now},
			wantAction:  "empty-record",
			wantDeleted: true,
		},
		{
			name: "self session never deleted",
			record: Record{
				SessionID:  "ses_self",
				PanePID:    definitelyDeadPID,
				RecordedAt: now,
			},
			setup: func(t *testing.T, dir string, rec *Record) {
				rec.Directory = dir
			},
			client:         &fakeServeClient{},
			currentSession: "ses_self",
			wantAction:     "self-session",
			wantDeleted:    true,
		},
		{
			name: "frontend alive keeps session",
			record: Record{
				SessionID:  "ses_alive",
				PanePID:    os.Getpid(),
				PaneStart:  ProcessStartTicks(os.Getpid()),
				RecordedAt: now,
			},
			client:      &fakeServeClient{},
			wantAction:  "frontend-alive",
			wantDeleted: true,
		},
		{
			name: "frontend unknown keeps record",
			record: Record{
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
			setup: func(t *testing.T, dir string, rec *Record) {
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
			setup: func(t *testing.T, dir string, rec *Record) {
				rec.Directory = dir
			},
			wantAction:  "deleted ses_pred",
			wantDeleted: true,
			wantGet:     1,
			wantDelete:  1,
		},
		{
			name:   "directory mismatch refuses delete",
			record: base,
			setup: func(t *testing.T, dir string, rec *Record) {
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
			setup: func(t *testing.T, dir string, rec *Record) {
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
			setup: func(t *testing.T, dir string, rec *Record) {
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
				sc.client.sess = testSession(dir)
			}
			// "delete failure" scenario: session dir must match record dir.
			if sc.name == "delete failure keeps record" {
				sc.client.sess = testSession(dir)
			}

			var log strings.Builder
			action, err := Reap(path, sc.dryRun, &log, fixedClient(sc.client), sc.currentSession)
			if err != nil {
				t.Fatalf("Reap returned error: %v", err)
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

func TestReapWritesAuditLog(t *testing.T) {
	dir := t.TempDir()
	rec := Record{
		SessionID:  "ses_audit",
		Directory:  dir,
		PanePID:    definitelyDeadPID,
		RecordedAt: time.Now().Unix(),
	}
	path := writeTestRecord(t, dir, rec)

	action, err := Reap(path, false, os.Stderr, fixedClient(&fakeServeClient{
		sess: func() *opencode.SessionInfo {
			s := &opencode.SessionInfo{ID: "ses_audit"}
			s.Location.Directory = dir
			return s
		}(),
	}), "")
	if err != nil {
		t.Fatalf("Reap: %v", err)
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

func TestCorrelatePaneSessions(t *testing.T) {
	paneStart := time.Date(2026, 12, 16, 7, 8, 32, 0, time.UTC)
	tol := DefaultCorrelationTolerance

	mk := func(id, dir string, createdMS int64) opencode.SessionInfo {
		var s opencode.SessionInfo
		s.ID = id
		s.Location.Directory = dir
		s.Time.Created = createdMS
		return s
	}
	baseMS := paneStart.UnixMilli()

	sessions := []opencode.SessionInfo{
		// Wrong directory — never a candidate.
		mk("ses_wrongdir", "/gt/mayor", baseMS+1000),
		// In window, same dir — candidate (the pane-bound one).
		mk("ses_bound", "/gt/deacon", baseMS+1000),
		// In window, same dir, created later — echo-wake candidate.
		mk("ses_echo", "/gt/deacon", baseMS+8000),
		// Out of window (too late) — not a candidate.
		mk("ses_late", "/gt/deacon", baseMS+int64(60*time.Second/time.Millisecond)),
		// Out of window (before pane start) — earlier generation, not a candidate.
		mk("ses_early", "/gt/deacon", baseMS-int64(60*time.Second/time.Millisecond)),
		// Created just BEFORE pane start (sub-second): impossible for the
		// pane's own frontend — must not be captured even though the old
		// absolute-diff window would have included it.
		mk("ses_prepane", "/gt/deacon", baseMS-500),
		// Same dir, no created time — not a candidate.
		mk("ses_nocreated", "/gt/deacon", 0),
	}

	got := CorrelatePaneSessions(sessions, "/gt/deacon", paneStart, tol)
	if len(got) != 2 {
		t.Fatalf("candidates = %d, want 2: %+v", len(got), got)
	}
	// Sorted created-at ascending: bound session first, echo second.
	if got[0].ID != "ses_bound" || got[1].ID != "ses_echo" {
		t.Errorf("order = [%s %s], want [ses_bound ses_echo]", got[0].ID, got[1].ID)
	}

	// Zero pane start — cannot correlate.
	if c := CorrelatePaneSessions(sessions, "/gt/deacon", time.Time{}, tol); c != nil {
		t.Errorf("zero paneStart should yield nil, got %d candidates", len(c))
	}
	// Tolerance boundary: a session exactly at the tolerance is included.
	edge := []opencode.SessionInfo{mk("ses_edge", "/gt/deacon", baseMS+int64(tol/time.Millisecond))}
	if c := CorrelatePaneSessions(edge, "/gt/deacon", paneStart, tol); len(c) != 1 {
		t.Errorf("tolerance boundary candidate missing: %d", len(c))
	}
}
