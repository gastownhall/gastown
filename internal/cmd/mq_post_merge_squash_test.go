package cmd

import (
	"errors"
	"testing"

	"github.com/steveyegge/gastown/internal/git"
	"github.com/steveyegge/gastown/internal/refinery"
)

func TestVerifyMQPostMergeProofAcceptsMergedPRForSquashMerges(t *testing.T) {
	mr := &refinery.MergeRequest{ID: "mr-1", Branch: "polecat/toast/x", TargetBranch: "main", CommitSHA: "abc1234"}
	notAncestor := errors.New("not an ancestor")

	squashed := &fakeMQPostMergeGit{verifyErr: notAncestor, pr: &git.PullRequestInfo{State: "MERGED", HeadSHA: "abc1234"}}
	if err := verifyMQPostMergeProof(squashed, mr); err != nil {
		t.Fatalf("merged PR at the submitted head should prove the merge: %v", err)
	}

	for name, pr := range map[string]*git.PullRequestInfo{
		"open PR":        {State: "OPEN", HeadSHA: "abc1234"},
		"different head": {State: "MERGED", HeadSHA: "deadbeef"},
		"no PR":          nil,
	} {
		g := &fakeMQPostMergeGit{verifyErr: notAncestor, pr: pr}
		if err := verifyMQPostMergeProof(g, mr); err == nil {
			t.Fatalf("%s: proof must fail", name)
		}
	}
}
