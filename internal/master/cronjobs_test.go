package master

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cron"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/operation"
)

func cronDoc(schedule, tag, extra string, withCron bool) string {
	members := "{kind: Workload, name: web}"
	if withCron {
		members += ", {kind: CronJob, name: backup}"
	}
	doc := fmt.Sprintf(`apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: shop}
spec: {members: [%s]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:1
  replicas: 1
  resources: {requests: {cpu: 500m, memory: 64Mi}}
  progressDeadline: 24h # the lab clock jumps ahead of operation creation times
`, members)
	if withCron {
		doc += fmt.Sprintf(`---
apiVersion: kontiner.io/v1alpha1
kind: CronJob
metadata: {name: backup}
spec:
  schedule: %q
%s  job:
    image: registry.lab.example/backup:%s
    command: [/bin/sh, -c, "echo backup"]
    resources: {requests: {cpu: 100m, memory: 32Mi}}
`, schedule, extra, tag)
	}
	return doc
}

// at moves the lab clock just past the schedule's next activation and runs
// one controller pass and one worker sync.
func (l *lab) tick(schedule string) {
	l.t.Helper()
	s, err := cron.Parse(schedule)
	if err != nil {
		l.t.Fatal(err)
	}
	l.now = s.Next(l.now.UTC()).Add(time.Second)
	l.workers() // heartbeats at the new time
	if err := l.m.Reconcile(l.now); err != nil {
		l.t.Fatal(err)
	}
	l.workers()
}

// align moves the lab clock to one minute past the next hour, so a test's
// first apply does not cross an activation of a */5 or hourly schedule.
func (l *lab) align() {
	l.t.Helper()
	l.now = l.now.UTC().Truncate(time.Hour).Add(time.Hour + time.Minute)
	l.workers()
}

func (l *lab) cronState() CronJobState {
	l.t.Helper()
	cjs, err := l.m.ListCronJobs(l.now)
	if err != nil || len(cjs) != 1 {
		l.t.Fatalf("cronjobs %v %v", cjs, err)
	}
	return CronJobState{Box: cjs[0].Box, Name: cjs[0].Name, Runs: cjs[0].Runs}
}

func phases(st CronJobState) string {
	var p []string
	for _, r := range st.Runs {
		p = append(p, r.Phase)
	}
	return strings.Join(p, ",")
}

func TestCronJobRuns(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.align()
	l.behave["done"] = "done"
	const every = "*/5 * * * *"
	if op := l.until(l.applyDoc(cronDoc(every, "done", "  history: 2\n", true)).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
	if st := l.cronState(); len(st.Runs) != 0 {
		t.Fatalf("ran at creation: %+v", st.Runs)
	}
	web := l.ids()
	l.tick(every)
	st := l.cronState()
	if phases(st) != RunRunning || st.Runs[0].Node != "a" || !strings.HasPrefix(st.Runs[0].Instance, "shop-backup-") {
		t.Fatalf("after first tick: %+v", st.Runs)
	}
	l.step() // the worker reported the exit
	if st = l.cronState(); phases(st) != RunSucceeded {
		t.Fatalf("not succeeded: %+v", st.Runs)
	}
	// The finished run stays listed (its logs reachable) and not stopping.
	ins, _ := l.m.ListInstances()
	found := false
	for _, in := range ins {
		if in.ID == st.Runs[0].Instance {
			found = !in.Stopping && in.Workload == "backup"
		}
	}
	if !found {
		t.Errorf("finished run not listed: %+v", ins)
	}
	// History 2: the third success releases the first run's instance.
	first := st.Runs[0].Instance
	for i := 0; i < 2; i++ {
		l.tick(every)
		l.step()
	}
	l.step() // collect
	if st = l.cronState(); phases(st) != "Succeeded,Succeeded" || st.Runs[0].Instance == first {
		t.Fatalf("history: %+v", st.Runs)
	}
	all, _, _ := l.m.assignments()
	if _, ok := all[first]; ok {
		t.Error("pruned run's instance not collected")
	}
	// The Workload was never touched.
	for _, id := range web {
		if _, ok := all[id]; !ok {
			t.Errorf("workload instance %s replaced", id)
		}
	}
}

func TestCronJobConcurrency(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.align()
	l.behave["slow"] = "slow"
	const hourly = "0 * * * *"
	l.until(l.applyDoc(cronDoc(hourly, "slow", "  activeDeadline: 90m\n", true)).ID, nil)
	l.tick(hourly)
	l.tick(hourly) // still running: Forbid skips
	st := l.cronState()
	if phases(st) != "Running,Skipped" || !strings.Contains(st.Runs[1].Reason, "still running") {
		t.Fatalf("forbid: %+v", st.Runs)
	}
	l.tick(hourly) // past 90m: the first run is stopped, a new one starts
	st = l.cronState()
	if phases(st) != "Failed,Skipped,Running" || !strings.Contains(st.Runs[0].Reason, "activeDeadline") {
		t.Fatalf("deadline: %+v", st.Runs)
	}

	// Replace stops the running one for the new one.
	l.until(l.applyDoc(cronDoc(hourly, "slow", "  concurrencyPolicy: Replace\n", true)).ID, nil)
	l.tick(hourly)
	st = l.cronState()
	n := len(st.Runs)
	if st.Runs[n-1].Phase != RunRunning || st.Runs[n-2].Phase != RunFailed || !strings.Contains(st.Runs[n-2].Reason, "replaced") {
		t.Fatalf("replace: %+v", st.Runs)
	}
	// A rollout of the Box leaves the running job alone.
	running := st.Runs[n-1].Instance
	l.until(l.applyDoc(strings.Replace(cronDoc(hourly, "slow", "  concurrencyPolicy: Replace\n", true), "web:1", "web:2", 1)).ID, nil)
	if all, _, _ := l.m.assignments(); all[running].Stop {
		t.Error("rollout stopped the running job")
	}

	// Missed by more than startingDeadline (master down): skipped.
	l.until(l.applyDoc(cronDoc(hourly, "slow", "  concurrencyPolicy: Allow\n", true)).ID, nil)
	l.now = l.now.Add(3 * time.Hour).Truncate(time.Hour).Add(30 * time.Minute)
	l.workers()
	l.step()
	st = l.cronState()
	if last := st.Runs[len(st.Runs)-1]; last.Phase != RunSkipped || !strings.Contains(last.Reason, "missed") {
		t.Fatalf("missed: %+v", last)
	}
}

func TestCronJobSuspendAndRemove(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.align()
	l.behave["slow"] = "slow"
	const hourly = "0 * * * *"
	l.until(l.applyDoc(cronDoc(hourly, "slow", "  suspend: true\n", true)).ID, nil)
	l.tick(hourly)
	if st := l.cronState(); len(st.Runs) != 0 {
		t.Fatalf("suspended but ran: %+v", st.Runs)
	}
	l.until(l.applyDoc(cronDoc(hourly, "slow", "", true)).ID, nil)
	l.tick(hourly)
	run := l.cronState().Runs[0].Instance

	// Removing the CronJob stops its run and forgets it.
	l.until(l.applyDoc(cronDoc(hourly, "slow", "", false)).ID, nil)
	l.step()
	l.step()
	all, _, _ := l.m.assignments()
	if _, ok := all[run]; ok {
		t.Error("removed CronJob's run still assigned")
	}
	if cjs, _ := l.m.ListCronJobs(l.now); len(cjs) != 0 {
		t.Errorf("still listed: %+v", cjs)
	}
	if _, err := l.m.KV.Get(cronKey("shop", "backup")); err == nil {
		t.Error("state kept")
	}

	// Deleting a Box with run history finishes.
	l.behave["done"] = "done"
	l.until(l.applyDoc(cronDoc(hourly, "done", "", true)).ID, nil)
	l.tick(hourly)
	l.step()
	op, err := l.m.DeleteBox("shop", "", "ops")
	if err != nil {
		t.Fatal(err)
	}
	if op = l.until(op.ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("delete: %s %s", op.Phase, op.Reason)
	}
}

// A run that no node can take waits, retried, until startingDeadline.
func TestCronJobWaitsForRoom(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.align()
	l.behave["done"] = "done"
	const hourly = "0 * * * *"
	l.until(l.applyDoc(strings.Replace(cronDoc(hourly, "done", "", true), "cpu: 100m", "cpu: 3800m", 1)).ID, nil)
	l.tick(hourly) // web holds 500m: 3800m does not fit
	cjs, _ := l.m.ListCronJobs(l.now)
	if len(cjs[0].Runs) != 0 || !strings.Contains(cjs[0].Waiting, "insufficient cpu") {
		t.Fatalf("not waiting: %+v", cjs[0])
	}
	// Room appears within the deadline (the Workload scaled to 0): it runs.
	if op := l.until(l.applyDoc(strings.Replace(strings.Replace(cronDoc(hourly, "done", "", true), "cpu: 100m", "cpu: 3800m", 1), "replicas: 1", "replicas: 0", 1)).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("scale to 0: %s %s", op.Phase, op.Reason)
	}
	l.step()
	if st := l.cronState(); len(st.Runs) != 1 || st.Runs[0].Scheduled.Minute() != 0 {
		t.Fatalf("after room: %+v", st.Runs)
	}
	// No room until the deadline passes: skipped, with the reason.
	l.until(l.applyDoc(strings.Replace(cronDoc(hourly, "done", "", true), "cpu: 100m", "cpu: 3800m", 1)).ID, nil)
	l.tick(hourly)
	l.now = l.now.Add(6 * time.Minute)
	l.workers()
	l.step()
	st := l.cronState()
	if last := st.Runs[len(st.Runs)-1]; last.Phase != RunSkipped || !strings.Contains(last.Reason, "insufficient cpu") {
		t.Fatalf("deadline: %+v", last)
	}
}

// A status report that rewrites a pruned run's assignment between the
// controller's read and its release must not leave the instance behind:
// the run leaves the record only once its release went through.
func TestCronJobPruneSurvivesStatusRace(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.align()
	l.behave["done"] = "done"
	const every = "*/5 * * * *"
	l.until(l.applyDoc(cronDoc(every, "done", "  history: 1\n", true)).ID, nil)
	l.tick(every)
	l.step()
	first := l.cronState().Runs[0].Instance

	// Read the controller's view, then let a heartbeat land on the old run.
	all, revs, err := l.m.assignments()
	if err != nil {
		t.Fatal(err)
	}
	if err := l.m.putAssignment(all[first], revs[first]); err != nil {
		t.Fatal(err)
	}
	nodes, list, _ := l.m.nodeMap()
	c := &cronCtl{m: l.m, all: all, revs: revs, nodes: nodes, list: list, now: l.now}
	if err := c.release(first); err != nil {
		t.Fatalf("release: %v", err)
	}
	all, _, _ = l.m.assignments()
	if a := all[first]; !a.Stop || a.Keep {
		t.Fatalf("stale release lost: stop=%v keep=%v", a.Stop, a.Keep)
	}
	l.step() // collect
	if all, _, _ = l.m.assignments(); func() bool { _, ok := all[first]; return ok }() {
		t.Error("released run not collected")
	}
}

// A run instance no record names (its record was dropped or never saved)
// is released and collected instead of kept forever.
func TestCronJobSweepsOrphanRuns(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.align()
	l.behave["done"] = "done"
	const every = "*/5 * * * *"
	l.until(l.applyDoc(cronDoc(every, "done", "", true)).ID, nil)
	l.tick(every)
	l.step()
	kept := l.cronState().Runs[0].Instance

	all, _, _ := l.m.assignments()
	orphan := all[kept]
	orphan.InstanceID = "shop-backup-orphan01"
	if err := l.m.putAssignment(orphan, 0); err != nil {
		t.Fatal(err)
	}
	l.step() // sweep releases it
	l.step() // collect forgets it
	all, _, _ = l.m.assignments()
	if _, ok := all[orphan.InstanceID]; ok {
		t.Error("orphan run instance kept")
	}
	if a, ok := all[kept]; !ok || !a.Keep {
		t.Error("recorded run released")
	}
}

// A run whose record was not saved is taken back: neither stopped midway
// nor started a second time.
func TestCronJobAdoptsUnrecordedRun(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.align()
	l.behave["slow"] = "slow"
	const hourly = "0 * * * *"
	l.until(l.applyDoc(cronDoc(hourly, "slow", "", true)).ID, nil)
	key := cronKey("shop", "backup")
	before, err := l.m.KV.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	l.tick(hourly)
	run := l.cronState().Runs[0].Instance

	// As if saving the record had failed after the start.
	if _, err := l.m.KV.Put(key, before.Value, -1); err != nil {
		t.Fatal(err)
	}
	l.step()
	l.step()
	st := l.cronState()
	if phases(st) != RunRunning || st.Runs[0].Instance != run {
		t.Fatalf("not adopted: %+v", st.Runs)
	}
	all, _, _ := l.m.assignments()
	if a, ok := all[run]; !ok || a.Stop {
		t.Error("unrecorded run stopped")
	}
	jobs := 0
	for _, a := range all {
		if a.Job != "" {
			jobs++
		}
	}
	if jobs != 1 {
		t.Errorf("%d job instances, want 1", jobs)
	}
}

// Instances of finished runs show the run's outcome, also after their
// worker restarted and reported them Failed.
func TestCronJobInstancePhase(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.align()
	l.behave["done"] = "done"
	const every = "*/5 * * * *"
	l.until(l.applyDoc(cronDoc(every, "done", "", true)).ID, nil)
	l.tick(every)
	id := l.cronState().Runs[0].Instance
	check := func(when, phase, reason string) {
		t.Helper()
		ins, err := l.m.ListInstances()
		if err != nil {
			t.Fatal(err)
		}
		for _, in := range ins {
			if in.ID == id && in.Phase != phase {
				t.Errorf("%s: listed %s, want %s", when, in.Phase, phase)
			}
		}
		bs, err := l.m.GetBoxStatus("shop")
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, in := range bs.Instances {
			if in.ID == id {
				found = true
				if in.Phase != phase || in.Reason != reason {
					t.Errorf("%s: box shows %s %q, want %s %q", when, in.Phase, in.Reason, phase, reason)
				}
			}
		}
		if !found {
			t.Errorf("%s: run not in the box", when)
		}
	}
	report := func(exit *instance.ExitStatus, reason string) {
		t.Helper()
		all, revs, _ := l.m.assignments()
		a := all[id]
		s := *a.Status
		s.Phase, s.Exit, s.Reason = instance.PhaseFailed, exit, reason
		a.Status = &s
		if err := l.m.putAssignment(a, revs[id]); err != nil {
			t.Fatal(err)
		}
	}
	report(&instance.ExitStatus{Exited: true}, "exited with code 0")
	check("exit not recorded yet", RunSucceeded, "")
	if err := l.m.Reconcile(l.now); err != nil {
		t.Fatal(err)
	}
	report(nil, "agent restarted; instance cleaned up")
	check("after a worker restart", RunSucceeded, "")

	// A run that did fail keeps its own reason.
	it, _ := l.m.KV.Get(cronKey("shop", "backup"))
	raw := strings.Replace(string(it.Value), `"phase":"Succeeded"`, `"phase":"Failed","reason":"exited with code 6"`, 1)
	if _, err := l.m.KV.Put(cronKey("shop", "backup"), []byte(raw), it.Revision); err != nil {
		t.Fatal(err)
	}
	check("failed run", RunFailed, "exited with code 6")
}

// Deleting a finished run removes it from the history; the others stay.
func TestCronJobDeleteFinishedRun(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.align()
	l.behave["done"] = "done"
	const every = "*/5 * * * *"
	l.until(l.applyDoc(cronDoc(every, "done", "", true)).ID, nil)
	for i := 0; i < 2; i++ {
		l.tick(every)
		l.step()
	}
	runs := l.cronState().Runs
	if len(runs) != 2 {
		t.Fatalf("runs: %+v", runs)
	}
	if _, err := l.m.ReplaceInstance(runs[0].Instance, "", "ops/ci"); err != nil {
		t.Fatal(err)
	}
	l.step()
	l.step()
	if st := l.cronState(); len(st.Runs) != 1 || st.Runs[0].Instance != runs[1].Instance {
		t.Errorf("history: %+v", st.Runs)
	}
	all, _, _ := l.m.assignments()
	if _, ok := all[runs[0].Instance]; ok {
		t.Error("deleted run's instance kept")
	}
	if _, ok := all[runs[1].Instance]; !ok {
		t.Error("other run's instance gone")
	}
}
