package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/podnet"
)

// AssignmentList is what a worker runs. FenceEpoch is the node's current
// fencing token; the agent must hold it before acting. ControlPlaneEpoch
// changes when the control-plane state is restored from a backup: the agent
// echoes it in its reports, and a report under another epoch is refused
// until the agent has fetched this list again (CodeStaleEpoch).
type AssignmentList struct {
	FenceEpoch        uint64              `json:"fenceEpoch"`
	ControlPlaneEpoch int64               `json:"controlPlaneEpoch"`
	Items             []master.Assignment `json:"items"`
	// Volumes are the named volumes this node must hold; the worker
	// creates any it lacks (kt volume create).
	Volumes []string `json:"volumes"`
	// Network is this node's instance network: its subnet, the routes to
	// other workers, internal names, and NodePorts. Absent from an older
	// master.
	Network *podnet.Plan `json:"network,omitempty"`
	// Logs, when set, is where the worker ships every instance's logs.
	Logs *LogSink `json:"logs,omitempty"`
	// RestoreHold is set after a control-plane restore until the workers
	// have confirmed their volume copies: do not start an instance with
	// volumes that is not running yet, and delete no volume copy.
	RestoreHold bool `json:"restoreHold,omitempty"`
	// MasterVersion and AgentVersion are the versions of the master and of
	// this node's agent as it last reported (for kt upgrade).
	MasterVersion string `json:"masterVersion,omitempty"`
	AgentVersion  string `json:"agentVersion,omitempty"`
}

// LogSink is the Loki the workers ship logs to: the monitoring Box's Loki
// NodePort, reached on the worker itself (every worker opens every
// NodePort).
type LogSink struct {
	LokiNodePort int `json:"lokiNodePort"`
}

// InstanceReport carries a worker's instance statuses.
type InstanceReport struct {
	FenceEpoch        uint64                  `json:"fenceEpoch"`
	ControlPlaneEpoch int64                   `json:"controlPlaneEpoch"`
	Instances         []master.InstanceStatus `json:"instances"`
	// Unlisted are local instances the assignment list does not name that
	// still run or hold volumes; Volumes are the volume copies on the node
	// (nil: unknown). After a restore, a report with no Unlisted and known
	// Volumes confirms the node to the restore hold.
	Unlisted []string `json:"unlisted,omitempty"`
	Volumes  []string `json:"volumes"`
}

// InstanceReportResult lists the instances the master rejected: the agent
// must stop them.
type InstanceReportResult struct {
	Accepted int               `json:"accepted"`
	Rejected []master.Rejected `json:"rejected,omitempty"`
}

// ownUnfencedNode checks that a worker acts on its own, unfenced node.
func (s *Server) ownUnfencedNode(w http.ResponseWriter, r *http.Request, id Identity) (uint64, bool) {
	name := r.PathValue("name")
	if name != id.Name {
		writeErr(w, http.StatusForbidden, CodeForbidden, "a worker may only act on its own node")
		return 0, false
	}
	n, err := s.M.Nodes.Get(name)
	if err != nil {
		fromError(w, err)
		return 0, false
	}
	if n.Fenced {
		writeErr(w, http.StatusForbidden, CodeForbidden, "node is fenced: stop instances and provide stop evidence before reporting")
		return 0, false
	}
	return n.FenceEpoch, true
}

func (s *Server) nodeAssignments(w http.ResponseWriter, r *http.Request, id Identity) {
	epoch, ok := s.ownUnfencedNode(w, r, id)
	if !ok {
		return
	}
	items, held, err := s.M.HeldAssignments(id.Name)
	if err != nil {
		fromError(w, err)
		return
	}
	if items == nil {
		items = []master.Assignment{}
	}
	vols, err := s.M.NodeVolumeRequests(id.Name)
	if err != nil {
		fromError(w, err)
		return
	}
	plan, err := s.M.NetworkPlan(id.Name)
	if err != nil {
		fromError(w, err)
		return
	}
	node, err := s.M.Nodes.Get(id.Name)
	if err != nil {
		fromError(w, err)
		return
	}
	list := AssignmentList{FenceEpoch: epoch, ControlPlaneEpoch: s.controlPlaneEpoch(), Items: items, Volumes: vols, Network: &plan, RestoreHold: held,
		MasterVersion: s.M.Version, AgentVersion: node.AgentVersion}
	if port, err := s.M.LokiNodePort(); err != nil {
		fromError(w, err)
		return
	} else if port > 0 {
		list.Logs = &LogSink{LokiNodePort: port}
	}
	writeJSON(w, http.StatusOK, list)
}

// NodeChanges is the answer to a change poll: pass Version as ?since next.
type NodeChanges struct {
	Version uint64 `json:"version"`
}

// nodeChanges long-polls until something a worker acts on has changed since
// ?since, or ?wait has passed.
func (s *Server) nodeChanges(w http.ResponseWriter, r *http.Request, id Identity) {
	if r.PathValue("name") != id.Name {
		writeErr(w, http.StatusForbidden, CodeForbidden, "a worker may only act on its own node")
		return
	}
	var since uint64
	if v := r.URL.Query().Get("since"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			writeErr(w, http.StatusBadRequest, CodeInvalid, "since must be a version from an earlier answer")
			return
		}
		since = n
	}
	wait := 20 * time.Second
	if v := r.URL.Query().Get("wait"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			writeErr(w, http.StatusBadRequest, CodeInvalid, "wait must be a duration such as 20s")
			return
		}
		wait = min(d, logPollMax)
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	writeJSON(w, http.StatusOK, NodeChanges{Version: s.M.WatchChanges(ctx, since)})
}

func (s *Server) reportInstances(w http.ResponseWriter, r *http.Request, id Identity) {
	if _, ok := s.ownUnfencedNode(w, r, id); !ok {
		return
	}
	var rep InstanceReport
	if !decode(w, r, &rep) {
		return
	}
	if !s.currentEpoch(w, rep.ControlPlaneEpoch) {
		return
	}
	rejected, err := s.M.ReportInstances(id.Name, rep.FenceEpoch, rep.Instances, s.now())
	if err != nil {
		fromError(w, err)
		return
	}
	if err := s.M.ConfirmAfterRestore(id.Name, rep.Unlisted, rep.Volumes, s.now()); err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, InstanceReportResult{Accepted: len(rep.Instances) - len(rejected), Rejected: rejected})
}

func (s *Server) ingressConfig(w http.ResponseWriter, _ *http.Request) {
	c, err := s.M.IngressConfig()
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// IngressAck reports the configuration generation the ingress controller
// has applied (validated and reloaded).
type IngressAck struct {
	Generation uint64 `json:"generation"`
}

func (s *Server) ingressAck(w http.ResponseWriter, r *http.Request) {
	var req IngressAck
	if !decode(w, r, &req) {
		return
	}
	acked, err := s.M.AckIngress(req.Generation)
	if errors.Is(err, master.ErrFutureGeneration) {
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
		return
	}
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, IngressAck{Generation: acked})
}

// controlPlaneEpoch is the store's restore epoch (0 for a store without one).
func (s *Server) controlPlaneEpoch() int64 {
	if e, ok := s.M.KV.(interface{ Epoch() int64 }); ok {
		return e.Epoch()
	}
	return 0
}

// currentEpoch refuses a worker report made under another control-plane
// epoch: the worker acted on state from before a restore and must fetch its
// assignments again before its reports count.
func (s *Server) currentEpoch(w http.ResponseWriter, got int64) bool {
	if cur := s.controlPlaneEpoch(); got != cur {
		writeErr(w, http.StatusConflict, CodeStaleEpoch, fmt.Sprintf("control-plane epoch %d is stale (now %d: the state was restored from a backup); fetch assignments again", got, cur))
		return false
	}
	return true
}
