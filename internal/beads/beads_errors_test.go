package beads

import (
	"strings"
	"testing"
)

// The message used to point at `pip install beads-cli`, a PyPI name the
// project does not own: a placeholder registered by a third party, since
// quarantined by PyPI. An agent that reads the error may run the command
// without asking, so the guide must name install methods the project owns
// and the repository it lives in.
func TestErrNotInstalledGuidesToOwnedInstallMethods(t *testing.T) {
	msg := ErrNotInstalled.Error()
	if strings.Contains(msg, "pip install") {
		t.Fatalf("ErrNotInstalled points at a package manager install that is not the project's: %q", msg)
	}
	if !strings.Contains(msg, "github.com/gastownhall/beads") {
		t.Fatalf("ErrNotInstalled lacks the project's repository link: %q", msg)
	}
}
