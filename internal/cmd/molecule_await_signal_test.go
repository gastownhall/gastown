package cmd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCalculateEffectiveTimeout(t *testing.T) {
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
			awaitSignalTimeout = tt.timeout
			awaitSignalBackoffBase = tt.backoffBase
			awaitSignalBackoffMult = tt.backoffMult
			if tt.backoffMult == 0 {
				awaitSignalBackoffMult = 2 // default
			}
			awaitSignalBackoffMax = tt.backoffMax

			got, err := calculateEffectiveTimeout(tt.idleCycles)
			if (err != nil) != tt.wantErr {
				t.Errorf("calculateEffectiveTimeout() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("calculateEffectiveTimeout() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAwaitSignalResult(t *testing.T) {
	// Test that result struct marshals correctly
	result := AwaitSignalResult{
		Reason:  "signal",
		Elapsed: 5 * time.Second,
		Signal:  "[12:34:56] + gt-abc created · New issue",
	}

	if result.Reason != "signal" {
		t.Errorf("expected reason 'signal', got %q", result.Reason)
	}
	if result.Signal == "" {
		t.Error("expected signal to be set")
	}
}

func TestWaitForEventsFile_MissingFile(t *testing.T) {
	// When the events file doesn't exist, waitForEventsFile creates it and
	// waits for new events. With no events, it should return timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	result, err := waitForEventsFile(ctx, filepath.Join(t.TempDir(), "nonexistent.jsonl"), awaitRecipientFilter{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "timeout" {
		t.Errorf("expected reason 'timeout', got %q", result.Reason)
	}
}

func TestWaitForEventsFile_Timeout(t *testing.T) {
	// When no new events are appended, waitForEventsFile should return timeout.
	eventsPath := filepath.Join(t.TempDir(), ".events.jsonl")
	if err := os.WriteFile(eventsPath, []byte(`{"ts":"2024-01-01","type":"test"}`+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	result, err := waitForEventsFile(ctx, eventsPath, awaitRecipientFilter{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "timeout" {
		t.Errorf("expected reason 'timeout', got %q", result.Reason)
	}
}

func TestWaitForEventsFile_Signal(t *testing.T) {
	// When a new event is appended, waitForEventsFile should return signal.
	eventsPath := filepath.Join(t.TempDir(), ".events.jsonl")
	// Write initial content (will be skipped — we seek to end)
	if err := os.WriteFile(eventsPath, []byte(`{"ts":"old","type":"ignore"}`+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Append a new line after a short delay
	go func() {
		time.Sleep(300 * time.Millisecond)
		f, err := os.OpenFile(eventsPath, os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			return
		}
		defer f.Close()
		_, _ = f.WriteString(`{"ts":"new","type":"sling","actor":"test"}` + "\n")
	}()

	result, err := waitForEventsFile(ctx, eventsPath, awaitRecipientFilter{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "signal" {
		t.Errorf("expected reason 'signal', got %q", result.Reason)
	}
	if result.Signal == "" {
		t.Error("expected signal line to be set")
	}
}

func TestWaitForActivitySignal_PathWiring(t *testing.T) {
	// Verify waitForActivitySignal constructs the correct events path from
	// townRoot. The events file should be at <townRoot>/.events.jsonl.
	townRoot := t.TempDir()
	eventsPath := filepath.Join(townRoot, ".events.jsonl")
	if err := os.WriteFile(eventsPath, []byte(`{"ts":"old","type":"ignore"}`+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	// Append a new event after a short delay
	go func() {
		time.Sleep(200 * time.Millisecond)
		f, err := os.OpenFile(eventsPath, os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			return
		}
		defer f.Close()
		_, _ = f.WriteString(`{"ts":"new","type":"sling"}` + "\n")
	}()

	result, err := waitForActivitySignal(ctx, townRoot, awaitRecipientFilter{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Reason != "signal" {
		t.Errorf("expected reason 'signal', got %q", result.Reason)
	}
}

func TestNewAwaitRecipientFilter(t *testing.T) {
	tests := []struct {
		name          string
		explicit      string
		envSession    string // value for GT_SESSION ("" = unset)
		recipientOnly bool
		wantRecipient string
		wantErr       bool
	}{
		{
			name:          "no identity: legacy broadcast watcher",
			explicit:      "",
			envSession:    "",
			wantRecipient: "",
		},
		{
			name:          "explicit flag wins",
			explicit:      "hq-dog-alpha",
			envSession:    "hq-deacon",
			wantRecipient: "hq-dog-alpha",
		},
		{
			name:          "falls back to GT_SESSION",
			explicit:      "",
			envSession:    "hq-deacon",
			wantRecipient: "hq-deacon",
		},
		{
			name:          "identity is trimmed",
			explicit:      "  hq-dog-alpha  ",
			envSession:    "",
			wantRecipient: "hq-dog-alpha",
		},
		{
			name:          "whitespace-only GT_SESSION is not an identity",
			explicit:      "",
			envSession:    "   ",
			wantRecipient: "",
		},
		{
			name:          "strict mode without identity is rejected",
			explicit:      "",
			envSession:    "",
			recipientOnly: true,
			wantErr:       true,
		},
		{
			name:          "strict mode with identity is fine",
			explicit:      "hq-dog-alpha",
			envSession:    "",
			recipientOnly: true,
			wantRecipient: "hq-dog-alpha",
		},
		{
			name:          "invalid recipient (newline) is rejected",
			explicit:      "hq-dog\nalpha",
			envSession:    "",
			wantErr:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.envSession == "" {
				// Ensure GT_SESSION is unset for this case.
				t.Setenv("GT_SESSION", "")
			} else {
				t.Setenv("GT_SESSION", tt.envSession)
			}

			got, err := newAwaitRecipientFilter(tt.explicit, tt.recipientOnly)
			if (err != nil) != tt.wantErr {
				t.Fatalf("newAwaitRecipientFilter() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if got.recipient != tt.wantRecipient {
				t.Errorf("recipient = %q, want %q", got.recipient, tt.wantRecipient)
			}
			if got.recipientOnly != tt.recipientOnly {
				t.Errorf("recipientOnly = %v, want %v", got.recipientOnly, tt.recipientOnly)
			}
		})
	}
}

func TestAwaitRecipientFilterWakesOn(t *testing.T) {
	const (
		broadcast    = `{"ts":"2026-01-01","type":"sling","actor":"deacon"}`
		toSelf       = `{"ts":"2026-01-01","type":"nudge","recipient":"hq-dog-alpha","actor":"deacon"}`
		toOther      = `{"ts":"2026-01-01","type":"nudge","recipient":"hq-deacon","actor":"deacon"}`
		malformed    = `{"ts":"2026-01-01","type":"nudge","recipient":`
		notJSON      = `not an event at all`
		emptyRecipFn = `{"ts":"2026-01-01","type":"nudge","recipient":"   ","actor":"deacon"}`
	)

	tests := []struct {
		name   string
		filter awaitRecipientFilter
		line   string
		want   bool
	}{
		// Legacy filter (no identity): wakes on everything, fail open.
		{name: "legacy: broadcast", filter: awaitRecipientFilter{}, line: broadcast, want: true},
		{name: "legacy: addressed to self", filter: awaitRecipientFilter{}, line: toSelf, want: true},
		{name: "legacy: addressed to other", filter: awaitRecipientFilter{}, line: toOther, want: true},
		{name: "legacy: malformed", filter: awaitRecipientFilter{}, line: malformed, want: true},

		// Inclusive filter with identity: broadcast + self-addressed wake.
		{name: "inclusive: broadcast wakes", filter: awaitRecipientFilter{recipient: "hq-dog-alpha"}, line: broadcast, want: true},
		{name: "inclusive: whitespace recipient is broadcast", filter: awaitRecipientFilter{recipient: "hq-dog-alpha"}, line: emptyRecipFn, want: true},
		{name: "inclusive: addressed to self wakes", filter: awaitRecipientFilter{recipient: "hq-dog-alpha"}, line: toSelf, want: true},
		{name: "inclusive: addressed to other is skipped", filter: awaitRecipientFilter{recipient: "hq-dog-alpha"}, line: toOther, want: false},
		{name: "inclusive: malformed fails open", filter: awaitRecipientFilter{recipient: "hq-dog-alpha"}, line: malformed, want: true},
		{name: "inclusive: non-JSON fails open", filter: awaitRecipientFilter{recipient: "hq-dog-alpha"}, line: notJSON, want: true},

		// Strict filter with identity: only self-addressed events wake.
		{name: "strict: broadcast ignored", filter: awaitRecipientFilter{recipient: "hq-dog-alpha", recipientOnly: true}, line: broadcast, want: false},
		{name: "strict: addressed to self wakes", filter: awaitRecipientFilter{recipient: "hq-dog-alpha", recipientOnly: true}, line: toSelf, want: true},
		{name: "strict: addressed to other ignored", filter: awaitRecipientFilter{recipient: "hq-dog-alpha", recipientOnly: true}, line: toOther, want: false},
		{name: "strict: malformed fails open", filter: awaitRecipientFilter{recipient: "hq-dog-alpha", recipientOnly: true}, line: malformed, want: true},

		// Matching is trim + case-insensitive.
		{name: "inclusive: case-insensitive match", filter: awaitRecipientFilter{recipient: "HQ-DOG-ALPHA"}, line: toSelf, want: true},
		{name: "inclusive: event recipient whitespace tolerated", filter: awaitRecipientFilter{recipient: "hq-dog-alpha"}, line: `{"ts":"t","type":"nudge","recipient":" hq-dog-alpha ","actor":"a"}`, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.filter.wakesOn(tt.line); got != tt.want {
				t.Errorf("wakesOn(%q) = %v, want %v", tt.line, got, tt.want)
			}
		})
	}
}

func TestWaitForEventsFile_RecipientRouting(t *testing.T) {
	// End-to-end: a waiter with an identity skips events addressed to other
	// sessions and wakes only on its own (inclusive mode), or only on
	// self-addressed events (strict mode).
	eventsPath := filepath.Join(t.TempDir(), ".events.jsonl")
	if err := os.WriteFile(eventsPath, []byte(""), 0644); err != nil {
		t.Fatal(err)
	}

	appendLine := func(line string) {
		f, err := os.OpenFile(eventsPath, os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("inclusive skips others, wakes on self", func(t *testing.T) {
		filter := awaitRecipientFilter{recipient: "hq-dog-alpha"}
		ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
		defer cancel()

		// Addressed to another session — must NOT wake this waiter.
		go func() {
			time.Sleep(200 * time.Millisecond)
			appendLine(`{"ts":"t","type":"nudge","recipient":"hq-deacon","actor":"deacon"}`)
		}()

		result, err := waitForEventsFile(ctx, eventsPath, filter)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.Reason != "timeout" {
			t.Errorf("expected timeout (event addressed to another session), got %q", result.Reason)
		}

		// Now an event addressed to this waiter — must wake.
		ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel2()
		go func() {
			time.Sleep(200 * time.Millisecond)
			appendLine(`{"ts":"t","type":"nudge","recipient":"hq-dog-alpha","actor":"deacon"}`)
		}()
		result, err = waitForEventsFile(ctx2, eventsPath, filter)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.Reason != "signal" {
			t.Errorf("expected signal, got %q", result.Reason)
		}
	})

	t.Run("strict ignores broadcasts, wakes on self", func(t *testing.T) {
		filter := awaitRecipientFilter{recipient: "hq-dog-alpha", recipientOnly: true}

		// A broadcast event must NOT wake a strict waiter.
		ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
		defer cancel()
		go func() {
			time.Sleep(200 * time.Millisecond)
			appendLine(`{"ts":"t","type":"sling","actor":"deacon"}`)
		}()
		result, err := waitForEventsFile(ctx, eventsPath, filter)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.Reason != "timeout" {
			t.Errorf("expected timeout (broadcast ignored in strict mode), got %q", result.Reason)
		}

		// An event addressed to this waiter must wake.
		ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel2()
		go func() {
			time.Sleep(200 * time.Millisecond)
			appendLine(`{"ts":"t","type":"nudge","recipient":"hq-dog-alpha","actor":"deacon"}`)
		}()
		result, err = waitForEventsFile(ctx2, eventsPath, filter)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.Reason != "signal" {
			t.Errorf("expected signal, got %q", result.Reason)
		}
	})
}

func TestBackoffWindowResumption(t *testing.T) {
	// Test the backoff window resumption logic that makes await-signal
	// resilient to interrupts. When a backoff-until timestamp is in the
	// future and remaining time <= full timeout, use remaining time.
	now := time.Now()

	tests := []struct {
		name           string
		fullTimeout    time.Duration
		backoffUntil   time.Time
		wantResumed    bool
		wantApproxTime time.Duration // approximate expected timeout
	}{
		{
			name:           "no stored window - use full timeout",
			fullTimeout:    5 * time.Minute,
			backoffUntil:   time.Time{}, // zero value
			wantResumed:    false,
			wantApproxTime: 5 * time.Minute,
		},
		{
			name:           "window in future - resume with remaining",
			fullTimeout:    5 * time.Minute,
			backoffUntil:   now.Add(2 * time.Minute),
			wantResumed:    true,
			wantApproxTime: 2 * time.Minute,
		},
		{
			name:           "window expired - use full timeout",
			fullTimeout:    5 * time.Minute,
			backoffUntil:   now.Add(-1 * time.Minute), // in the past
			wantResumed:    false,
			wantApproxTime: 5 * time.Minute,
		},
		{
			name:           "window exceeds full timeout (stale) - use full timeout",
			fullTimeout:    2 * time.Minute,
			backoffUntil:   now.Add(10 * time.Minute), // remaining > full
			wantResumed:    false,
			wantApproxTime: 2 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			timeout := tt.fullTimeout
			resumed := false

			if !tt.backoffUntil.IsZero() && tt.backoffUntil.After(now) {
				remaining := tt.backoffUntil.Sub(now)
				if remaining <= tt.fullTimeout {
					timeout = remaining
					resumed = true
				}
			}

			if resumed != tt.wantResumed {
				t.Errorf("resumed = %v, want %v", resumed, tt.wantResumed)
			}

			// Allow 2s tolerance for timing
			diff := timeout - tt.wantApproxTime
			if diff < 0 {
				diff = -diff
			}
			if diff > 2*time.Second {
				t.Errorf("timeout = %v, want ~%v (diff: %v)", timeout, tt.wantApproxTime, diff)
			}
		})
	}
}

func TestRunMoleculeAwaitSignalAgentBeadUsesCwdRigBeadsDirWhenBeadsDirPointsTown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell fake bd")
	}

	tmp := t.TempDir()
	townRoot := filepath.Join(tmp, "gt")
	townBeads := filepath.Join(townRoot, ".beads")
	rigWorkDir := filepath.Join(townRoot, "gastown", "refinery", "rig")
	rigRedirect := filepath.Join(rigWorkDir, ".beads")
	rigBeads := filepath.Join(townRoot, "gastown", "mayor", "rig", ".beads")

	for _, dir := range []string{
		filepath.Join(townRoot, "mayor"),
		townBeads,
		rigRedirect,
		rigBeads,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(townRoot, "mayor", "town.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatalf("write town marker: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rigRedirect, "redirect"), []byte("../../mayor/rig/.beads"), 0o644); err != nil {
		t.Fatalf("write rig redirect: %v", err)
	}
	metadata := []byte(`{"dolt_database":"rigdb","dolt_server_host":"127.0.0.1","dolt_server_port":3307}`)
	if err := os.WriteFile(filepath.Join(rigBeads, "metadata.json"), metadata, 0o644); err != nil {
		t.Fatalf("write rig metadata: %v", err)
	}

	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	logPath := filepath.Join(tmp, "bd.log")
	bdScript := `#!/bin/sh
printf 'cmd=%s BEADS_DIR=%s DB=%s READONLY=%s AUTO=%s\n' "$1" "${BEADS_DIR-}" "${BEADS_DOLT_SERVER_DATABASE-}" "${BD_READONLY-}" "${BD_DOLT_AUTO_COMMIT-}" >> "$BD_LOG"
case "$1" in
  show)
    printf '[{"labels":["gt:agent","idle:0"]}]\n'
    ;;
  update)
    ;;
  *)
    printf 'unexpected bd command: %s\n' "$1" >&2
    exit 1
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(bdScript), 0o755); err != nil {
		t.Fatalf("write fake bd: %v", err)
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BD_LOG", logPath)
	t.Setenv("BEADS_DIR", townBeads)
	t.Setenv("BEADS_DOLT_SERVER_DATABASE", "town")
	t.Setenv("BD_READONLY", "true")
	t.Setenv("BD_DOLT_AUTO_COMMIT", "off")

	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	defer func() { _ = os.Chdir(oldWd) }()
	if err := os.Chdir(rigWorkDir); err != nil {
		t.Fatalf("chdir rig work dir: %v", err)
	}

	oldTimeout := awaitSignalTimeout
	oldBackoffBase := awaitSignalBackoffBase
	oldBackoffMult := awaitSignalBackoffMult
	oldBackoffMax := awaitSignalBackoffMax
	oldQuiet := awaitSignalQuiet
	oldAgentBead := awaitSignalAgentBead
	oldRecipient := awaitSignalRecipient
	oldRecipientOnly := awaitSignalRecipientOnly
	oldJSON := moleculeJSON
	t.Cleanup(func() {
		awaitSignalTimeout = oldTimeout
		awaitSignalBackoffBase = oldBackoffBase
		awaitSignalBackoffMult = oldBackoffMult
		awaitSignalBackoffMax = oldBackoffMax
		awaitSignalQuiet = oldQuiet
		awaitSignalAgentBead = oldAgentBead
		awaitSignalRecipient = oldRecipient
		awaitSignalRecipientOnly = oldRecipientOnly
		moleculeJSON = oldJSON
	})

	awaitSignalTimeout = "1ms"
	awaitSignalBackoffBase = ""
	awaitSignalBackoffMult = 2
	awaitSignalBackoffMax = ""
	awaitSignalQuiet = true
	awaitSignalAgentBead = "gt-gastown-refinery"
	awaitSignalRecipient = ""
	awaitSignalRecipientOnly = false
	moleculeJSON = false

	if err := runMoleculeAwaitSignal(nil, nil); err != nil {
		t.Fatalf("runMoleculeAwaitSignal() error = %v", err)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read fake bd log: %v", err)
	}
	log := strings.TrimSpace(string(data))
	if log == "" {
		t.Fatal("fake bd was not invoked")
	}

	for _, line := range strings.Split(log, "\n") {
		if !strings.Contains(line, "BEADS_DIR="+rigBeads) {
			t.Fatalf("bd call was not pinned to rig beads %q: %s\nfull log:\n%s", rigBeads, line, log)
		}
		if strings.Contains(line, "BEADS_DIR="+townBeads) {
			t.Fatalf("bd call used inherited town BEADS_DIR %q: %s\nfull log:\n%s", townBeads, line, log)
		}
		if !strings.Contains(line, "DB=rigdb") {
			t.Fatalf("bd call was not pinned to rig database: %s\nfull log:\n%s", line, log)
		}
		if strings.Contains(line, "DB=town") {
			t.Fatalf("bd call used inherited town database: %s\nfull log:\n%s", line, log)
		}
		if strings.Contains(line, "cmd=show") {
			if !strings.Contains(line, "READONLY=true") || !strings.Contains(line, "AUTO=off") {
				t.Fatalf("bd read was not read-only pinned: %s\nfull log:\n%s", line, log)
			}
		}
		if strings.Contains(line, "cmd=update") {
			if !strings.Contains(line, "READONLY= ") && !strings.HasSuffix(line, "READONLY= AUTO=on") {
				t.Fatalf("bd mutation inherited read-only mode: %s\nfull log:\n%s", line, log)
			}
			if !strings.Contains(line, "AUTO=on") {
				t.Fatalf("bd mutation was not auto-commit pinned: %s\nfull log:\n%s", line, log)
			}
		}
	}
}
