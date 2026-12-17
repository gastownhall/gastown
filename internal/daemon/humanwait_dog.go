package daemon

import (
	"time"

	"github.com/steveyegge/gastown/internal/humanwait"
)

const defaultHumanWaitDogInterval = 1 * time.Hour

// humanWaitDogInterval returns the configured interval, or the default (1h).
func humanWaitDogInterval(config *DaemonPatrolConfig) time.Duration {
	if config != nil && config.Patrols != nil && config.Patrols.HumanWaitDog != nil {
		if config.Patrols.HumanWaitDog.IntervalStr != "" {
			if d, err := time.ParseDuration(config.Patrols.HumanWaitDog.IntervalStr); err == nil && d > 0 {
				return d
			}
		}
	}
	return defaultHumanWaitDogInterval
}

// humanWaitDogTopN returns the configured digest cap, or the default.
func humanWaitDogTopN(config *DaemonPatrolConfig) int {
	if config != nil && config.Patrols != nil && config.Patrols.HumanWaitDog != nil {
		if config.Patrols.HumanWaitDog.TopN > 0 {
			return config.Patrols.HumanWaitDog.TopN
		}
	}
	return humanwait.DefaultTopN
}

// humanWaitDogStaleAfter returns the configured staleness expiry, or the
// default (48h). A value <= 0 in config falls back to the default — the
// 48h re-surface is the law-bearing behavior of the push path and must not
// be disableable by accident.
func humanWaitDogStaleAfter(config *DaemonPatrolConfig) time.Duration {
	if config != nil && config.Patrols != nil && config.Patrols.HumanWaitDog != nil {
		if config.Patrols.HumanWaitDog.StaleAfterStr != "" {
			if d, err := time.ParseDuration(config.Patrols.HumanWaitDog.StaleAfterStr); err == nil && d > 0 {
				return d
			}
		}
	}
	return humanwait.DefaultStaleAfter
}

// runHumanWaitDog executes one blocked-on-human push-path cycle (ga-vvw).
//
// Zero-LLM: pure bd queries + text rendering via internal/humanwait. The
// cycle scans every town store for open beads carrying the EXPLICIT
// "blocked-on-human" marker, reconciles first-seen state (48h staleness →
// re-surface), refreshes the ONE rolling digest bead (digest-collapse:
// never mints a new digest bead per cycle), and persists state for the
// session-start marker.
//
// ZFC Exemption: like the compactor/checkpoint dogs, this executes
// imperatively in Go rather than via agent-driven formula execution — the
// job is deterministic text processing with no judgment calls, and routing
// it through an LLM would reintroduce exactly the inference the decision
// brief forbids (marker must be explicit, never inferred).
func (d *Daemon) runHumanWaitDog() {
	if !d.isPatrolActive("human_wait_dog") {
		return
	}

	stores := humanwait.DiscoverStores(d.config.TownRoot)
	if len(stores) == 0 {
		d.logger.Printf("humanwait_dog: no beads stores found, skipping cycle")
		return
	}

	topN := humanWaitDogTopN(d.patrolConfig)
	staleAfter := humanWaitDogStaleAfter(d.patrolConfig)

	d.logger.Printf("humanwait_dog: cycle starting (%d stores, topN=%d, staleAfter=%v)",
		len(stores), topN, staleAfter)

	res, err := humanwait.RunCycle(humanwait.CycleOptions{
		TownRoot:   d.config.TownRoot,
		Stores:     stores,
		TopN:       topN,
		StaleAfter: staleAfter,
	})

	if res != nil {
		staleCount := 0
		for _, it := range res.Items {
			if it.Stale {
				staleCount++
			}
		}
		d.logger.Printf("humanwait_dog: cycle #%d done — total=%d stale=%d new=%d resolved=%d digest-bead=%s",
			res.State.Cycle, len(res.Items), staleCount, res.NewCount, res.ResolvedCount, res.DigestBeadID)
	}
	if err != nil {
		// Soft failure: state may still be persisted; the next cycle retries.
		d.logger.Printf("humanwait_dog: cycle completed with errors: %v", err)
	}
}
