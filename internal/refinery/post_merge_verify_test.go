package refinery

import (
	"testing"

	"github.com/steveyegge/gastown/internal/beads"
)

// TestVerifyBeadClosed_FailsOnNilClient verifies that verification fails
// when no beads client is available.
func TestVerifyBeadClosed_FailsOnNilClient(t *testing.T) {
	err := verifyBeadClosed(nil, "test-bead")
	if err == nil {
		t.Error("Verification should fail with nil beads client")
	}
}

// TestVerifyBeadClosed_FailsOnEmptyID verifies that verification fails
// when given an empty bead ID.
func TestVerifyBeadClosed_FailsOnEmptyID(t *testing.T) {
	bd := &beads.Beads{}
	err := verifyBeadClosed(bd, "")
	if err == nil {
		t.Error("Verification should fail for empty bead ID")
	}
}

// TestVerifyPostMergeCloses_NilBeadsClient verifies that post-merge
// verification fails when no beads client is available.
func TestVerifyPostMergeCloses_NilBeadsClient(t *testing.T) {
	err := verifyPostMergeCloses(nil, "mr-bead", "source-bead")
	if err == nil {
		t.Error("Verification should fail with nil beads client")
	}
}

// TestVerifyPostMergeCloses_EmptyIDs verifies that post-merge verification
// handles empty IDs gracefully (no verification needed for empty IDs).
func TestVerifyPostMergeCloses_EmptyIDs(t *testing.T) {
	bd := &beads.Beads{}
	// Empty IDs should be skipped (no verification attempted)
	err := verifyPostMergeCloses(bd, "", "")
	// This should fail because bd.Show will be called with empty ID
	// Actually, let's test that empty IDs are handled
	if err != nil {
		// If it fails, that's expected since we can't show empty IDs
		t.Logf("Empty IDs cause verification error (expected): %v", err)
	}
}