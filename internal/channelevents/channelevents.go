// Package channelevents provides file-based event emission for named channels.
//
// Channel events are JSON files written to ~/gt/events/<channel>/*.event
// and consumed by await-event subscribers (e.g., the refinery watching for
// MERGE_READY events). This is distinct from the activity feed events in
// the events package (~/gt/.events.jsonl).
//
// # Recipient routing
//
// Channel event files MAY carry a first-class "recipient" field naming the
// session the event is addressed to (conventionally the recipient's tmux
// session name, matching $GT_SESSION — the same vocabulary as the events
// package). Recipient semantics mirror the activity feed (hq-35mv/hq-afj9):
//
//   - Recipient == "" (the default): broadcast — wakes every waiter on the
//     channel (inclusive mode) and is ignored by strict waiters.
//   - Recipient set: targeted — only a waiter whose identity matches should
//     act on it (see await-event --recipient/--recipient-only).
//
// The field is omitempty routing metadata: older consumers tolerate its
// absence and wake on every file regardless (they simply never see it).
// Producers use EmitAddressed / EmitToTownAddressed to address an event;
// unresolved targets must stay broadcast — never guess (hq-afj9 rule).
package channelevents

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/steveyegge/gastown/internal/events"
	"github.com/steveyegge/gastown/internal/workspace"
)

// ValidChannelName restricts channel names to safe characters (no path traversal).
var ValidChannelName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// emitSeq is an atomic counter to ensure unique event filenames even when
// time.Now().UnixNano() has low resolution.
var emitSeq atomic.Uint64

// Emit creates an event file in the channel directory, resolving the town
// root from the current working directory. The event is a broadcast (no
// recipient).
func Emit(channel, eventType string, payloadPairs []string) (string, error) {
	return EmitAddressed(channel, eventType, "", payloadPairs)
}

// EmitAddressed creates an event file addressed at a specific session,
// resolving the town root from the current working directory. An empty
// recipient is a broadcast (identical to Emit).
func EmitAddressed(channel, eventType, recipient string, payloadPairs []string) (string, error) {
	if !ValidChannelName.MatchString(channel) {
		return "", fmt.Errorf("invalid channel name %q: must match [a-zA-Z0-9_-]", channel)
	}

	townRoot, err := workspace.FindFromCwd()
	if err != nil || townRoot == "" {
		home, _ := os.UserHomeDir()
		townRoot = filepath.Join(home, "gt")
	}
	eventDir := filepath.Join(townRoot, "events", channel)
	if err := os.MkdirAll(eventDir, 0755); err != nil {
		return "", fmt.Errorf("creating event directory: %w", err)
	}

	return emitToDir(eventDir, channel, eventType, recipient, payloadPairs)
}

// EmitToTown creates an event file using an explicit town root. The event is
// a broadcast (no recipient). Used by internal callers that already know the
// town root.
func EmitToTown(townRoot, channel, eventType string, payloadPairs []string) (string, error) {
	return EmitToTownAddressed(townRoot, channel, eventType, "", payloadPairs)
}

// EmitToTownAddressed creates an event file using an explicit town root,
// addressed at a specific session. An empty recipient is a broadcast
// (identical to EmitToTown).
func EmitToTownAddressed(townRoot, channel, eventType, recipient string, payloadPairs []string) (string, error) {
	if !ValidChannelName.MatchString(channel) {
		return "", fmt.Errorf("invalid channel name %q: must match [a-zA-Z0-9_-]", channel)
	}

	eventDir := filepath.Join(townRoot, "events", channel)
	if err := os.MkdirAll(eventDir, 0755); err != nil {
		return "", fmt.Errorf("creating event directory: %w", err)
	}
	return emitToDir(eventDir, channel, eventType, recipient, payloadPairs)
}

// emitToDir writes an event file to the given directory. A non-empty
// recipient is validated and embedded as top-level routing metadata; an
// empty recipient produces a broadcast event (no recipient field).
func emitToDir(eventDir, channel, eventType, recipient string, payloadPairs []string) (string, error) {
	if !ValidChannelName.MatchString(channel) {
		return "", fmt.Errorf("invalid channel name %q: must match [a-zA-Z0-9_-]", channel)
	}

	recipient = strings.TrimSpace(recipient)
	if recipient != "" {
		// Same validation as the activity feed: a malformed producer must
		// not smuggle unbounded or newline-bearing routing metadata into
		// the channel directory.
		if err := events.ValidateRecipient(recipient); err != nil {
			return "", fmt.Errorf("invalid recipient: %w", err)
		}
	}

	payload := make(map[string]string)
	for _, pair := range payloadPairs {
		key, val, found := strings.Cut(pair, "=")
		if found {
			payload[key] = val
		}
	}

	now := time.Now()
	event := map[string]interface{}{
		"type":      eventType,
		"channel":   channel,
		"timestamp": now.Format(time.RFC3339),
		"payload":   payload,
	}
	if recipient != "" {
		event["recipient"] = recipient
	}

	data, err := json.MarshalIndent(event, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshaling event: %w", err)
	}

	seq := emitSeq.Add(1)
	eventFile := filepath.Join(eventDir, fmt.Sprintf("%d-%d-%d.event", now.UnixNano(), seq, os.Getpid()))
	if err := os.WriteFile(eventFile, data, 0644); err != nil {
		return "", fmt.Errorf("writing event file: %w", err)
	}

	return eventFile, nil
}
