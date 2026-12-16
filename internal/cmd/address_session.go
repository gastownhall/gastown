package cmd

import (
	"strings"

	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/events"
	"github.com/steveyegge/gastown/internal/mail"
	"github.com/steveyegge/gastown/internal/session"
)

// resolveAddressToSession maps a Gas Town agent address to the tmux session
// name hosting its pane-bound agent process. It returns "" when the address
// does not resolve to a single session — callers must treat that as "no
// recipient" (e.g. keep the event a broadcast), never guess.
//
// This is the shared address→session vocabulary for event routing (hq-35mv
// phase 2 / hq-afj9): recipient-aware await-signal waiters identify
// themselves by tmux session name ($GT_SESSION), so producers addressing
// events at one session must speak session names, not raw agent addresses.
//
// Resolution is purely deterministic — no tmux liveness checks:
//
//	"mayor" / "mayor/"          → hq-mayor
//	"deacon" / "deacon/"        → hq-deacon
//	"deacon/boot"               → hq-boot
//	"deacon/dogs/<name>"        → hq-dog-<name>
//	"<rig>/witness"             → <prefix>-witness
//	"<rig>/refinery"            → <prefix>-refinery
//	"<rig>/crew/<name>"         → <prefix>-crew-<name>
//	"<rig>/polecats/<name>"     → <prefix>-<name>
//	"<rig>/<name>" (short form) → <prefix>-<name> (polecat reading; crew
//	                              needs the canonical form — the
//	                              deterministic resolver never probes tmux)
//
// Everything else resolves to "" — overseer (no agent session), town
// sub-addresses ("mayor/staff", "deacon/mail"), channels, queues, groups,
// wildcard patterns, malformed forms. Broadcast is always the safe fallback:
// inclusive waiters wake on it, while a wrong recipient would silently drop
// the wake from the intended pane-bound session.
func resolveAddressToSession(address string) string {
	address = strings.TrimSpace(address)
	if address == "" {
		return ""
	}
	// Canonical town-level addresses carry a trailing slash ("mayor/",
	// "deacon/"); normalize so the forms below match.
	address = strings.TrimSuffix(address, "/")
	if address == "" {
		return ""
	}

	// Boot is a deacon-variant town-level watchdog with its own session.
	if address == constants.RoleDeacon+"/boot" {
		return session.BootSessionName()
	}

	// Dog addresses (deacon/dogs/<name>) are town-level; session.ParseAddress
	// does not know the dogs sub-path (its three-part form only accepts
	// crew/polecats), so handle them here.
	if dogName, ok := mail.DogAddressName(address); ok {
		return session.DogSessionName(dogName)
	}

	// Town sub-addresses (mayor/staff, deacon/<anything else>) have no single
	// session — the same rejection nudge applies to them.
	if strings.HasPrefix(address, constants.RoleMayor+"/") ||
		strings.HasPrefix(address, constants.RoleDeacon+"/") {
		return ""
	}

	// Wildcard patterns (gastown/polecats/*) address many sessions, never one.
	if strings.Contains(address, "*") {
		return ""
	}

	identity, err := session.ParseAddress(address)
	if err != nil {
		return ""
	}
	sessionName := identity.SessionName()
	// Defense in depth: a malformed address must never smuggle an invalid
	// recipient (newline-bearing or over-long names) into the shared event
	// stream; treat it as unresolvable instead.
	if err := events.ValidateRecipient(sessionName); err != nil {
		return ""
	}
	return sessionName
}

// logFeedToAddress writes a feed-visible event addressed to the session
// hosting the given agent address, falling back to broadcast when the
// address does not resolve to a session (hq-35mv phase 2 rule: unresolved →
// broadcast, never guess). The returned error follows events.Log semantics —
// best-effort at call sites; an event write must never fail an operation.
func logFeedToAddress(address, eventType, actor string, payload map[string]interface{}) error {
	if sessionName := resolveAddressToSession(address); sessionName != "" {
		return events.LogFeedTo(sessionName, eventType, actor, payload)
	}
	return events.LogFeed(eventType, actor, payload)
}