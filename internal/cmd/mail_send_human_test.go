package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/mail"
)

// resetMailSendFlags restores all mail-send flag globals to their cobra
// defaults so unit tests do not leak state into each other or into later
// tests in the package.
func resetMailSendFlags() {
	mailSubject = ""
	mailBody = ""
	mailPriority = 2
	mailUrgent = false
	mailPinned = false
	mailWisp = true
	mailPermanent = false
	mailType = "notification"
	mailReplyTo = ""
	mailNotify = false
	mailNoNotify = false
	mailTo = ""
	mailFrom = ""
	mailSendSelf = false
	mailHuman = false
	mailCC = nil
	mailStdin = false
}

// TestMailSendHumanFlagRegistered covers hq-ntrc: 'gt mail send --human'
// used to fail with "unknown flag: --human" even though 'gt mail directory'
// and the mail help list --human as a well-known human address.
func TestMailSendHumanFlagRegistered(t *testing.T) {
	f := mailSendCmd.Flags().Lookup("human")
	if f == nil {
		t.Fatal("mail send is missing the --human flag")
	}
	if f.Value.Type() != "bool" {
		t.Errorf("--human flag type = %q, want bool", f.Value.Type())
	}
}

// TestMailSendHumanRejectsConflictingRecipients verifies --human cannot be
// combined with another recipient selector; silently dropping one of them
// would deliver the alert to the wrong target.
func TestMailSendHumanRejectsConflictingRecipients(t *testing.T) {
	tests := []struct {
		name  string
		setup func()
		args  []string
	}{
		{"--human with --self", func() { mailHuman = true; mailSendSelf = true }, nil},
		{"--human with --to", func() { mailHuman = true; mailTo = "mayor/" }, nil},
		{"--human with positional address", func() { mailHuman = true }, []string{"mayor/"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetMailSendFlags()
			tt.setup()
			err := runMailSend(&cobra.Command{}, tt.args)
			if err == nil {
				t.Fatal("expected conflict error, got nil")
			}
			if !strings.Contains(err.Error(), "--human") {
				t.Errorf("error should mention --human, got: %v", err)
			}
		})
	}
}

// TestMailSendHumanSendsToOverseer is the end-to-end regression test for
// hq-ntrc: 'gt mail send --human' must persist a message addressed to the
// human overseer (assignee "overseer") in the town store. A stub bd records
// the create invocation.
func TestMailSendHumanSendsToOverseer(t *testing.T) {
	townRoot := setupTestTownForCrewList(t, nil)

	// Pre-seed the custom-types sentinel so EnsureCustomTypes takes the fast
	// path; the stubbed bd is then only exercised for the message create.
	beadsDir := filepath.Join(townRoot, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatalf("mkdir .beads: %v", err)
	}
	sentinel := beads.TypeConfigSentinelValue() + "\n"
	if err := os.WriteFile(filepath.Join(beadsDir, ".gt-types-configured"), []byte(sentinel), 0644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}

	// Stub bd: log every invocation and succeed with empty output.
	stubDir := t.TempDir()
	logPath := filepath.Join(stubDir, "bd.log")
	stubPath := filepath.Join(stubDir, "bd")
	script := "#!/bin/sh\nprintf 'bd %s\\n' \"$*\" >> " + shQuote(logPath) + "\nexit 0\n"
	if err := os.WriteFile(stubPath, []byte(script), 0755); err != nil {
		t.Fatalf("write stub bd: %v", err)
	}

	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GT_TOWN_ROOT", townRoot)
	// Clear inherited agent identity/routing env so sender detection and bd
	// targeting are deterministic.
	for _, k := range []string{"GT_ROLE", "GT_RIG", "GT_POLECAT", "GT_DOG_NAME", "GT_CREW", "BD_ACTOR", "BEADS_DIR"} {
		t.Setenv(k, "")
	}

	resetMailSendFlags()
	mailHuman = true
	mailSubject = "CRITICAL alert probe"
	mailBody = "hq-ntrc verification: host alert channel"

	withCwd(t, townRoot)

	output := captureStdout(t, func() {
		if err := runMailSend(&cobra.Command{}, nil); err != nil {
			t.Fatalf("runMailSend(--human) error: %v", err)
		}
	})
	if !strings.Contains(output, "Message sent") {
		t.Errorf("expected success output, got:\n%s", output)
	}

	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read bd stub log: %v", err)
	}
	log := string(logData)
	if !strings.Contains(log, "create") ||
		!strings.Contains(log, "--assignee") ||
		!strings.Contains(log, mail.HumanRecipientAddress) {
		t.Errorf("bd create for overseer not found in stub log:\n%s", log)
	}
}

// shQuote minimally single-quotes a path for embedding in an sh script.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}