package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/channelevents"
)

var (
	emitEventChannel   string
	emitEventType      string
	emitEventPayload   []string
	emitEventRecipient string
)

var moleculeEmitEventCmd = &cobra.Command{
	Use:   "emit-event",
	Short: "Emit a file-based event on a named channel",
	Long: `Emit an event file to ~/gt/events/<channel>/ for subscribers to pick up.

This is the Go counterpart to emit-event.sh. Events are JSON files consumed
by await-event subscribers (e.g., the refinery watching for MERGE_READY events).

EVENT FORMAT:
Creates a JSON file at ~/gt/events/<channel>/<timestamp>.event:
  {"type": "...", "channel": "...", "timestamp": "...", "payload": {...}}

RECIPIENT ROUTING:
With --recipient, the event file carries a top-level "recipient" field
naming the session it is addressed to (conventionally a tmux session name,
matching $GT_SESSION). Default is broadcast (no recipient field). Inclusive
await-event waiters wake on broadcasts and on events addressed to them;
strict (--recipient-only) waiters wake only on events addressed to them.

EXAMPLES:
  # Emit a MERGE_READY event for the refinery
  gt mol step emit-event --channel refinery --type MERGE_READY \
    --payload polecat=nux --payload branch=polecat/nux/gt-iw7m

  # Emit a PATROL_WAKE event addressed at the game rig's refinery session
  gt mol step emit-event --channel refinery --type PATROL_WAKE \
    --recipient ga-refinery --payload source=witness --payload queue_depth=3

  # Emit an MQ_SUBMIT event
  gt mol step emit-event --channel refinery --type MQ_SUBMIT \
    --payload branch=feat/new-feature --payload mr_id=bd-42`,
	RunE: runMoleculeEmitEvent,
}

// EmitEventResult is returned when an event is emitted.
type EmitEventResult struct {
	Path      string `json:"path"`
	Channel   string `json:"channel"`
	Type      string `json:"type"`
	Recipient string `json:"recipient,omitempty"` // addressed session; empty = broadcast
}

func init() {
	moleculeEmitEventCmd.Flags().StringVar(&emitEventChannel, "channel", "",
		"Event channel name (required, e.g., 'refinery')")
	moleculeEmitEventCmd.Flags().StringVar(&emitEventType, "type", "",
		"Event type (required, e.g., 'MERGE_READY')")
	moleculeEmitEventCmd.Flags().StringArrayVar(&emitEventPayload, "payload", nil,
		"Payload key=value pairs (repeatable)")
	moleculeEmitEventCmd.Flags().StringVar(&emitEventRecipient, "recipient", "",
		"Address the event at this session (e.g., 'ga-refinery'); empty = broadcast")
	moleculeEmitEventCmd.Flags().BoolVar(&moleculeJSON, "json", false,
		"Output as JSON")
	_ = moleculeEmitEventCmd.MarkFlagRequired("channel")
	_ = moleculeEmitEventCmd.MarkFlagRequired("type")

	moleculeStepCmd.AddCommand(moleculeEmitEventCmd)
}

func runMoleculeEmitEvent(cmd *cobra.Command, args []string) error {
	path, err := channelevents.EmitAddressed(emitEventChannel, emitEventType, emitEventRecipient, emitEventPayload)
	if err != nil {
		return err
	}

	if moleculeJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(EmitEventResult{
			Path:      path,
			Channel:   emitEventChannel,
			Type:      emitEventType,
			Recipient: strings.TrimSpace(emitEventRecipient),
		})
	}

	fmt.Println(path)
	return nil
}
