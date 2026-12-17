// Package humanwait implements the blocked-on-human push path (ga-vvw).
//
// A zero-LLM standing job queries open beads carrying an EXPLICIT
// blocked-on-human marker (the "blocked-on-human" label) and surfaces them:
//
//   - (a) a daily digest bead on the human dashboard — ONE rolling bead,
//     append-only cycle log, capped at top-N items + total count
//     (digest-collapse pattern: no per-cycle bead minting);
//   - (b) a one-line marker at session start (gt humanwait marker, wired
//     into gt prime).
//
// Each queue item carries its bead ID as correlation id so the human can
// act on it and close it. Items unresolved for >= 48h are stale and
// re-surface (sorted oldest-first) until resolved — an hq-3xd-class stall
// cannot exceed one digest cycle un-surfaced.
//
// THE MARKER MUST BE SET EXPLICITLY. Nothing in this package infers
// "human-required" from bead text, notes, or status. A bead enters the
// queue only when it carries MarkerLabel (set via `gt humanwait mark` or
// `bd update <id> --add-label blocked-on-human`). This is the
// false-classification mitigation from the ga-vvw decision brief.
package humanwait

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/atomicfile"
	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/constants"
)

const (
	// MarkerLabel is the EXPLICIT blocked-on-human marker. A bead joins the
	// push path only when it carries this label. Never inferred.
	MarkerLabel = "blocked-on-human"

	// DigestLabel marks the rolling digest bead.
	DigestLabel = "gt:human-digest"

	// DigestTitle is the fixed title of the rolling digest bead.
	DigestTitle = "Human Action Digest — blocked-on-human (rolling)"

	// DefaultTopN caps how many items the digest renders (noise mitigation
	// from the ga-vvw decision brief; total count is always rendered).
	DefaultTopN = 10

	// DefaultStaleAfter is the expiry after which an unresolved item is
	// stale and re-surfaces until resolved (48h per the decision brief).
	DefaultStaleAfter = 48 * time.Hour

	// DefaultCycleLogCap caps the append-only cycle log rendered in the
	// digest bead body (rolling: oldest entries drop off).
	DefaultCycleLogCap = 14

	// StateVersion is the on-disk state schema version.
	StateVersion = 1
)

// Item is one blocked-on-human queue entry.
type Item struct {
	Store     string        `json:"store"`
	BeadID    string        `json:"bead_id"` // correlation id — human acts via bd show/close <BeadID>
	Title     string        `json:"title"`
	Status    string        `json:"status"`
	Priority  int           `json:"priority"`
	Assignee  string        `json:"assignee,omitempty"`
	CreatedAt time.Time     `json:"created_at"`
	FirstSeen time.Time     `json:"first_seen"` // when the push path first observed the item (zero = unknown)
	LastSeen  time.Time     `json:"last_seen"`
	Age       time.Duration `json:"age"`   // time waiting on the push path (first_seen, fallback created_at)
	Stale     bool          `json:"stale"` // Age >= StaleAfter → re-surface until resolved
}

// CorrID returns the correlation id for this item. The bead ID is the
// correlation handle: unique across town stores (per-store prefixes) and
// directly actionable (bd show <id>, bd close <id>).
func (i Item) CorrID() string { return i.BeadID }

// AgeString renders the item age compactly (e.g. "9d3h", "45m").
func (i Item) AgeString() string { return formatDuration(i.Age) }

// StateItem tracks per-bead history across cycles.
type StateItem struct {
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	Title     string    `json:"title,omitempty"` // snapshot for drift detection
}

// CycleLogEntry is one append-only line of digest history.
type CycleLogEntry struct {
	At       time.Time `json:"at"`
	Cycle    int       `json:"cycle"`
	Total    int       `json:"total"`
	Stale    int       `json:"stale"`
	New      int       `json:"new"`
	Resolved int       `json:"resolved"`
}

// State is the on-disk push-path state (daemon/humanwait-state.json).
type State struct {
	Version   int                     `json:"version"`
	UpdatedAt time.Time               `json:"updated_at"`
	Cycle     int                     `json:"cycle"` // completed cycles count
	Items     map[string]*StateItem   `json:"items"`       // key: store + "/" + bead ID
	Log       []CycleLogEntry         `json:"log,omitempty"` // newest first, capped
}

func newState() *State {
	return &State{Version: StateVersion, Items: map[string]*StateItem{}}
}

// StateKey is the state map key for a (store, bead) pair.
func StateKey(store, beadID string) string { return store + "/" + beadID }

// StatePath returns the push-path state file path for a town.
func StatePath(townRoot string) string {
	return filepath.Join(townRoot, "daemon", "humanwait-state.json")
}

// LoadState reads the state file. A missing or corrupt file yields a fresh
// empty state (first run) — the push path must never wedge on bad state;
// the queue is simply rebuilt from the next scan.
func LoadState(path string) (*State, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is town-scoped, constructed internally
	if err != nil {
		if os.IsNotExist(err) {
			return newState(), nil
		}
		return nil, fmt.Errorf("reading state file: %w", err)
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		// Corrupt state: rebuild rather than wedge.
		return newState(), nil
	}
	if st.Items == nil {
		st.Items = map[string]*StateItem{}
	}
	if st.Version != StateVersion {
		// Unknown schema: start fresh rather than misinterpret.
		return newState(), nil
	}
	return &st, nil
}

// SaveState atomically writes the state file (creating the daemon dir if needed).
func SaveState(path string, st *State) error {
	st.Version = StateVersion
	st.UpdatedAt = time.Now().UTC()
	return atomicfile.EnsureDirAndWriteJSON(path, st)
}

// StoreRef names a beads store to scan.
type StoreRef struct {
	Name string // display name ("hq", rig name, ...)
	Dir  string // .beads directory
}

// ScanFunc fetches the open+marked issues from one store. Injected for
// tests; production uses ScanStore (bd CLI path).
type ScanFunc func(ref StoreRef) ([]*beads.Issue, error)

// ScanStore lists open issues carrying MarkerLabel from one store via the
// bd CLI wrapper. The label filter is the ONLY queue admission criterion —
// this is the explicit-marker guarantee, enforced at query level.
func ScanStore(ref StoreRef) ([]*beads.Issue, error) {
	b := beads.NewWithBeadsDir(ref.Dir, ref.Dir)
	return b.List(beads.ListOptions{
		Status: "open",
		Label:  MarkerLabel,
		// Priority: -1 means "no priority filter". The zero value (0) would
		// serialize as --priority=0 and silently restrict the queue to P0
		// beads only (beads.listIssues appends the flag for any value >= 0).
		Priority: -1,
		Limit:    0, // no truncation
	})
}

// CycleOptions configures one push-path cycle.
type CycleOptions struct {
	TownRoot    string
	Stores      []StoreRef
	TopN        int           // 0 → DefaultTopN
	StaleAfter  time.Duration // 0 → DefaultStaleAfter
	CycleLogCap int           // 0 → DefaultCycleLogCap
	DryRun      bool          // scan + render, no state write, no digest bead update
	Now         time.Time     // zero → time.Now
	Scan        ScanFunc      // nil → ScanStore
}

// CycleResult is the outcome of one push-path cycle.
type CycleResult struct {
	Items         []Item
	State         *State
	NewCount      int
	ResolvedCount int
	ScanErrors    []string
	DigestBeadID  string // rolling digest bead ID ("" in dry-run)
	DigestBody    string
}

// RunCycle executes one push-path cycle: scan all stores, reconcile state
// (first-seen tracking + 48h staleness), render the digest, update the
// rolling digest bead, and persist state. Zero LLM calls — pure bd queries
// and text rendering.
func RunCycle(opts CycleOptions) (*CycleResult, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	topN := opts.TopN
	if topN <= 0 {
		topN = DefaultTopN
	}
	staleAfter := opts.StaleAfter
	if staleAfter <= 0 {
		staleAfter = DefaultStaleAfter
	}
	logCap := opts.CycleLogCap
	if logCap <= 0 {
		logCap = DefaultCycleLogCap
	}
	scan := opts.Scan
	if scan == nil {
		scan = ScanStore
	}

	statePath := StatePath(opts.TownRoot)
	state, err := LoadState(statePath)
	if err != nil {
		return nil, fmt.Errorf("humanwait: loading state: %w", err)
	}

	// Scan every store; collect open+marked issues.
	issuesByStore := make(map[string][]*beads.Issue, len(opts.Stores))
	var scanErrs []string
	for _, ref := range opts.Stores {
		issues, err := scan(ref)
		if err != nil {
			scanErrs = append(scanErrs, fmt.Sprintf("%s: %v", ref.Name, err))
			continue
		}
		issuesByStore[ref.Name] = issues
	}

	items := BuildItems(issuesByStore, state, now, staleAfter)
	// Oldest first: stale items (>= 48h) naturally lead and re-surface every
	// cycle until resolved.
	SortItems(items)

	newCount, resolvedCount := UpdateState(state, items, now, logCap)

	result := &CycleResult{
		Items:         items,
		State:         state,
		NewCount:      newCount,
		ResolvedCount: resolvedCount,
		ScanErrors:    scanErrs,
	}
	result.DigestBody = RenderDigest(items, state, topN, staleAfter, now)

	if opts.DryRun {
		return result, nil
	}

	if err := SaveState(statePath, state); err != nil {
		return nil, fmt.Errorf("humanwait: saving state: %w", err)
	}

	// Update (or mint once) the rolling digest bead in the town store.
	// Failures here are soft: state is already persisted and the next cycle
	// retries. Aggregate them with scan errors into one returned error so
	// callers log everything that went wrong this cycle.
	var softErrs []string
	softErrs = append(softErrs, scanErrs...)

	hqDir := filepath.Join(opts.TownRoot, ".beads")
	if isBeadsDir(hqDir) {
		hq := beads.NewWithBeadsDir(opts.TownRoot, hqDir)
		id, err := EnsureDigestBead(hq, result.DigestBody)
		if err != nil {
			softErrs = append(softErrs, fmt.Sprintf("digest bead update: %v", err))
		} else {
			result.DigestBeadID = id
		}
	} else {
		softErrs = append(softErrs, "town store missing; digest bead not updated")
	}

	if len(softErrs) > 0 {
		return result, fmt.Errorf("humanwait: %s", strings.Join(softErrs, "; "))
	}
	return result, nil
}

// BuildItems converts per-store issue lists into queue items, reconciling
// first-seen tracking against state. Pure function — testable without bd.
func BuildItems(issuesByStore map[string][]*beads.Issue, state *State, now time.Time, staleAfter time.Duration) []Item {
	var items []Item
	for store, issues := range issuesByStore {
		for _, iss := range issues {
			if iss == nil {
				continue
			}
			// Defensive re-check: the query already filters by label, but the
			// explicit-marker guarantee must hold even if a future caller
			// passes an unfiltered list.
			if !beads.HasLabel(iss, MarkerLabel) {
				continue
			}
			created := parseTime(iss.CreatedAt)
			firstSeen := time.Time{}
			if state != nil && state.Items != nil {
				if si, ok := state.Items[StateKey(store, iss.ID)]; ok {
					firstSeen = si.FirstSeen
				}
			}
			// Age = time waiting on the push path: first-seen when known,
			// bead creation otherwise.
			ageAnchor := created
			if !firstSeen.IsZero() {
				ageAnchor = firstSeen
			}
			var age time.Duration
			if !ageAnchor.IsZero() {
				age = now.Sub(ageAnchor)
				if age < 0 {
					age = 0
				}
			}
			items = append(items, Item{
				Store:     store,
				BeadID:    iss.ID,
				Title:     iss.Title,
				Status:    iss.Status,
				Priority:  iss.Priority,
				Assignee:  iss.Assignee,
				CreatedAt: created,
				FirstSeen: firstSeen,
				LastSeen:  now,
				Age:       age,
				Stale:     staleAfter > 0 && age >= staleAfter,
			})
		}
	}
	return items
}

// SortItems orders the queue oldest-first so stale items re-surface at the
// top and the 48h expiry never lets an item sink silently.
func SortItems(items []Item) {
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.Age != b.Age {
			return a.Age > b.Age // older first
		}
		// Deterministic tiebreak: store then bead ID.
		if a.Store != b.Store {
			return a.Store < b.Store
		}
		return a.BeadID < b.BeadID
	})
}

// UpdateState reconciles state against the current queue: records first-seen
// for new items, refreshes last-seen, drops resolved items, and appends one
// cycle-log entry (newest first, capped at logCap — rolling). Returns the
// new/resolved counts.
func UpdateState(state *State, items []Item, now time.Time, logCap int) (newCount int, resolvedCount int) {
	if logCap <= 0 {
		logCap = DefaultCycleLogCap
	}
	if state.Items == nil {
		state.Items = map[string]*StateItem{}
	}

	current := make(map[string]Item, len(items))
	staleCount := 0
	for _, it := range items {
		current[StateKey(it.Store, it.BeadID)] = it
		if it.Stale {
			staleCount++
		}
	}

	for key, it := range current {
		si, ok := state.Items[key]
		if !ok {
			state.Items[key] = &StateItem{FirstSeen: now, LastSeen: now, Title: it.Title}
			newCount++
			continue
		}
		si.LastSeen = now
		si.Title = it.Title
	}

	// Items in state but no longer open+marked are resolved (closed or
	// unmarked). Drop them — the cycle log preserves the counts.
	for key := range state.Items {
		if _, ok := current[key]; !ok {
			delete(state.Items, key)
			resolvedCount++
		}
	}

	state.Cycle++
	entry := CycleLogEntry{
		At:       now,
		Cycle:    state.Cycle,
		Total:    len(items),
		Stale:    staleCount,
		New:      newCount,
		Resolved: resolvedCount,
	}
	state.Log = append([]CycleLogEntry{entry}, state.Log...)
	if len(state.Log) > logCap {
		state.Log = state.Log[:logCap]
	}
	return newCount, resolvedCount
}

// RenderDigest renders the rolling digest bead body: header, current queue
// (top-N + total), and the append-only cycle log. Digest-collapse: one line
// per item, never a per-cycle bead.
func RenderDigest(items []Item, state *State, topN int, staleAfter time.Duration, now time.Time) string {
	var b strings.Builder

	staleCount := 0
	for _, it := range items {
		if it.Stale {
			staleCount++
		}
	}

	fmt.Fprintf(&b, "# %s\n\n", DigestTitle)
	b.WriteString("Zero-LLM standing job (daemon `human_wait_dog`), refreshed every cycle.\n")
	b.WriteString("Queue admission is EXPLICIT: a bead appears here only while it carries the\n")
	b.WriteString("`blocked-on-human` label. Nothing is inferred from bead text.\n\n")

	cycle := 0
	if state != nil {
		cycle = state.Cycle
	}
	fmt.Fprintf(&b, "Last cycle: %s (#%d)\n", now.UTC().Format(time.RFC3339), cycle)
	fmt.Fprintf(&b, "Open blocked-on-human: **%d total** | %d stale (>=%s) | showing top %d (cap %d)\n\n",
		len(items), staleCount, formatDuration(staleAfter), min(topN, len(items)), topN)

	b.WriteString("## Queue (oldest first — stale items re-surface until resolved)\n\n")
	if len(items) == 0 {
		b.WriteString("(empty — nothing is blocked on a human right now)\n\n")
	} else {
		shown := items
		if len(shown) > topN {
			shown = shown[:topN]
		}
		for i, it := range shown {
			staleTag := ""
			if it.Stale {
				staleTag = " STALE"
			}
			fmt.Fprintf(&b, "%d. [%s]%s age=%s pri=P%d assignee=%s — %s\n",
				i+1, it.CorrID(), staleTag, it.AgeString(), it.Priority,
				orDash(it.Assignee), truncate(it.Title, 80))
			fmt.Fprintf(&b, "   store=%s created=%s first-seen=%s\n",
				it.Store, formatTime(it.CreatedAt), formatTimeOrDash(it.FirstSeen))
		}
		if len(items) > topN {
			fmt.Fprintf(&b, "\n(+%d beyond cap — full list: `gt humanwait list`)\n", len(items)-topN)
		}
		b.WriteString("\n")
	}

	b.WriteString("## Cycle log (append-only, newest first)\n\n")
	if state == nil || len(state.Log) == 0 {
		b.WriteString("(no cycles recorded yet)\n")
	} else {
		for _, e := range state.Log {
			fmt.Fprintf(&b, "- %s #%d total=%d stale=%d new=%d resolved=%d\n",
				e.At.UTC().Format(time.RFC3339), e.Cycle, e.Total, e.Stale, e.New, e.Resolved)
		}
	}
	b.WriteString("\nAct on an item: `bd show <id>` → take the human action → `bd close <id>`\n")
	b.WriteString("(the queue reflects open+marked beads only; closing or unmarking removes it).\n")
	b.WriteString("Set/clear the marker explicitly: `gt humanwait mark <id>` / `gt humanwait unmark <id>`\n")

	return b.String()
}

// RenderMarker renders the one-line session-start marker. Returns "" when
// the queue is empty (no line = no noise). Items must be sorted oldest-first
// (SortItems / ItemsFromState guarantee this).
func RenderMarker(items []Item) string {
	if len(items) == 0 {
		return ""
	}
	staleCount := 0
	for _, it := range items {
		if it.Stale {
			staleCount++
		}
	}
	oldest := items[0]
	staleNote := ""
	if staleCount > 0 {
		staleNote = fmt.Sprintf(", %d stale", staleCount)
	}
	extra := ""
	if len(items) > 1 {
		extra = fmt.Sprintf(" (+%d more)", len(items)-1)
	}
	return fmt.Sprintf("HUMANWAIT: %d bead(s) blocked on human%s — oldest [%s] %s%s — `gt humanwait list`",
		len(items), staleNote, oldest.CorrID(), oldest.AgeString(), extra)
}

// EnsureDigestBead updates the ONE rolling digest bead in the town store,
// minting it only if it does not exist (digest-collapse: never mint a new
// digest bead per cycle). If multiple digest beads exist (legacy/mislabel),
// the oldest open one is updated and the extras are left untouched for
// human cleanup — the job never deletes beads.
func EnsureDigestBead(b *beads.Beads, body string) (string, error) {
	// Priority: -1 = no priority filter (zero value would mean --priority=0).
	existing, err := b.List(beads.ListOptions{Status: "open", Label: DigestLabel, Priority: -1})
	if err != nil {
		return "", fmt.Errorf("listing digest beads: %w", err)
	}
	if len(existing) > 0 {
		// Oldest first — stable target across cycles.
		sort.SliceStable(existing, func(i, j int) bool {
			return parseTime(existing[i].CreatedAt).Before(parseTime(existing[j].CreatedAt))
		})
		target := existing[0]
		desc := body
		if err := b.Update(target.ID, beads.UpdateOptions{Description: &desc}); err != nil {
			return "", fmt.Errorf("updating digest bead %s: %w", target.ID, err)
		}
		return target.ID, nil
	}

	created, err := b.Create(beads.CreateOptions{
		Title:       DigestTitle,
		Description: body,
		Labels:      []string{DigestLabel},
		Priority:    2,
	})
	if err != nil {
		return "", fmt.Errorf("creating digest bead: %w", err)
	}
	if created == nil || created.ID == "" {
		return "", fmt.Errorf("digest bead created but no ID returned")
	}
	return created.ID, nil
}

// ItemsFromState renders queue items from persisted state without a live
// scan (fast path for the session-start marker). Returns items sorted
// oldest-first; staleness is recomputed against `now`.
func ItemsFromState(state *State, now time.Time, staleAfter time.Duration) []Item {
	if state == nil || len(state.Items) == 0 {
		return nil
	}
	items := make([]Item, 0, len(state.Items))
	for key, si := range state.Items {
		store, beadID, ok := splitStateKey(key)
		if !ok {
			continue
		}
		anchor := si.FirstSeen
		if anchor.IsZero() {
			continue
		}
		age := now.Sub(anchor)
		if age < 0 {
			age = 0
		}
		items = append(items, Item{
			Store:     store,
			BeadID:    beadID,
			FirstSeen: si.FirstSeen,
			LastSeen:  si.LastSeen,
			Title:     si.Title,
			Age:       age,
			Stale:     staleAfter > 0 && age >= staleAfter,
		})
	}
	SortItems(items)
	return items
}

func splitStateKey(key string) (store, beadID string, ok bool) {
	idx := strings.Index(key, "/")
	if idx <= 0 || idx == len(key)-1 {
		return "", "", false
	}
	return key[:idx], key[idx+1:], true
}

// DiscoverStores resolves the stores the push path scans: the town (hq)
// store, every store referenced in routes.jsonl, and every rig in
// mayor/rigs.json — deduplicated by resolved .beads directory. Best-effort:
// missing/uninitialized directories are skipped silently.
func DiscoverStores(townRoot string) []StoreRef {
	seen := map[string]bool{}
	var refs []StoreRef

	add := func(name, dir string) {
		if dir == "" || seen[dir] {
			return
		}
		if !isBeadsDir(dir) {
			return
		}
		seen[dir] = true
		refs = append(refs, StoreRef{Name: name, Dir: dir})
	}

	// Town (hq) store.
	add("hq", filepath.Join(townRoot, ".beads"))

	// Routes (covers stores like gastown that are not rig-registered).
	hqDir := filepath.Join(townRoot, ".beads")
	if routes, err := beads.LoadRoutes(hqDir); err == nil {
		for _, r := range routes {
			if r.Path == "" || r.Path == "." {
				continue
			}
			add(r.Path, resolveStoreDir(townRoot, r.Path))
		}
	}

	// Rig-registered stores.
	for _, rig := range loadRigNames(townRoot) {
		add(rig, resolveStoreDir(townRoot, rig))
	}

	sort.Slice(refs, func(i, j int) bool { return refs[i].Name < refs[j].Name })
	return refs
}

func resolveStoreDir(townRoot, name string) string {
	// Canonical rig layout first, then the plain rig-root layout.
	candidate := filepath.Join(townRoot, name, "mayor", "rig", ".beads")
	if isBeadsDir(candidate) {
		return candidate
	}
	return filepath.Join(townRoot, name, ".beads")
}

// isBeadsDir reports whether dir looks like an initialized beads store.
func isBeadsDir(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "metadata.json")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, "config.yaml")); err == nil {
		return true
	}
	return false
}

func loadRigNames(townRoot string) []string {
	path := filepath.Join(townRoot, constants.RoleMayor, "rigs.json")
	cfg, err := config.LoadRigsConfig(path)
	if err != nil || cfg == nil {
		return nil
	}
	names := make([]string, 0, len(cfg.Rigs))
	for name := range cfg.Rigs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// parseTime parses a beads timestamp (RFC3339 preferred, tolerant fallbacks).
func parseTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
		return t
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t
	}
	return time.Time{}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func formatTimeOrDash(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return formatTime(t)
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max-1] + "…"
}

// formatDuration renders a duration compactly: "9d3h", "45m", "3h12m".
func formatDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	minutes := int(d.Minutes()) % 60
	switch {
	case days > 0:
		if hours > 0 {
			return fmt.Sprintf("%dd%dh", days, hours)
		}
		return fmt.Sprintf("%dd", days)
	case hours > 0:
		if minutes > 0 {
			return fmt.Sprintf("%dh%dm", hours, minutes)
		}
		return fmt.Sprintf("%dh", hours)
	case minutes > 0:
		return fmt.Sprintf("%dm", minutes)
	default:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
}


