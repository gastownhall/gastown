package cmd

import (
	"sync"

	"github.com/steveyegge/gastown/internal/session"
	"github.com/steveyegge/gastown/internal/tmux"
)

// censusTmux is the tmux surface the heartbeat census needs. *tmux.Tmux
// satisfies it; tests substitute a fake.
type censusTmux interface {
	ListSessions() ([]string, error)
	IsAgentAlive(session string) bool
}

// deaconAgentCensusFn is the census hook used by syncDeaconHeartbeatStores.
// Tests replace it to keep heartbeat writes hermetic; the default runs the
// real tmux census.
var deaconAgentCensusFn = agentHeartbeatCensus

// agentHeartbeatCensus counts the town's agent population for the Deacon
// heartbeat file (hq-quze). healthy_agents = Gas Town tmux sessions whose
// agent process is alive; unhealthy_agents = Gas Town sessions whose agent
// process is dead (zombie sessions). Previously the heartbeat writer hardcoded
// 0/0, so monitoring read "zero healthy agents" during normal operation while
// 7-8 tmux sessions were alive.
//
// Scope note: this is a tmux-observable census. Agents that are expected but
// absent from tmux entirely are not counted here (a tmux-only census cannot
// see them); the daemon's ensure*Running paths own that population.
//
// Cost: one ListSessions call plus one IsAgentAlive check per known session
// (parallelized, same pattern as gt status). Heartbeat writes happen a few
// times per patrol cycle, not on a hot path.
func agentHeartbeatCensus() (healthy, unhealthy int) {
	return censusSessions(tmux.NewTmux())
}

// censusSessions implements the hq-quze census against an injectable tmux.
// Sessions that do not belong to Gas Town (session.IsKnownSession) are
// ignored — the town tmux socket may also host unrelated sessions.
// When the tmux server is unreachable there is no observable population, so
// both counts are zero rather than a guess; the heartbeat timestamp still
// carries Deacon liveness.
func censusSessions(t censusTmux) (healthy, unhealthy int) {
	sessions, err := t.ListSessions()
	if err != nil {
		return 0, 0
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, s := range sessions {
		if !session.IsKnownSession(s) {
			continue
		}
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			alive := t.IsAgentAlive(name)
			mu.Lock()
			if alive {
				healthy++
			} else {
				unhealthy++
			}
			mu.Unlock()
		}(s)
	}
	wg.Wait()
	return healthy, unhealthy
}
