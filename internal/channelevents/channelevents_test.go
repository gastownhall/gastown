package channelevents

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmitToTown(t *testing.T) {
	t.Parallel()
	townRoot := t.TempDir()

	path, err := EmitToTown(townRoot, "refinery", "MERGE_READY", []string{
		"source=witness",
		"rig=dashboard",
	})
	if err != nil {
		t.Fatalf("EmitToTown failed: %v", err)
	}

	if !strings.HasSuffix(path, ".event") {
		t.Errorf("expected .event suffix, got %q", path)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading event file: %v", err)
	}

	var event map[string]interface{}
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatalf("unmarshaling event: %v", err)
	}

	if event["type"] != "MERGE_READY" {
		t.Errorf("type = %v, want MERGE_READY", event["type"])
	}
	if event["channel"] != "refinery" {
		t.Errorf("channel = %v, want refinery", event["channel"])
	}

	payload, ok := event["payload"].(map[string]interface{})
	if !ok {
		t.Fatal("payload is not a map")
	}
	if payload["source"] != "witness" {
		t.Errorf("payload.source = %v, want witness", payload["source"])
	}
	if payload["rig"] != "dashboard" {
		t.Errorf("payload.rig = %v, want dashboard", payload["rig"])
	}
}

func TestEmitToTown_InvalidChannel(t *testing.T) {
	t.Parallel()
	_, err := EmitToTown(t.TempDir(), "../escape", "TEST", nil)
	if err == nil {
		t.Error("expected error for invalid channel name")
	}
}

func TestEmitToTown_UniqueFilenames(t *testing.T) {
	t.Parallel()
	townRoot := t.TempDir()
	seen := make(map[string]bool)

	for i := 0; i < 10; i++ {
		path, err := EmitToTown(townRoot, "test", "EVENT", nil)
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		if seen[path] {
			t.Errorf("duplicate filename: %s", path)
		}
		seen[path] = true
	}
}

func TestValidChannelName(t *testing.T) {
	t.Parallel()
	valid := []string{"refinery", "witness", "my-channel", "test_chan", "abc123"}
	for _, name := range valid {
		if !ValidChannelName.MatchString(name) {
			t.Errorf("%q should be valid", name)
		}
	}

	invalid := []string{"../escape", "has space", "has/slash", "", "has.dot"}
	for _, name := range invalid {
		if ValidChannelName.MatchString(name) {
			t.Errorf("%q should be invalid", name)
		}
	}
}

func TestEmitToTown_CreatesDirectory(t *testing.T) {
	t.Parallel()
	townRoot := t.TempDir()
	channelDir := filepath.Join(townRoot, "events", "newchannel")

	if _, err := os.Stat(channelDir); !os.IsNotExist(err) {
		t.Fatal("channel dir should not exist yet")
	}

	_, err := EmitToTown(townRoot, "newchannel", "TEST", nil)
	if err != nil {
		t.Fatalf("EmitToTown failed: %v", err)
	}

	if _, err := os.Stat(channelDir); err != nil {
		t.Errorf("channel dir should exist after emit: %v", err)
	}
}

// --- Recipient routing (hq-drek) ---

func TestEmitToTownAddressed_RecipientField(t *testing.T) {
	t.Parallel()
	townRoot := t.TempDir()

	path, err := EmitToTownAddressed(townRoot, "refinery", "MERGE_READY", "ga-refinery", []string{
		"source=witness",
		"rig=game",
	})
	if err != nil {
		t.Fatalf("EmitToTownAddressed failed: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading event file: %v", err)
	}

	var event map[string]interface{}
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatalf("unmarshaling event: %v", err)
	}
	if event["recipient"] != "ga-refinery" {
		t.Errorf("recipient = %v, want ga-refinery", event["recipient"])
	}
	if event["type"] != "MERGE_READY" {
		t.Errorf("type = %v, want MERGE_READY", event["type"])
	}
}

func TestEmitToTown_BroadcastHasNoRecipientField(t *testing.T) {
	t.Parallel()
	townRoot := t.TempDir()

	// EmitToTown (and EmitAddressed with "") must produce wire-compatible
	// broadcast events: no recipient field at all (omitempty).
	path, err := EmitToTown(townRoot, "refinery", "MQ_SUBMIT", nil)
	if err != nil {
		t.Fatalf("EmitToTown failed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading event file: %v", err)
	}
	if strings.Contains(string(data), `"recipient"`) {
		t.Errorf("broadcast event must not carry a recipient field: %s", data)
	}

	path2, err := EmitToTownAddressed(townRoot, "refinery", "MQ_SUBMIT", "   ", nil)
	if err != nil {
		t.Fatalf("EmitToTownAddressed(whitespace recipient) failed: %v", err)
	}
	data2, err := os.ReadFile(path2)
	if err != nil {
		t.Fatalf("reading event file: %v", err)
	}
	if strings.Contains(string(data2), `"recipient"`) {
		t.Errorf("whitespace recipient must normalize to broadcast: %s", data2)
	}
}

func TestEmitToTownAddressed_InvalidRecipient(t *testing.T) {
	t.Parallel()
	townRoot := t.TempDir()

	invalid := []string{
		"ga-refinery\nSLOT_OPEN", // newline-bearing
		strings.Repeat("x", 257), // over-long (>256)
	}
	for _, recip := range invalid {
		dir := filepath.Join(townRoot, "events", "refinery")
		before, _ := os.ReadDir(dir)
		_, err := EmitToTownAddressed(townRoot, "refinery", "TEST", recip, nil)
		if err == nil {
			t.Errorf("expected error for invalid recipient %q", recip)
			continue
		}
		after, _ := os.ReadDir(dir)
		if len(after) != len(before) {
			t.Errorf("invalid recipient %q must not write an event file", recip)
		}
	}
}

func TestEmitToTownAddressed_ValidRecipientBoundary(t *testing.T) {
	t.Parallel()
	townRoot := t.TempDir()

	// Exactly 256 chars is valid (maxRecipientLen boundary).
	maxRecip := strings.Repeat("x", 256)
	if _, err := EmitToTownAddressed(townRoot, "refinery", "TEST", maxRecip, nil); err != nil {
		t.Errorf("256-char recipient should be valid: %v", err)
	}
}
