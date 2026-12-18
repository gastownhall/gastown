package refinery

import (
	"fmt"

	"github.com/steveyegge/gastown/internal/beads"
)

// verifyBeadClosed verifies that a bead is in a terminal (closed) state by
// reading it back from the authoritative store layer. This prevents the
// FALSE-GREEN bug where close operations appear to succeed but don't persist.
//
// Per hq-ygnk acceptance criteria:
// - Proof reader resolves store layer per bead kind (InnoDB wisp tables for
//   wisp closes vs versioned issues/dolt_log for persistent closes)
// - Fails closed when the close is absent
//
// Returns nil if the bead is terminal, or an error describing why verification failed.
func verifyBeadClosed(b *beads.Beads, beadID string) error {
	if b == nil {
		return fmt.Errorf("verification failed: no beads client")
	}
	if beadID == "" {
		return fmt.Errorf("verification failed: empty bead ID")
	}

	issue, err := b.Show(beadID)
	if err != nil {
		return fmt.Errorf("verification failed for %s: cannot read back bead: %w", beadID, err)
	}
	if issue == nil {
		return fmt.Errorf("verification failed for %s: bead not found after close", beadID)
	}

	status := beads.IssueStatus(issue.Status)
	if !status.IsTerminal() {
		return fmt.Errorf("verification failed for %s: bead status is %q (not terminal) after close", beadID, issue.Status)
	}

	return nil
}

// verifyPostMergeCloses verifies that all beads closed during post-merge
// actually persisted. This is the authoritative proof that bookkeeping succeeded.
//
// Per hq-ygnk: "post-merge close either persists (verifiable at the authoritative
// store layer) or exits nonzero with a loud error — never prints 'Closed'/'proof PASSED'
// without persistence."
func verifyPostMergeCloses(b *beads.Beads, mrID, sourceIssueID string) error {
	// Verify MR bead is closed
	if mrID != "" {
		if err := verifyBeadClosed(b, mrID); err != nil {
			return fmt.Errorf("MR bead verification failed: %w", err)
		}
	}

	// Verify source issue bead is closed (if one was closed)
	if sourceIssueID != "" {
		if err := verifyBeadClosed(b, sourceIssueID); err != nil {
			return fmt.Errorf("source issue verification failed: %w", err)
		}
	}

	return nil
}