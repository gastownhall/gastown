package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/events"
	"github.com/steveyegge/gastown/internal/session"
)

// setupAddressSessionRegistry installs a deterministic prefix registry so
// rig-derived session names are reproducible regardless of the host town.
func setupAddressSessionRegistry(t *testing.T) {
	t.Helper()
	reg := session.NewPrefixRegistry()
	reg.Register("gt", "gastown")
	reg.Register("ga", "game")
	old := session.DefaultRegistry()
	session.SetDefaultRegistry(reg)
	t.Cleanup(func() { session.SetDefaultRegistry(old) })
}

func TestResolveAddressToSession(t *testing.T) {
	setupAddressSessionRegistry(t)
	tests := []struct {
		name     string
		address  string
		expected string
	}{
		// Town-level roles (with and without canonical trailing slash).
		{"mayor bare", "mayor", "hq-mayor"},
		{"mayor slash", "mayor/", "hq-mayor"},
		{"deacon bare", "deacon", "hq-deacon"},
		{"deacon slash", "deacon/", "hq-deacon"},
		{"boot watchdog", "deacon/boot", "hq-boot"},

		// Dogs are town-level (hq-dog-<name>), addressed deacon/dogs/<name>.
		{"dog", "deacon/dogs/alpha", "hq-dog-alpha"},
		{"dog trailing slash", "deacon/dogs/alpha/", "hq-dog-alpha"},

		// Rig-level roles.
		{"witness", "game/witness", "ga-witness"},
		{"refinery", "game/refinery", "ga-refinery"},
		{"crew canonical", "game/crew/max", "ga-crew-max"},
		{"polecat canonical", "game/polecats/alpha", "ga-alpha"},
		{"polecat short form", "game/alpha", "ga-alpha"},
		{"other rig", "gastown/witness", "gt-witness"},

		// Unresolvable → "" (broadcast fallback; never guess).
		{"empty", "", ""},
		{"whitespace", "   ", ""},
		{"slash only", "/", ""},
		{"overseer has no agent session", "overseer", ""},
		{"town sub-address mayor", "mayor/staff", ""},
		{"town sub-address deacon", "deacon/mail", ""},
		{"bare name is ambiguous", "alpha", ""},
		{"wildcard pattern", "game/polecats/*", ""},
		{"channel syntax", "channel:workers", ""},
		{"queue prefix", "queue:foo", ""},
		{"group prefix", "group:x", ""},
		{"malformed three-part", "game/foo/bar/baz", ""},
		{"invalid role segment", "game/staff/max", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveAddressToSession(tc.address)
			if got != tc.expected {
				t.Errorf("resolveAddressToSession(%q) = %q, want %q", tc.address, got, tc.expected)
			}
		})
	}
}

// setupAddressSessionWorkspace creates a throwaway Gas Town workspace (the
// mayor/town.json marker events.write() looks for) and chdir's into it so
// logFeedToAddress appends to a local .events.jsonl.
func setupAddressSessionWorkspace(t *testing.T) string {
	t.Helper()
	townRoot := t.TempDir()
	mayorDir := filepath.Join(townRoot, "mayor")
	if err := os.MkdirAll(mayorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mayorDir, "town.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(townRoot)
	return townRoot
}

func readEventLines(t *testing.T, townRoot string) []events.Event {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(townRoot, events.EventsFile))
	if err != nil {
		t.Fatalf("reading events file: %v", err)
	}
	var out []events.Event
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var e events.Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("unmarshaling event line %q: %v", line, err)
		}
		out = append(out, e)
	}
	return out
}

func TestLogFeedToAddress_RoutedAndBroadcast(t *testing.T) {
	setupAddressSessionRegistry(t)
	townRoot := setupAddressSessionWorkspace(t)

	// Resolvable addresses produce session-addressed events.
	if err := logFeedToAddress("deacon/dogs/alpha", events.TypeSling, "deacon",
		events.SlingPayload("hq-1", "deacon/dogs/alpha")); err != nil {
		t.Fatalf("logFeedToAddress dog: %v", err)
	}
	if err := logFeedToAddress("game/witness", events.TypeHook, "deacon",
		events.HookPayload("hq-2")); err != nil {
		t.Fatalf("logFeedToAddress witness: %v", err)
	}
	// Unresolvable addresses fall back to broadcast (empty recipient).
	if err := logFeedToAddress("channel:workers", events.TypeMail, "deacon",
		events.MailPayload("channel:workers", "hi")); err != nil {
		t.Fatalf("logFeedToAddress channel: %v", err)
	}
	if err := logFeedToAddress("", events.TypeMail, "deacon",
		events.MailPayload("mayor/staff", "hi")); err != nil {
		t.Fatalf("logFeedToAddress empty: %v", err)
	}

	lines := readEventLines(t, townRoot)
	if len(lines) != 4 {
		t.Fatalf("expected 4 event lines, got %d", len(lines))
	}

	wantRecipients := []string{"hq-dog-alpha", "ga-witness", "", ""}
	for i, want := range wantRecipients {
		if lines[i].Recipient != want {
			t.Errorf("event %d recipient = %q, want %q (type %s)", i, lines[i].Recipient, want, lines[i].Type)
		}
	}

	// The targeted events match their intended waiter identity; broadcasts
	// match nobody.
	if !events.RecipientMatches(lines[0].Recipient, "hq-dog-alpha") {
		t.Error("dog event should match hq-dog-alpha")
	}
	if events.RecipientMatches(lines[2].Recipient, "hq-dog-alpha") {
		t.Error("broadcast event must not match any recipient")
	}
}

func TestLogFeedToAddress_NeverFailsOutsideWorkspace(t *testing.T) {
	// Outside a Gas Town workspace events.write is a silent no-op — the
	// helper must still report success (events are best-effort).
	t.Chdir(t.TempDir())
	if err := logFeedToAddress("deacon/dogs/alpha", events.TypeNudge, "x", nil); err != nil {
		t.Errorf("logFeedToAddress outside workspace: %v", err)
	}
}