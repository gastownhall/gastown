package daemon

import (
	"fmt"
	"os/exec"
	"strings"
	"time"

	agentconfig "github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/doltserver"
	"github.com/steveyegge/gastown/internal/reaper"
	"github.com/steveyegge/gastown/internal/util"
)

const (
	// defaultWispReaperInterval is the patrol interval. Set to 1h since reaping
	// is cleanup work, not latency-sensitive. Was 30m before Dog-driven refactor.
	defaultWispReaperInterval = 1 * time.Hour
	// Wisps older than this are reaped (closed). Configurable via formula var max_age.
	defaultWispMaxAge = 24 * time.Hour
	// Closed wisps older than this are permanently deleted. Formula var: purge_age.
	defaultWispDeleteAge = 7 * 24 * time.Hour
	// Alert threshold: if open wisp count exceeds this, the Dog should escalate.
	// Shared with `gt reaper run` warning. See reaper.DefaultAlertThreshold.
	wispAlertThreshold = reaper.DefaultAlertThreshold
	// Closed mail older than this is permanently deleted. Formula var: mail_delete_age.
	defaultMailDeleteAge = 7 * 24 * time.Hour
	// Issues stale longer than this are auto-closed. Formula var: stale_issue_age.
	defaultStaleIssueAge = 7 * 24 * time.Hour
)

// WispReaperConfig holds configuration for the wisp_reaper patrol.
type WispReaperConfig struct {
	Enabled      bool     `json:"enabled"`
	DryRun       bool     `json:"dry_run,omitempty"`
	IntervalStr  string   `json:"interval,omitempty"`
	MaxAgeStr    string   `json:"max_age,omitempty"`
	DeleteAgeStr string   `json:"delete_age,omitempty"`
	Databases    []string `json:"databases,omitempty"`
}

// wispReaperInterval returns the configured interval, or the default (1h).
func wispReaperInterval(config *DaemonPatrolConfig) time.Duration {
	if config != nil && config.Patrols != nil && config.Patrols.WispReaper != nil {
		if config.Patrols.WispReaper.IntervalStr != "" {
			if d, err := time.ParseDuration(config.Patrols.WispReaper.IntervalStr); err == nil && d > 0 {
				return d
			}
		}
	}
	return defaultWispReaperInterval
}

// wispReaperMaxAge returns the configured max age, or the default (24h).
func wispReaperMaxAge(config *DaemonPatrolConfig) time.Duration {
	if config != nil && config.Patrols != nil && config.Patrols.WispReaper != nil {
		if config.Patrols.WispReaper.MaxAgeStr != "" {
			if d, err := time.ParseDuration(config.Patrols.WispReaper.MaxAgeStr); err == nil && d > 0 {
				return d
			}
		}
	}
	return defaultWispMaxAge
}

// wispDeleteAge returns the configured delete age, or the default (7 days).
func wispDeleteAge(config *DaemonPatrolConfig) time.Duration {
	if config != nil && config.Patrols != nil && config.Patrols.WispReaper != nil {
		if config.Patrols.WispReaper.DeleteAgeStr != "" {
			if d, err := time.ParseDuration(config.Patrols.WispReaper.DeleteAgeStr); err == nil && d > 0 {
				return d
			}
		}
	}
	return defaultWispDeleteAge
}

// reaperGateScan is the outcome of the scan-first dispatch gate (hq-bord).
type reaperGateScan struct {
	Databases         int // databases scanned (those with a reaper schema)
	HeavyCandidates   int // reap + purge + mail candidates: Dog-worthy work
	MolStepCandidates int // closed molecule steps awaiting close (mechanical)
	StaleCandidates   int // stale issues awaiting auto-close (mechanical)
	TotalCandidates   int // HeavyCandidates + MolStepCandidates + StaleCandidates
	OpenWisps         int // sum of open wisps, kept for the alert-threshold check
}

// scanHeavyCandidates sums the candidate counters that justify a Dog session:
// stale wisps to reap (a wisp-lifecycle problem worth a look), and old closed
// wisps and mail to purge (irreversible deletions that deserve judgment).
// This is the triage's dispatch list for hq-bord.
func scanHeavyCandidates(s *reaper.ScanResult) int {
	if s == nil {
		return 0
	}
	return s.ReapCandidates + s.PurgeCandidates + s.MailCandidates
}

// scanMechCandidates sums the mechanical close counters: closed molecule steps
// and stale issues. Both are age-driven SQL closes with strict eligibility
// exclusions; the inline path executes the same statements the Dog's
// `gt reaper` helpers run, so no judgment is required and they never justify
// a Dog session on their own (hq-bord: Dogs were burned on routine mol-step
// cleanup cycles that the inline path does in seconds).
func scanMechCandidates(s *reaper.ScanResult) int {
	if s == nil {
		return 0
	}
	return s.MoleculeStepCandidates + s.StaleCandidates
}

// reaperGateDecision is the scan-first dispatch gate's verdict (hq-bord).
type reaperGateDecision int

const (
	// gateSkipCycle: zero candidates anywhere — do nothing (log-only).
	gateSkipCycle reaperGateDecision = iota
	// gateInlineOnly: mechanical work only (molecule steps / stale issues) —
	// run the inline cycle directly; no Dog session is burned.
	gateInlineOnly
	// gateDispatchDog: heavy work is present (reap/purge/mail), or the scan
	// failed and we are failing open — dispatch to a Dog as before.
	gateDispatchDog
)

// reaperGateDecide maps a gate scan to a cycle verdict. A scan error always
// FAILS OPEN to Dog dispatch so a transient Dolt hiccup never suppresses a
// cleanup cycle that might have had work.
func reaperGateDecide(gate reaperGateScan, scanErr error) reaperGateDecision {
	if scanErr != nil {
		return gateDispatchDog
	}
	if gate.TotalCandidates == 0 {
		return gateSkipCycle
	}
	if gate.HeavyCandidates == 0 {
		return gateInlineOnly
	}
	return gateDispatchDog
}

// reaperGateScan runs the cheap read-only candidate scan that gates Dog
// dispatch. It opens each configured (or discovered) database and counts
// reap/molecule-step/purge/mail/stale candidates without modifying anything.
// The same Scan() queries the Dog's `gt reaper scan` step runs, so gate counts
// match what a dispatched cycle would find. Any database that fails to scan
// returns an error: the caller must fail open rather than skip on uncertainty.
func (d *Daemon) reaperGateScan(config *WispReaperConfig, maxAge, deleteAge time.Duration) (gate reaperGateScan, err error) {
	// The gate runs in the daemon's main select loop, which has no global panic
	// recovery: a panic here would take down the whole daemon. Fail open on
	// panic (dispatch as before) rather than crash the town's scheduler.
	defer func() {
		if r := recover(); r != nil {
			gate = reaperGateScan{}
			err = fmt.Errorf("gate scan panic: %v", r)
		}
	}()

	databases := config.Databases
	host := d.doltServerHost()
	if len(databases) == 0 {
		databases = reaper.DiscoverDatabases(host, d.doltServerPort())
	}

	if len(databases) == 0 {
		return gate, nil
	}

	port := d.doltServerPort()
	for _, dbName := range databases {
		if err := reaper.ValidateDBName(dbName); err != nil {
			continue
		}
		db, err := reaper.OpenDB(host, port, dbName, 10*time.Second, 10*time.Second)
		if err != nil {
			return gate, fmt.Errorf("%s: connect: %w", dbName, err)
		}
		if ok, _ := reaper.HasReaperSchema(db); !ok {
			db.Close()
			continue
		}
		scan, err := reaper.Scan(db, dbName, maxAge, deleteAge, defaultMailDeleteAge, defaultStaleIssueAge)
		db.Close()
		if err != nil {
			return gate, fmt.Errorf("%s: scan: %w", dbName, err)
		}
		gate.Databases++
		heavy := scanHeavyCandidates(scan)
		mech := scanMechCandidates(scan)
		gate.HeavyCandidates += heavy
		gate.MolStepCandidates += scan.MoleculeStepCandidates
		gate.StaleCandidates += scan.StaleCandidates
		gate.TotalCandidates += heavy + mech
		gate.OpenWisps += scan.OpenWisps
	}
	return gate, nil
}

// reapWisps is the thin orchestrator for the wisp_reaper patrol.
// It runs the scan-first dispatch gate (hq-bord), then either skips an empty
// cycle, runs mechanical cleanup inline, or pours a mol-dog-reaper molecule
// and dispatches a Dog to execute it. The Dog reads the formula steps and
// calls `gt reaper` CLI helpers. Falls back to inline execution if Dog
// dispatch fails.
func (d *Daemon) reapWisps() {
	if !d.isPatrolActive("wisp_reaper") {
		return
	}

	config := d.patrolConfig.Patrols.WispReaper
	maxAge := wispReaperMaxAge(d.patrolConfig)
	deleteAge := wispDeleteAge(d.patrolConfig)

	// Scan-first dispatch gate (hq-bord): the timer fires on a fixed interval
	// regardless of whether the previous cycle found work, and the long tail of
	// zero-candidate cycles each burned a full Dog session + report bead +
	// Dolt commits. Run the cheap read-only scan first and route the cycle on
	// the work it would find: skip truly-empty cycles, run mechanical closes
	// (molecule steps / stale issues) inline without burning a Dog session,
	// and reserve Dog dispatch for heavy work (reap/purge/mail). On scan error
	// fail open and dispatch as before — cleanup must not be suppressed by a
	// transient failure.
	gate, gateErr := d.reaperGateScan(config, maxAge, deleteAge)
	decision := reaperGateDecide(gate, gateErr)

	if decision == gateSkipCycle {
		if gate.OpenWisps > wispAlertThreshold {
			d.logger.Printf("wisp_reaper: WARNING: %d open wisps exceed threshold %d — investigate wisp lifecycle",
				gate.OpenWisps, wispAlertThreshold)
		}
		d.logger.Printf("wisp_reaper: scan found 0 candidates across %d database(s) (open=%d) — skipping cycle, no Dog dispatch",
			gate.Databases, gate.OpenWisps)
		return
	}
	if gateErr != nil {
		d.logger.Printf("wisp_reaper: dispatch-gate scan failed (%v) — proceeding with dispatch (fail open)", gateErr)
	} else if decision == gateInlineOnly {
		d.logger.Printf("wisp_reaper: scan found %d mechanical candidate(s) (mol-steps=%d stale=%d) across %d database(s), no heavy work — running inline cycle, no Dog dispatch",
			gate.MolStepCandidates+gate.StaleCandidates, gate.MolStepCandidates, gate.StaleCandidates, gate.Databases)
	}

	vars := map[string]string{
		"max_age":         maxAge.String(),
		"purge_age":       deleteAge.String(),
		"stale_issue_age": defaultStaleIssueAge.String(),
		"mail_delete_age": defaultMailDeleteAge.String(),
		"alert_threshold": fmt.Sprintf("%d", wispAlertThreshold),
	}

	if config.DryRun {
		vars["dry_run"] = "true"
	}
	if len(config.Databases) > 0 {
		vars["databases"] = strings.Join(config.Databases, ",")
	}

	// Pour the molecule for observability tracking.
	mol := d.pourDogMolecule(constants.MolDogReaper, vars)
	defer mol.close()

	if config.DryRun {
		d.logger.Printf("wisp_reaper: DRY RUN — reporting only, no changes will be made")
	}

	if decision == gateInlineOnly {
		// Mechanical closes only (closed molecule steps / stale issues): the
		// inline path runs the same age-driven SQL the Dog would invoke via
		// `gt reaper`, so no Dog session is needed. It also closes plugin
		// receipts/dispatches, which the Dog formula does not cover.
		d.reapWispsInline(config, maxAge, deleteAge, mol)
		return
	}

	// Try dispatching to a Dog for formula-driven execution.
	if err := d.dispatchReaperDog(vars); err != nil {
		d.logger.Printf("wisp_reaper: Dog dispatch failed (%v), running inline fallback", err)
		d.reapWispsInline(config, maxAge, deleteAge, mol)
		return
	}

	d.logger.Printf("wisp_reaper: dispatched to Dog for formula-driven execution")
}

// dispatchReaperDog dispatches the mol-dog-reaper formula to a Dog via gt sling.
func (d *Daemon) dispatchReaperDog(vars map[string]string) error {
	args := []string{"sling", constants.MolDogReaper, "deacon/dogs"}
	for k, v := range vars {
		args = append(args, "--var", fmt.Sprintf("%s=%s", k, v))
	}

	cmd := exec.Command(d.gtPath, args...) //nolint:gosec // G204: d.gtPath resolved at daemon init via LookPath
	cmd.Dir = d.config.TownRoot
	// gt sling performs writes, so use mutation routing env: it preserves PATH
	// while stripping stale bd target selectors and derived Beads endpoint aliases.
	cmd.Env = bdMutationRoutingEnv(d.config.TownRoot)
	util.SetDetachedProcessGroup(cmd)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("gt sling: %w", err)
	}
	return nil
}

// reapWispsInline runs a full reaper cycle inline: either planned by the
// dispatch gate for mechanical-only work (hq-bord) or as a fallback when Dog
// dispatch is unavailable. Delegates to the reaper package for SQL execution.
func (d *Daemon) reapWispsInline(config *WispReaperConfig, maxAge, deleteAge time.Duration, mol *dogMol) {
	databases := config.Databases
	host := d.doltServerHost()
	if len(databases) == 0 {
		databases = reaper.DiscoverDatabases(host, d.doltServerPort())
	}
	if len(databases) == 0 {
		d.logger.Printf("wisp_reaper: no databases to reap")
		mol.failStep("scan", "no databases found")
		return
	}
	d.logger.Printf("wisp_reaper: scanning %d databases (inline cycle)", len(databases))
	mol.closeStep("scan")

	port := d.doltServerPort()
	dryRun := config.DryRun
	var totalReaped, totalMoleculeSteps, totalOpen, totalPurged, totalMailPurged, totalDanglingDeps, totalAutoClosed int

	// Step 2: Reap
	reapErrors := 0
	for _, dbName := range databases {
		if err := reaper.ValidateDBName(dbName); err != nil {
			continue
		}
		db, err := reaper.OpenDB(host, port, dbName, 10*time.Second, 10*time.Second)
		if err != nil {
			d.logger.Printf("wisp_reaper: %s: connect error: %v", dbName, err)
			reapErrors++
			continue
		}
		if ok, _ := reaper.HasReaperSchema(db); !ok {
			d.logger.Printf("wisp_reaper: %s: skipped (no reaper schema)", dbName)
			db.Close()
			continue
		}
		result, err := reaper.Reap(db, dbName, maxAge, dryRun)
		db.Close()
		if err != nil {
			d.logger.Printf("wisp_reaper: %s: reap error: %v", dbName, err)
			reapErrors++
			continue
		}
		totalReaped += result.Reaped
		totalMoleculeSteps += result.MoleculeStepsClosed
		totalOpen += result.OpenRemain
		if result.Reaped > 0 || result.MoleculeStepsClosed > 0 {
			reapSummary := fmt.Sprintf("wisp_reaper: %s: reaped %d stale wisps", dbName, result.Reaped)
			if result.MoleculeStepsClosed > 0 {
				reapSummary += fmt.Sprintf(", closed %d molecule steps", result.MoleculeStepsClosed)
			}
			d.logger.Printf("%s, %d open remain", reapSummary, result.OpenRemain)
		}
	}
	if reapErrors > 0 {
		mol.failStep("reap", fmt.Sprintf("%d databases had reap errors", reapErrors))
	} else {
		mol.closeStep("reap")
	}

	// Step 3: Purge
	purgeErrors := 0
	for _, dbName := range databases {
		if err := reaper.ValidateDBName(dbName); err != nil {
			continue
		}
		db, err := reaper.OpenDB(host, port, dbName, 30*time.Second, 30*time.Second)
		if err != nil {
			purgeErrors++
			continue
		}
		if ok, _ := reaper.HasReaperSchema(db); !ok {
			db.Close()
			continue
		}
		result, err := reaper.Purge(db, dbName, deleteAge, defaultMailDeleteAge, dryRun)
		db.Close()
		if err != nil {
			d.logger.Printf("wisp_reaper: %s: purge error: %v", dbName, err)
			purgeErrors++
			continue
		}
		totalPurged += result.WispsPurged
		totalMailPurged += result.MailPurged
		totalDanglingDeps += result.DanglingDepsPurged
		if result.DanglingDepsPurged > 0 {
			d.logger.Printf("wisp_reaper: %s: purged %d dangling wisp_dependencies rows", dbName, result.DanglingDepsPurged)
		}
		for _, a := range result.Anomalies {
			d.logger.Printf("wisp_reaper: %s: ANOMALY: %s", dbName, a.Message)
		}
	}
	if purgeErrors > 0 {
		mol.failStep("purge", fmt.Sprintf("%d databases had purge errors", purgeErrors))
	} else {
		mol.closeStep("purge")
	}

	// Step 3b: Close plugin receipts (fast-track — 1h instead of 7d stale age)
	pluginReceiptAge := 1 * time.Hour
	var totalPluginClosed int
	for _, dbName := range databases {
		if err := reaper.ValidateDBName(dbName); err != nil {
			continue
		}
		db, err := reaper.OpenDB(host, port, dbName, 10*time.Second, 10*time.Second)
		if err != nil {
			continue
		}
		if ok, _ := reaper.HasReaperSchema(db); !ok {
			db.Close()
			continue
		}
		result, err := reaper.ClosePluginReceipts(db, dbName, pluginReceiptAge, dryRun)
		db.Close()
		if err != nil {
			d.logger.Printf("wisp_reaper: %s: plugin receipt close error: %v", dbName, err)
			continue
		}
		totalPluginClosed += result.Closed
		if result.Closed > 0 {
			d.logger.Printf("wisp_reaper: %s: closed %d plugin receipts", dbName, result.Closed)
		}
	}

	// Step 3c: Close plugin dispatch mails (daemon→dog instruction beads that are never closed)
	pluginDispatchAge := 1 * time.Hour
	var totalDispatchClosed int
	for _, dbName := range databases {
		if err := reaper.ValidateDBName(dbName); err != nil {
			continue
		}
		db, err := reaper.OpenDB(host, port, dbName, 10*time.Second, 10*time.Second)
		if err != nil {
			continue
		}
		if ok, _ := reaper.HasReaperSchema(db); !ok {
			db.Close()
			continue
		}
		result, err := reaper.ClosePluginDispatches(db, dbName, pluginDispatchAge, dryRun)
		db.Close()
		if err != nil {
			d.logger.Printf("wisp_reaper: %s: plugin dispatch close error: %v", dbName, err)
			continue
		}
		totalDispatchClosed += result.Closed
		if result.Closed > 0 {
			d.logger.Printf("wisp_reaper: %s: closed %d plugin dispatches", dbName, result.Closed)
		}
	}

	// Step 4: Auto-close
	autoCloseErrors := 0
	for _, dbName := range databases {
		if err := reaper.ValidateDBName(dbName); err != nil {
			continue
		}
		db, err := reaper.OpenDB(host, port, dbName, 10*time.Second, 10*time.Second)
		if err != nil {
			autoCloseErrors++
			continue
		}
		// Auto-close operates on the issues table, not wisps, but if the database
		// has no beads schema at all we should skip it too.
		if ok, _ := reaper.HasReaperSchema(db); !ok {
			db.Close()
			continue
		}
		result, err := reaper.AutoClose(db, dbName, defaultStaleIssueAge, dryRun)
		db.Close()
		if err != nil {
			d.logger.Printf("wisp_reaper: %s: auto-close error: %v", dbName, err)
			autoCloseErrors++
			continue
		}
		totalAutoClosed += result.Closed
	}
	if autoCloseErrors > 0 {
		mol.failStep("auto-close", fmt.Sprintf("%d databases had auto-close errors", autoCloseErrors))
	} else {
		mol.closeStep("auto-close")
	}

	// Step 5: Report
	if totalOpen > wispAlertThreshold {
		d.logger.Printf("wisp_reaper: WARNING: %d open wisps exceed threshold %d — investigate wisp lifecycle",
			totalOpen, wispAlertThreshold)
	}
	summary := fmt.Sprintf("wisp_reaper: cycle complete — reaped=%d", totalReaped)
	if totalMoleculeSteps > 0 {
		summary += fmt.Sprintf(" molecule_steps_closed=%d", totalMoleculeSteps)
	}
	summary += fmt.Sprintf(" purged=%d mail_purged=%d dangling_deps_purged=%d plugin_closed=%d dispatch_closed=%d auto_closed=%d open=%d databases=%d dryRun=%v",
		totalPurged, totalMailPurged, totalDanglingDeps, totalPluginClosed, totalDispatchClosed, totalAutoClosed, totalOpen, len(databases), dryRun)
	d.logger.Printf("%s", summary)
	mol.closeStep("report")
}

// doltServerPort returns the configured Dolt server port.
func (d *Daemon) doltServerPort() int {
	if d.doltServer != nil {
		return d.doltServer.config.Port
	}
	if port := agentconfig.ResolveDoltPort(d.config.TownRoot); port > 0 {
		return port
	}
	return doltserver.DefaultPort
}

func (d *Daemon) doltServerHost() string {
	if d.doltServer != nil && d.doltServer.config.Host != "" {
		return d.doltServer.config.Host
	}
	if host := agentconfig.ResolveDoltHost(d.config.TownRoot); host != "" {
		return host
	}
	if cfg := doltserver.DefaultConfig(d.config.TownRoot); cfg.Host != "" {
		return cfg.Host
	}
	return "127.0.0.1"
}
