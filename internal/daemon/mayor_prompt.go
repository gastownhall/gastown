package daemon

// hq-9z6t: condition-based mayor prompting. The daemon has mayor LIVENESS
// coverage (ensureMayorRunning, restart-if-dead) but no prompting coverage:
// a live-but-unresponsive Mayor with a piling inbox is never nudged. This
// heartbeat step adds a nudge-tier, condition-gated prompt so the host-side
// GTM watchdog can be retired (or demoted to backstop).
//
// Hard boundary (GTM): the patrol key "mayor" is opt-in and defaults to
// DISABLED (IsPatrolEnabled). Enabling patrols.mayor in mayor/daemon.json is
// a config change requiring reviewer GREEN + Overseer GO — the code itself
// lands inert. There is deliberately NO kill tier here: a live Mayor is never
// a restart candidate for prompting.

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/mail"
	"github.com/steveyegge/gastown/internal/mayor"
)

// nudgeMayorSessionFn is the seam through which checkMayorPrompting delivers
// the MAIL_CHECK prompt. Tests swap it (restore via t.Cleanup) to observe the
// poke without driving the full tmux nudge-delivery protocol; the default
// uses the same primitive as the deacon stale-tier nudge.
var nudgeMayorSessionFn = func(d *Daemon, session, message string) error {
	return d.tmux.NudgeSession(session, message)
}

// checkMayorPrompting pokes the Mayor when its mailbox has piled up unread
// mail. All conditions must hold (hq-9z6t):
//
//  1. patrol gate: patrols.mayor enabled (opt-in, default disabled);
//  2. the Mayor tmux session is alive — liveness is ensureMayorRunning's job,
//     prompting only pokes a live Mayor;
//  3. unread mail >= operational.mayor.unread_min (default 3);
//  4. cooldown since the last poke >= operational.mayor.cooldown (default 60m);
//  5. the pane is NOT actively changing — an active pane means the Mayor is
//     mid-turn and a prompt would inject noise into a live turn (hq-ek6i
//     lesson). Quiet or unprobeable panes still get the poke, mirroring the
//     deacon stale-tier nudge.
//
// Action: NudgeSession "MAIL_CHECK: <N> unread messages — process inbox".
// On success the cooldown anchor (d.mayorLastPokeAt) is set; a daemon restart
// resets it, which is acceptable — prompting is a convenience tier with the
// host GTM watchdog as backstop.
func (d *Daemon) checkMayorPrompting() {
	// 1. Opt-in gate. Silent when disabled — this is the default state and
	// logging it every tick would spam the daemon log.
	if !d.isPatrolActive("mayor") {
		return
	}

	mgr := mayor.NewManager(d.config.TownRoot)
	sessionName := mgr.SessionName()

	// 2. The Mayor session must exist. ensureMayorRunning (step 6) owns
	// liveness; a dead session is never a prompting target.
	exists, err := d.tmux.HasSession(sessionName)
	if err != nil || !exists {
		return
	}

	mayorCfg := d.loadOperationalConfig().GetMayorConfig()
	unreadMin := mayorCfg.UnreadMinV()
	cooldown := mayorCfg.CooldownD()

	// 3. Unread mail threshold. A failed count skips the prompt rather than
	// nudging on a guessed count.
	unread, ok := d.mayorMailUnread()
	if !ok || unread < unreadMin {
		return
	}

	// 4. Cooldown since the last poke. Silent skip: during a cooldown window
	// every tick would otherwise log.
	if !d.mayorLastPokeAt.IsZero() && time.Since(d.mayorLastPokeAt) < cooldown {
		return
	}

	// 5. Pane-activity probe: skip when the Mayor is visibly mid-turn.
	if d.probeDeaconPaneActivity(sessionName) == paneVerdictActive {
		d.logger.Printf("Mayor prompt skipped: pane actively changing — mid-turn, not idle (hq-9z6t)")
		return
	}

	// Action: same nudge primitive as the deacon stale-tier nudge.
	message := fmt.Sprintf("MAIL_CHECK: %d unread messages — process inbox", unread)
	if err := nudgeMayorSessionFn(d, sessionName, message); err != nil {
		d.logger.Printf("Error nudging Mayor for unread mail: %v", err)
		return
	}
	d.mayorLastPokeAt = time.Now()
	d.logger.Printf("Mayor nudged for unread mail: %d unread >= %d (cooldown %s)", unread, unreadMin, cooldown)
}

// mayorMailUnread returns the Mayor's unread mail count (mailbox.Count).
// It uses the daemon's in-process town beads store when available and falls
// back to a bd-subprocess mailbox. ok=false on lookup failure — callers skip
// the prompt rather than nudging on a guessed count.
func (d *Daemon) mayorMailUnread() (int, bool) {
	townRoot := d.config.TownRoot
	// "mayor/" is the town-level mayor address; the mailbox resolves identity
	// variants (mayor, mayor/) so legacy messages without the slash count too.
	address := constants.RoleMayor + "/"
	mb := mail.NewMailboxFromAddress(address, townRoot)
	if store, found := d.beadsStores["hq"]; found && store != nil {
		mb = mail.NewMailboxWithBeadsDirAndStore(address, townRoot, filepath.Join(townRoot, ".beads"), store)
	}
	_, unread, err := mb.Count()
	if err != nil {
		d.logger.Printf("Mayor prompt: unread mail count failed: %v", err)
		return 0, false
	}
	return unread, true
}
