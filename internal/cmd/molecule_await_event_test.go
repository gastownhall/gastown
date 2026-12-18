package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCalculateEventTimeout(t *testing.T) {
	tests := []struct {
		name        string
		timeout     string
		backoffBase string
		backoffMult int
		backoffMax  string
		idleCycles  int
		want        time.Duration
		wantErr     bool
	}{
		{
			name:    "simple timeout 60s",
			timeout: "60s",
			want:    60 * time.Second,
		},
		{
			name:    "simple timeout 5m",
			timeout: "5m",
			want:    5 * time.Minute,
		},
		{
			name:        "backoff base only, idle=0",
			timeout:     "60s",
			backoffBase: "30s",
			idleCycles:  0,
			want:        30 * time.Second,
		},
		{
			name:        "backoff with idle=1, mult=2",
			timeout:     "60s",
			backoffBase: "30s",
			backoffMult: 2,
			idleCycles:  1,
			want:        60 * time.Second,
		},
		{
			name:        "backoff with idle=2, mult=2",
			timeout:     "60s",
			backoffBase: "30s",
			backoffMult: 2,
			idleCycles:  2,
			want:        2 * time.Minute,
		},
		{
			name:        "backoff with max cap",
			timeout:     "60s",
			backoffBase: "30s",
			backoffMult: 2,
			backoffMax:  "5m",
			idleCycles:  10, // Would be 30s * 2^10 = ~8.5h but capped at 5m
			want:        5 * time.Minute,
		},
		{
			name:        "backoff overflow guard: idle=34 with max cap",
			timeout:     "60s",
			backoffBase: "30s",
			backoffMult: 2,
			backoffMax:  "5m",
			idleCycles:  34, // 30s * 2^34 overflows int64; must clamp to 5m
			want:        5 * time.Minute,
		},
		{
			name:        "backoff overflow guard: idle=34 no max (no overflow without cap)",
			timeout:     "60s",
			backoffBase: "1ns",
			backoffMult: 2,
			idleCycles:  34, // 1ns * 2^34 = 17179869184ns ≈ 17s — fits in int64, no overflow
			want:        time.Duration(1 << 34),
		},
		{
			name:        "backoff base exceeds max",
			timeout:     "60s",
			backoffBase: "15m",
			backoffMax:  "10m",
			want:        10 * time.Minute,
		},
		{
			name:    "invalid timeout",
			timeout: "invalid",
			wantErr: true,
		},
		{
			name:        "invalid backoff base",
			timeout:     "60s",
			backoffBase: "invalid",
			wantErr:     true,
		},
		{
			name:        "invalid backoff max",
			timeout:     "60s",
			backoffBase: "30s",
			backoffMax:  "invalid",
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set package-level variables
			awaitEventTimeout = tt.timeout
			awaitEventBackoffBase = tt.backoffBase
			awaitEventBackoffMult = tt.backoffMult
			if tt.backoffMult == 0 {
				awaitEventBackoffMult = 2 // default
			}
			awaitEventBackoffMax = tt.backoffMax

			got, err := calculateEventTimeout(tt.idleCycles)
			if (err != nil) != tt.wantErr {
				t.Errorf("calculateEventTimeout() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("calculateEventTimeout() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAwaitEventResult(t *testing.T) {
	result := AwaitEventResult{
		Reason:  "event",
		Elapsed: 5 * time.Second,
		Events: []EventFile{
			{
				Path:    "/tmp/test/123.event",
				Content: json.RawMessage(`{"type":"MERGE_READY"}`),
			},
		},
		IdleCycles: 3,
	}

	if result.Reason != "event" {
		t.Errorf("expected reason 'event', got %q", result.Reason)
	}
	if len(result.Events) != 1 {
		t.Errorf("expected 1 event, got %d", len(result.Events))
	}
	if result.IdleCycles != 3 {
		t.Errorf("expected idle_cycles 3, got %d", result.IdleCycles)
	}

	// Verify JSON marshaling
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("failed to marshal result: %v", err)
	}

	var decoded AwaitEventResult
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}
	if decoded.Reason != "event" {
		t.Errorf("decoded reason = %q, want 'event'", decoded.Reason)
	}
	if len(decoded.Events) != 1 {
		t.Errorf("decoded events count = %d, want 1", len(decoded.Events))
	}
}

func TestReadPendingEvents(t *testing.T) {
	t.Run("empty directory", func(t *testing.T) {
		dir := t.TempDir()
		events, err := readPendingEvents(dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(events) != 0 {
			t.Errorf("expected 0 events, got %d", len(events))
		}
	})

	t.Run("nonexistent directory", func(t *testing.T) {
		events, err := readPendingEvents("/tmp/nonexistent-dir-test-" + t.Name())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if events != nil {
			t.Errorf("expected nil events for nonexistent dir, got %v", events)
		}
	})

	t.Run("single event file", func(t *testing.T) {
		dir := t.TempDir()
		content := `{"type":"MERGE_READY","channel":"refinery","timestamp":"2026-02-21T00:00:00Z","payload":{"polecat":"nux"}}`
		if err := os.WriteFile(filepath.Join(dir, "001.event"), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}

		events, err := readPendingEvents(dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(events) != 1 {
			t.Fatalf("expected 1 event, got %d", len(events))
		}

		var parsed map[string]interface{}
		if err := json.Unmarshal(events[0].Content, &parsed); err != nil {
			t.Fatalf("failed to parse event content: %v", err)
		}
		if parsed["type"] != "MERGE_READY" {
			t.Errorf("expected type MERGE_READY, got %v", parsed["type"])
		}
	})

	t.Run("multiple events sorted by name", func(t *testing.T) {
		dir := t.TempDir()
		for _, name := range []string{"003.event", "001.event", "002.event"} {
			content := `{"type":"` + name + `"}`
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
		}

		events, err := readPendingEvents(dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(events) != 3 {
			t.Fatalf("expected 3 events, got %d", len(events))
		}

		// Should be sorted: 001, 002, 003
		for i, expected := range []string{"001.event", "002.event", "003.event"} {
			if filepath.Base(events[i].Path) != expected {
				t.Errorf("event[%d] = %q, want %q", i, filepath.Base(events[i].Path), expected)
			}
		}
	})

	t.Run("ignores non-event files", func(t *testing.T) {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "001.event"), []byte(`{"type":"A"}`), 0644)
		os.WriteFile(filepath.Join(dir, "readme.txt"), []byte("not an event"), 0644)
		os.WriteFile(filepath.Join(dir, "002.json"), []byte(`{"type":"B"}`), 0644)
		os.Mkdir(filepath.Join(dir, "subdir.event"), 0755) // directory, not file

		events, err := readPendingEvents(dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(events) != 1 {
			t.Errorf("expected 1 event (only .event files), got %d", len(events))
		}
	})
}

func TestValidChannelName(t *testing.T) {
	tests := []struct {
		name  string
		input string
		valid bool
	}{
		{"simple alpha", "refinery", true},
		{"with hyphen", "my-channel", true},
		{"with underscore", "my_channel", true},
		{"with numbers", "chan123", true},
		{"mixed", "A-b_3", true},
		{"path traversal dots", "../etc", false},
		{"path traversal slash", "foo/bar", false},
		{"empty string", "", false},
		{"space", "foo bar", false},
		{"shell metachar", "chan;rm", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := validChannelName.MatchString(tt.input)
			if got != tt.valid {
				t.Errorf("validChannelName.MatchString(%q) = %v, want %v", tt.input, got, tt.valid)
			}
		})
	}
}

func TestWaitForEventFilesPolling(t *testing.T) {
	// Test that polling picks up events written after the wait starts.
	dir := t.TempDir()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Write an event after a short delay in a goroutine
	go func() {
		time.Sleep(800 * time.Millisecond) // longer than one poll interval (500ms)
		content := `{"type":"DELAYED_EVENT","channel":"test"}`
		os.WriteFile(filepath.Join(dir, "delayed.event"), []byte(content), 0644)
	}()

	start := time.Now()
	result, err := waitForEventFiles(ctx, dir, 0, awaitRecipientFilter{})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "event" {
		t.Fatalf("expected reason 'event', got %q (elapsed: %v)", result.Reason, elapsed)
	}
	if len(result.Events) != 1 {
		t.Errorf("expected 1 event, got %d", len(result.Events))
	}
	// Should have taken at least 800ms (the delay) but less than 5s (timeout)
	if elapsed < 700*time.Millisecond {
		t.Errorf("polling returned too quickly (%v), event was delayed 800ms", elapsed)
	}
	if elapsed > 3*time.Second {
		t.Errorf("polling took too long (%v), expected ~1-1.5s", elapsed)
	}
}

func TestWaitForEventFilesWithPending(t *testing.T) {
	// When events already exist, waitForEventFiles should return immediately.
	dir := t.TempDir()
	content := `{"type":"PATROL_WAKE","channel":"refinery"}`
	os.WriteFile(filepath.Join(dir, "existing.event"), []byte(content), 0644)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := waitForEventFiles(ctx, dir, 0, awaitRecipientFilter{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "event" {
		t.Errorf("expected reason 'event', got %q", result.Reason)
	}
	if len(result.Events) != 1 {
		t.Errorf("expected 1 event, got %d", len(result.Events))
	}
}

func TestWaitForEventFilesTimeout(t *testing.T) {
	// With no events and an expired context, should return timeout.
	dir := t.TempDir()

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-1*time.Second))
	defer cancel()

	result, err := waitForEventFiles(ctx, dir, 0, awaitRecipientFilter{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "timeout" {
		t.Errorf("expected reason 'timeout', got %q", result.Reason)
	}
}

func TestWaitForEventFilesNoDeadline(t *testing.T) {
	// With a context that has no deadline, should return timeout immediately.
	dir := t.TempDir()

	result, err := waitForEventFiles(context.Background(), dir, 0, awaitRecipientFilter{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "timeout" {
		t.Errorf("expected reason 'timeout', got %q", result.Reason)
	}
}

func TestWaitForEventFilesTimeoutWithPolling(t *testing.T) {
	// Regression test for gt-x2lc: the ticker-driven poll must honor
	// ctx cancellation even if events never arrive. Previously the wait
	// could stall past the deadline if readPendingEvents was slow.
	dir := t.TempDir()

	deadline := 600 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()

	start := time.Now()
	result, err := waitForEventFiles(ctx, dir, 0, awaitRecipientFilter{})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "timeout" {
		t.Errorf("expected reason 'timeout', got %q", result.Reason)
	}
	// Must return close to the deadline, not hang.
	if elapsed > deadline+2*time.Second {
		t.Errorf("wait took %v; expected ~%v (ctx.Done not honored?)", elapsed, deadline)
	}
}

func TestReadPendingEventsBoundedFinishes(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.event"), []byte(`{"type":"X"}`), 0644)

	events := readPendingEventsBounded(context.Background(), dir, 2*time.Second)
	if len(events) != 1 {
		t.Errorf("expected 1 event, got %d", len(events))
	}
}

func TestReadPendingEventsBoundedCtxDone(t *testing.T) {
	dir := t.TempDir()
	// Even when ctx is already done, the bounded read should return
	// promptly (within the grace window) rather than hang.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_ = readPendingEventsBounded(ctx, dir, 5*time.Second)
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Errorf("bounded read took %v with cancelled ctx; expected prompt return", elapsed)
	}
}

func TestWaitForEventFilesContextYield(t *testing.T) {
	// Regression test for #3870: --context-check-interval must cause an early
	// return with reason "context-yield" before the full backoff timeout expires.
	dir := t.TempDir()

	// Full timeout is much longer than the yield interval.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	yieldAfter := 600 * time.Millisecond

	start := time.Now()
	result, err := waitForEventFiles(ctx, dir, yieldAfter, awaitRecipientFilter{})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "context-yield" {
		t.Errorf("expected reason 'context-yield', got %q (elapsed: %v)", result.Reason, elapsed)
	}
	// Must return close to the yield interval, not the full 10s timeout.
	if elapsed < yieldAfter-100*time.Millisecond {
		t.Errorf("returned too early (%v); yield interval was %v", elapsed, yieldAfter)
	}
	if elapsed > yieldAfter+2*time.Second {
		t.Errorf("returned too late (%v); yield interval was %v", elapsed, yieldAfter)
	}
}

func TestWaitForEventFilesContextYieldEventWins(t *testing.T) {
	// When an event arrives before the context-yield interval, the event
	// result takes priority.
	dir := t.TempDir()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	yieldAfter := 5 * time.Second // yield interval is long — event arrives first

	go func() {
		time.Sleep(800 * time.Millisecond)
		os.WriteFile(filepath.Join(dir, "early.event"), []byte(`{"type":"MERGE_READY"}`), 0644)
	}()

	result, err := waitForEventFiles(ctx, dir, yieldAfter, awaitRecipientFilter{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "event" {
		t.Errorf("expected reason 'event' (event arrived before yield), got %q", result.Reason)
	}
	if len(result.Events) != 1 {
		t.Errorf("expected 1 event, got %d", len(result.Events))
	}
}

func TestWaitForEventFilesContextYieldTimeoutWins(t *testing.T) {
	// When the backoff timeout is shorter than the yield interval, timeout
	// fires first and the result is "timeout", not "context-yield".
	dir := t.TempDir()

	// Timeout is shorter than the yield interval.
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()

	yieldAfter := 5 * time.Second

	result, err := waitForEventFiles(ctx, dir, yieldAfter, awaitRecipientFilter{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "timeout" {
		t.Errorf("expected reason 'timeout' (timeout < yield interval), got %q", result.Reason)
	}
}

func TestWaitForEventFilesNoContextYieldWhenZero(t *testing.T) {
	// When contextCheckAfter is 0 (not set), behavior is unchanged:
	// the wait runs to the full timeout without yielding.
	dir := t.TempDir()

	deadline := 600 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()

	start := time.Now()
	result, err := waitForEventFiles(ctx, dir, 0, awaitRecipientFilter{}) // zero = no yield
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "timeout" {
		t.Errorf("expected reason 'timeout' with zero yield interval, got %q", result.Reason)
	}
	if elapsed > deadline+2*time.Second {
		t.Errorf("wait took %v; should have returned at ~%v", elapsed, deadline)
	}
}

func TestAwaitEventContextYieldPreservesBackoffWindow(t *testing.T) {
	until := time.Now().Add(2 * time.Second).Unix()
	log := runAwaitEventBackoffTest(t, []string{"gt:agent", "idle:1", fmt.Sprintf("backoff-until:%d", until)}, "5s", "50ms")

	updates := updateLines(log)
	if len(updates) == 0 {
		t.Fatalf("expected bd update calls, log:\n%s", log)
	}
	for _, line := range updates {
		if !strings.Contains(line, "backoff-until:") {
			t.Fatalf("context-yield cleared backoff window; update %q in log:\n%s", line, log)
		}
	}
}

func TestAwaitEventTimeoutClearsBackoffWindow(t *testing.T) {
	until := time.Now().Add(2 * time.Second).Unix()
	log := runAwaitEventBackoffTest(t, []string{"gt:agent", "idle:1", fmt.Sprintf("backoff-until:%d", until)}, "80ms", "")

	updates := updateLines(log)
	if len(updates) == 0 {
		t.Fatalf("expected bd update calls, log:\n%s", log)
	}
	last := updates[len(updates)-1]
	if strings.Contains(last, "backoff-until:") {
		t.Fatalf("timeout did not clear backoff window; last update %q in log:\n%s", last, log)
	}
}

func runAwaitEventBackoffTest(t *testing.T, labels []string, timeout, contextCheck string) string {
	t.Helper()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "mayor"), 0755); err != nil {
		t.Fatalf("mkdir mayor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "mayor", "town.json"), []byte(`{"name":"test"}`), 0644); err != nil {
		t.Fatalf("write town.json: %v", err)
	}
	beadsDir := filepath.Join(root, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatalf("mkdir .beads: %v", err)
	}
	t.Setenv("BEADS_DIR", beadsDir)
	t.Chdir(root)

	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	logPath := filepath.Join(root, "bd.log")
	showJSON, err := json.Marshal([]struct {
		Labels []string `json:"labels"`
	}{{Labels: labels}})
	if err != nil {
		t.Fatalf("marshal labels: %v", err)
	}
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
case "$1" in
show)
cat <<'JSON'
%s
JSON
;;
update)
exit 0
;;
*)
exit 0
;;
esac
`, logPath, string(showJSON))
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(script), 0755); err != nil {
		t.Fatalf("write bd stub: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	oldChannel := awaitEventChannel
	oldTimeout := awaitEventTimeout
	oldBackoffBase := awaitEventBackoffBase
	oldBackoffMult := awaitEventBackoffMult
	oldBackoffMax := awaitEventBackoffMax
	oldQuiet := awaitEventQuiet
	oldAgentBead := awaitEventAgentBead
	oldCleanup := awaitEventCleanup
	oldContextCheck := awaitEventContextCheckInterval
	oldRecipient := awaitEventRecipient
	oldRecipientOnly := awaitEventRecipientOnly
	oldJSON := moleculeJSON
	t.Cleanup(func() {
		awaitEventChannel = oldChannel
		awaitEventTimeout = oldTimeout
		awaitEventBackoffBase = oldBackoffBase
		awaitEventBackoffMult = oldBackoffMult
		awaitEventBackoffMax = oldBackoffMax
		awaitEventQuiet = oldQuiet
		awaitEventAgentBead = oldAgentBead
		awaitEventCleanup = oldCleanup
		awaitEventContextCheckInterval = oldContextCheck
		awaitEventRecipient = oldRecipient
		awaitEventRecipientOnly = oldRecipientOnly
		moleculeJSON = oldJSON
	})

	awaitEventChannel = "test"
	awaitEventTimeout = timeout
	awaitEventBackoffBase = ""
	awaitEventBackoffMult = 2
	awaitEventBackoffMax = ""
	awaitEventQuiet = true
	awaitEventAgentBead = "gt-agent"
	awaitEventCleanup = false
	awaitEventContextCheckInterval = contextCheck
	awaitEventRecipient = ""
	awaitEventRecipientOnly = false
	moleculeJSON = false

	if err := runMoleculeAwaitEvent(nil, nil); err != nil {
		t.Fatalf("runMoleculeAwaitEvent: %v", err)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read bd log: %v", err)
	}
	return string(data)
}

func updateLines(log string) []string {
	var updates []string
	for _, line := range strings.Split(log, "\n") {
		if strings.HasPrefix(line, "update ") {
			updates = append(updates, line)
		}
	}
	return updates
}

func TestEffortLevelContextYield(t *testing.T) {
	// context-yield must produce EffortLevel "full" so context-check is
	// not abbreviated.
	result := &AwaitEventResult{
		Reason:     "context-yield",
		IdleCycles: 5, // high idle count that would normally produce "abbreviated"
	}

	// Replicate the effort-level logic from runMoleculeAwaitEvent.
	if result.Reason == "event" || result.Reason == "context-yield" || result.IdleCycles == 0 {
		result.EffortLevel = "full"
	} else {
		result.EffortLevel = "abbreviated"
	}

	if result.EffortLevel != "full" {
		t.Errorf("context-yield should produce EffortLevel 'full', got %q", result.EffortLevel)
	}
}

func TestEventFileStruct(t *testing.T) {
	ef := EventFile{
		Path:    "/home/gt/events/refinery/12345.event",
		Content: json.RawMessage(`{"type":"MQ_SUBMIT","payload":{"branch":"feat/test"}}`),
	}

	data, err := json.Marshal(ef)
	if err != nil {
		t.Fatalf("failed to marshal EventFile: %v", err)
	}

	var decoded EventFile
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("failed to unmarshal EventFile: %v", err)
	}
	if decoded.Path != ef.Path {
		t.Errorf("path = %q, want %q", decoded.Path, ef.Path)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(decoded.Content, &parsed); err != nil {
		t.Fatalf("failed to parse decoded content: %v", err)
	}
	if parsed["type"] != "MQ_SUBMIT" {
		t.Errorf("type = %v, want MQ_SUBMIT", parsed["type"])
	}
}

// --- Recipient routing (hq-drek) ---

const (
	testChannelBroadcast = `{"type":"MERGE_READY","channel":"refinery"}`
	testChannelToSelf    = `{"type":"MERGE_READY","channel":"refinery","recipient":"ga-refinery"}`
	testChannelToOther   = `{"type":"MERGE_READY","channel":"refinery","recipient":"hq-deacon"}`
	testChannelMalformed = `this is not json`
)

func TestFilterEventsByRecipient(t *testing.T) {
	mkEvents := func(contents ...string) []EventFile {
		out := make([]EventFile, 0, len(contents))
		for _, c := range contents {
			out = append(out, EventFile{Path: "/tmp/x.event", Content: json.RawMessage(c)})
		}
		return out
	}

	tests := []struct {
		name        string
		filter      awaitRecipientFilter
		events      []EventFile
		wantMatched int
		wantSkipped int
	}{
		{name: "legacy: everything wakes", filter: awaitRecipientFilter{},
			events:      mkEvents(testChannelBroadcast, testChannelToSelf, testChannelToOther, testChannelMalformed),
			wantMatched: 4, wantSkipped: 0},
		{name: "inclusive: broadcast wakes", filter: awaitRecipientFilter{recipient: "ga-refinery"},
			events: mkEvents(testChannelBroadcast), wantMatched: 1, wantSkipped: 0},
		{name: "inclusive: addressed to self wakes", filter: awaitRecipientFilter{recipient: "ga-refinery"},
			events: mkEvents(testChannelToSelf), wantMatched: 1, wantSkipped: 0},
		{name: "inclusive: addressed to other skipped", filter: awaitRecipientFilter{recipient: "ga-refinery"},
			events: mkEvents(testChannelToOther), wantMatched: 0, wantSkipped: 1},
		{name: "inclusive: malformed fails open", filter: awaitRecipientFilter{recipient: "ga-refinery"},
			events: mkEvents(testChannelMalformed), wantMatched: 1, wantSkipped: 0},
		{name: "inclusive: mixed partitions", filter: awaitRecipientFilter{recipient: "ga-refinery"},
			events:      mkEvents(testChannelBroadcast, testChannelToSelf, testChannelToOther),
			wantMatched: 2, wantSkipped: 1},
		{name: "strict: broadcast ignored", filter: awaitRecipientFilter{recipient: "ga-refinery", recipientOnly: true},
			events: mkEvents(testChannelBroadcast), wantMatched: 0, wantSkipped: 1},
		{name: "strict: addressed to self wakes", filter: awaitRecipientFilter{recipient: "ga-refinery", recipientOnly: true},
			events: mkEvents(testChannelToSelf), wantMatched: 1, wantSkipped: 0},
		{name: "strict: addressed to other ignored", filter: awaitRecipientFilter{recipient: "ga-refinery", recipientOnly: true},
			events: mkEvents(testChannelToOther), wantMatched: 0, wantSkipped: 1},
		{name: "strict: malformed fails open", filter: awaitRecipientFilter{recipient: "ga-refinery", recipientOnly: true},
			events: mkEvents(testChannelMalformed), wantMatched: 1, wantSkipped: 0},
		{name: "inclusive: case-insensitive match", filter: awaitRecipientFilter{recipient: "GA-Refinery"},
			events: mkEvents(testChannelToSelf), wantMatched: 1, wantSkipped: 0},
		{name: "empty input", filter: awaitRecipientFilter{recipient: "ga-refinery", recipientOnly: true},
			events: nil, wantMatched: 0, wantSkipped: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			matched, skipped := filterEventsByRecipient(tt.events, tt.filter)
			if len(matched) != tt.wantMatched {
				t.Errorf("matched = %d, want %d", len(matched), tt.wantMatched)
			}
			if skipped != tt.wantSkipped {
				t.Errorf("skipped = %d, want %d", skipped, tt.wantSkipped)
			}
		})
	}
}

func TestWaitForEventFilesStrictIgnoresOtherAddressed(t *testing.T) {
	// A strict waiter must NOT wake on events addressed to another session,
	// and must report them as skipped (they stay in the directory).
	dir := t.TempDir()
	content := `{"type":"MERGE_READY","channel":"refinery","recipient":"hq-deacon"}`
	if err := os.WriteFile(filepath.Join(dir, "other.event"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	filter := awaitRecipientFilter{recipient: "ga-refinery", recipientOnly: true}
	result, err := waitForEventFiles(ctx, dir, 0, filter)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "timeout" {
		t.Errorf("expected timeout (event addressed elsewhere), got %q", result.Reason)
	}
	if result.SkippedEvents != 1 {
		t.Errorf("SkippedEvents = %d, want 1", result.SkippedEvents)
	}
	// The file must still be on disk (not consumed by a non-recipient).
	if _, err := os.Stat(filepath.Join(dir, "other.event")); err != nil {
		t.Errorf("other-addressed event file was removed: %v", err)
	}
}

func TestWaitForEventFilesStrictWakesOnOwnAddressed(t *testing.T) {
	dir := t.TempDir()
	content := `{"type":"MERGE_READY","channel":"refinery","recipient":"ga-refinery"}`
	if err := os.WriteFile(filepath.Join(dir, "mine.event"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	filter := awaitRecipientFilter{recipient: "ga-refinery", recipientOnly: true}
	result, err := waitForEventFiles(ctx, dir, 0, filter)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "event" {
		t.Fatalf("expected event, got %q", result.Reason)
	}
	if len(result.Events) != 1 {
		t.Errorf("expected 1 event, got %d", len(result.Events))
	}
}

func TestWaitForEventFilesInclusiveMixed(t *testing.T) {
	// Inclusive mode wakes on the broadcast, skips the other-addressed file.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "001-other.event"),
		[]byte(`{"type":"MQ_SUBMIT","channel":"refinery","recipient":"hq-deacon"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "002-broadcast.event"),
		[]byte(`{"type":"PATROL_WAKE","channel":"refinery"}`), 0644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	filter := awaitRecipientFilter{recipient: "ga-refinery"}
	result, err := waitForEventFiles(ctx, dir, 0, filter)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "event" {
		t.Fatalf("expected event, got %q", result.Reason)
	}
	if len(result.Events) != 1 {
		t.Errorf("expected 1 matched event, got %d", len(result.Events))
	}
	if result.SkippedEvents != 1 {
		t.Errorf("SkippedEvents = %d, want 1", result.SkippedEvents)
	}
	// The other-addressed file stays for its recipient.
	if _, err := os.Stat(filepath.Join(dir, "001-other.event")); err != nil {
		t.Errorf("other-addressed event file was removed: %v", err)
	}
}

func TestRunMoleculeAwaitEventRecipientValidation(t *testing.T) {
	// Strict mode without an identity must fail at startup with the
	// await-signal error contract, before any I/O.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "mayor"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "mayor", "town.json"), []byte(`{"name":"test"}`), 0644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	t.Setenv("GT_SESSION", "")

	oldChannel := awaitEventChannel
	oldTimeout := awaitEventTimeout
	oldQuiet := awaitEventQuiet
	oldRecipient := awaitEventRecipient
	oldRecipientOnly := awaitEventRecipientOnly
	oldAgentBead := awaitEventAgentBead
	oldCleanup := awaitEventCleanup
	oldContextCheck := awaitEventContextCheckInterval
	oldBackoffBase := awaitEventBackoffBase
	oldBackoffMax := awaitEventBackoffMax
	oldJSON := moleculeJSON
	t.Cleanup(func() {
		awaitEventChannel = oldChannel
		awaitEventTimeout = oldTimeout
		awaitEventQuiet = oldQuiet
		awaitEventRecipient = oldRecipient
		awaitEventRecipientOnly = oldRecipientOnly
		awaitEventAgentBead = oldAgentBead
		awaitEventCleanup = oldCleanup
		awaitEventContextCheckInterval = oldContextCheck
		awaitEventBackoffBase = oldBackoffBase
		awaitEventBackoffMax = oldBackoffMax
		moleculeJSON = oldJSON
	})

	awaitEventChannel = "test"
	awaitEventTimeout = "1ms"
	awaitEventQuiet = true
	awaitEventAgentBead = ""
	awaitEventCleanup = false
	awaitEventContextCheckInterval = ""
	awaitEventBackoffBase = ""
	awaitEventBackoffMax = ""
	moleculeJSON = false

	// Strict without identity -> startup refusal.
	awaitEventRecipient = ""
	awaitEventRecipientOnly = true
	err := runMoleculeAwaitEvent(nil, nil)
	if err == nil {
		t.Fatal("expected error for --recipient-only without identity, got nil")
	}
	if !strings.Contains(err.Error(), "requires a recipient identity") {
		t.Errorf("error = %v, want 'requires a recipient identity' contract", err)
	}

	// Strict WITH explicit identity -> validation passes (wait runs to its
	// 1ms timeout and returns nil).
	awaitEventRecipient = "ga-refinery"
	if err := runMoleculeAwaitEvent(nil, nil); err != nil {
		t.Errorf("strict with explicit recipient should validate and run: %v", err)
	}

	// Inclusive with identity from GT_SESSION -> validation passes.
	awaitEventRecipient = ""
	awaitEventRecipientOnly = false
	t.Setenv("GT_SESSION", "hq-dog-alpha")
	if err := runMoleculeAwaitEvent(nil, nil); err != nil {
		t.Errorf("inclusive with GT_SESSION identity should validate and run: %v", err)
	}
}
