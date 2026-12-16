// Wake/resume field conventions for deadline-bearing work.
//
// Anti-stall plan C5 (factory-operations spec R4 "Wake and resume for
// deadline-bearing work", openspec change add-anti-stall-operations).
// These fields extend the C4 field-block convention (expected-action-by,
// hold-timeboxing) with the wake-registration rows the completion contract
// and the killed-turn RESUME duty write:
//
//	expected-action-by: <ISO>   — C4 deadline marker (pre-existing convention)
//	wake-requested: <ISO>       — one-shot wake request (the wake's deadline/ETA)
//	resumer-triple: (agent=A, time=T, mechanism=M) — named resumer
//	status-bead: <bead-id>      — status bead posted by the completion contract
//	wake-for: <bead-id>         — cross-row wake reference (on the wake row)
//
// The resumer triple (agent, time, mechanism — glossary sec8) is what a
// registered wake NAMES. A stopped state with no named triple is
// indistinguishable from abandoned work (spec R4).
//
// Pause law (plan sec6:474): these fields are store-visible bead rows ONLY.
// Nothing here may hand-edit scheduler state files or bypass the
// heartbeat/watchdog pause mechanism; recording a wake is bookkeeping, the
// re-trigger itself stays with the registered mechanism (e.g. gt sling
// re-dispatch by the named resumer).
package beads

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// WakeFields holds the wake/resume convention fields for a bead row.
// Fields are stored as "key: value" lines in the issue description,
// following the same convention as AttachmentFields / ConvoyFields.
type WakeFields struct {
	// ExpectedActionBy is the C4 deadline marker (expected-action-by).
	ExpectedActionBy string
	// WakeRequested is the one-shot wake request value (wake-requested):
	// the wake's deadline/ETA, free text (typically ISO 8601).
	WakeRequested string
	// ResumerAgent names the resumer (resumer-triple agent component).
	ResumerAgent string
	// ResumerTime names when the wake fires (resumer-triple time component).
	ResumerTime string
	// ResumerMechanism names how the wake fires (resumer-triple mechanism
	// component), e.g. "gt sling re-dispatch".
	ResumerMechanism string
	// StatusBead is the status bead posted by the completion contract
	// (status-bead field on the deadline-bearing row).
	StatusBead string
	// WakeFor is the cross-row wake reference (wake-for field): on a wake
	// row, it names the deadline-bearing item this row wakes. This is the
	// wake-row convention the wake-gap audit's cross-row leg (L2) matches.
	WakeFor string
}

// IsDeadlineBearing reports whether the row carries the C4 deadline marker.
func (f *WakeFields) IsDeadlineBearing() bool {
	return f != nil && strings.TrimSpace(f.ExpectedActionBy) != ""
}

// HasPendingWake reports whether the row carries a store-visible pending
// wake in one of the two registered forms (spec R4): a named bead row with
// a processor field (hasAssignee) OR a requested one-shot wake
// (wake-requested). Mirrors the wake-gap audit's pending_wake() predicate.
func (f *WakeFields) HasPendingWake(hasAssignee bool) bool {
	if f == nil {
		return hasAssignee
	}
	return hasAssignee || strings.TrimSpace(f.WakeRequested) != ""
}

// HasResumerTriple reports whether a complete resumer triple
// (agent, time, mechanism) is registered.
func (f *WakeFields) HasResumerTriple() bool {
	return f != nil &&
		strings.TrimSpace(f.ResumerAgent) != "" &&
		strings.TrimSpace(f.ResumerTime) != "" &&
		strings.TrimSpace(f.ResumerMechanism) != ""
}

// CompletionContractComplete reports whether the row carries the full
// completion-contract registration: a requested wake, a posted status bead,
// and a named owner (complete resumer triple). Spec R4: "the three travel
// together or the completion contract is violated".
func (f *WakeFields) CompletionContractComplete() bool {
	return f != nil &&
		strings.TrimSpace(f.WakeRequested) != "" &&
		strings.TrimSpace(f.StatusBead) != "" &&
		f.HasResumerTriple()
}

// FormatResumerTriple renders the triple in the registered shape:
// (agent=A, time=T, mechanism=M).
func FormatResumerTriple(agent, time, mechanism string) string {
	return fmt.Sprintf("(agent=%s, time=%s, mechanism=%s)", agent, time, mechanism)
}

// ParseResumerTriple parses the registered triple shape
// "(agent=A, time=T, mechanism=M)" into its components. The parentheses
// are optional; components are key=value pairs separated by commas.
// Returns empty strings for missing components (never an error — the
// caller checks completeness via HasResumerTriple).
func ParseResumerTriple(value string) (agent, time, mechanism string) {
	v := strings.TrimSpace(value)
	v = strings.TrimPrefix(v, "(")
	v = strings.TrimSuffix(v, ")")
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		eq := strings.Index(part, "=")
		if eq == -1 {
			continue
		}
		key := strings.TrimSpace(part[:eq])
		val := strings.TrimSpace(part[eq+1:])
		switch strings.ToLower(key) {
		case "agent":
			agent = val
		case "time":
			time = val
		case "mechanism":
			mechanism = val
		}
	}
	return agent, time, mechanism
}

// ParseWakeFields extracts wake/resume fields from an issue's description.
// Fields are expected as "key: value" lines (mixed with prose, per house
// convention). Returns nil if no wake fields are found.
func ParseWakeFields(issue *Issue) *WakeFields {
	if issue == nil || issue.Description == "" {
		return nil
	}
	return parseWakeFieldsFromDescription(issue.Description)
}

func parseWakeFieldsFromDescription(description string) *WakeFields {
	fields := &WakeFields{}
	hasFields := false

	for _, line := range strings.Split(description, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		colonIdx := strings.Index(line, ":")
		if colonIdx == -1 {
			continue
		}
		key := strings.TrimSpace(line[:colonIdx])
		value := strings.TrimSpace(line[colonIdx+1:])
		if value == "" || strings.EqualFold(value, "null") {
			continue
		}

		switch strings.ToLower(key) {
		case "expected-action-by", "expected_action_by", "expectedactionby":
			fields.ExpectedActionBy = value
			hasFields = true
		case "wake-requested", "wake_requested", "wakerequested":
			fields.WakeRequested = value
			hasFields = true
		case "resumer-triple", "resumer_triple", "resumertriple":
			fields.ResumerAgent, fields.ResumerTime, fields.ResumerMechanism =
				ParseResumerTriple(value)
			hasFields = true
		case "status-bead", "status_bead", "statusbead":
			fields.StatusBead = value
			hasFields = true
		case "wake-for", "wake_for", "wakefor":
			fields.WakeFor = value
			hasFields = true
		}
	}

	if !hasFields {
		return nil
	}
	return fields
}

// FormatWakeFields formats WakeFields as description field lines.
// Only non-empty fields are included.
func FormatWakeFields(fields *WakeFields) string {
	if fields == nil {
		return ""
	}
	var lines []string
	if fields.ExpectedActionBy != "" {
		lines = append(lines, "expected-action-by: "+fields.ExpectedActionBy)
	}
	if fields.WakeRequested != "" {
		lines = append(lines, "wake-requested: "+fields.WakeRequested)
	}
	if fields.ResumerAgent != "" || fields.ResumerTime != "" || fields.ResumerMechanism != "" {
		lines = append(lines, "resumer-triple: "+
			FormatResumerTriple(fields.ResumerAgent, fields.ResumerTime, fields.ResumerMechanism))
	}
	if fields.StatusBead != "" {
		lines = append(lines, "status-bead: "+fields.StatusBead)
	}
	if fields.WakeFor != "" {
		lines = append(lines, "wake-for: "+fields.WakeFor)
	}
	return strings.Join(lines, "\n")
}

// wakeFieldKeys are the description-line keys SetWakeFields replaces.
var wakeFieldKeys = map[string]bool{
	"expected-action-by": true,
	"expected_action_by": true,
	"expectedactionby":   true,
	"wake-requested":     true,
	"wake_requested":     true,
	"wakerequested":      true,
	"resumer-triple":     true,
	"resumer_triple":     true,
	"resumertriple":      true,
	"status-bead":        true,
	"status_bead":        true,
	"statusbead":         true,
	"wake-for":           true,
	"wake_for":           true,
	"wakefor":            true,
}

// SetWakeFields updates an issue's description with the given wake fields.
// Existing wake-field lines are replaced; other content is preserved
// (same contract as SetAttachmentFields / SetConvoyFields). Wake fields
// are written first, then the remaining content.
func SetWakeFields(issue *Issue, fields *WakeFields) string {
	// Collect non-wake lines from existing description
	var otherLines []string
	if issue != nil && issue.Description != "" {
		for _, line := range strings.Split(issue.Description, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				otherLines = append(otherLines, line)
				continue
			}
			colonIdx := strings.Index(trimmed, ":")
			if colonIdx == -1 {
				otherLines = append(otherLines, line)
				continue
			}
			key := strings.ToLower(strings.TrimSpace(trimmed[:colonIdx]))
			if !wakeFieldKeys[key] {
				otherLines = append(otherLines, line)
			}
			// Wake-field lines are skipped — they get replaced
		}
	}

	// Trim leading/trailing blank lines from preserved content
	for len(otherLines) > 0 && strings.TrimSpace(otherLines[len(otherLines)-1]) == "" {
		otherLines = otherLines[:len(otherLines)-1]
	}
	for len(otherLines) > 0 && strings.TrimSpace(otherLines[0]) == "" {
		otherLines = otherLines[1:]
	}

	formatted := FormatWakeFields(fields)
	if formatted == "" {
		return strings.Join(otherLines, "\n")
	}
	if len(otherLines) == 0 {
		return formatted
	}
	return formatted + "\n\n" + strings.Join(otherLines, "\n")
}

// LiveWakeStatuses are the statuses a deadline-bearing row may sit in while
// still live work (mirrors the wake-gap audit's audited set: deferred is
// parked-by-directive territory and NEVER audited; closed is done).
var LiveWakeStatuses = []string{"open", "in_progress", StatusHooked, "blocked"}

// IsLiveWakeStatus reports whether the status counts as live work for
// wake/resume purposes (deferred and closed/tombstone never do).
func IsLiveWakeStatus(status string) bool {
	switch status {
	case "open", "in_progress", StatusHooked, "blocked":
		return true
	default:
		return false
	}
}

// ListDeadlineBearingByAssignee returns live (open/in_progress/hooked/
// blocked) durable issues assigned to assignee whose description carries
// the C4 deadline marker (expected-action-by). Deferred and closed rows
// are excluded. One bd query + client-side field-block parse.
func (b *Beads) ListDeadlineBearingByAssignee(assignee string) ([]*Issue, error) {
	if assignee == "" {
		return nil, nil
	}
	issues, err := b.List(ListOptions{
		Status:   "all",
		Assignee: assignee,
		Priority: -1,
	})
	if err != nil {
		return nil, err
	}
	var out []*Issue
	for _, issue := range issues {
		if !IsLiveWakeStatus(issue.Status) {
			continue
		}
		f := ParseWakeFields(issue)
		if f == nil || !f.IsDeadlineBearing() {
			continue
		}
		out = append(out, issue)
	}
	return out, nil
}

// RoutedBeadsDirs returns the beads stores to scan for an agent's work:
// the town store (townRoot/.beads, always present in the list — bd errors
// on a missing store are swallowed by callers as best-effort) plus every
// routed rig store named in routes.jsonl that exists on disk. Read-only
// enumeration; store order is deterministic (town first, routes order).
func RoutedBeadsDirs(townRoot string) []string {
	if townRoot == "" {
		return nil
	}
	townBeadsDir := filepath.Join(townRoot, ".beads")
	dirs := []string{townBeadsDir}
	routes, err := LoadRoutes(townBeadsDir)
	if err != nil || len(routes) == 0 {
		return dirs
	}
	seen := map[string]bool{townBeadsDir: true}
	for _, r := range routes {
		if r.Path == "." {
			continue // town-level, already covered
		}
		rigDir := filepath.Join(townRoot, r.Path)
		bd := ResolveBeadsDir(rigDir)
		if bd == "" || seen[bd] {
			continue
		}
		if info, err := os.Stat(bd); err != nil || !info.IsDir() {
			continue // routed store not on disk — nothing to scan
		}
		seen[bd] = true
		dirs = append(dirs, bd)
	}
	return dirs
}

// ListDeadlineBearingByAssigneeAllStores returns deadline-bearing live
// issues assigned to assignee across EVERY beads store of the town (town
// store + routed rig stores), deduplicated by ID. An agent's deadline-
// bearing work can live in any rig store (a dog dispatched cross-rig has
// work in the target rig's store, e.g. ga-* beads; bd list is store-local,
// so each store must be queried). Stores are queried in parallel; store
// errors are skipped (best-effort census, never a hard failure).
func ListDeadlineBearingByAssigneeAllStores(townRoot, assignee string) ([]*Issue, error) {
	if townRoot == "" || assignee == "" {
		return nil, nil
	}
	stores := RoutedBeadsDirs(townRoot)
	type result struct {
		issues []*Issue
	}
	results := make([]result, len(stores))
	var wg sync.WaitGroup
	for i, store := range stores {
		wg.Add(1)
		go func(idx int, beadsDir string) {
			defer wg.Done()
			b := NewWithBeadsDir(townRoot, beadsDir)
			issues, err := b.ListDeadlineBearingByAssignee(assignee)
			if err != nil {
				return // best-effort: one unreadable store never fails the census
			}
			results[idx].issues = issues
		}(i, store)
	}
	wg.Wait()

	seen := map[string]bool{}
	var out []*Issue
	for _, res := range results {
		for _, issue := range res.issues {
			if seen[issue.ID] {
				continue
			}
			seen[issue.ID] = true
			out = append(out, issue)
		}
	}
	return out, nil
}