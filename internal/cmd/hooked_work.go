package cmd

import (
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/beads"
)

// listBeadsAcrossTables lists matching durable issues and ephemeral wisps.
// Hooked molecule roots can live in either table, so active-work readers must
// explicitly merge both sources instead of relying on issue-only bd list output.
func listBeadsAcrossTables(b *beads.Beads, opts beads.ListOptions) ([]*beads.Issue, error) {
	limit := opts.Limit

	issueOpts := opts
	issueOpts.Ephemeral = false
	issueOpts.Limit = 0
	issues, err := b.List(issueOpts)
	if err != nil {
		return nil, err
	}

	wispOpts := opts
	wispOpts.Ephemeral = true
	wispOpts.Limit = 0
	wisps, err := b.List(wispOpts)
	if err != nil {
		return nil, err
	}

	merged := mergeBeadLists(issues, wisps)
	if limit > 0 && len(merged) > limit {
		return merged[:limit], nil
	}
	return merged, nil
}

// assigneeAliases returns every spelling under which work may be assigned to
// an agent. Town-level roles are written both with and without the trailing
// slash: hook and sling use the canonical address ("deacon/"), while patrol
// wisps are assigned to the bare role name ("deacon"). Looking up only one
// spelling hides the other half of the agent's work.
func assigneeAliases(assignee string) []string {
	switch assignee {
	case "mayor", "mayor/":
		return []string{assignee, alternateTownAssignee(assignee)}
	case "deacon", "deacon/":
		return []string{assignee, alternateTownAssignee(assignee)}
	}
	return []string{assignee}
}

func alternateTownAssignee(assignee string) string {
	if strings.HasSuffix(assignee, "/") {
		return strings.TrimSuffix(assignee, "/")
	}
	return assignee + "/"
}

// listAssignedForStatus lists beads in one status across every assignee alias.
func listAssignedForStatus(b *beads.Beads, assignee, status string) ([]*beads.Issue, error) {
	aliases := assigneeAliases(assignee)
	var found []*beads.Issue
	for _, alias := range aliases {
		beadsForStatus, err := listBeadsAcrossTables(b, beads.ListOptions{
			Status:   status,
			Assignee: alias,
			Priority: -1,
		})
		if err != nil {
			return nil, err
		}
		found = append(found, beadsForStatus...)
	}
	if len(aliases) > 1 {
		return mergeBeadLists(found, nil), nil
	}
	return found, nil
}

func listAssignedActiveWork(b *beads.Beads, assignee string) ([]*beads.Issue, error) {
	for _, status := range activeWorkStatuses() {
		beadsForStatus, err := listAssignedForStatus(b, assignee, status)
		if err != nil {
			return nil, err
		}
		if len(beadsForStatus) > 0 {
			return beadsForStatus, nil
		}
	}
	return nil, nil
}

func listAssignedActiveWorkAcrossStatuses(b *beads.Beads, assignee string) ([]*beads.Issue, error) {
	var assigned []*beads.Issue
	for _, status := range activeWorkStatuses() {
		beadsForStatus, err := listAssignedForStatus(b, assignee, status)
		if err != nil {
			return nil, err
		}
		assigned = append(assigned, beadsForStatus...)
	}
	return mergeBeadLists(assigned, nil), nil
}

func listChildrenAcrossTables(b *beads.Beads, parentID string) ([]*beads.Issue, error) {
	return listBeadsAcrossTables(b, beads.ListOptions{
		Parent:   parentID,
		Status:   "all",
		Priority: -1,
	})
}

func resolveHookLookupWorkDir(workDir, target, townRoot string) string {
	target = strings.TrimSpace(target)
	if townRoot == "" || isTownLevelRole(target) {
		return workDir
	}
	if !safeAgentTargetPath(target) {
		return workDir
	}

	rigName := strings.Split(target, "/")[0]
	if rigName == "" || rigName == "mayor" || rigName == "deacon" {
		return workDir
	}
	if rigDir := beads.GetRigDirForName(townRoot, rigName); rigDir != "" {
		return rigDir
	}
	return filepath.Join(townRoot, rigName)
}

func activeWorkStatuses() []string {
	return []string{beads.StatusHooked, string(beads.StatusInProgress)}
}

func safeAgentTargetPath(target string) bool {
	parts := strings.Split(target, "/")
	for _, part := range parts {
		if !safeAgentPathSegment(part) {
			return false
		}
	}
	return len(parts) > 0
}

func safeAgentPathSegment(value string) bool {
	if value == "" || value == "." || value == ".." {
		return false
	}
	for _, r := range value {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func mergeBeadLists(primary, secondary []*beads.Issue) []*beads.Issue {
	merged := make([]*beads.Issue, 0, len(primary)+len(secondary))
	seen := make(map[string]struct{}, len(primary)+len(secondary))
	for _, issue := range append(primary, secondary...) {
		if issue == nil || issue.ID == "" {
			continue
		}
		if _, ok := seen[issue.ID]; ok {
			continue
		}
		seen[issue.ID] = struct{}{}
		merged = append(merged, issue)
	}

	sort.SliceStable(merged, func(i, j int) bool {
		left := beadRecencyTime(merged[i])
		right := beadRecencyTime(merged[j])
		if !left.Equal(right) {
			return left.After(right)
		}
		return beadSortID(merged[i]) > beadSortID(merged[j])
	})
	return merged
}

func beadRecencyTime(issue *beads.Issue) time.Time {
	if issue == nil {
		return time.Time{}
	}
	if ts := parseBeadTime(issue.UpdatedAt); !ts.IsZero() {
		return ts
	}
	return parseBeadTime(issue.CreatedAt)
}

func parseBeadTime(value string) time.Time {
	if value == "" {
		return time.Time{}
	}
	ts, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	return ts
}

func beadSortID(issue *beads.Issue) string {
	if issue == nil {
		return ""
	}
	return issue.ID
}
