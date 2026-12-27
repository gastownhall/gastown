package cmd

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/steveyegge/gastown/internal/beads"
)

// closeDogMolecules force-closes the formula molecules still hooked to a dog:
// open steps first, then the root. Dogs routinely skip steps (a reaper run with
// nothing to reap), which otherwise leaves the molecule hooked forever.
// Hooked beads that are not formula runs are left alone.
// Returns the number of molecules closed.
func closeDogMolecules(townRoot, dogName string) (int, error) {
	b := beads.New(townRoot)
	hooked, err := b.List(beads.ListOptions{
		Status:    beads.StatusHooked,
		Assignee:  fmt.Sprintf("deacon/dogs/%s", dogName),
		Priority:  -1,
		Ephemeral: true,
	})
	if err != nil {
		return 0, fmt.Errorf("listing hooked molecules: %w", err)
	}

	closed := 0
	var errs []error
	for _, root := range hooked {
		if fields := beads.ParseAttachmentFields(root); fields == nil || fields.AttachedFormula == "" {
			continue
		}
		if err := forceCloseMolecule(b, root.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		closed++
	}
	return closed, errors.Join(errs...)
}

// forceCloseMolecule closes a molecule's open steps and then its root. Steps
// are listed with `bd show --children` because `bd list --parent` omits wisps.
// --force is needed for steps still blocked by a skipped sibling.
func forceCloseMolecule(b *beads.Beads, rootID string) error {
	out, err := b.Run("show", rootID, "--children", "--json")
	if err != nil {
		return fmt.Errorf("listing steps of %s: %w", rootID, err)
	}
	// The reply maps the parent ID to its children, next to envelope fields
	// such as "schema_version", so decode only this molecule's entry.
	var reply map[string]json.RawMessage
	if err := json.Unmarshal(out, &reply); err != nil {
		return fmt.Errorf("parsing steps of %s: %w", rootID, err)
	}
	var children []struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if raw, ok := reply[rootID]; ok {
		if err := json.Unmarshal(raw, &children); err != nil {
			return fmt.Errorf("parsing steps of %s: %w", rootID, err)
		}
	}

	var open []string
	for _, step := range children {
		if step.Status != "closed" {
			open = append(open, step.ID)
		}
	}
	if len(open) > 0 {
		if err := b.ForceCloseWithReason("dog done: step left open", open...); err != nil {
			return fmt.Errorf("closing steps of %s: %w", rootID, err)
		}
	}
	if err := b.ForceCloseWithReason("dog done", rootID); err != nil {
		return fmt.Errorf("closing molecule %s: %w", rootID, err)
	}
	return nil
}
