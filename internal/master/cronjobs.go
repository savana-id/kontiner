package master

import (
	"crypto/rand"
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
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/scheduler"
	"github.com/savana-id/kontiner/internal/store"
)

// Phases of a CronJob run.
const (
	RunRunning   = "Running"
	RunSucceeded = "Succeeded"
	RunFailed    = "Failed"
	RunSkipped   = "Skipped" // not started: concurrency policy, missed deadline
)

// CronRun is one run of a CronJob.
type CronRun struct {
	Instance  string    `json:"instance,omitempty"`
	Node      string    `json:"node,omitempty"`
	Revision  int64     `json:"revision"`
	Scheduled time.Time `json:"scheduled"`
	Started   time.Time `json:"started,omitempty"`
	Finished  time.Time `json:"finished,omitempty"`
	Phase     string    `json:"phase"`
	Reason    string    `json:"reason,omitempty"`
}

// CronJobState is the controller's record of one CronJob.
type CronJobState struct {
	Box  string `json:"box"`
	Name string `json:"name"`
	// LastSchedule is the latest activation handled (run, skipped, or
	// passed while suspended); the next one is computed from it.
	LastSchedule time.Time `json:"lastSchedule"`
	Runs         []CronRun `json:"runs,omitempty"` // oldest first
	// Waiting says why a due run has not started yet (no node fits); it is
	// retried every pass until startingDeadline.
	Waiting string `json:"waiting,omitempty"`
}

func cronKey(box, name string) string { return "cronjobs/" + box + "/" + name }

// reconcileCronJobs starts due runs, follows running ones to their end,
// trims history, and releases the runs of CronJobs that are gone. It runs
// on every Reconcile, apart from any operation: a CronJob follows the Box's
// desired revision.
func (m *Master) reconcileCronJobs(now time.Time) error {
	recs, err := m.KV.List("boxes/")
	if err != nil {
		return err
	}
	states, err := m.KV.List("cronjobs/")
	if err != nil {
		return err
	}
	all, revs, err := m.assignments()
	if err != nil {
		return err
	}
	nodes, list, err := m.nodeMap()
	if err != nil {
		return err
	}
	now = now.UTC()
	c := &cronCtl{m: m, all: all, revs: revs, nodes: nodes, list: list, now: now}
	var errs []error
	desired := map[string]bool{}
	// owned holds every run instance a CronJob's record names; unsure, the
	// CronJobs whose record this pass could not settle. sweep releases the
	// run instances no record names.
	owned, unsure := map[string]bool{}, map[string]bool{}
	own := func(st CronJobState) {
		for _, r := range st.Runs {
			owned[r.Instance] = true
		}
	}
	names := make([]string, 0, len(recs))
	for k := range recs {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		var rec BoxRecord
		if err := json.Unmarshal(recs[k].Value, &rec); err != nil {
			return err
		}
		for _, cj := range rec.Bundle.CronJobs {
			key := cronKey(rec.Name, cj.Name)
			desired[key] = true
			st, rev := CronJobState{Box: rec.Name, Name: cj.Name, LastSchedule: now}, int64(0)
			if it, ok := states[key]; ok {
				if err := json.Unmarshal(it.Value, &st); err != nil {
					return err
				}
				rev = it.Revision
			}
			before, _ := json.Marshal(st)
			c.adopt(&st)
			own(st)
			if err := c.step(rec, cj, &st); err != nil {
				unsure[key] = true
				errs = append(errs, fmt.Errorf("%s/%s: %w", rec.Name, cj.Name, err))
				continue
			}
			own(st)
			if after, _ := json.Marshal(st); rev == 0 || string(after) != string(before) {
				if _, err := m.KV.Put(key, after, rev); err != nil {
					unsure[key] = true
					if !errors.Is(err, store.ErrConflict) {
						errs = append(errs, err)
					}
				}
			}
		}
	}
	for key, it := range states {
		if desired[key] {
			continue
		}
		var st CronJobState
		if err := json.Unmarshal(it.Value, &st); err != nil {
			return err
		}
		ok := true
		for _, r := range st.Runs {
			if err := c.release(r.Instance); err != nil {
				errs, ok = append(errs, err), false
			}
		}
		if !ok {
			own(st)
			continue
		}
		if err := m.KV.Delete(key, it.Revision); err != nil && !errors.Is(err, store.ErrNotFound) {
			own(st)
			if !errors.Is(err, store.ErrConflict) {
				errs = append(errs, err)
			}
		}
	}
	if err := c.sweep(owned, unsure); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// adopt puts back the runs that were started but whose record was not saved
// (a storage error after start). Their activation counts as handled, so it
// is not started a second time, and follow sees them to their end.
func (c *cronCtl) adopt(st *CronJobState) {
	known := map[string]bool{}
	for _, r := range st.Runs {
		known[r.Instance] = true
	}
	var lost []Assignment
	for id, a := range c.all {
		if a.Box == st.Box && a.Job == st.Name && !a.Stop && !known[id] {
			lost = append(lost, a)
		}
	}
	sort.Slice(lost, func(i, j int) bool { return lost[i].CreatedAt.Before(lost[j].CreatedAt) })
	for _, a := range lost {
		// The activation time was lost with the record; the start is the
		// closest known.
		st.Runs = append(st.Runs, CronRun{Instance: a.InstanceID, Node: a.Node, Revision: a.RevisionNum,
			Scheduled: a.CreatedAt, Started: a.CreatedAt, Phase: RunRunning})
		if a.CreatedAt.After(st.LastSchedule) {
			st.LastSchedule, st.Waiting = a.CreatedAt, ""
		}
	}
}

// sweep releases the run instances that no CronJob record names: one a
// record dropped before its release went through, or one of a CronJob that
// is gone (adopt took back the live runs of the others). Left alone,
// collect never forgets them. A CronJob whose record this pass could not settle is left to the next.
func (c *cronCtl) sweep(owned, unsure map[string]bool) error {
	var errs []error
	for id, a := range c.all {
		if a.Job == "" || owned[id] || (a.Stop && !a.Keep) || unsure[cronKey(a.Box, a.Job)] {
			continue
		}
		if err := c.release(id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type cronCtl struct {
	m     *Master
	all   map[string]Assignment
	revs  map[string]int64
	nodes map[string]cluster.Node
	list  []cluster.Node
	now   time.Time
}

func (c *cronCtl) step(rec BoxRecord, cj manifest.Named[manifest.CronJobSpec], st *CronJobState) error {
	spec := cj.Spec
	for i := range st.Runs {
		if st.Runs[i].Phase == RunRunning {
			if err := c.follow(&st.Runs[i], spec); err != nil {
				return err
			}
		}
	}
	if spec.Suspend {
		st.LastSchedule = c.now // runs missed while suspended are not caught up
	} else if err := c.due(rec, cj, st); err != nil {
		return err
	}
	return c.prune(st, spec.Keep())
}

// follow ends a running run once its instance finished, overran its
// deadline, or was lost with its node.
func (c *cronCtl) follow(r *CronRun, spec manifest.CronJobSpec) error {
	a, ok := c.all[r.Instance]
	if !ok {
		r.Phase, r.Reason, r.Finished = RunFailed, "instance record lost", c.now
		return nil
	}
	if n, known := c.nodes[a.Node]; !known || n.Fenced {
		r.Phase, r.Reason, r.Finished = RunFailed, "node "+a.Node+" lost", c.now
		return c.finish(a)
	}
	if s := trusted(a, c.nodes); s != nil && s.Phase.Terminal() {
		r.Finished = c.now
		switch {
		case s.Exit != nil && s.Exit.Exited && s.Exit.Code == 0:
			r.Phase, r.Reason = RunSucceeded, ""
		case s.Exit != nil && s.Exit.OOMKilled:
			r.Phase, r.Reason = RunFailed, "killed: out of memory"
		default:
			r.Phase, r.Reason = RunFailed, s.Reason
		}
		return c.finish(a)
	}
	if limit := spec.RunFor(); c.now.Sub(r.Started) > limit {
		r.Phase, r.Reason, r.Finished = RunFailed, fmt.Sprintf("stopped: ran longer than activeDeadline %s", limit), c.now
		return c.finish(a)
	}
	return nil
}

// finish stops a run's instance and keeps its record for the history.
func (c *cronCtl) finish(a Assignment) error {
	if a.Stop && a.Keep {
		return nil
	}
	a.Stop, a.Keep = true, true
	if err := c.m.putAssignment(a, c.revs[a.InstanceID]); err != nil {
		return err
	}
	c.all[a.InstanceID] = a
	return nil
}

// release lets collect forget a run's instance (stopping it if running).
// The caller drops the run from its record once this returns nil, so a
// conflict (a worker's status report rewrites the assignment on every
// heartbeat) is retried on a fresh read, not left to a next round that
// would no longer know the instance.
func (c *cronCtl) release(id string) error {
	if id == "" {
		return nil
	}
	if _, ok := c.all[id]; !ok {
		return nil
	}
	for {
		it, err := c.m.KV.Get(assignKey(id))
		if errors.Is(err, store.ErrNotFound) {
			delete(c.all, id)
			return nil
		}
		if err != nil {
			return err
		}
		var a Assignment
		if err := json.Unmarshal(it.Value, &a); err != nil {
			return err
		}
		if a.Stop && !a.Keep {
			c.all[id], c.revs[id] = a, it.Revision
			return nil
		}
		a.Stop, a.Keep = true, false
		raw, err := json.Marshal(a)
		if err != nil {
			return err
		}
		rev, err := c.m.KV.Put(assignKey(id), raw, it.Revision)
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		if err != nil {
			return err
		}
		c.m.changes.bump()
		c.all[id], c.revs[id] = a, rev
		return nil
	}
}

// due starts the latest activation that came due, if any. Earlier missed
// ones are not caught up.
func (c *cronCtl) due(rec BoxRecord, cj manifest.Named[manifest.CronJobSpec], st *CronJobState) error {
	spec := cj.Spec
	sched, err := cron.Parse(spec.Schedule)
	if err != nil {
		return err
	}
	loc := spec.Location()
	at := sched.Next(st.LastSchedule.In(loc))
	if at.IsZero() || c.now.Before(at) {
		return nil
	}
	for i := 0; i < 100000; i++ {
		n := sched.Next(at)
		if n.IsZero() || n.After(c.now) {
			break
		}
		at = n
	}
	prev := st.LastSchedule
	st.LastSchedule = at
	run := CronRun{Revision: rec.Revision, Scheduled: at.UTC()}
	if late := c.now.Sub(at); late > spec.StartWithin() {
		run.Phase, run.Reason = RunSkipped, fmt.Sprintf("missed: %s late, past startingDeadline %s", late.Round(time.Second), spec.StartWithin())
		if st.Waiting != "" {
			run.Reason += "; " + st.Waiting
		}
		st.Runs, st.Waiting = append(st.Runs, run), ""
		return nil
	}
	var active []int
	for i, r := range st.Runs {
		if r.Phase == RunRunning {
			active = append(active, i)
		}
	}
	switch spec.Policy() {
	case manifest.ConcurrencyForbid:
		if len(active) > 0 {
			run.Phase, run.Reason = RunSkipped, "previous run "+st.Runs[active[0]].Instance+" still running (concurrencyPolicy Forbid)"
			st.Runs = append(st.Runs, run)
			return nil
		}
	case manifest.ConcurrencyReplace:
		for _, i := range active {
			r := &st.Runs[i]
			r.Phase, r.Reason, r.Finished = RunFailed, "replaced by the run scheduled at "+at.Format(time.RFC3339), c.now
			if err := c.finish(c.all[r.Instance]); err != nil {
				return err
			}
		}
	}
	waiting, err := c.start(rec, cj, st, run)
	if err != nil || waiting == "" {
		st.Waiting = ""
		return err
	}
	// No node fits now: retry next pass, until startingDeadline.
	st.LastSchedule, st.Waiting = prev, waiting
	return nil
}

// start places a run; it returns why when no node fits.
func (c *cronCtl) start(rec BoxRecord, cj manifest.Named[manifest.CronJobSpec], st *CronJobState, run CronRun) (string, error) {
	job := cj.Spec.Job
	job.Replicas = 1
	req, err := request(job)
	if err != nil {
		return "", err
	}
	req.Now, req.HeartbeatGrace = c.now, HeartbeatGrace
	req.SystemOnly = systemPlacement(rec.Name, c.list)
	c.m.sched.Lock() // capacity is shared with Box rollouts running in parallel
	defer c.m.sched.Unlock()
	fresh, _, err := c.m.assignments()
	if err != nil {
		return "", err
	}
	res := scheduler.Schedule(req, 1, withAllocations(c.list, fresh))
	if len(res.Placements) == 0 {
		var reasons map[string]string
		if len(res.Unschedulable) > 0 {
			reasons = res.Unschedulable[0].Reasons
		}
		return unschedulable(1, reasons), nil
	}
	node := res.Placements[0]
	gen, err := c.m.nextGeneration()
	if err != nil {
		return "", err
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	id := fmt.Sprintf("%s-%s-%s", rec.Name, cj.Name, hex.EncodeToString(b))
	a := Assignment{
		Assignment: cluster.Assignment{WorkloadID: rec.Name + "/" + cj.Name, InstanceID: id,
			Revision: strconv.FormatInt(rec.Revision, 10), PlacementGeneration: gen, Node: node, Resources: req.Resources},
		Box: rec.Name, Workload: cj.Name, Job: cj.Name, RevisionNum: rec.Revision, Image: job.Image, Spec: job,
		PlacedEpoch: c.nodes[node].FenceEpoch, CreatedAt: c.now.UTC(),
	}
	if err := c.m.putAssignment(a, 0); err != nil {
		return "", err
	}
	c.all[id] = a
	run.Instance, run.Node, run.Started, run.Phase = id, node, c.now.UTC(), RunRunning
	st.Runs = append(st.Runs, run)
	return "", nil
}

// prune keeps the newest keep finished runs of each outcome (skipped runs
// count as failed) and releases the instances of the others.
func (c *cronCtl) prune(st *CronJobState, keep int) error {
	ok, failed := 0, 0
	var out []CronRun
	for i := len(st.Runs) - 1; i >= 0; i-- {
		r := st.Runs[i]
		drop := false
		switch r.Phase {
		case RunSucceeded:
			ok++
			drop = ok > keep
		case RunFailed, RunSkipped:
			failed++
			drop = failed > keep
		}
		if drop {
			if err := c.release(r.Instance); err != nil {
				return err
			}
			continue
		}
		out = append(out, r)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	st.Runs = out
	return nil
}

// forgetRun removes a finished run from its CronJob's record and releases
// its instance. The record goes first: if the release then fails, sweep
// does it.
func (m *Master) forgetRun(a Assignment) error {
	key := cronKey(a.Box, a.Job)
	for {
		it, err := m.KV.Get(key)
		if errors.Is(err, store.ErrNotFound) {
			break
		}
		if err != nil {
			return err
		}
		var st CronJobState
		if err := json.Unmarshal(it.Value, &st); err != nil {
			return err
		}
		var keep []CronRun
		for _, r := range st.Runs {
			if r.Instance != a.InstanceID {
				keep = append(keep, r)
			}
		}
		if len(keep) == len(st.Runs) {
			break
		}
		st.Runs = keep
		raw, err := json.Marshal(st)
		if err != nil {
			return err
		}
		if _, err = m.KV.Put(key, raw, it.Revision); errors.Is(err, store.ErrConflict) {
			continue // the controller recorded something: read again
		} else if err != nil {
			return err
		}
		break
	}
	c := &cronCtl{m: m, all: map[string]Assignment{a.InstanceID: a}, revs: map[string]int64{}}
	return c.release(a.InstanceID)
}

// finishedRuns returns the finished runs of every CronJob by instance.
func (m *Master) finishedRuns() (map[string]CronRun, error) {
	states, err := m.KV.List("cronjobs/")
	if err != nil {
		return nil, err
	}
	out := map[string]CronRun{}
	for _, it := range states {
		var st CronJobState
		if err := json.Unmarshal(it.Value, &st); err != nil {
			return nil, err
		}
		for _, r := range st.Runs {
			if r.Instance != "" && r.Phase != RunRunning {
				out[r.Instance] = r
			}
		}
	}
	return out, nil
}

// shownPhase is the phase and reason to show for an instance that reported
// s. A worker calls any exit it did not ask for Failed, and forgets how an
// instance ended when it restarts; a CronJob run is meant to exit, so it
// shows its recorded outcome, or its exit code until that is recorded.
func shownPhase(a Assignment, s *InstanceStatus, finished map[string]CronRun) (phase, reason string) {
	if a.Job != "" {
		if r, ok := finished[a.InstanceID]; ok {
			return r.Phase, r.Reason
		}
		if s.Phase == instance.PhaseFailed && s.Exit != nil && s.Exit.Exited && s.Exit.Code == 0 {
			return RunSucceeded, ""
		}
	}
	return string(s.Phase), s.Reason
}

// CronJobSummary is a CronJob with its schedule state and recent runs.
type CronJobSummary struct {
	Box               string    `json:"box"`
	Name              string    `json:"name"`
	Schedule          string    `json:"schedule"`
	TimeZone          string    `json:"timeZone,omitempty"`
	ConcurrencyPolicy string    `json:"concurrencyPolicy"`
	Suspend           bool      `json:"suspend"`
	Image             string    `json:"image"`
	Active            int       `json:"active"`
	LastSchedule      time.Time `json:"lastSchedule,omitempty"`
	NextSchedule      time.Time `json:"nextSchedule,omitempty"`
	Waiting           string    `json:"waiting,omitempty"`
	Runs              []CronRun `json:"runs"`
}

// ListCronJobs lists every CronJob of every Box's desired revision, by Box
// then name.
func (m *Master) ListCronJobs(now time.Time) ([]CronJobSummary, error) {
	recs, err := m.KV.List("boxes/")
	if err != nil {
		return nil, err
	}
	states, err := m.KV.List("cronjobs/")
	if err != nil {
		return nil, err
	}
	var out []CronJobSummary
	for _, it := range recs {
		var rec BoxRecord
		if err := json.Unmarshal(it.Value, &rec); err != nil {
			return nil, err
		}
		for _, cj := range rec.Bundle.CronJobs {
			s := CronJobSummary{Box: rec.Name, Name: cj.Name, Schedule: cj.Spec.Schedule, TimeZone: cj.Spec.TimeZone,
				ConcurrencyPolicy: cj.Spec.Policy(), Suspend: cj.Spec.Suspend, Image: cj.Spec.Job.Image, Runs: []CronRun{}}
			from := now
			if it, ok := states[cronKey(rec.Name, cj.Name)]; ok {
				var st CronJobState
				if err := json.Unmarshal(it.Value, &st); err != nil {
					return nil, err
				}
				s.Runs, s.Waiting = append(s.Runs, st.Runs...), st.Waiting
				if len(st.Runs) > 0 {
					s.LastSchedule = st.Runs[len(st.Runs)-1].Scheduled
				}
				if st.LastSchedule.After(from) {
					from = st.LastSchedule
				}
			}
			for _, r := range s.Runs {
				if r.Phase == RunRunning {
					s.Active++
				}
			}
			if sched, err := cron.Parse(cj.Spec.Schedule); err == nil && !cj.Spec.Suspend {
				if n := sched.Next(from.In(cj.Spec.Location())); !n.IsZero() {
					s.NextSchedule = n.UTC()
				}
			}
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.Compare(out[i].Box+"/"+out[i].Name, out[j].Box+"/"+out[j].Name) < 0
	})
	return out, nil
}
