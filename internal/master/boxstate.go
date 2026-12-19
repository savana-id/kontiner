package master

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/instance"

	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

// BoxState is what the controller knows about a Box beyond its desired
// revision: the last revision that rolled out successfully.
type BoxState struct {
	LastSucceededRevision int64  `json:"lastSucceededRevision,omitempty"`
	LastSucceededOp       string `json:"lastSucceededOperation,omitempty"`
}

// InstanceView is one instance as seen in the Box status.
type InstanceView struct {
	ID       string `json:"id"`
	Workload string `json:"workload"`
	Revision int64  `json:"revision"`
	Node     string `json:"node"`
	Phase    string `json:"phase"`
	Ready    bool   `json:"ready"`
	Stopping bool   `json:"stopping,omitempty"`
	// Reason is what the worker last reported, e.g. why the instance failed.
	Reason string `json:"reason,omitempty"`
	// IP is the internal address (WORKLOAD.BOX resolves to the ready ones).
	IP string `json:"ip,omitempty"`
}

// BoxEvent is one entry of a Box's history: an operation starting, its
// progress, and how it ended.
type BoxEvent struct {
	Time      time.Time `json:"time"`
	Operation string    `json:"operation"`
	Message   string    `json:"message"`
}

// maxBoxEvents bounds the events describe returns (the newest are kept).
const maxBoxEvents = 30

// BoxStatus is the desired revision, the last successful one, the latest
// operation, and the instances actually assigned.
type BoxStatus struct {
	BoxRecord
	BoxState
	LastOperation      string `json:"lastOperation,omitempty"`
	LastOperationPhase string `json:"lastOperationPhase,omitempty"`
	// LastOperationReason says why the latest operation failed or was aborted.
	LastOperationReason string `json:"lastOperationReason,omitempty"`
	// Members is each member's state in the latest apply.
	Members   []deploy.Member `json:"members,omitempty"`
	Instances []InstanceView  `json:"instances"`
	// Events is the Box's operation history, oldest first.
	Events []BoxEvent `json:"events"`
}

func boxStateKey(box string) string { return "boxstate/" + box }

// BoxState returns the recorded state of a Box (zero if none yet).
func (m *Master) BoxState(box string) (BoxState, error) {
	it, err := m.KV.Get(boxStateKey(box))
	if errors.Is(err, store.ErrNotFound) {
		return BoxState{}, nil
	}
	if err != nil {
		return BoxState{}, err
	}
	var s BoxState
	err = json.Unmarshal(it.Value, &s)
	return s, err
}

func (m *Master) recordSuccess(box string, rev int64, opID string) error {
	raw, _ := json.Marshal(BoxState{LastSucceededRevision: rev, LastSucceededOp: opID})
	_, err := m.KV.Put(boxStateKey(box), raw, -1)
	return err
}

// BoxRevision returns one revision of a Box from history.
func (m *Master) BoxRevision(box string, rev int64) (BoxRecord, error) {
	it, err := m.KV.Get(boxRevKey(box, rev))
	if err != nil {
		return BoxRecord{}, fmt.Errorf("box %s revision %d: %w", box, rev, err)
	}
	var rec BoxRecord
	err = json.Unmarshal(it.Value, &rec)
	return rec, err
}

// GetBoxStatus returns the desired and actual state of a Box.
func (m *Master) GetBoxStatus(box string) (BoxStatus, error) {
	rec, err := m.GetBox(box)
	if err != nil {
		return BoxStatus{}, err
	}
	st, err := m.BoxState(box)
	if err != nil {
		return BoxStatus{}, err
	}
	out := BoxStatus{BoxRecord: rec, BoxState: st, Instances: []InstanceView{}}
	all, _, err := m.assignments()
	if err != nil {
		return BoxStatus{}, err
	}
	nodes, _, err := m.nodeMap()
	if err != nil {
		return BoxStatus{}, err
	}
	finished, err := m.finishedRuns()
	if err != nil {
		return BoxStatus{}, err
	}
	for _, a := range all {
		if a.Box != box {
			continue
		}
		v := InstanceView{ID: a.InstanceID, Workload: a.Workload, Revision: a.RevisionNum, Node: a.Node,
			Phase: "Assigned", Ready: ready(a, nodes), Stopping: a.Stop}
		if s := trusted(a, nodes); s != nil {
			v.Phase, v.Reason = shownPhase(a, s, finished)
			v.IP = s.IP
		}
		out.Instances = append(out.Instances, v)
	}
	sort.Slice(out.Instances, func(i, j int) bool { return out.Instances[i].ID < out.Instances[j].ID })
	ops, err := m.Operations.List()
	if err != nil {
		return BoxStatus{}, err
	}
	var latest *operation.Operation
	out.Events = []BoxEvent{}
	for i := range ops {
		if ops[i].Target != boxTarget(box) {
			continue
		}
		if latest == nil || ops[i].CreatedAt.After(latest.CreatedAt) {
			latest = &ops[i]
		}
		out.Events = append(out.Events, opEvents(ops[i])...)
	}
	sort.SliceStable(out.Events, func(i, j int) bool { return out.Events[i].Time.Before(out.Events[j].Time) })
	if len(out.Events) > maxBoxEvents {
		out.Events = out.Events[len(out.Events)-maxBoxEvents:]
	}
	if latest != nil {
		out.LastOperation, out.LastOperationPhase = latest.ID, string(latest.Phase)
		if latest.Phase == operation.Failed || latest.Phase == operation.Aborted || latest.Phase == operation.Aborting {
			out.LastOperationReason = latest.Reason
		}
		if latest.Type == OpApplyBox {
			if members, err := m.RolloutMembers(latest.ID); err == nil {
				out.Members = members
			}
		}
		if latest.Phase.Terminal() {
			liveMembers(rec, out.Members, all, nodes)
		}
	}
	return out, nil
}

// liveMembers corrects, once the latest operation has ended, the Workload
// and Service members it recorded with what is running now: instances fail
// after an apply (an agent restart cleans them up), and a status that still
// read "2/2 ready" would hide the outage.
func liveMembers(rec BoxRecord, members []deploy.Member, all map[string]Assignment, nodes map[string]cluster.Node) {
	type count struct{ ready, failed int }
	live := map[string]*count{}
	for _, a := range all {
		if a.Box != rec.Name || a.Stop || a.Job != "" || !rec.current(a) {
			continue
		}
		c := live[a.Workload]
		if c == nil {
			c = &count{}
			live[a.Workload] = c
		}
		if ready(a, nodes) {
			c.ready++
		} else if s := trusted(a, nodes); s != nil && s.Phase == instance.PhaseFailed {
			c.failed++
		}
	}
	want := map[string]int{}
	for _, w := range rec.Bundle.Workloads {
		want[w.Name] = w.Spec.Replicas
	}
	selects := map[string]string{}
	for _, s := range rec.Bundle.Services {
		selects[s.Name] = s.Spec.Workload
	}
	degraded := func(workload string) (string, bool) {
		n, ok := want[workload]
		c := live[workload]
		if c == nil {
			c = &count{}
		}
		if !ok || c.ready >= n {
			return "", false
		}
		why := fmt.Sprintf("%d/%d ready now", c.ready, n)
		if c.failed > 0 {
			why += fmt.Sprintf("; %d failed", c.failed)
		}
		return why, true
	}
	for i := range members {
		mem := &members[i]
		if mem.Phase != string(operation.Succeeded) {
			continue
		}
		var why string
		var bad bool
		switch mem.Kind {
		case "Workload":
			why, bad = degraded(mem.Name)
		case "Service":
			if _, bad = degraded(selects[mem.Name]); bad {
				n := 0
				if c := live[selects[mem.Name]]; c != nil {
					n = c.ready
				}
				why = fmt.Sprintf("%d ready endpoint(s) now", n)
			}
		}
		if bad {
			mem.Phase, mem.Reason = "Degraded", why
		}
	}
}

// ErrNoRollbackTarget means there is no earlier revision to roll back to.
var ErrNoRollbackTarget = errors.New("master: no revision to roll back to")

// RollbackBox applies an earlier revision of a Box again as a new apply
// operation (recorded as a new revision with the old content). toRevision 0
// means the last successful revision other than the current desired one.
func (m *Master) RollbackBox(box string, toRevision int64, idempotencyKey, caller string) (ApplyResult, error) {
	cur, err := m.GetBox(box)
	if err != nil {
		return ApplyResult{}, err
	}
	if toRevision == 0 {
		st, err := m.BoxState(box)
		if err != nil {
			return ApplyResult{}, err
		}
		toRevision = st.LastSucceededRevision
		if toRevision == 0 || (toRevision == cur.Revision && cur.Revision > 0) {
			return ApplyResult{}, fmt.Errorf("%w: box %s has no successful revision other than the current one; pass a revision", ErrNoRollbackTarget, box)
		}
	}
	target, err := m.BoxRevision(box, toRevision)
	if err != nil {
		return ApplyResult{}, err
	}
	b := target.Bundle
	return m.ApplyBox(&b, idempotencyKey, caller)
}

// opEvents turns one operation into events: created, each progress
// message, and its end.
func opEvents(op operation.Operation) []BoxEvent {
	ev := []BoxEvent{{Time: op.CreatedAt, Operation: op.ID, Message: op.Type + " started" + by(op.Caller)}}
	for _, p := range op.Progress {
		ev = append(ev, BoxEvent{Time: p.Time, Operation: op.ID, Message: p.Message})
	}
	if op.Phase.Terminal() || op.Phase == operation.Aborting {
		msg := string(op.Phase)
		if op.Reason != "" {
			msg += ": " + op.Reason
		}
		ev = append(ev, BoxEvent{Time: op.UpdatedAt, Operation: op.ID, Message: msg})
	}
	return ev
}

func by(caller string) string {
	if caller == "" {
		return ""
	}
	return " by " + caller
}
