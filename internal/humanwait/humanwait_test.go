package humanwait

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/beads"
)

func markedIssue(id, title string, labels ...string) *beads.Issue {
	return &beads.Issue{
		ID:        id,
		Title:     title,
		Status:    "open",
		Priority:  1,
		Labels:    append([]string{MarkerLabel}, labels...),
		CreatedAt: "2026-12-01T09:40:00Z",
	}
}

func TestBuildItems_ExplicitMarkerOnly(t *testing.T) {
	// The queue admits ONLY beads carrying MarkerLabel. An issue without the
	// label must be rejected even if it appears in the scanned list (the
	// explicit-marker guarantee must hold at every layer).
	issues := map[string][]*beads.Issue{
		"hq": {
			markedIssue("hq-aaa", "needs human"),
			{ID: "hq-bbb", Title: "unlabeled", Status: "open", Labels: []string{"bug"}},
			nil,
		},
	}
	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)
	items := BuildItems(issues, nil, now, DefaultStaleAfter)
	if len(items) != 1 {
		t.Fatalf("got %d items, want 1 (only the labeled bead)", len(items))
	}
	if items[0].BeadID != "hq-aaa" {
		t.Errorf("BeadID = %q, want hq-aaa", items[0].BeadID)
	}
	if items[0].CorrID() != "hq-aaa" {
		t.Errorf("CorrID = %q, want hq-aaa (bead ID is the correlation id)", items[0].CorrID())
	}
}

func TestBuildItems_AgeAndStale(t *testing.T) {
	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)

	t.Run("no state: age falls back to created_at", func(t *testing.T) {
		// Created 2026-12-01 → 16 days old at `now` → stale (>= 48h).
		items := BuildItems(map[string][]*beads.Issue{
			"hq": {markedIssue("hq-3xd", "gt beads store missing")},
		}, nil, now, DefaultStaleAfter)
		if len(items) != 1 {
			t.Fatalf("got %d items", len(items))
		}
		it := items[0]
		if !it.Stale {
			t.Errorf("item aged 16d should be stale")
		}
		if it.Age < 15*24*time.Hour {
			t.Errorf("Age = %v, want >= 15d", it.Age)
		}
	})

	t.Run("state first_seen wins over created_at", func(t *testing.T) {
		// Bead created long ago but marked yesterday → age 1d → NOT stale.
		firstSeen := now.Add(-24 * time.Hour)
		state := &State{Items: map[string]*StateItem{
			StateKey("hq", "hq-new"): {FirstSeen: firstSeen, LastSeen: firstSeen},
		}}
		items := BuildItems(map[string][]*beads.Issue{
			"hq": {markedIssue("hq-new", "freshly marked")},
		}, state, now, DefaultStaleAfter)
		if len(items) != 1 {
			t.Fatalf("got %d items", len(items))
		}
		it := items[0]
		if it.Stale {
			t.Errorf("item first seen 24h ago should not be stale, age=%v", it.Age)
		}
		if it.FirstSeen.IsZero() {
			t.Errorf("FirstSeen should be carried from state")
		}
	})

	t.Run("48h boundary", func(t *testing.T) {
		firstSeen := now.Add(-48 * time.Hour)
		state := &State{Items: map[string]*StateItem{
			StateKey("hq", "hq-edge"): {FirstSeen: firstSeen},
		}}
		items := BuildItems(map[string][]*beads.Issue{
			"hq": {markedIssue("hq-edge", "exactly 48h")},
		}, state, now, DefaultStaleAfter)
		if !items[0].Stale {
			t.Errorf("age exactly at 48h threshold should be stale")
		}
	})
}

func TestSortItems_OldestFirst(t *testing.T) {
	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)
	// Same age → deterministic tiebreak by store then bead ID.
	items := []Item{
		{Store: "game", BeadID: "ga-zzz", Age: time.Hour},
		{Store: "hq", BeadID: "hq-aaa", Age: 48 * time.Hour},
		{Store: "hq", BeadID: "hq-bbb", Age: 48 * time.Hour},
		{Store: "game", BeadID: "ga-aaa", Age: time.Hour},
	}
	SortItems(items)
	want := []string{"hq/hq-aaa", "hq/hq-bbb", "game/ga-aaa", "game/ga-zzz"}
	got := []string{}
	for _, it := range items {
		got = append(got, it.Store+"/"+it.BeadID)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sort order = %v, want %v", got, want)
		}
	}
	_ = now
}

func TestUpdateState_Lifecycle(t *testing.T) {
	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)
	state := newState()

	items := []Item{
		{Store: "hq", BeadID: "hq-aaa", Stale: false},
		{Store: "game", BeadID: "ga-bbb", Stale: true},
	}
	newCount, resolved := UpdateState(state, items, now, DefaultCycleLogCap)
	if newCount != 2 || resolved != 0 {
		t.Fatalf("cycle 1: new=%d resolved=%d, want 2/0", newCount, resolved)
	}
	if state.Cycle != 1 {
		t.Errorf("Cycle = %d, want 1", state.Cycle)
	}
	si := state.Items[StateKey("hq", "hq-aaa")]
	if si == nil || !si.FirstSeen.Equal(now) {
		t.Errorf("first-seen not recorded: %+v", si)
	}

	// Cycle 2: hq-aaa resolved (gone), ga-bbb still there, hq-ccc new.
	later := now.Add(time.Hour)
	items2 := []Item{
		{Store: "game", BeadID: "ga-bbb", Stale: true},
		{Store: "hq", BeadID: "hq-ccc", Stale: false},
	}
	newCount, resolved = UpdateState(state, items2, later, DefaultCycleLogCap)
	if newCount != 1 || resolved != 1 {
		t.Fatalf("cycle 2: new=%d resolved=%d, want 1/1", newCount, resolved)
	}
	if _, ok := state.Items[StateKey("hq", "hq-aaa")]; ok {
		t.Errorf("resolved item should be dropped from state")
	}
	if si := state.Items[StateKey("game", "ga-bbb")]; si == nil || !si.LastSeen.Equal(later) {
		t.Errorf("last-seen not refreshed: %+v", si)
	}
	if state.Cycle != 2 {
		t.Errorf("Cycle = %d, want 2", state.Cycle)
	}
	if len(state.Log) != 2 {
		t.Fatalf("log len = %d, want 2", len(state.Log))
	}
	if state.Log[0].Cycle != 2 || state.Log[1].Cycle != 1 {
		t.Errorf("log should be newest-first: %+v", state.Log)
	}
	if state.Log[0].New != 1 || state.Log[0].Resolved != 1 {
		t.Errorf("log entry counts wrong: %+v", state.Log[0])
	}
}

func TestUpdateState_LogCap_Rolling(t *testing.T) {
	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)
	state := newState()
	cap := 3
	for i := 0; i < 10; i++ {
		UpdateState(state, nil, now.Add(time.Duration(i)*time.Hour), cap)
	}
	if len(state.Log) != cap {
		t.Fatalf("log len = %d, want cap %d", len(state.Log), cap)
	}
	// Newest first, oldest dropped.
	if state.Log[0].Cycle != 10 {
		t.Errorf("newest entry = #%d, want #10", state.Log[0].Cycle)
	}
	if state.Log[cap-1].Cycle != 8 {
		t.Errorf("oldest kept entry = #%d, want #8", state.Log[cap-1].Cycle)
	}
}

func TestRenderDigest_TopNCapAndTotal(t *testing.T) {
	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)
	var items []Item
	for i := 0; i < 25; i++ {
		age := time.Duration(25-i) * 24 * time.Hour // i=0 oldest (25d) … i=24 newest (1d)
		items = append(items, Item{
			Store:    "hq",
			BeadID:   fmt.Sprintf("hq-item-%02d", i),
			Title:    fmt.Sprintf("item %02d", i),
			Priority: 2,
			Age:      age,
			Stale:    age >= DefaultStaleAfter, // 48h expiry
		})
	}
	SortItems(items)

	staleTotal := 0
	for _, it := range items {
		if it.Stale {
			staleTotal++
		}
	}

	state := newState()
	state.Cycle = 42
	state.Log = []CycleLogEntry{{At: now, Cycle: 42, Total: 25, Stale: staleTotal, New: 0, Resolved: 0}}

	body := RenderDigest(items, state, DefaultTopN, DefaultStaleAfter, now)

	if !strings.Contains(body, "**25 total**") {
		t.Errorf("digest must render total count, got:\n%s", body)
	}
	if !strings.Contains(body, fmt.Sprintf("%d stale", staleTotal)) {
		t.Errorf("digest must render stale count (%d)", staleTotal)
	}
	if !strings.Contains(body, "(cap 10)") {
		t.Errorf("digest must state the cap")
	}
	if !strings.Contains(body, "(+15 beyond cap") {
		t.Errorf("digest must render overflow count, got:\n%s", body)
	}
	// Exactly topN numbered items rendered.
	numbered := 0
	for _, line := range strings.Split(body, "\n") {
		if len(line) > 2 && line[0] >= '0' && line[0] <= '9' && strings.Contains(line, "] ") {
			numbered++
		}
	}
	if numbered != DefaultTopN {
		t.Errorf("rendered %d numbered items, want %d", numbered, DefaultTopN)
	}
	// Stale items lead (oldest first) and carry the STALE tag.
	if !strings.Contains(body, "STALE") {
		t.Errorf("stale items must carry the STALE tag, got:\n%s", body)
	}
	queueSection := body[strings.Index(body, "## Queue"):]
	queueSection = queueSection[:strings.Index(queueSection, "## Cycle log")]
	if strings.Index(queueSection, "STALE") < 0 {
		t.Errorf("STALE tag should appear within the queue section")
	}
	// The oldest item (25d, stale) leads the queue.
	if !strings.Contains(queueSection, "1. [hq-item-00] STALE") {
		t.Errorf("oldest stale item should lead the queue, got:\n%s", queueSection)
	}
	// Cycle log rendered.
	if !strings.Contains(body, "#42 total=25") {
		t.Errorf("cycle log entry missing")
	}
	// Explicit-marker statement present (law-bearing copy).
	if !strings.Contains(body, "blocked-on-human") {
		t.Errorf("digest must document the explicit marker convention")
	}
}

func TestRenderDigest_EmptyQueue(t *testing.T) {
	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)
	body := RenderDigest(nil, newState(), DefaultTopN, DefaultStaleAfter, now)
	if !strings.Contains(body, "**0 total**") {
		t.Errorf("empty digest must render zero total")
	}
	if !strings.Contains(body, "empty") {
		t.Errorf("empty digest must say the queue is empty")
	}
}

func TestRenderMarker(t *testing.T) {
	t.Run("empty queue → no line", func(t *testing.T) {
		if got := RenderMarker(nil); got != "" {
			t.Errorf("empty queue must render no marker line, got %q", got)
		}
	})
	t.Run("single item", func(t *testing.T) {
		items := []Item{{Store: "hq", BeadID: "hq-3xd", Age: 9 * 24 * time.Hour, Stale: true}}
		got := RenderMarker(items)
		if !strings.Contains(got, "1 bead(s) blocked on human") {
			t.Errorf("marker missing count: %q", got)
		}
		if !strings.Contains(got, "1 stale") {
			t.Errorf("marker missing stale note: %q", got)
		}
		if !strings.Contains(got, "[hq-3xd]") {
			t.Errorf("marker missing correlation id: %q", got)
		}
		if strings.Contains(got, "more)") {
			t.Errorf("single item should not render +N more: %q", got)
		}
	})
	t.Run("multiple items", func(t *testing.T) {
		items := []Item{
			{Store: "hq", BeadID: "hq-aaa", Age: 3 * 24 * time.Hour, Stale: true},
			{Store: "game", BeadID: "ga-bbb", Age: 2 * time.Hour},
		}
		got := RenderMarker(items)
		if !strings.Contains(got, "2 bead(s)") {
			t.Errorf("marker missing count: %q", got)
		}
		if !strings.Contains(got, "(+1 more)") {
			t.Errorf("marker missing overflow: %q", got)
		}
		if !strings.Contains(got, "[hq-aaa]") {
			t.Errorf("marker should name the oldest item: %q", got)
		}
	})
}

func TestStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "humanwait-state.json")

	missing, err := LoadState(path)
	if err != nil {
		t.Fatalf("LoadState on missing file: %v", err)
	}
	if len(missing.Items) != 0 || missing.Cycle != 0 {
		t.Fatalf("missing file should yield fresh state: %+v", missing)
	}

	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)
	st := newState()
	st.Cycle = 3
	st.Items[StateKey("hq", "hq-aaa")] = &StateItem{FirstSeen: now, LastSeen: now, Title: "x"}
	st.Log = []CycleLogEntry{{At: now, Cycle: 3, Total: 1}}

	if err := SaveState(path, st); err != nil {
		t.Fatalf("SaveState: %v", err)
	}
	loaded, err := LoadState(path)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if loaded.Cycle != 3 {
		t.Errorf("Cycle = %d, want 3", loaded.Cycle)
	}
	if loaded.Items[StateKey("hq", "hq-aaa")] == nil {
		t.Errorf("items lost in round trip")
	}
	if len(loaded.Log) != 1 || loaded.Log[0].Cycle != 3 {
		t.Errorf("log lost in round trip: %+v", loaded.Log)
	}

	// Corrupt file → fresh state, no error (never wedge).
	if err := os.WriteFile(path, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh, err := LoadState(path)
	if err != nil {
		t.Fatalf("LoadState on corrupt file should not error: %v", err)
	}
	if len(fresh.Items) != 0 {
		t.Errorf("corrupt file should yield fresh state")
	}

	// Wrong schema version → fresh state.
	if err := os.WriteFile(path, []byte(`{"version":999,"items":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	v999, err := LoadState(path)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if v999.Version != StateVersion {
		t.Errorf("version = %d, want reset to %d", v999.Version, StateVersion)
	}
}

func TestItemsFromState(t *testing.T) {
	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)
	st := &State{Items: map[string]*StateItem{
		"hq/hq-old":   {FirstSeen: now.Add(-72 * time.Hour)},
		"game/ga-new": {FirstSeen: now.Add(-1 * time.Hour)},
		"hq/hq-bad":   {}, // zero first-seen → skipped
	}}
	items := ItemsFromState(st, now, DefaultStaleAfter)
	if len(items) != 2 {
		t.Fatalf("got %d items, want 2 (zero-anchor skipped)", len(items))
	}
	if items[0].BeadID != "hq-old" || !items[0].Stale {
		t.Errorf("oldest stale item should lead: %+v", items[0])
	}
	if items[1].Stale {
		t.Errorf("fresh item should not be stale: %+v", items[1])
	}
}

func TestRunCycle_DryRun_NoWrites(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)

	scan := func(ref StoreRef) ([]*beads.Issue, error) {
		if ref.Name == "hq" {
			return []*beads.Issue{markedIssue("hq-3xd", "gt beads store missing")}, nil
		}
		return nil, nil
	}

	res, err := RunCycle(CycleOptions{
		TownRoot: dir,
		Stores:   []StoreRef{{Name: "hq", Dir: filepath.Join(dir, ".beads")}},
		DryRun:   true,
		Now:      now,
		Scan:     scan,
	})
	if err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].BeadID != "hq-3xd" {
		t.Fatalf("unexpected items: %+v", res.Items)
	}
	if res.NewCount != 1 {
		t.Errorf("NewCount = %d, want 1", res.NewCount)
	}
	if res.DigestBeadID != "" {
		t.Errorf("dry-run must not touch beads, got %q", res.DigestBeadID)
	}
	// No state file written.
	if _, err := os.Stat(StatePath(dir)); !os.IsNotExist(err) {
		t.Errorf("dry-run wrote state file")
	}
	if !strings.Contains(res.DigestBody, "hq-3xd") {
		t.Errorf("digest body missing item")
	}
}

func TestRunCycle_StoreErrorIsSoft(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)

	scan := func(ref StoreRef) ([]*beads.Issue, error) {
		if ref.Name == "broken" {
			return nil, os.ErrNotExist
		}
		return nil, nil
	}

	// RunCycle with a failing store still completes the cycle (state saved),
	// surfacing the scan error alongside the result. Digest bead update will
	// fail too (no real store) — that's fine, we only check the scan error.
	res, err := RunCycle(CycleOptions{
		TownRoot: dir,
		Stores: []StoreRef{
			{Name: "broken", Dir: filepath.Join(dir, "nope")},
			{Name: "hq", Dir: filepath.Join(dir, ".beads")},
		},
		Now:  now,
		Scan: scan,
	})
	if res == nil {
		t.Fatal("RunCycle returned nil result")
	}
	if err == nil {
		t.Fatalf("expected soft error mentioning scan failure")
	}
	if !strings.Contains(err.Error(), "broken") {
		t.Errorf("error should mention the failing store: %v", err)
	}
	if len(res.ScanErrors) != 1 {
		t.Errorf("ScanErrors = %v, want 1", res.ScanErrors)
	}
	// State was still persisted (queue empty).
	if _, err := os.Stat(StatePath(dir)); err != nil {
		t.Errorf("state should be persisted despite store errors: %v", err)
	}
}

func TestDiscoverStores(t *testing.T) {
	dir := t.TempDir()

	// hq store.
	hqDir := filepath.Join(dir, ".beads")
	if err := os.MkdirAll(hqDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hqDir, "metadata.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// routes.jsonl pointing at a gastown store + a rig.
	routes := "{\"prefix\":\"hq-\",\"path\":\".\"}\n{\"prefix\":\"gt-\",\"path\":\"gastown\"}\n{\"prefix\":\"ga-\",\"path\":\"game\"}\n"
	if err := os.WriteFile(filepath.Join(hqDir, "routes.jsonl"), []byte(routes), 0o600); err != nil {
		t.Fatal(err)
	}
	gtDir := filepath.Join(dir, "gastown", ".beads")
	if err := os.MkdirAll(gtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gtDir, "config.yaml"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// game store uses the canonical mayor/rig layout.
	gameDir := filepath.Join(dir, "game", "mayor", "rig", ".beads")
	if err := os.MkdirAll(gameDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gameDir, "metadata.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// rigs.json registers game (already covered by route → dedup) + unknown
	// (no store → skipped).
	rigs := `{"version":1,"rigs":{"game":{"git_url":"x","added_at":"2026-01-01T00:00:00Z"},"ghost":{"git_url":"y","added_at":"2026-01-01T00:00:00Z"}}}`
	mayorDir := filepath.Join(dir, "mayor")
	if err := os.MkdirAll(mayorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mayorDir, "rigs.json"), []byte(rigs), 0o600); err != nil {
		t.Fatal(err)
	}

	refs := DiscoverStores(dir)
	got := map[string]string{}
	for _, r := range refs {
		got[r.Name] = r.Dir
	}
	if got["hq"] != hqDir {
		t.Errorf("hq store missing: %v", got)
	}
	if got["gastown"] != gtDir {
		t.Errorf("gastown store (route-only) missing: %v", got)
	}
	if got["game"] != gameDir {
		t.Errorf("game store missing or wrong layout resolution: %v", got)
	}
	if _, ok := got["ghost"]; ok {
		t.Errorf("ghost rig without a store should be skipped: %v", got)
	}
	// game must appear exactly once despite route + rigs.json.
	count := 0
	for _, r := range refs {
		if r.Name == "game" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("game store dedup failed: %d entries", count)
	}
}

func TestFormatDuration(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{0, "0s"},
		{-time.Hour, "0s"},
		{30 * time.Second, "30s"},
		{45 * time.Minute, "45m"},
		{3*time.Hour + 12*time.Minute, "3h12m"},
		{2 * time.Hour, "2h"},
		{24*time.Hour + 3*time.Hour, "1d3h"},
		{9 * 24 * time.Hour, "9d"},
	}
	for _, c := range cases {
		if got := formatDuration(c.d); got != c.want {
			t.Errorf("formatDuration(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

func TestParseTime(t *testing.T) {
	if !parseTime("").IsZero() {
		t.Errorf("empty string should parse to zero time")
	}
	if !parseTime("garbage").IsZero() {
		t.Errorf("garbage should parse to zero time")
	}
	tt := parseTime("2026-12-01T09:40:00Z")
	if tt.IsZero() || tt.Year() != 2026 {
		t.Errorf("RFC3339 parse failed: %v", tt)
	}
	if parseTime("2026-12-01").IsZero() {
		t.Errorf("date-only parse failed")
	}
}

// Ensure State JSON shape is stable (dashboard/state consumers may read it).
func TestStateJSONShape(t *testing.T) {
	st := newState()
	st.Cycle = 1
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"version", "updated_at", "cycle", "items"} {
		if _, ok := m[key]; !ok {
			t.Errorf("state JSON missing key %q: %s", key, data)
		}
	}
}
