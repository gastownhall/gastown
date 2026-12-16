package daemon

// hq-ek6i: hang detection independent of heartbeat age + pause-aware stuck
// detection for the Deacon watchdog.
//
// Evidence (Dec 15/16 overnight, hq-ek6i / hq-6i6wd / hq-fww83 / ga-10d):
// heartbeat-age-only detection cannot distinguish "hung" from "working but
// stale" from "deliberately paused", and killed the wrong sessions:
//
//   - a human-PAUSED deacon was kill-looped five times (~16 min cycle,
//     23:45:52Z / 00:01:46Z / 00:17:30Z / 00:33:13Z / 00:48:56Z): a paused
//     Deacon CANNOT heartbeat (gt deacon heartbeat refuses while paused), so
//     the watchdog read the frozen heartbeat as stuck, overrode the liveness
//     gate, and restarted — which does not clear the pause — in a loop;
//   - a healthy mid-turn deacon was falsely killed at 07:08:31Z ("started
//     6h19m but heartbeat still pre-restart") right after its pause lifted,
//     before its first post-resume heartbeat could land;
//   - "stuck/nudging" false positives fired during long patrol turns while
//     the pane was visibly working (ga-10d D72: pane context grew
//     83.0K->87.3K in 2min = definitive liveness).
//
// The fix has two halves:
//
//  1. Pause-awareness (checkDeaconHeartbeat / restartStuckDeacon): a
//     deliberately paused Deacon (.runtime/deacon/paused.json) is a valid
//     non-stuck state — no nudge, no kill, no restart while paused; the
//     paused->resumed transition resets the start baseline and holds off
//     staleness actions for one very-stale window (the Deacon owes no
//     heartbeat until its next wake cycle completes; patrol backoff can run
//     up to 15m).
//
//  2. Pane-activity signal (this file): the pane's visible content tells
//     "working" (content changing — streaming turn output) from "hung"
//     (content frozen — ga-10d D76/D78: static pane, flat tokens, nudges
//     unprocessed for 20+ minutes). The override-kill path no longer kills a
//     live frontend without sustained freeze evidence, and the nudge path
//     skips agents whose pane is actively changing. Heartbeat age decides
//     WHEN to look; pane activity decides WHAT the session is doing.

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

const (
	// deaconPaneCaptureLines matches the pane capture depth used by the
	// usage-limit signature check: the visible screen, not scrollback.
	deaconPaneCaptureLines = 30

	// deaconKillFreezeQuorum is the number of consecutive quiet pane probes
	// required before the liveness-gate override may kill a live frontend.
	// Each probe spans at least one daemon tick (~3m default) plus an in-tick
	// confirmation window, so a quorum of 2 means the pane has been frozen
	// across roughly two observation intervals — a hung session, not a quiet
	// moment between output bursts.
	deaconKillFreezeQuorum = 2
)

// deaconPaneActivitySampleDelay is the gap between the two in-tick pane
// captures used to confirm whether the pane is actively changing. It is a
// variable (not a const) so tests can shorten it.
var deaconPaneActivitySampleDelay = 3 * time.Second

// paneVerdict is the outcome of one pane-activity probe.
type paneVerdict int

const (
	// paneVerdictUnknown means the pane could not be sampled (no tmux,
	// capture error). Callers fall back to pre-hq-ek6i behavior so the
	// safety net never regresses into a no-kill state.
	paneVerdictUnknown paneVerdict = iota
	// paneVerdictActive means pane content changed between observations:
	// the agent is visibly producing output and a stale heartbeat is a long
	// turn, not a hang.
	paneVerdictActive
	// paneVerdictQuiet means every observation was byte-identical: a
	// candidate hang. The quiet count accumulates across probes.
	paneVerdictQuiet
)

// deaconPaneSample records the last observed pane content for freeze
// detection. quietCount counts consecutive quiet observations; any active
// verdict resets it to zero. panePID guards against cross-generation
// confusion: a killed+respawned pane with identical startup content must not
// inherit the previous generation's freeze count.
type deaconPaneSample struct {
	contentHash string
	panePID     string
	at          time.Time
	quietCount  int
}

// probeDeaconPaneActivity samples the Deacon pane and classifies it.
//
// Observations, in order:
//  1. the previous cross-tick sample, if recent (within 2x the recovery
//     heartbeat interval) and from the same pane generation;
//  2. the current capture;
//  3. a second capture after deaconPaneActivitySampleDelay whenever the
//     first two observations are inconclusive (no usable prior sample, or
//     identical content).
//
// Active: any observation differs from the one before it. Quiet: every
// observation identical — quietCount is incremented once per quiet probe.
// Unknown: capture failed.
//
// The probe mutates d.deaconPaneSamples[sessionName]. Like all deacon
// watchdog state it is only accessed from the heartbeat loop goroutine — no
// synchronization. hq-9z6t: slots are per-session so the mayor prompting
// probe cannot clobber the deacon watchdog's freeze count (or vice versa).
func (d *Daemon) probeDeaconPaneActivity(sessionName string) paneVerdict {
	if d.tmux == nil {
		return paneVerdictUnknown
	}
	if d.deaconPaneSamples == nil {
		d.deaconPaneSamples = make(map[string]deaconPaneSample)
	}
	c1, err := d.tmux.CapturePane(sessionName, deaconPaneCaptureLines)
	if err != nil {
		return paneVerdictUnknown
	}
	panePID := d.deaconPanePID(sessionName)
	hash1 := hashPaneContent(c1)
	prev := d.deaconPaneSamples[sessionName]
	now := time.Now()

	// Observation 1: a recent sample from the same pane generation.
	if !prev.at.IsZero() && prev.panePID == panePID &&
		now.Sub(prev.at) < 2*d.recoveryHeartbeatInterval() {
		if prev.contentHash != hash1 {
			// Changed since the last tick — actively working; no second
			// sample needed.
			d.deaconPaneSamples[sessionName] = deaconPaneSample{contentHash: hash1, panePID: panePID, at: now}
			return paneVerdictActive
		}
		// Identical to the last tick: confirm with an in-tick second sample
		// before counting it as quiet (a quiet moment between output bursts
		// must not accumulate freeze evidence on its own).
		c2, ok := d.capturePaneAfterSampleDelay(sessionName)
		if !ok {
			return paneVerdictUnknown
		}
		if hashPaneContent(c2) != hash1 {
			d.deaconPaneSamples[sessionName] = deaconPaneSample{contentHash: hashPaneContent(c2), panePID: panePID, at: time.Now()}
			return paneVerdictActive
		}
		d.deaconPaneSamples[sessionName] = deaconPaneSample{contentHash: hash1, panePID: panePID, at: time.Now(), quietCount: prev.quietCount + 1}
		return paneVerdictQuiet
	}

	// No usable prior sample (first probe of the episode, daemon restart,
	// stale sample, or pane generation change): confirm the current state
	// with an in-tick second sample so the first probe is not blind.
	c2, ok := d.capturePaneAfterSampleDelay(sessionName)
	if !ok {
		return paneVerdictUnknown
	}
	if hashPaneContent(c2) != hash1 {
		d.deaconPaneSamples[sessionName] = deaconPaneSample{contentHash: hashPaneContent(c2), panePID: panePID, at: time.Now()}
		return paneVerdictActive
	}
	d.deaconPaneSamples[sessionName] = deaconPaneSample{contentHash: hash1, panePID: panePID, at: time.Now(), quietCount: 1}
	return paneVerdictQuiet
}

// capturePaneAfterSampleDelay waits deaconPaneActivitySampleDelay and takes a
// second capture. The second sample fails closed (ok=false) so callers treat
// an unusable confirmation as Unknown rather than guessing.
func (d *Daemon) capturePaneAfterSampleDelay(sessionName string) (string, bool) {
	time.Sleep(deaconPaneActivitySampleDelay)
	c2, err := d.tmux.CapturePane(sessionName, deaconPaneCaptureLines)
	if err != nil {
		return "", false
	}
	return c2, true
}

// deaconPanePID returns the pane frontend pid of the named session as a
// trimmed string, or "" when it cannot be resolved. Unlike
// deaconFrontendAlive it does not probe liveness — it only labels the pane
// generation for the activity sampler.
func (d *Daemon) deaconPanePID(sessionName string) string {
	if d.tmux == nil {
		return ""
	}
	pidStr, err := d.tmux.GetPanePID(sessionName)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(pidStr)
}

// hashPaneContent hashes captured pane content for change detection.
func hashPaneContent(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}
