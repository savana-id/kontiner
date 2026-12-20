package master

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/volume"
)

// lab is a master plus simulated workers that run what they are assigned and
// an ingress agent that applies every configuration it is given.
type lab struct {
	t   *testing.T
	m   *Master
	now time.Time
	// behave by image tag: "ready" (default), "fail", "slow" (never ready)
	behave map[string]string
	// unmount: workers confirm volume unmount when stopping (default true)
	unmount bool
	ingress bool // the ingress agent acknowledges configurations
	// silent nodes stop reporting (their agent is down)
	silent map[string]bool
	ips    map[string]string // instance -> internal address, like the agent's IPAM
	// lost instances report Failed, as after their agent restarted and
	// cleaned them up.
	lost map[string]bool
	// cores, when set, is the CPU use each ready instance reports.
	cores *float64
}

// ip leases the next address of node's subnet to instance id.
func (l *lab) ip(node, id string) string {
	if ip, ok := l.ips[id]; ok {
		return ip
	}
	sn, err := l.m.NodeSubnet(node)
	if err != nil {
		l.t.Fatal(err)
	}
	a := netip.MustParsePrefix(sn).Addr().Next() // the gateway
	for i := 0; i <= len(l.ips); i++ {
		a = a.Next()
	}
	l.ips[id] = a.String()
	return a.String()
}

func newLab(t *testing.T, nodes ...cluster.Node) *lab {
	m, err := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	now := time.Now()
	for _, n := range nodes {
		if n.Arch == "" {
			n.Arch = "amd64"
		}
		if n.LastHeartbeat.IsZero() {
			n.LastHeartbeat = now // the agent is running
		}
		if err := m.Nodes.Register(n); err != nil {
			t.Fatal(err)
		}
	}
	return &lab{t: t, m: m, now: now, behave: map[string]string{}, unmount: true, ingress: true, silent: map[string]bool{}, ips: map[string]string{}, lost: map[string]bool{}}
}

func node(name string, cpu int64, vols ...string) cluster.Node {
	return cluster.Node{Name: name, Allocatable: cluster.Resources{CPUMillis: cpu, MemBytes: 8 << 30}, Volumes: vols}
}

// workers simulates one agent sync on every unfenced node.
func (l *lab) workers() {
	l.t.Helper()
	nodes, _ := l.m.Nodes.List()
	for _, n := range nodes {
		if n.Fenced {
			continue
		}
		if l.silent[n.Name] {
			continue
		}
		// Like the agent: create the requested volumes, report all held.
		vols, err := l.m.NodeVolumeRequests(n.Name)
		if err != nil {
			l.t.Fatal(err)
		}
		for _, v := range n.Volumes {
			if !slices.Contains(vols, v) {
				vols = append(vols, v)
			}
		}
		if _, err := l.m.ReportStatus(n.Name, cluster.Report{AgentVersion: l.m.Version, FenceEpoch: n.FenceEpoch, At: l.now, Volumes: vols}); err != nil {
			l.t.Fatalf("heartbeat %s: %v", n.Name, err)
		}
		as, err := l.m.NodeAssignments(n.Name)
		if err != nil {
			l.t.Fatal(err)
		}
		var reps []InstanceStatus
		for _, a := range as {
			r := InstanceStatus{InstanceID: a.InstanceID, PlacementGeneration: a.PlacementGeneration, IP: l.ip(n.Name, a.InstanceID)}
			tag := a.Image[strings.LastIndex(a.Image, ":")+1:]
			switch {
			case a.Stop:
				r.Phase, r.VolumesUnmounted = instance.PhaseStopped, l.unmount
			case l.lost[a.InstanceID]:
				r.Phase, r.Reason, r.VolumesUnmounted = instance.PhaseFailed, "agent restarted; instance cleaned up", true
			case l.behave[tag] == "done": // a job that finished
				r.Phase, r.Exit = instance.PhaseFailed, &instance.ExitStatus{Exited: true}
			case l.behave[tag] == "fail":
				r.Phase, r.Reason = instance.PhaseFailed, "exit code 1"
			case l.behave[tag] == "slow":
				r.Phase = instance.PhaseRunning
			default:
				r.Phase, r.Ready, r.CPUCores = instance.PhaseReady, true, l.cores
			}
			reps = append(reps, r)
		}
		if rej, err := l.m.ReportInstances(n.Name, n.FenceEpoch, reps, l.now); err != nil || len(rej) > 0 {
			l.t.Fatalf("report %s: %v %v", n.Name, rej, err)
		}
	}
	if l.ingress {
		c, err := l.m.IngressConfig()
		if err != nil {
			l.t.Fatal(err)
		}
		if _, err := l.m.AckIngress(c.Generation); err != nil {
			l.t.Fatal(err)
		}
	}
}

// step runs one controller pass then one worker sync.
func (l *lab) step() {
	l.t.Helper()
	l.now = l.now.Add(2 * time.Second)
	if err := l.m.Reconcile(l.now); err != nil {
		l.t.Fatal(err)
	}
	l.workers()
}

func shop(image string, replicas int, extra string) string {
	return fmt.Sprintf(`apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: shop}
spec: {members: [{kind: Workload, name: web}, {kind: Service, name: web}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:%s
  replicas: %d
  resources: {requests: {cpu: 500m, memory: 64Mi}}
%s---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata: {name: web}
spec: {workload: web, protocol: http, port: 80, targetPort: 8080}
`, image, replicas, extra)
}

func (l *lab) applyDoc(doc string) operation.Operation {
	l.t.Helper()
	b, err := manifest.Parse(strings.NewReader(doc))
	if err != nil {
		l.t.Fatal(err)
	}
	r, err := l.m.ApplyBox(b, "", "ops/ci")
	if err != nil {
		l.t.Fatal(err)
	}
	return r.Operation
}

func (l *lab) apply(image string, replicas int) operation.Operation {
	return l.applyDoc(shop(image, replicas, ""))
}

// until steps until the operation is terminal, checking inv after every step.
func (l *lab) until(id string, inv func()) operation.Operation {
	l.t.Helper()
	for i := 0; i < 80; i++ {
		l.step()
		if inv != nil {
			inv()
		}
		op, _ := l.m.Operations.Get(id)
		if op.Phase.Terminal() {
			l.step() // let stopped instances be collected
			return op
		}
	}
	op, _ := l.m.Operations.Get(id)
	l.t.Fatalf("operation %s did not finish: %s", id, op.Phase)
	return operation.Operation{}
}

// count returns live (not stopping) instances per revision, ready ones, and
// all assignments including stopping ones.
func (l *lab) count() (byRev map[int64]int, readyN, total int) {
	all, _, _ := l.m.assignments()
	nodes, _, _ := l.m.nodeMap()
	byRev = map[int64]int{}
	for _, a := range all {
		total++
		if a.Stop {
			continue
		}
		byRev[a.RevisionNum]++
		if ready(a, nodes) {
			readyN++
		}
	}
	return byRev, readyN, total
}

func (l *lab) bounds(minReady, maxTotal int) func() {
	return func() {
		l.t.Helper()
		if _, r, total := l.count(); r < minReady || total > maxTotal {
			l.t.Fatalf("ready=%d (min %d) total=%d (max %d)", r, minReady, total, maxTotal)
		}
	}
}

func TestRolloutMaxSurgeOne(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 4000))
	op := l.until(l.apply("1", 3).ID, nil)
	if op.Phase != operation.Succeeded {
		t.Fatalf("first apply: %s %s", op.Phase, op.Reason)
	}
	members, _ := l.m.RolloutMembers(op.ID)
	if members[0].Reason != "3/3 ready" || members[1].Kind != "Service" || members[1].Phase != "Succeeded" {
		t.Errorf("members = %+v", members)
	}
	// Default policy: never below 3 ready, never more than 3+1 instances.
	op = l.until(l.apply("2", 3).ID, l.bounds(3, 4))
	byRev, r, total := l.count()
	if op.Phase != operation.Succeeded || byRev[2] != 3 || byRev[1] != 0 || r != 3 || total != 3 {
		t.Fatalf("after update: %s %v ready=%d total=%d", op.Phase, byRev, r, total)
	}
	if st, _ := l.m.BoxState("shop"); st.LastSucceededRevision != 2 {
		t.Errorf("last succeeded = %d", st.LastSucceededRevision)
	}
}

func TestRolloutNoRoomRespectsPolicy(t *testing.T) {
	// Room for exactly two 500m replicas: no surge possible.
	l := newLab(t, node("a", 1000))
	l.until(l.apply("1", 2).ID, nil)
	// Default maxUnavailable=0: it must not take a replica down; it waits,
	// then fails at the deadline with the reason and keeps revision 1.
	op := l.applyDoc(shop("2", 2, "  progressDeadline: 1m\n"))
	for i := 0; i < 5; i++ {
		l.step()
		l.bounds(2, 2)()
	}
	members, _ := l.m.RolloutMembers(op.ID)
	if !strings.Contains(members[0].Reason, "no capacity to surge (maxSurge=1, maxUnavailable=0)") {
		t.Errorf("reason = %q", members[0].Reason)
	}
	l.now = l.now.Add(2 * time.Minute)
	op = l.until(op.ID, l.bounds(2, 2))
	if op.Phase != operation.Failed || !strings.Contains(op.Reason, "progress deadline 1m0s") || !strings.Contains(op.Reason, "restored revision 1") {
		t.Fatalf("no-room failure: %s %q", op.Phase, op.Reason)
	}
	// With maxUnavailable=1 it replaces one at a time and never drops below 1.
	op = l.until(l.applyDoc(shop("2", 2, "  rollout: {maxUnavailable: 1}\n")).ID, l.bounds(1, 2))
	if byRev, _, _ := l.count(); op.Phase != operation.Succeeded || byRev[3] != 2 {
		t.Fatalf("maxUnavailable=1: %s %q %v", op.Phase, op.Reason, byRev)
	}
}

func TestRolloutFailureAfterOldStoppedRestoresCapacity(t *testing.T) {
	l := newLab(t, node("a", 1000))
	l.until(l.apply("1", 2).ID, nil)
	l.behave["bad"] = "fail"
	op := l.until(l.applyDoc(shop("bad", 2, "  rollout: {maxUnavailable: 1}\n")).ID, nil)
	byRev, r, _ := l.count()
	if op.Phase != operation.Failed || !strings.Contains(op.Reason, "exit code 1") || !strings.Contains(op.Reason, "restored revision 1") {
		t.Fatalf("failed apply: %s %q", op.Phase, op.Reason)
	}
	if byRev[1] != 2 || byRev[2] != 0 || r != 2 {
		t.Errorf("capacity not restored: %v ready=%d", byRev, r)
	}
	// Desired stays at the failed revision; status shows both.
	st, _ := l.m.GetBoxStatus("shop")
	if st.Revision != 2 || st.LastSucceededRevision != 1 || st.LastOperationPhase != "Failed" || len(st.Instances) != 2 {
		t.Errorf("box status = rev %d last %d op %s instances %d", st.Revision, st.LastSucceededRevision, st.LastOperationPhase, len(st.Instances))
	}
	// Explicit rollback re-applies revision 1 as revision 3.
	rb, err := l.m.RollbackBox("shop", 0, "", "ops/ci")
	if err != nil || rb.Box.Revision != 3 || rb.Box.Bundle.Workloads[0].Spec.Image != "registry.lab.example/web:1" {
		t.Fatalf("rollback: %+v %v", rb.Box.Revision, err)
	}
	before, _, _ := l.m.assignments()
	if op := l.until(rb.Operation.ID, nil); op.Phase != operation.Succeeded {
		t.Errorf("rollback op: %s %q", op.Phase, op.Reason)
	}
	// Rolling back to what already runs restarts nothing.
	after, _, _ := l.m.assignments()
	for id := range before {
		if _, ok := after[id]; !ok {
			t.Errorf("rollback to the running spec replaced instance %s", id)
		}
	}
}

func TestFirstApplyFailureStopsEverything(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.behave["bad"] = "fail"
	op := l.until(l.apply("bad", 2).ID, nil)
	if op.Phase != operation.Failed || !strings.Contains(op.Reason, "no earlier successful revision") {
		t.Fatalf("%s %q", op.Phase, op.Reason)
	}
	if _, _, total := l.count(); total != 0 {
		t.Errorf("%d instances left", total)
	}
	if _, err := l.m.RollbackBox("shop", 0, "", "ops/ci"); !errors.Is(err, ErrNoRollbackTarget) {
		t.Errorf("rollback without target: %v", err)
	}
}

// Re-applying the last successful revision after its agent restarted and
// cleaned up an instance replaces that instance: it must not fail the
// operation and stop the whole Box (as it did to the ingress controller).
func TestReconvergeReplacesInstanceLostToAgentRestart(t *testing.T) {
	l := newLab(t, node("a", 1000))
	l.until(l.applyDoc(shop("1", 1, "  rollout: {maxSurge: 0, maxUnavailable: 1}\n")).ID, nil)
	all, _, _ := l.m.assignments()
	for id := range all {
		l.lost[id] = true
	}
	l.workers()
	op := l.until(l.applyDoc(shop("1", 1, "  rollout: {maxSurge: 0, maxUnavailable: 1}\n")).ID, nil)
	byRev, r, _ := l.count()
	if op.Phase != operation.Succeeded || byRev[1] != 1 || r != 1 {
		t.Fatalf("re-converge: %s %q %v ready=%d", op.Phase, op.Reason, byRev, r)
	}
	after, _, _ := l.m.assignments()
	for id := range after {
		if l.lost[id] {
			t.Errorf("lost instance %s still assigned", id)
		}
	}
}

// When re-converging the last successful revision fails anyway, its
// instances are left running instead of the Box being stopped.
func TestReconvergeFailureKeepsLastSuccessfulRunning(t *testing.T) {
	l := newLab(t, node("a", 1000), node("b", 1000))
	l.until(l.apply("1", 2).ID, nil)
	l.behave["1"] = "slow" // replacements never become ready
	all, _, _ := l.m.assignments()
	var lostID string
	for id := range all {
		lostID = id
		break
	}
	l.lost[lostID] = true
	l.workers()
	id := l.apply("1", 2).ID
	l.step()
	l.now = l.now.Add(manifest.DefaultProgressDeadline) // the replacement never got ready
	op := l.until(id, nil)
	if op.Phase != operation.Failed || !strings.Contains(op.Reason, "left running") {
		t.Fatalf("%s %q", op.Phase, op.Reason)
	}
	if byRev, _, _ := l.count(); byRev[1] != 2 {
		t.Errorf("instances of the last successful revision stopped: %v", byRev)
	}
}

func TestRolloutUnschedulable(t *testing.T) {
	l := newLab(t)
	op := l.until(l.apply("1", 1).ID, nil)
	if op.Phase != operation.Failed || !strings.Contains(op.Reason, "no workers registered") {
		t.Errorf("no workers: %s %q", op.Phase, op.Reason)
	}
	l = newLab(t, node("a", 400))
	op = l.until(l.apply("1", 1).ID, nil)
	if op.Phase != operation.Failed || !strings.Contains(op.Reason, "a: ") {
		t.Errorf("too small: %s %q", op.Phase, op.Reason)
	}
}

func TestRolloutAbortRestoresPrevious(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 4000))
	l.until(l.apply("1", 2).ID, nil)
	l.behave["2"] = "slow"
	op := l.apply("2", 2)
	l.step()
	l.step()
	if byRev, _, _ := l.count(); byRev[2] == 0 {
		t.Fatalf("new revision not started: %v", byRev)
	}
	if got, err := l.m.AbortOperation(op.ID, "operator"); err != nil || got.Phase != operation.Aborting {
		t.Fatalf("abort: %v %v", got.Phase, err)
	}
	final := l.until(op.ID, l.bounds(2, 3))
	byRev, r, _ := l.count()
	if final.Phase != operation.Aborted || !strings.HasPrefix(final.Reason, "operator; restored revision 1") || byRev[2] != 0 || byRev[1] != 2 || r != 2 {
		t.Errorf("after abort: %s %q %v ready=%d", final.Phase, final.Reason, byRev, r)
	}
}

func statefulDoc(tag string) string {
	return `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: db}
spec: {members: [{kind: Workload, name: pg}, {kind: Volume, name: data}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: pg}
spec:
  image: registry.lab.example/pg:` + tag + `
  replicas: 1
  resources: {requests: {cpu: 500m, memory: 64Mi}}
  volumes: [{name: data, mountPath: /var/lib/pg}]
`
}

func (l *lab) single() {
	all, _, _ := l.m.assignments()
	nodes, _, _ := l.m.nodeMap()
	live := 0
	for _, a := range all {
		if s := trusted(a, nodes); s == nil || !s.Phase.Terminal() || !s.VolumesUnmounted {
			live++
		}
	}
	if live > 1 {
		l.t.Fatalf("%d instances may hold the volume at once", live)
	}
}

func TestStatefulStopsAndUnmountsBeforeStart(t *testing.T) {
	l := newLab(t, node("a", 4000, "data"), node("b", 4000))
	if op := l.until(l.applyDoc(statefulDoc("1")).ID, l.single); op.Phase != operation.Succeeded {
		t.Fatalf("stateful apply: %s %s", op.Phase, op.Reason)
	}
	if as, _ := l.m.NodeAssignments("a"); len(as) != 1 {
		t.Fatalf("not pinned to the volume's node")
	}
	// A stop without unmount confirmation keeps the volume held: the new
	// instance must not be placed.
	l.unmount = false
	op := l.applyDoc(statefulDoc("2"))
	for i := 0; i < 6; i++ {
		l.step()
		l.single()
	}
	if byRev, _, _ := l.count(); byRev[2] != 0 {
		t.Fatalf("new instance placed before the volume was released: %v", byRev)
	}
	// Fencing alone is not proof either.
	old, _ := l.m.NodeAssignments("a")
	l.m.Nodes.Fence("a", []string{old[0].InstanceID}, []string{"data"}, l.now)
	l.step()
	if as, _, _ := l.m.assignments(); len(as) != 1 {
		t.Fatalf("assignment released on a bare fence flag")
	}
	// Accepted stop evidence covering the instance and the volume is.
	if _, err := l.m.Nodes.Unfence("a", cluster.StopEvidence{Method: "power", StoppedInstances: []string{old[0].InstanceID}, UnmountedVolumes: []string{"data"}}); err != nil {
		t.Fatal(err)
	}
	l.m.Nodes.Uncordon("a")
	l.unmount = true
	if op := l.until(op.ID, l.single); op.Phase != operation.Succeeded {
		t.Fatalf("stateful update: %s %s", op.Phase, op.Reason)
	}
	if as, _ := l.m.NodeAssignments("a"); len(as) != 1 || as[0].RevisionNum != 2 {
		t.Errorf("after update: %+v", as)
	}
}

func TestReportsAreBoundToAssignment(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 4000))
	l.apply("1", 1)
	l.m.Reconcile(l.now)
	var a Assignment
	for _, n := range []string{"a", "b"} {
		if as, _ := l.m.NodeAssignments(n); len(as) == 1 {
			a = as[0]
		}
	}
	other := map[string]string{"a": "b", "b": "a"}[a.Node]
	st := func(gen uint64) []InstanceStatus {
		return []InstanceStatus{{InstanceID: a.InstanceID, PlacementGeneration: gen, Phase: instance.PhaseReady, Ready: true}}
	}
	rej, _ := l.m.ReportInstances(other, 0, st(a.PlacementGeneration), l.now)
	rej2, _ := l.m.ReportInstances(a.Node, 0, st(a.PlacementGeneration-1), l.now)
	rej3, _ := l.m.ReportInstances(a.Node, 0, []InstanceStatus{{InstanceID: "ghost", PlacementGeneration: 1}}, l.now)
	if len(rej) != 1 || len(rej2) != 1 || !strings.Contains(rej2[0].Reason, "stale") || len(rej3) != 1 {
		t.Errorf("rejections: %v %v %v", rej, rej2, rej3)
	}
	if as, _ := l.m.NodeAssignments(a.Node); as[0].Status != nil {
		t.Errorf("rejected report was stored: %+v", as[0].Status)
	}
}

func TestFencingInvalidatesReports(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.apply("1", 1)
	l.m.Reconcile(l.now)
	as, _ := l.m.NodeAssignments("a")
	readyRep := []InstanceStatus{{InstanceID: as[0].InstanceID, PlacementGeneration: as[0].PlacementGeneration, Phase: instance.PhaseReady, Ready: true}}
	if _, err := l.m.ReportInstances("a", 0, readyRep, l.now); err != nil {
		t.Fatal(err)
	}
	isReady := func() bool {
		as, _ := l.m.NodeAssignments("a")
		nodes, _, _ := l.m.nodeMap()
		return ready(as[0], nodes)
	}
	if !isReady() {
		t.Fatal("report not counted")
	}
	l.m.Nodes.Fence("a", []string{as[0].InstanceID}, nil, l.now)
	if isReady() {
		t.Fatal("status from a fenced node is trusted")
	}
	if _, err := l.m.ReportInstances("a", 0, readyRep, l.now); !errors.Is(err, cluster.ErrFenced) {
		t.Errorf("fenced node reported: %v", err)
	}
	before, _ := l.m.Nodes.Get("a")
	if _, err := l.m.ReportStatus("a", cluster.Report{AgentVersion: l.m.Version, At: l.now.Add(time.Minute)}); !errors.Is(err, cluster.ErrFenced) {
		t.Errorf("fenced status report: %v", err)
	}
	if after, _ := l.m.Nodes.Get("a"); !after.LastHeartbeat.Equal(before.LastHeartbeat) {
		t.Errorf("rejected report still wrote a heartbeat")
	}
	n, err := l.m.Nodes.Unfence("a", cluster.StopEvidence{Method: "stop", StoppedInstances: []string{as[0].InstanceID}})
	if err != nil {
		t.Fatal(err)
	}
	if isReady() {
		t.Error("pre-fence status trusted after unfence")
	}
	if _, err := l.m.ReportInstances("a", 0, readyRep, l.now); !errors.Is(err, cluster.ErrFenced) {
		t.Errorf("stale epoch accepted: %v", err)
	}
	if _, err := l.m.ReportInstances("a", n.FenceEpoch, readyRep, l.now); err != nil || !isReady() {
		t.Errorf("current-epoch report: %v", err)
	}
}

func TestProgressDeadlineOverride(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.behave["1"] = "slow"
	op := l.applyDoc(shop("1", 1, "  progressDeadline: 2m\n"))
	l.step()
	l.now = l.now.Add(90 * time.Second)
	l.step()
	if got, _ := l.m.Operations.Get(op.ID); got.Phase != operation.Running {
		t.Fatalf("failed before its own deadline: %s", got.Phase)
	}
	l.now = l.now.Add(time.Minute)
	op = l.until(op.ID, nil)
	if op.Phase != operation.Failed || !strings.Contains(op.Reason, "progress deadline 2m0s") {
		t.Errorf("deadline: %s %q", op.Phase, op.Reason)
	}
}

func TestIngressReadinessNeedsAcknowledgement(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.ingress = false
	doc := strings.Replace(shop("1", 1, ""), "{kind: Service, name: web}]", "{kind: Service, name: web}, {kind: Ingress, name: web}]", 1) +
		"---\napiVersion: kontiner.io/v1alpha1\nkind: Ingress\nmetadata: {name: web}\nspec: {host: shop.lab.example, path: /, service: web, tlsRef: kv/ingress/shop}\n"
	op := l.applyDoc(doc)
	for i := 0; i < 5; i++ {
		l.step()
	}
	members, _ := l.m.RolloutMembers(op.ID)
	ing := members[len(members)-1]
	if got, _ := l.m.Operations.Get(op.ID); got.Phase != operation.Running || ing.Kind != "Ingress" || !strings.Contains(ing.Reason, "waiting for the ingress controller") {
		t.Fatalf("succeeded without ingress ack: %s %+v", got.Phase, ing)
	}
	c, _ := l.m.IngressConfig()
	// Backends are on the instance network: the instance's address.
	if len(c.Routes) != 1 || len(c.Routes[0].Backends) != 1 || !strings.HasPrefix(c.Routes[0].Backends[0].Address, "10.88.0.") ||
		!strings.HasSuffix(c.Routes[0].Backends[0].Address, ":8080") {
		t.Errorf("routes = %+v", c.Routes)
	}
	if _, err := l.m.AckIngress(c.Generation + 5); !errors.Is(err, ErrFutureGeneration) {
		t.Errorf("future ack: %v", err)
	}
	l.ingress = true
	if op := l.until(op.ID, nil); op.Phase != operation.Succeeded {
		t.Errorf("after ack: %s %q", op.Phase, op.Reason)
	}
}

func TestServiceOnlyChangeRestartsNothing(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.until(l.apply("1", 2).ID, nil)
	before, _, _ := l.m.assignments()
	op := l.until(l.applyDoc(strings.Replace(shop("1", 2, ""), "targetPort: 8080", "targetPort: 9090", 1)).ID, nil)
	after, _, _ := l.m.assignments()
	if op.Phase != operation.Succeeded || len(after) != len(before) {
		t.Fatalf("%s %d->%d", op.Phase, len(before), len(after))
	}
	for id := range before {
		if _, ok := after[id]; !ok {
			t.Errorf("instance %s restarted for a Service-only change", id)
		}
	}
}

// A registration whose agent never reported (e.g. a join whose pending key
// was lost) and a node that went silent take no new instances.
func TestPlacementSkipsNodesThatDoNotReport(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 4000))
	// "c" joined, but its agent never ran with the identity.
	if err := l.m.Nodes.Register(cluster.Node{Name: "c", Arch: "amd64", Allocatable: cluster.Resources{CPUMillis: 4000, MemBytes: 8 << 30}}); err != nil {
		t.Fatal(err)
	}
	l.silent["b"], l.silent["c"] = true, true
	l.now = l.now.Add(time.Minute) // b's last heartbeat is now stale
	l.workers()                    // a reports
	op := l.until(l.apply("1.0", 2).ID, nil)
	if op.Phase != operation.Succeeded {
		t.Fatalf("apply = %s %s", op.Phase, op.Reason)
	}
	as, _ := l.m.NodeAssignments("a")
	for _, n := range []string{"b", "c"} {
		if got, _ := l.m.NodeAssignments(n); len(got) != 0 {
			t.Errorf("%d instance(s) placed on %s, which does not report", len(got), n)
		}
	}
	if len(as) != 2 {
		t.Errorf("a has %d instances, want 2", len(as))
	}
	// With only non-reporting nodes, the failure says why.
	l2 := newLab(t, node("x", 4000))
	if err := l2.m.Nodes.Register(cluster.Node{Name: "y", Arch: "amd64", Allocatable: cluster.Resources{CPUMillis: 4000, MemBytes: 8 << 30}}); err != nil {
		t.Fatal(err)
	}
	l2.silent["x"], l2.silent["y"] = true, true
	l2.now = l2.now.Add(time.Minute)
	op = l2.until(l2.apply("1.0", 1).ID, nil)
	if op.Phase != operation.Failed || !strings.Contains(op.Reason, "y: node has not reported since it joined") || !strings.Contains(op.Reason, "x: no heartbeat for") {
		t.Errorf("apply = %s %q", op.Phase, op.Reason)
	}
}

// After a move the ownership record decides placement and the assignment
// carries the generation the worker must mount.
func TestStatefulPlacementFollowsOwnership(t *testing.T) {
	// Both nodes report a copy: a's is the stale source left by the move.
	l := newLab(t, node("a", 4000, "data"), node("b", 4000, "data"))
	b, _ := json.Marshal(volume.Ownership{Owner: "b", Generation: 4})
	if _, err := l.m.KV.Put("volumeowner/data", b, 0); err != nil {
		t.Fatal(err)
	}
	if op := l.until(l.applyDoc(statefulDoc("1")).ID, l.single); op.Phase != operation.Succeeded {
		t.Fatalf("stateful apply: %s %s", op.Phase, op.Reason)
	}
	as, _ := l.m.NodeAssignments("b")
	if stale, _ := l.m.NodeAssignments("a"); len(stale) != 0 || len(as) != 1 {
		t.Fatalf("placed on a=%d b=%d, want only the owner b", len(stale), len(as))
	}
	if g := as[0].VolumeGenerations["data"]; g != 4 {
		t.Errorf("assignment generation = %d, want 4", g)
	}
}

// Applying a Box creates its volumes: on the node the workload is placed
// on, and the workload starts there once the worker reports the volume.
func TestApplyProvisionsBoxVolumes(t *testing.T) {
	l := newLab(t, node("a", 400), node("b", 4000)) // only b fits pg
	op := l.applyDoc(statefulDoc("1"))
	l.step()
	reqs, err := l.m.volumeRequests()
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := reqs["data"]; !ok || r.Node != "b" || r.CreatedBy != "box/db" {
		t.Fatalf("volume request: %+v", reqs)
	}
	if as, _, _ := l.m.assignments(); len(as) != 0 {
		t.Fatalf("placed before the volume exists: %+v", as)
	}
	if op := l.until(op.ID, l.single); op.Phase != operation.Succeeded {
		t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
	if as, _ := l.m.NodeAssignments("b"); len(as) != 1 {
		t.Fatalf("not placed with its volume on b: %+v", as)
	}

	// Deleted and applied again, the Box reuses the volume where it is.
	l2 := newLab(t, node("a", 4000), node("b", 4000, "data"))
	if op := l2.until(l2.applyDoc(statefulDoc("1")).ID, l2.single); op.Phase != operation.Succeeded {
		t.Fatalf("apply with existing volume: %s %s", op.Phase, op.Reason)
	}
	if reqs, _ := l2.m.volumeRequests(); len(reqs) != 0 {
		t.Errorf("requested a volume that exists: %+v", reqs)
	}
	if as, _ := l2.m.NodeAssignments("b"); len(as) != 1 {
		t.Errorf("not placed on the volume's node")
	}
}

// With no node able to take the workload, apply fails with the reasons and
// creates no volume.
func TestApplyProvisionUnschedulable(t *testing.T) {
	l := newLab(t, node("a", 100))
	op := l.until(l.applyDoc(statefulDoc("1")).ID, nil)
	if op.Phase != operation.Failed || !strings.Contains(op.Reason, "insufficient cpu") {
		t.Fatalf("got %s %s", op.Phase, op.Reason)
	}
	if reqs, _ := l.m.volumeRequests(); len(reqs) != 0 {
		t.Errorf("volume requested though nothing fits: %+v", reqs)
	}
}

// After an agent restart cleans up every instance of a Box outside any
// operation, the controller re-applies the Box by itself at once, so the Box
// comes back without an operator.
func TestRepairAfterAgentRestart(t *testing.T) {
	l := newLab(t, node("a", 2000))
	l.until(l.apply("1", 2).ID, nil)
	all, _, _ := l.m.assignments()
	for id := range all {
		l.lost[id] = true
	}
	l.workers()
	st, err := l.m.GetBoxStatus("shop")
	if err != nil {
		t.Fatal(err)
	}
	for _, mem := range st.Members {
		if (mem.Kind == "Workload" || mem.Kind == "Service") && mem.Phase != "Degraded" {
			t.Errorf("status after the instances failed: %s %s %s %q", mem.Kind, mem.Name, mem.Phase, mem.Reason)
		}
	}
	start := l.now
	var ops []operation.Operation
	var repair operation.Operation
	for i := 0; i < 80 && repair.ID == ""; i++ {
		l.step()
		ops, _ = l.m.Operations.List()
		for _, op := range ops {
			if op.Caller == RepairCaller {
				repair = op
			}
		}
	}
	if repair.ID == "" {
		t.Fatal("no repair operation")
	}
	if d := repair.CreatedAt.Sub(start); d >= RepairDelay {
		t.Errorf("the first repair waited %s", d)
	}
	op := l.until(repair.ID, nil)
	byRev, r, _ := l.count()
	if op.Phase != operation.Succeeded || byRev[1] != 2 || r != 2 {
		t.Fatalf("repair: %s %q %v ready=%d", op.Phase, op.Reason, byRev, r)
	}
	if rec, _ := l.m.GetBox("shop"); rec.Revision != 1 {
		t.Errorf("repair recorded revision %d", rec.Revision)
	}
	// Healthy now: no further repair.
	l.now = l.now.Add(RepairBackoff)
	l.step()
	l.step()
	ops, _ = l.m.Operations.List()
	if len(ops) != 2 {
		t.Errorf("%d operations after a healthy repair", len(ops))
	}
}

// Repairs in a row wait longer each time, up to RepairBackoff; a deploy or a
// long healthy stretch starts over, and an unsuccessful operation gets the
// whole wait.
func TestRepairWait(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// ops builds a history, newest first, from callers oldest first, each gap apart.
	ops := func(gap time.Duration, callers ...string) []operation.Operation {
		var out []operation.Operation
		for i, c := range callers {
			at := t0.Add(time.Duration(i) * gap)
			out = append([]operation.Operation{{Caller: c, Phase: operation.Succeeded, CreatedAt: at, UpdatedAt: at}}, out...)
		}
		return out
	}
	const u, r, s = "kontiner:operators/alice", RepairCaller, AutoscalerCaller
	failed := ops(time.Minute, u, r)
	failed[0].Phase = operation.Failed
	for name, c := range map[string]struct {
		ops  []operation.Operation
		want time.Duration
	}{
		"after a deploy":         {ops(time.Minute, u), 0},
		"second":                 {ops(time.Minute, u, r), 10 * time.Second},
		"third":                  {ops(time.Minute, u, r, r), 20 * time.Second},
		"capped":                 {ops(time.Minute, u, r, r, r, r, r, r, r), RepairBackoff},
		"deploy starts over":     {ops(time.Minute, u, r, r, r, u), 0},
		"healthy starts over":    {ops(RepairReset, u, r, r, r), 10 * time.Second},
		"autoscaling is ignored": {ops(time.Minute, u, r, s, r, s), 20 * time.Second},
		"failed":                 {failed, RepairBackoff},
	} {
		if got := repairWait(c.ops); got != c.want {
			t.Errorf("%s: wait %s, want %s", name, got, c.want)
		}
	}
}

// A Box whose desired revision never succeeded is the deployer's to fix:
// its failed instances are not repaired.
func TestNoRepairOfUnprovenRevision(t *testing.T) {
	l := newLab(t, node("a", 2000))
	l.behave["1"] = "fail"
	l.until(l.apply("1", 1).ID, nil)
	l.now = l.now.Add(RepairBackoff)
	l.step()
	l.step()
	if ops, _ := l.m.Operations.List(); len(ops) != 1 {
		t.Errorf("%d operations: an unproven revision was repaired", len(ops))
	}
}
