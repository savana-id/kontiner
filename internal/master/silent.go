package master

import (
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
)

// silentNodes are the nodes whose last heartbeat is older than
// HeartbeatGrace. For that long after the master started there are none: no
// worker could report while it was down, so old heartbeats say nothing yet.
func (m *Master) silentNodes(nodes map[string]cluster.Node) map[string]bool {
	now := time.Now()
	if m.clock != nil {
		now = m.clock()
	}
	if now.Sub(m.started) <= HeartbeatGrace {
		return nil
	}
	silent := map[string]bool{}
	for name, n := range nodes {
		if n.Unhealthy(now, HeartbeatGrace) {
			silent[name] = true
		}
	}
	return silent
}

// withdrawn are the IDs of the instances that get no new traffic because
// their node went silent: their last status still says ready, but the node
// may be gone. They are not replaced; that takes a fence, since the node may
// also be running and only cut off from the master.
//
// An instance stays in use while no instance of its workload is ready on a
// node that reports: an address that may work is better than none.
func (m *Master) withdrawn(all map[string]Assignment, nodes map[string]cluster.Node) map[string]bool {
	silent := m.silentNodes(nodes)
	if len(silent) == 0 {
		return nil
	}
	type workload struct{ box, name string }
	covered := map[workload]bool{}
	for _, a := range all {
		if a.Job == "" && !silent[a.Node] && instanceIP(a, nodes) != "" {
			covered[workload{a.Box, a.Workload}] = true
		}
	}
	out := map[string]bool{}
	for id, a := range all {
		if silent[a.Node] && covered[workload{a.Box, a.Workload}] {
			out[id] = true
		}
	}
	return out
}
