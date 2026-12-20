package master

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/cron"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/quantity"
	"github.com/savana-id/kontiner/internal/scheduler"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/internal/volume"
)

// Assignment tells a worker to run (or, with Stop, to stop) one instance.
// The worker runs exactly the assignments listed for its node and stops any
// instance that is not listed. The worker's latest status is stored in the
// assignment itself, so a status can only ever describe the assignment it
// was reported against.
type Assignment struct {
	cluster.Assignment
	Box         string                `json:"box"`
	Workload    string                `json:"workload"`
	RevisionNum int64                 `json:"revisionNum"`
	Image       string                `json:"image"`
	Spec        manifest.WorkloadSpec `json:"spec"`
	APIAccess   bool                  `json:"apiAccess,omitempty"`
	Stop        bool                  `json:"stop,omitempty"`
	// Job names the CronJob this instance is a run of (Workload then holds
	// the same name); empty for a Workload's instance.
	Job string `json:"job,omitempty"`
	// Keep holds a finished run's record (and so its logs) for the
	// CronJob's history: collect does not delete it while set.
	Keep bool `json:"keep,omitempty"`
	// Replace marks an instance an operator asked to replace (kt delete
	// instance): converge treats it as outdated, so a replacement is placed
	// and made ready before it is stopped, as in a rolling update.
	Replace bool `json:"replace,omitempty"`
	// PlacedEpoch is the node's fence epoch when the instance was placed.
	PlacedEpoch uint64          `json:"placedEpoch"`
	CreatedAt   time.Time       `json:"createdAt"`
	Status      *InstanceStatus `json:"status,omitempty"`
}

// InstanceStatus is what a worker reports for one assigned instance.
type InstanceStatus struct {
	InstanceID          string               `json:"instanceID"`
	PlacementGeneration uint64               `json:"placementGeneration"`
	FenceEpoch          uint64               `json:"fenceEpoch"`
	Phase               instance.Phase       `json:"phase"`
	Ready               bool                 `json:"ready"`
	Reason              string               `json:"reason,omitempty"`
	Exit                *instance.ExitStatus `json:"exit,omitempty"`
	// VolumesUnmounted confirms, with a Stopped or Failed phase, that every
	// volume of the instance is unmounted on the worker. A writable volume is
	// released only on this confirmation or on accepted fencing evidence.
	VolumesUnmounted bool      `json:"volumesUnmounted,omitempty"`
	ReportedAt       time.Time `json:"reportedAt"`
	// IP is the instance's internal address on its worker's subnet.
	IP string `json:"ip,omitempty"`
	// CPUCores is the instance's CPU use, in cores, since the worker's
	// previous report; nil until the worker has a rate. The horizontal
	// autoscaler reads it. It is not a change a rollout acts on.
	CPUCores *float64 `json:"cpuCores,omitempty"`
	// MemoryBytes is the instance's current memory use (its cgroup's
	// memory.current) when the worker sampled CPU; nil when unknown. It is
	// exported as a metric only.
	MemoryBytes *uint64 `json:"memoryBytes,omitempty"`
}

// Rejected names a reported instance the master does not accept.
type Rejected struct {
	InstanceID string `json:"instanceID"`
	Reason     string `json:"reason"`
}

// UnboundGrace is how long an apply may stay unbound to a revision (a client
// retry can still complete it) before the controller fails it.
var UnboundGrace = time.Minute

// HeartbeatGrace is how recently a node must have reported to take new
// instances.
var HeartbeatGrace = cluster.DefaultHeartbeatGrace

func assignKey(id string) string  { return "assign/" + id }
func rolloutKey(op string) string { return "rollout/" + op }

// RolloutState is the controller's record of one apply operation.
type RolloutState struct {
	Members []deploy.Member `json:"members"`
	// Restoring is set after the apply failed or was aborted: the controller
	// then converges the Box back to RestoreRevision (0: no earlier
	// successful revision, so the Box's instances are stopped).
	Restoring       bool      `json:"restoring,omitempty"`
	Failure         string    `json:"failure,omitempty"`
	RestoreRevision int64     `json:"restoreRevision,omitempty"`
	RestoreSince    time.Time `json:"restoreSince,omitempty"`
	// KeepRunning: the failed apply re-converged the last successful
	// revision, so its instances are left running rather than stopped.
	KeepRunning bool `json:"keepRunning,omitempty"`
	// IngressGen is, per Ingress member, the first ingress configuration
	// generation that routes it to a ready backend of the target revision.
	IngressGen map[string]uint64 `json:"ingressGen,omitempty"`
}

func (m *Master) assignments() (map[string]Assignment, map[string]int64, error) {
	items, err := m.KV.List("assign/")
	if err != nil {
		return nil, nil, err
	}
	out, revs := map[string]Assignment{}, map[string]int64{}
	for _, it := range items {
		var a Assignment
		if err := json.Unmarshal(it.Value, &a); err != nil {
			return nil, nil, err
		}
		out[a.InstanceID], revs[a.InstanceID] = a, it.Revision
	}
	return out, revs, nil
}

// trusted returns the assignment's status if the controller may rely on it:
// reported for this placement generation at the node's current fence epoch
// while the node is unfenced.
func trusted(a Assignment, nodes map[string]cluster.Node) *InstanceStatus {
	s := a.Status
	if s == nil || s.PlacementGeneration != a.PlacementGeneration {
		return nil
	}
	if n, ok := nodes[a.Node]; !ok || !n.ValidToken(s.FenceEpoch) {
		return nil
	}
	return s
}

func ready(a Assignment, nodes map[string]cluster.Node) bool {
	s := trusted(a, nodes)
	return s != nil && s.Ready && s.Phase == instance.PhaseReady
}

// specDigest identifies what an instance runs: image, user, env, files,
// resources, volumes, probes, and init. An instance whose digest equals the
// target's is current whatever revision created it, so an apply that changes
// only other members, or a rollback to what is running, restarts nothing.
// Replicas, scaling, rollout, and the progress deadline shape the workload,
// not its instances: changing them adds or stops instances and replaces none.
func specDigest(spec manifest.WorkloadSpec) string {
	spec.Replicas, spec.Scaling, spec.Rollout, spec.ProgressDeadline = 0, manifest.Scaling{}, manifest.Rollout{}, ""
	raw, _ := json.Marshal(spec)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// currentFor reports whether a is a current instance of workload w.
func currentFor(a Assignment, w manifest.Named[manifest.WorkloadSpec]) bool {
	return a.Workload == w.Name && specDigest(a.Spec) == specDigest(w.Spec)
}

func (m *Master) nodeMap() (map[string]cluster.Node, []cluster.Node, error) {
	list, err := m.Nodes.List()
	if err != nil {
		return nil, nil, err
	}
	byName := map[string]cluster.Node{}
	for _, n := range list {
		byName[n.Name] = n
	}
	return byName, list, nil
}

// NodeAssignments returns the assignments of one node, sorted by instance.
func (m *Master) NodeAssignments(node string) ([]Assignment, error) {
	all, _, err := m.assignments()
	if err != nil {
		return nil, err
	}
	var out []Assignment
	for _, a := range all {
		if a.Node == node {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].InstanceID < out[j].InstanceID })
	return out, nil
}

// ReportInstances records worker statuses. A status is accepted only for an
// instance assigned to that node at the same placement generation; anything
// else is rejected so the agent stops it.
//
// Each status is written into its assignment with a compare-and-swap on the
// assignment record, so it cannot outlive or attach to a replaced or deleted
// assignment. The node's fencing token is checked first and recorded with
// the status; the controller re-checks it against the node's current epoch
// whenever it uses a status, so a report racing with fencing is never relied
// on.
func (m *Master) ReportInstances(node string, epoch uint64, reports []InstanceStatus, now time.Time) ([]Rejected, error) {
	n, err := m.Nodes.Get(node)
	if err != nil {
		return nil, err
	}
	if !n.ValidToken(epoch) {
		return nil, cluster.ErrFenced
	}
	var rejected []Rejected
	for _, r := range reports {
		r.ReportedAt, r.FenceEpoch = now.UTC(), epoch
		reason, err := m.recordStatus(node, r)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			rejected = append(rejected, Rejected{r.InstanceID, reason})
		}
	}
	return rejected, nil
}

func (m *Master) recordStatus(node string, r InstanceStatus) (string, error) {
	for {
		it, err := m.KV.Get(assignKey(r.InstanceID))
		if errors.Is(err, store.ErrNotFound) {
			return "not assigned to this node: stop it", nil
		}
		if err != nil {
			return "", err
		}
		var a Assignment
		if err := json.Unmarshal(it.Value, &a); err != nil {
			return "", err
		}
		switch {
		case a.Node != node:
			return "not assigned to this node: stop it", nil
		case !cluster.AcceptStatus(a.PlacementGeneration, r.PlacementGeneration):
			return fmt.Sprintf("stale placement generation %d (current %d)", r.PlacementGeneration, a.PlacementGeneration), nil
		}
		changed, moved := statusChanged(a.Status, &r), phaseChanged(a.Status, &r)
		a.Status = &r
		err = m.writeAssignment(a, it.Revision)
		if errors.Is(err, store.ErrConflict) {
			continue // the controller changed the assignment: check again
		}
		if err == nil && changed {
			m.notify(a.Box) // a rollout may be waiting for this
		}
		if err == nil && moved {
			m.changes.bump() // routes and names follow readiness
		}
		return "", err
	}
}

// statusChanged reports a change a rollout acts on (not a mere heartbeat).
func statusChanged(old, cur *InstanceStatus) bool {
	return old == nil || old.Phase != cur.Phase || old.Ready != cur.Ready || old.IP != cur.IP ||
		old.VolumesUnmounted != cur.VolumesUnmounted || old.Reason != cur.Reason
}

// phaseChanged reports a change that alters the network plan. It leaves out
// the reason, which may change on every report.
func phaseChanged(old, cur *InstanceStatus) bool {
	return old == nil || old.Phase != cur.Phase || old.Ready != cur.Ready || old.IP != cur.IP
}

// putAssignment records a change of what a node must run and wakes the workers.
func (m *Master) putAssignment(a Assignment, rev int64) error {
	err := m.writeAssignment(a, rev)
	if err == nil {
		m.changes.bump()
	}
	return err
}

func (m *Master) writeAssignment(a Assignment, rev int64) error {
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	_, err = m.KV.Put(assignKey(a.InstanceID), raw, rev)
	return err
}

func (m *Master) stop(a Assignment, rev int64) error {
	if a.Stop {
		return nil
	}
	a.Stop = true
	return m.putAssignment(a, rev)
}

// Rollout returns the controller state recorded for an apply operation.
func (m *Master) Rollout(opID string) (RolloutState, error) {
	it, err := m.KV.Get(rolloutKey(opID))
	if err != nil {
		return RolloutState{}, err
	}
	var st RolloutState
	err = json.Unmarshal(it.Value, &st)
	return st, err
}

// RolloutMembers returns the per-member state recorded for an apply operation.
func (m *Master) RolloutMembers(opID string) ([]deploy.Member, error) {
	st, err := m.Rollout(opID)
	return st.Members, err
}

// Reconcile advances every active apply operation one step and removes
// instances that finished stopping. It is safe to call repeatedly and from a
// single loop; each step is idempotent.
func (m *Master) Reconcile(now time.Time) error {
	var errs []error
	if err := m.refreshIngress(); err != nil {
		errs = append(errs, err)
	}
	ops, err := m.Operations.List()
	if err != nil {
		return err
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].CreatedAt.Before(ops[j].CreatedAt) })
	for _, op := range ops {
		if op.Phase.Terminal() {
			continue
		}
		if err := m.reconcileOp(op, now); err != nil && !transient(err) {
			errs = append(errs, fmt.Errorf("operation %s: %w", op.ID, err))
		}
	}
	if err := m.reconcileCluster(now); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Reconcile runs everything in one pass, one Box after another: tests and
// tools use it. A running master uses a Controller, which works on Boxes in
// parallel and on the cluster-wide tasks separately.

// reconcileOp advances one Box operation.
func (m *Master) reconcileOp(op operation.Operation, now time.Time) error {
	switch op.Type {
	case OpApplyBox:
		return m.reconcileApply(op, now)
	case OpDeleteBox:
		return m.reconcileDelete(op)
	}
	return nil
}

// transientRetries is how often ReconcileBox starts over at once.
const transientRetries = 5

// transient errors mean another writer moved first: retry soon.
func transient(err error) bool {
	return errors.Is(err, operation.ErrPhaseChanged) || errors.Is(err, store.ErrConflict)
}

// reconcileCluster runs the tasks that are not about one Box operation:
// cron jobs, forgetting stopped instances, and repairing Boxes whose
// instances failed outside an operation.
func (m *Master) reconcileCluster(now time.Time) error {
	var errs []error
	if err := m.reconcileCronJobs(now); err != nil {
		errs = append(errs, fmt.Errorf("cronjobs: %w", err))
	}
	if err := m.collect(); err != nil {
		errs = append(errs, err)
	}
	if err := m.repairBoxes(now); err != nil {
		errs = append(errs, err)
	}
	if err := m.refreshPending(now); err != nil {
		errs = append(errs, err)
	}
	if err := m.reconcileRestoreHold(); err != nil {
		errs = append(errs, fmt.Errorf("restore hold: %w", err))
	}
	if err := PruneRevocations(m.KV, now); err != nil {
		errs = append(errs, fmt.Errorf("revocations: %w", err))
	}
	return errors.Join(errs...)
}

// ReconcileBox advances the operation in progress for box, if any. more
// reports that it is still in progress, so it should be looked at again.
func (m *Master) ReconcileBox(box string, now time.Time) (more bool, err error) {
	op, ok, err := m.Operations.Active(boxTarget(box))
	if err != nil {
		return true, err
	}
	if !ok {
		return false, m.repairBoxes(now) // an instance may have failed
	}
	if op.Phase.Terminal() || (op.Type != OpApplyBox && op.Type != OpDeleteBox) {
		return false, nil
	}
	// Forget what has stopped now: it holds room the rollout is waiting for.
	if err := m.collect(); err != nil {
		return true, err
	}
	err = m.reconcileOp(op, now)
	for i := 0; i < transientRetries && transient(err); i++ {
		// Usually a status report of the same instances: read again and go on
		// now, not after the controller's interval.
		if op, err = m.Operations.Get(op.ID); err != nil || op.Phase.Terminal() {
			break
		}
		err = m.reconcileOp(op, now)
	}
	if transient(err) {
		return true, nil
	}
	if err != nil {
		return true, fmt.Errorf("operation %s: %w", op.ID, err)
	}
	if op, err = m.Operations.Get(op.ID); err != nil {
		return true, err
	}
	if op.Phase.Terminal() {
		m.changes.bump() // Services and Ingresses may have changed on their own
		return false, nil
	}
	return true, nil
}

// OpenBoxes lists the Boxes with an operation in progress.
func (m *Master) OpenBoxes() ([]string, error) {
	ops, err := m.Operations.List()
	if err != nil {
		return nil, err
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].CreatedAt.Before(ops[j].CreatedAt) })
	seen := map[string]bool{}
	var boxes []string
	for _, op := range ops {
		box, isBox := strings.CutPrefix(op.Target, "box/")
		if op.Phase.Terminal() || !isBox || seen[box] || (op.Type != OpApplyBox && op.Type != OpDeleteBox) {
			continue
		}
		seen[box] = true
		boxes = append(boxes, box)
	}
	return boxes, nil
}

// collect deletes stopped assignments once it is safe to forget them.
//
// Without volumes: when the worker reported the instance stopped, never
// reported it (it may not have started; the worker stops anything not
// assigned), or the node is fenced or gone.
//
// With volumes (single writer): only when the worker confirmed Stopped or
// Failed with the volumes unmounted at the node's current epoch, or when
// fencing evidence accepted at unfence proves this instance stopped and its
// volumes unmounted. A fenced flag or a vanished node alone is not proof.
func (m *Master) collect() error {
	all, revs, err := m.assignments()
	if err != nil {
		return err
	}
	nodes, _, err := m.nodeMap()
	if err != nil {
		return err
	}
	for id, a := range all {
		if !a.Stop || a.Keep {
			continue
		}
		n, known := nodes[a.Node]
		s := trusted(a, nodes)
		var gone bool
		if len(a.Volumes) == 0 {
			gone = !known || n.Fenced || a.Status == nil || (s != nil && s.Phase.Terminal())
		} else {
			gone = (s != nil && s.Phase.Terminal() && s.VolumesUnmounted) ||
				(known && n.StopProof != nil && n.StopProof.Epoch > a.PlacedEpoch && n.StopProof.Proves(id, a.Volumes))
		}
		if !gone {
			continue
		}
		if err := m.KV.Delete(assignKey(id), revs[id]); err == nil {
			m.changes.bump()
		} else if !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

func (m *Master) saveRollout(opID string, st RolloutState) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = m.KV.Put(rolloutKey(opID), raw, -1)
	return err
}

func (m *Master) reconcileApply(op operation.Operation, now time.Time) error {
	rec, err := m.BoundRevision(op)
	if errors.Is(err, ErrUnbound) {
		// The master stopped between creating the operation and recording
		// its revision; a retry with the same key would finish it.
		if now.Sub(op.CreatedAt) < UnboundGrace {
			return nil
		}
		_, err = m.Operations.Transition(op.ID, []operation.Phase{operation.Pending, operation.Running, operation.Aborting},
			operation.Failed, "desired state was never recorded (the master stopped during apply); nothing was rolled out, apply again")
		return err
	}
	if err != nil {
		return err
	}
	if op.Phase == operation.Pending {
		if op, err = m.Operations.Transition(op.ID, []operation.Phase{operation.Pending}, operation.Running, ""); err != nil {
			return err
		}
	}
	st, err := m.Rollout(op.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	state, err := m.BoxState(rec.Name)
	if err != nil {
		return err
	}

	if !st.Restoring {
		failure := ""
		if op.Phase == operation.Aborting {
			failure = "aborted"
		} else {
			// The last successful revision is proven: a failed instance of
			// it (its agent restarted, its node lost it) is replaced, not a
			// reason to fail the operation.
			proven := rec.Revision == state.LastSucceededRevision
			members, why, done, err := m.converge(rec, &st, proven, now)
			if err != nil {
				return err
			}
			st.Members = members
			if why == "" && !done && now.Sub(op.CreatedAt) > deadline(rec) {
				why = fmt.Sprintf("progress deadline %s exceeded", deadline(rec))
				for _, member := range members {
					if _, wait, ok := strings.Cut(member.Reason, "; waiting for "); ok {
						why += "; " + wait
						break
					}
				}
			}
			if done {
				if err := m.saveRollout(op.ID, st); err != nil {
					return err
				}
				if err := m.recordSuccess(rec.Name, rec.Revision, op.ID); err != nil {
					return err
				}
				_, err = m.Operations.Transition(op.ID, []operation.Phase{operation.Running}, operation.Succeeded, "")
				return err
			}
			failure = why
		}
		if failure == "" {
			return m.saveRollout(op.ID, st)
		}
		// Switch to restoring the last successful revision.
		st.Restoring, st.Failure, st.RestoreSince = true, failure, now
		st.RestoreRevision = state.LastSucceededRevision
		if st.RestoreRevision == rec.Revision {
			// Converging the last successful revision again failed: there
			// is nothing better to restore, and stopping the Box would turn
			// an incident into an outage. Leave its instances as they are.
			st.RestoreRevision, st.KeepRunning = 0, true
		}
		for i := range st.Members {
			if st.Members[i].Phase != string(operation.Succeeded) && st.Members[i].Reason == "" {
				st.Members[i].Reason = "not rolled out: the apply " + failure
			}
			if st.Members[i].Phase != string(operation.Succeeded) {
				st.Members[i].Phase = string(operation.Failed)
			}
		}
		if err := m.saveRollout(op.ID, st); err != nil {
			return err
		}
	}
	return m.restore(op, rec, st, now)
}

// restore converges the Box back to the last successful revision after a
// failed or aborted apply, so capacity stopped during the rollout comes back,
// then finishes the operation as Failed or Aborted with what was restored.
func (m *Master) restore(op operation.Operation, rec BoxRecord, st RolloutState, now time.Time) error {
	final := operation.Failed
	prefix := st.Failure
	if op.Phase == operation.Aborting {
		final, prefix = operation.Aborted, op.Reason
	}
	finish := func(note string) error {
		_, err := m.Operations.Transition(op.ID, []operation.Phase{operation.Running, operation.Aborting}, final, prefix+"; "+note)
		return err
	}
	if st.KeepRunning {
		return finish(fmt.Sprintf("revision %d is the last successful one; its instances were left running", rec.Revision))
	}
	var target BoxRecord
	if st.RestoreRevision > 0 {
		var err error
		if target, err = m.BoxRevision(rec.Name, st.RestoreRevision); err != nil {
			return err
		}
	} else {
		target = BoxRecord{Name: rec.Name} // nothing to restore: stop the Box's instances
	}
	scratch := RolloutState{IngressGen: map[string]uint64{}}
	_, why, done, err := m.converge(target, &scratch, st.RestoreRevision > 0, now)
	if err != nil {
		return err
	}
	switch {
	case done && st.RestoreRevision > 0:
		return finish(fmt.Sprintf("restored revision %d (last successful)", st.RestoreRevision))
	case done:
		return finish("no earlier successful revision; the Box's instances were stopped")
	case why != "":
		return finish(fmt.Sprintf("restoring revision %d failed: %s", st.RestoreRevision, why))
	case now.Sub(st.RestoreSince) > deadline(target):
		return finish(fmt.Sprintf("restoring revision %d did not finish within %s", st.RestoreRevision, deadline(target)))
	}
	return nil
}

func deadline(rec BoxRecord) time.Duration {
	d := manifest.DefaultProgressDeadline
	for i, w := range rec.Bundle.Workloads {
		if i == 0 || w.Spec.Deadline() > d {
			d = w.Spec.Deadline()
		}
	}
	return d
}

// converge takes one step towards rec for every member, in order Volume,
// Workload, Service, Ingress, and reports member state, a failure reason, and
// whether everything is ready. Instances of the Box that belong to no
// workload of rec are stopped. When rec is proven (it succeeded before),
// failed instances of it are replaced instead of failing the rollout.
func (m *Master) converge(rec BoxRecord, st *RolloutState, proven bool, now time.Time) ([]deploy.Member, string, bool, error) {
	all, revs, err := m.assignments()
	if err != nil {
		return nil, "", false, err
	}
	nodes, list, err := m.nodeMap()
	if err != nil {
		return nil, "", false, err
	}
	wanted := map[string]bool{}
	for _, w := range rec.Bundle.Workloads {
		wanted[w.Name] = true
	}
	for id, a := range all {
		if a.Box == rec.Name && a.Job == "" && !wanted[a.Workload] {
			if err := m.stop(a, revs[id]); err != nil {
				return nil, "", false, err
			}
		}
	}
	var members []deploy.Member
	var failures []string
	workloadsDone := true
	for _, mb := range rec.Bundle.Members {
		if mb.Kind == "Volume" {
			mem, err := m.volumeMember(mb.Name, list)
			if err != nil {
				return nil, "", false, err
			}
			members = append(members, mem)
		}
	}
	for _, w := range rec.Bundle.Workloads {
		mem, failure, done, err := m.convergeWorkload(rec, w, proven, all, revs, nodes, list, now)
		if err != nil {
			return nil, "", false, err
		}
		if failure != "" {
			mem.Phase, mem.Reason = string(operation.Failed), failure
			failures = append(failures, "Workload/"+w.Name+": "+failure)
		}
		members = append(members, mem)
		workloadsDone = workloadsDone && done
	}
	for _, c := range rec.Bundle.CronJobs {
		mem := deploy.Member{Kind: "CronJob", Name: c.Name, Phase: string(operation.Succeeded), Reason: "scheduled"}
		if sched, err := cron.Parse(c.Spec.Schedule); err == nil {
			if next := sched.Next(now.In(c.Spec.Location())); !next.IsZero() && !c.Spec.Suspend {
				mem.Reason = "next run " + next.Format(time.RFC3339)
			}
		}
		if c.Spec.Suspend {
			mem.Reason = "suspended"
		}
		members = append(members, mem)
	}
	if failure, err := m.reserveNodePorts(rec); err != nil {
		return nil, "", false, err
	} else if failure != "" {
		failures = append(failures, failure)
	}
	// Services are ready when they have a ready endpoint of this revision.
	servicesDone := true
	for _, s := range rec.Bundle.Services {
		mem := m.serviceStatus(rec, s, all, nodes)
		servicesDone = servicesDone && mem.Phase == string(operation.Succeeded)
		members = append(members, mem)
	}
	ingressDone := true
	for _, in := range rec.Bundle.Ingresses {
		mem := m.ingressStatus(rec, in, st, servicesDone)
		ingressDone = ingressDone && mem.Phase == string(operation.Succeeded)
		members = append(members, mem)
	}
	if len(failures) > 0 {
		return members, strings.Join(failures, "; "), false, nil
	}
	return members, "", workloadsDone && servicesDone && ingressDone, nil
}

func (m *Master) serviceStatus(rec BoxRecord, s manifest.Named[manifest.ServiceSpec], all map[string]Assignment, nodes map[string]cluster.Node) deploy.Member {
	mem := deploy.Member{Kind: "Service", Name: s.Name, Phase: string(operation.Running)}
	n := len(m.endpoints(rec, s.Spec, all, nodes))
	mem.Reason = fmt.Sprintf("%d ready endpoint(s) of revision %d", n, rec.Revision)
	if n > 0 {
		mem.Phase = string(operation.Succeeded)
	}
	return mem
}

// endpoints are the ready, current-generation instances of the Service's
// workload at rec's revision, as "node:targetPort".
func (m *Master) endpoints(rec BoxRecord, s manifest.ServiceSpec, all map[string]Assignment, nodes map[string]cluster.Node) []string {
	var out []string
	for _, a := range all {
		if a.Box == rec.Name && rec.current(a) && a.Workload == s.Workload && !a.Stop && ready(a, nodes) {
			out = append(out, endpointAddr(nodes[a.Node], s.TargetPort))
		}
	}
	sort.Strings(out)
	return out
}

func (m *Master) convergeWorkload(rec BoxRecord, w manifest.Named[manifest.WorkloadSpec], proven bool, all map[string]Assignment,
	revs map[string]int64, nodes map[string]cluster.Node, list []cluster.Node, now time.Time) (deploy.Member, string, bool, error) {

	mem := deploy.Member{Kind: "Workload", Name: w.Name, Phase: string(operation.Running)}
	want := w.Spec.Replicas
	systemOnly := systemPlacement(rec.Name, list)
	var cur, old []Assignment
	stopping := 0
	for _, a := range all {
		if a.Box != rec.Name || a.Workload != w.Name || a.Job != "" {
			continue
		}
		switch {
		case a.Stop:
			stopping++
		case currentFor(a, w) && !a.Replace && a.APIAccess == rec.apiAccessFor(w.Name) &&
			(len(a.Volumes) != 0 || (nodes[a.Node].SystemWorker == systemOnly && !evicting(nodes[a.Node]))):
			// A stateless instance on a draining or fenced node is replaced
			// elsewhere like an outdated one; one with volumes stays with
			// its data.
			cur = append(cur, a)
		default:
			old = append(old, a)
		}
	}
	sort.Slice(cur, func(i, j int) bool { return cur[i].InstanceID < cur[j].InstanceID })
	sort.Slice(old, func(i, j int) bool { return old[i].InstanceID < old[j].InstanceID })
	readyCur, readyOld := 0, 0
	if proven {
		// A failed instance of a proven revision is an incident, not a bad
		// revision: stop it so a replacement is placed below.
		var live []Assignment
		for _, a := range cur {
			if s := trusted(a, nodes); s != nil && s.Phase == instance.PhaseFailed {
				stopping++
				if err := m.stop(a, revs[a.InstanceID]); err != nil {
					return mem, "", false, err
				}
				continue
			}
			live = append(live, a)
		}
		cur = live
	}
	for _, a := range cur {
		if s := trusted(a, nodes); s != nil && s.Phase == instance.PhaseFailed {
			reason := s.Reason
			if s.Exit != nil && s.Exit.OOMKilled {
				reason = "killed: out of memory"
			}
			return mem, fmt.Sprintf("instance %s on %s failed: %s", a.InstanceID, a.Node, reason), false, nil
		}
		if ready(a, nodes) {
			readyCur++
		}
	}
	for _, a := range old {
		if ready(a, nodes) {
			readyOld++
		}
	}
	mem.Reason = fmt.Sprintf("%d/%d ready", readyCur, want)
	for _, a := range cur {
		if s := trusted(a, nodes); s != nil && s.Phase == instance.PhaseStarting && s.Reason != "" {
			mem.Reason += "; waiting for " + s.Reason
			break
		}
	}
	stop := func(a Assignment) error { stopping++; return m.stop(a, revs[a.InstanceID]) }

	// Surplus of this revision: stop the not-ready ones first.
	if len(cur) > want {
		sort.SliceStable(cur, func(i, j int) bool { return !ready(cur[i], nodes) && ready(cur[j], nodes) })
		for _, a := range cur[want:] {
			if ready(a, nodes) {
				readyCur--
			}
			if err := stop(a); err != nil {
				return mem, "", false, err
			}
		}
		cur = cur[:want]
	}

	if len(w.Spec.Volumes) > 0 {
		for _, a := range cur {
			if evicting(nodes[a.Node]) {
				mem.Reason += fmt.Sprintf("; instance %s stays on %s: %s", a.InstanceID, a.Node, BlockedByVolumes)
				break
			}
		}
		// Single writer: the old instance must be proven gone first.
		for _, a := range old {
			if err := stop(a); err != nil {
				return mem, "", false, err
			}
		}
		if len(old) > 0 || stopping > 0 {
			mem.Reason += "; waiting for the previous instance to stop and unmount its volumes (single writer)"
			return mem, "", false, nil
		}
		return m.place(rec, w, cur, readyCur, want-len(cur), list, all, mem, now)
	}

	surge, maxUnavail := w.Spec.Rollout.Surge(), w.Spec.Rollout.Unavailable()
	minAvailable := want - maxUnavail
	// Old instances that are not ready serve nothing: stop them.
	var keep []Assignment
	for _, a := range old {
		if !ready(a, nodes) {
			if err := stop(a); err != nil {
				return mem, "", false, err
			}
			continue
		}
		keep = append(keep, a)
	}
	old = keep
	// Retire ready old instances while availability (ready instances, never
	// counting stopping ones) stays at or above replicas-maxUnavailable.
	for len(old) > 0 && readyCur+readyOld-1 >= minAvailable {
		if err := stop(old[0]); err != nil {
			return mem, "", false, err
		}
		old, readyOld = old[1:], readyOld-1
	}
	// Place new instances within the surge room (stopping ones still count).
	room := want + surge - (len(cur) + len(old) + stopping)
	need := min(want-len(cur), max(room, 0))
	if need > 0 {
		mem2, failure, done, err := m.place(rec, w, cur, readyCur, need, list, all, mem, now)
		if failure == "" || len(old) > 0 || stopping > 0 {
			if failure != "" {
				mem2.Reason = mem.Reason + fmt.Sprintf("; no capacity to surge (maxSurge=%d, maxUnavailable=%d): %s", surge, maxUnavail, failure)
			}
			return mem2, "", done, err
		}
		return mem2, failure, done, err
	}
	if len(cur) < want {
		mem.Reason += fmt.Sprintf("; waiting for room (maxSurge=%d, maxUnavailable=%d)", surge, maxUnavail)
		return mem, "", false, nil
	}
	if readyCur < want || len(old) > 0 || stopping > 0 {
		if len(old) > 0 || stopping > 0 {
			mem.Reason += "; retiring previous revision"
		}
		return mem, "", false, nil
	}
	mem.Phase = string(operation.Succeeded)
	return mem, "", true, nil
}

// place schedules n new instances. A failure is returned only when nothing
// at all can be placed; the caller decides whether that is final.
func (m *Master) place(rec BoxRecord, w manifest.Named[manifest.WorkloadSpec], cur []Assignment, readyCur, n int,
	list []cluster.Node, all map[string]Assignment, mem deploy.Member, now time.Time) (deploy.Member, string, bool, error) {
	if n <= 0 {
		if readyCur == len(cur) && len(cur) == w.Spec.Replicas {
			mem.Phase = string(operation.Succeeded)
			return mem, "", true, nil
		}
		return mem, "", false, nil
	}
	if len(w.Spec.Volumes) > 0 {
		if held, err := m.RestoreHoldActive(); err != nil {
			return mem, "", false, err
		} else if held {
			mem.Reason += "; held after a control-plane restore until the workers confirm which volume copies they hold (kt restore status)"
			return mem, "", false, nil
		}
	}
	req, err := request(w.Spec)
	if err != nil {
		return mem, err.Error(), false, nil
	}
	gens, err := m.volumeOwnership(&req)
	if err != nil {
		return mem, "", false, err
	}
	// Only nodes that report place new instances: a registration whose
	// agent never ran, or a silent node, would leave them pending.
	req.Now, req.HeartbeatGrace = now, HeartbeatGrace
	req.SystemOnly = systemPlacement(rec.Name, list)
	// Capacity is shared by every Box: reserve it under the placement lock,
	// from the assignments as they are now, not as this pass first read
	// them (another Box may have been placed since).
	m.sched.Lock()
	defer m.sched.Unlock()
	fresh, _, err := m.assignments()
	if err != nil {
		return mem, "", false, err
	}
	fit := withAllocations(list, fresh)
	if wait, failure, err := m.provisionVolumes(rec, req, fit, now); err != nil {
		return mem, "", false, err
	} else if failure != "" {
		return mem, failure, false, nil
	} else if wait != "" {
		mem.Reason += "; " + wait
		return mem, "", false, nil
	}
	res := scheduler.Schedule(req, n, fit)
	if placeHook != nil {
		placeHook() // tests: widen the gap between choosing nodes and recording it
	}
	epochs := map[string]uint64{}
	for _, nd := range list {
		epochs[nd.Name] = nd.FenceEpoch
	}
	for _, node := range res.Placements {
		if err := m.create(rec, w, node, epochs[node], req.Resources, gens); err != nil {
			return mem, "", false, err
		}
	}
	if len(res.Placements) == 0 && len(res.Unschedulable) > 0 {
		return mem, unschedulable(len(res.Unschedulable), res.Unschedulable[0].Reasons), false, nil
	}
	return mem, "", false, nil
}

// placeHook, when set by a test, runs between choosing nodes and recording
// the placement.
var placeHook func()

func request(s manifest.WorkloadSpec) (scheduler.Request, error) {
	cpu, err := quantity.ParseCPUMillis(s.Resources.Requests.CPU)
	if err != nil {
		return scheduler.Request{}, err
	}
	mem, err := quantity.ParseMemoryBytes(s.Resources.Requests.Memory)
	if err != nil {
		return scheduler.Request{}, err
	}
	var vols []string
	for _, v := range s.Volumes {
		vols = append(vols, v.Name)
	}
	return scheduler.Request{Resources: cluster.Resources{CPUMillis: cpu, MemBytes: mem}, RequiredVolumes: vols}, nil
}

// withAllocations returns node copies whose Allocated is the sum of the
// requests of every assignment on them, stopping ones included until gone.
func withAllocations(nodes []cluster.Node, all map[string]Assignment) []cluster.Node {
	out := make([]cluster.Node, len(nodes))
	idx := map[string]int{}
	for i, n := range nodes {
		n.Allocated = cluster.Resources{}
		out[i], idx[n.Name] = n, i
	}
	for _, a := range all {
		if i, ok := idx[a.Node]; ok {
			out[i].Allocated.CPUMillis += a.Resources.CPUMillis
			out[i].Allocated.MemBytes += a.Resources.MemBytes
		}
	}
	return out
}

func unschedulable(n int, reasons map[string]string) string {
	if len(reasons) == 0 {
		return fmt.Sprintf("%d replica(s) unschedulable: no workers registered", n)
	}
	var parts []string
	for node, why := range reasons {
		parts = append(parts, node+": "+why)
	}
	sort.Strings(parts)
	return fmt.Sprintf("%d replica(s) unschedulable (%s)", n, strings.Join(parts, "; "))
}

func (m *Master) create(rec BoxRecord, w manifest.Named[manifest.WorkloadSpec], node string, epoch uint64, res cluster.Resources, gens map[string]uint64) error {
	gen, err := m.nextGeneration()
	if err != nil {
		return err
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	id := fmt.Sprintf("%s-%s-%s", rec.Name, w.Name, hex.EncodeToString(b))
	var vols []string
	for _, v := range w.Spec.Volumes {
		vols = append(vols, v.Name)
	}
	a := Assignment{
		Assignment: cluster.Assignment{WorkloadID: rec.Name + "/" + w.Name, InstanceID: id,
			Revision: strconv.FormatInt(rec.Revision, 10), PlacementGeneration: gen, Node: node,
			Resources: res, Volumes: vols, VolumeGenerations: gens},
		Box: rec.Name, Workload: w.Name, RevisionNum: rec.Revision, Image: w.Spec.Image, Spec: w.Spec, APIAccess: rec.apiAccessFor(w.Name),
		PlacedEpoch: epoch, CreatedAt: time.Now().UTC(),
	}
	return m.putAssignment(a, 0)
}

// volumeOwnership pins req's volumes to the nodes their ownership records
// name and returns the generations an assignment must mount. A volume that
// was never moved has no record and is found by the copies nodes report.
func (m *Master) volumeOwnership(req *scheduler.Request) (map[string]uint64, error) {
	var gens map[string]uint64
	for _, v := range req.RequiredVolumes {
		o, ok, err := volume.LoadOwnership(m.KV, v)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if req.VolumeOwners == nil {
			req.VolumeOwners, gens = map[string]string{}, map[string]uint64{}
		}
		req.VolumeOwners[v], gens[v] = o.Owner, o.Generation
	}
	return gens, nil
}

// nextGeneration hands out cluster-wide increasing placement generations.
func (m *Master) nextGeneration() (uint64, error) {
	for {
		var cur uint64
		var rev int64
		it, err := m.KV.Get("seq/placement")
		switch {
		case err == nil:
			cur, _ = strconv.ParseUint(string(it.Value), 10, 64)
			rev = it.Revision
		case !errors.Is(err, store.ErrNotFound):
			return 0, err
		}
		_, err = m.KV.Put("seq/placement", []byte(strconv.FormatUint(cur+1, 10)), rev)
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		return cur + 1, err
	}
}

// current reports whether a is a current instance of one of rec's workloads.
func (rec BoxRecord) current(a Assignment) bool {
	for _, w := range rec.Bundle.Workloads {
		if currentFor(a, w) && a.APIAccess == rec.apiAccessFor(w.Name) {
			return true
		}
	}
	return false
}

// CurrentPluginAssignment limits Box credentials to the current plugin workload.
func (rec BoxRecord) CurrentPluginAssignment(a Assignment) bool {
	return rec.Name == a.Box && PluginBox(a.Box) && a.APIAccess && rec.Bundle.APIAccess != nil && rec.current(a)
}
