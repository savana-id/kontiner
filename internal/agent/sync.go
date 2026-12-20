package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/podnet"
)

// Executor runs instances on this node. Start and Stop must be idempotent
// and return quickly; progress shows up in Instances.
type Executor interface {
	// Start begins running an assigned instance. Calling it again for a known
	// instance does nothing: a failed instance is not restarted in place (the
	// master places a replacement).
	Start(ctx context.Context, a master.Assignment) error
	// Stop stops the instance and releases its volumes.
	Stop(ctx context.Context, instanceID string) error
	// Forget drops a stopped instance the master no longer lists.
	Forget(instanceID string)
	// Instances returns the state of every instance this executor knows.
	Instances() []ExecStatus
}

// ExecStatus is the local state of one instance.
type ExecStatus struct {
	InstanceID       string
	Phase            instance.Phase
	Ready            bool
	Reason           string
	Exit             *instance.ExitStatus
	VolumesUnmounted bool
	// IP is the instance's internal address ("" without a network).
	IP string
}

// CPUSource reports each running instance's CPU use for the horizontal
// autoscaler.
type CPUSource interface {
	// CPUCores is the instance's CPU use in cores since the previous call
	// for it; ok is false on the first call or when it cannot be read.
	CPUCores(instanceID string) (cores float64, ok bool)
	// Retain drops the sampling state of every instance not in live.
	Retain(live map[string]bool)
}

// MemorySource reports an instance's memory use. A CPUSource that also
// implements it adds memory to the reports, read at the same CPU sample.
type MemorySource interface {
	// MemoryBytes is the instance's memory use at its latest CPU sample.
	MemoryBytes(instanceID string) (bytes uint64, ok bool)
}

// MasterAPI is the part of the master API the sync loop uses (Master
// implements it over mTLS).
type MasterAPI interface {
	ReportStatus(ctx context.Context, r api.StatusReport) error
	Assignments(ctx context.Context) (api.AssignmentList, error)
	ReportInstances(ctx context.Context, r api.InstanceReport) (api.InstanceReportResult, error)
}

// ChangeWatcher is a MasterAPI that can wait for changes (Master).
type ChangeWatcher interface {
	Changes(ctx context.Context, since uint64) (uint64, error)
}

// ChangeSource is an Executor that signals when an instance changes phase.
type ChangeSource interface {
	Changed() <-chan struct{}
}

// minSyncGap separates syncs that changes trigger, so a burst of them
// (ten instances starting) takes a few rounds, not one each.
const minSyncGap = 100 * time.Millisecond

// Syncer keeps this node in step with the master: heartbeat, assignments,
// instance statuses. While the master is unreachable, running instances
// keep running; when the master says the node is fenced, every instance is
// stopped (the master may already have replaced them elsewhere).
type Syncer struct {
	API      MasterAPI
	Exec     Executor
	Version  string
	Address  string
	Disk     func() (free int64, pressure bool)
	Log      io.Writer
	Interval time.Duration
	// Moves, when set, cleans up interrupted volume moves after each
	// accepted instance report.
	Moves *MoveCleanup
	// Volumes, when set, creates requested volumes and reports the node's
	// volumes with each status report.
	Volumes *LocalVolumes
	// Net, when set, applies the master's network plan (bridge, routes,
	// firewall, names, NodePorts) before instances start.
	Net interface {
		Apply(ctx context.Context, p podnet.Plan) error
	}
	// Ship, when set, receives each assignment list: what to ship to Loki.
	Ship *LogShipper
	// Ingress, when set, acknowledges the configuration the local ingress
	// controller has loaded.
	Ingress *IngressAcker
	// CPU, when set, adds each running instance's CPU use to its report.
	CPU CPUSource

	// cpuAt and cpuLast keep CPU samples at least Interval apart: the use
	// over the short time between two triggered syncs is mostly noise.
	cpuAt   map[string]time.Time
	cpuLast map[string]*float64

	epoch uint64
	// cpEpoch is the control-plane epoch of the latest assignment list.
	cpEpoch int64
	listed  bool // an assignment list was received
	fenced  bool
}

// Run syncs every Interval, and soon after a change on the master or in a
// local instance, until ctx is cancelled.
func (s *Syncer) Run(ctx context.Context) error {
	if s.Interval <= 0 {
		s.Interval = 2 * time.Second
	}
	t := time.NewTicker(s.Interval)
	defer t.Stop()
	remote := make(chan struct{}, 1)
	if w, ok := s.API.(ChangeWatcher); ok {
		go watchChanges(ctx, w, remote)
	}
	var local <-chan struct{}
	if c, ok := s.Exec.(ChangeSource); ok {
		local = c.Changed()
	}
	last := "\x00" // log the first round, success or not
	for {
		msg := ""
		synced := time.Now()
		if err := s.Sync(ctx); err != nil {
			msg = err.Error()
		}
		if msg != last { // log changes, not every tick
			if msg == "" {
				fmt.Fprintln(s.Log, "worker: in sync with master")
			} else {
				fmt.Fprintln(s.Log, "worker:", msg)
			}
			last = msg
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			continue
		case <-remote:
		case <-local:
		}
		if wait := minSyncGap - time.Since(synced); wait > 0 { // let the rest of a burst arrive
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
		}
	}
}

// watchChanges signals wake whenever the master reports a change. A master
// without the route (older than this agent) is asked again only rarely: the
// sync interval covers for it.
func watchChanges(ctx context.Context, w ChangeWatcher, wake chan<- struct{}) {
	delay, since := time.Second, uint64(0)
	for ctx.Err() == nil {
		v, err := w.Changes(ctx, since)
		if err != nil {
			var ae *APIError
			if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
				delay = time.Minute
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			delay = min(2*delay, time.Minute)
			continue
		}
		delay = time.Second
		if v != since {
			since = v
			select {
			case wake <- struct{}{}:
			default: // a sync is due already
			}
		}
	}
}

// Sync performs one round.
func (s *Syncer) Sync(ctx context.Context) error {
	free, pressure := int64(0), false
	if s.Disk != nil {
		free, pressure = s.Disk()
	}
	rep := api.StatusReport{
		FenceEpoch: s.epoch, ControlPlaneEpoch: s.cpEpoch, AgentVersion: s.Version, Address: s.Address,
		FreeDiskBytes: free, DiskPressure: pressure, Features: []string{cluster.FeatureRestoreHold},
	}
	if s.Volumes != nil {
		names, err := s.Volumes.Names()
		if err != nil {
			return fmt.Errorf("list volumes: %w", err)
		}
		rep.Volumes = names
	}
	err := s.API.ReportStatus(ctx, rep)
	// A stale control-plane epoch (the master's state was restored): the
	// assignment list below carries the new one; resync from it.
	if err != nil && !Fenced(err) && !StaleEpoch(err) {
		return fmt.Errorf("status report: %w", err)
	}
	list, err := s.API.Assignments(ctx)
	if Fenced(err) {
		return s.fence(ctx)
	}
	if err != nil {
		return fmt.Errorf("assignments: %w", err)
	}
	s.fenced = false
	if s.listed && list.ControlPlaneEpoch != s.cpEpoch && s.Log != nil {
		fmt.Fprintf(s.Log, "worker: control plane restored (epoch %d -> %d): reconciling to its assignments\n", s.cpEpoch, list.ControlPlaneEpoch)
	}
	s.epoch, s.cpEpoch, s.listed = list.FenceEpoch, list.ControlPlaneEpoch, true
	if s.Ship != nil {
		s.Ship.Update(list)
	}

	listed := map[string]master.Assignment{}
	var errs []string
	if s.Net != nil && list.Network != nil {
		if err := s.Net.Apply(ctx, *list.Network); err != nil {
			errs = append(errs, fmt.Sprintf("network: %v", err))
		}
	}
	if s.Volumes != nil && len(list.Volumes) > 0 {
		created, verrs := s.Volumes.Ensure(ctx, list.Volumes, s.Log)
		errs = append(errs, verrs...)
		if created { // tell the scheduler now rather than next round
			if names, err := s.Volumes.Names(); err == nil {
				rep.Volumes, rep.FenceEpoch, rep.ControlPlaneEpoch = names, s.epoch, s.cpEpoch
				if err := s.API.ReportStatus(ctx, rep); err != nil {
					errs = append(errs, fmt.Sprintf("report volumes: %v", err))
				}
			}
		}
	}
	// After a control-plane restore the master holds workloads with
	// volumes until every worker has confirmed its copies: start none that
	// is not already running here.
	local := map[string]bool{}
	for _, st := range s.Exec.Instances() {
		if !st.Phase.Terminal() {
			local[st.InstanceID] = true
		}
	}
	held := map[string]bool{}
	for _, a := range list.Items {
		listed[a.InstanceID] = a
		if list.RestoreHold && !a.Stop && len(a.Volumes) > 0 && !local[a.InstanceID] {
			held[a.InstanceID] = true
			continue
		}
		if a.Stop {
			if err := s.Exec.Stop(ctx, a.InstanceID); err != nil {
				errs = append(errs, fmt.Sprintf("stop %s: %v", a.InstanceID, err))
			}
			continue
		}
		if err := s.Exec.Start(ctx, a); err != nil {
			errs = append(errs, fmt.Sprintf("start %s: %v", a.InstanceID, err))
		}
	}
	// Instances the master no longer lists: stop, then forget once stopped.
	for _, st := range s.Exec.Instances() {
		if _, ok := listed[st.InstanceID]; ok {
			continue
		}
		if st.Phase.Terminal() {
			s.Exec.Forget(st.InstanceID)
		} else if err := s.Exec.Stop(ctx, st.InstanceID); err != nil {
			errs = append(errs, fmt.Sprintf("stop unlisted %s: %v", st.InstanceID, err))
		}
	}

	report := api.InstanceReport{FenceEpoch: s.epoch, ControlPlaneEpoch: s.cpEpoch, Instances: s.statuses(list.Items)}
	for i := range report.Instances {
		if held[report.Instances[i].InstanceID] {
			report.Instances[i].Reason = "held after a control-plane restore"
		}
	}
	// What still runs (or holds volumes) here without being listed, and the
	// volume copies held: the master's restore hold waits for both.
	for _, st := range s.Exec.Instances() {
		if _, ok := listed[st.InstanceID]; !ok && !(st.Phase.Terminal() && st.VolumesUnmounted) {
			report.Unlisted = append(report.Unlisted, st.InstanceID)
		}
	}
	sort.Strings(report.Unlisted)
	report.Volumes = []string{} // no volume store: no copies
	if s.Volumes != nil {
		names, err := s.Volumes.Names()
		if err != nil {
			report.Volumes = nil // unknown: confirms nothing
			errs = append(errs, fmt.Sprintf("list volumes: %v", err))
		} else {
			report.Volumes = names
		}
	}
	res, err := s.API.ReportInstances(ctx, report)
	if Fenced(err) {
		return s.fence(ctx)
	}
	if err != nil {
		errs = append(errs, fmt.Sprintf("instance report: %v", err))
	} else if !list.RestoreHold {
		// Only in step with the master: its records decide what is deleted.
		// During a restore hold the records may be older than the copies.
		errs = append(errs, s.cleanupMoves(ctx)...)
	}
	for _, r := range res.Rejected {
		if err := s.Exec.Stop(ctx, r.InstanceID); err != nil {
			errs = append(errs, fmt.Sprintf("stop rejected %s: %v", r.InstanceID, err))
		}
	}
	if s.Ingress != nil {
		if err := s.Ingress.Check(ctx, list.Items, s.Exec.Instances()); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return fmt.Errorf("%d problem(s): %v", len(errs), errs)
	}
	return nil
}

func (s *Syncer) statuses(items []master.Assignment) []master.InstanceStatus {
	local := map[string]ExecStatus{}
	for _, st := range s.Exec.Instances() {
		local[st.InstanceID] = st
	}
	out := make([]master.InstanceStatus, 0, len(items))
	live := map[string]bool{}
	for _, a := range items {
		st, ok := local[a.InstanceID]
		if !ok {
			st = ExecStatus{InstanceID: a.InstanceID, Phase: instance.PhasePending}
			if a.Stop {
				// Never started here: nothing runs and nothing is mounted.
				st.Phase, st.VolumesUnmounted = instance.PhaseStopped, true
			}
		}
		out = append(out, master.InstanceStatus{
			InstanceID: a.InstanceID, PlacementGeneration: a.PlacementGeneration, FenceEpoch: s.epoch,
			Phase: st.Phase, Ready: st.Ready, Reason: st.Reason, Exit: st.Exit, VolumesUnmounted: st.VolumesUnmounted,
			IP: st.IP, CPUCores: s.cpu(a, st, live), MemoryBytes: s.memory(a, live),
		})
	}
	if s.CPU != nil {
		s.CPU.Retain(live)
		for id := range s.cpuAt {
			if !live[id] {
				delete(s.cpuAt, id)
				delete(s.cpuLast, id)
			}
		}
	}
	return out
}

// memory is a running instance's memory use from the CPU sample just
// taken (cpu runs first); nil when there is none.
func (s *Syncer) memory(a master.Assignment, live map[string]bool) *uint64 {
	src, ok := s.CPU.(MemorySource)
	if !ok || !live[a.InstanceID] {
		return nil
	}
	b, ok := src.MemoryBytes(a.InstanceID)
	if !ok {
		return nil
	}
	return &b
}

// cpu samples a running instance's CPU use; nil when there is none.
func (s *Syncer) cpu(a master.Assignment, st ExecStatus, live map[string]bool) *float64 {
	if s.CPU == nil || a.Stop || (st.Phase != instance.PhaseRunning && st.Phase != instance.PhaseReady) {
		return nil
	}
	live[a.InstanceID] = true
	if at, ok := s.cpuAt[a.InstanceID]; ok && time.Since(at) < s.Interval*9/10 {
		return s.cpuLast[a.InstanceID]
	}
	if s.cpuAt == nil {
		s.cpuAt, s.cpuLast = map[string]time.Time{}, map[string]*float64{}
	}
	s.cpuAt[a.InstanceID], s.cpuLast[a.InstanceID] = time.Now(), nil
	if cores, ok := s.CPU.CPUCores(a.InstanceID); ok {
		s.cpuLast[a.InstanceID] = &cores
	}
	return s.cpuLast[a.InstanceID]
}

// fence stops every local instance: the master has taken this node's work
// away and may run it elsewhere.
func (s *Syncer) fence(ctx context.Context) error {
	if !s.fenced {
		fmt.Fprintln(s.Log, "worker: node is fenced by the master; stopping all instances")
		s.fenced = true
	}
	var errs []string
	for _, st := range s.Exec.Instances() {
		if !st.Phase.Terminal() {
			if err := s.Exec.Stop(ctx, st.InstanceID); err != nil {
				errs = append(errs, err.Error())
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("fenced; stopping instances failed: %v", errs)
	}
	return fmt.Errorf("node is fenced; all instances stopped, waiting for an operator to unfence it")
}
