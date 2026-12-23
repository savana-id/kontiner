package sdk_test

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/version"
	"github.com/savana-id/kontiner/sdk"
)

const shop = `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: shop}
spec: {members: [{kind: Workload, name: web}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:TAG
  replicas: 2
  resources: {requests: {cpu: 100m, memory: 64Mi}}
`

// readyExec makes every instance Ready at once.
type readyExec struct {
	mu   sync.Mutex
	inst map[string]*agent.ExecStatus
}

func (f *readyExec) Start(_ context.Context, a master.Assignment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.inst[a.InstanceID]; !ok {
		f.inst[a.InstanceID] = &agent.ExecStatus{InstanceID: a.InstanceID, Phase: instance.PhaseReady, Ready: true}
	}
	return nil
}

func (f *readyExec) Stop(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.inst[id]; ok {
		st.Phase, st.Ready, st.VolumesUnmounted = instance.PhaseStopped, false, true
	}
	return nil
}

func (f *readyExec) Forget(id string) { f.mu.Lock(); delete(f.inst, id); f.mu.Unlock() }

func (f *readyExec) Instances() []agent.ExecStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []agent.ExecStatus
	for _, st := range f.inst {
		out = append(out, *st)
	}
	return out
}

type cluster_ struct {
	m      *master.Master
	server string
	caPEM  []byte
	// worker w1's API client and data directory
	worker    *agent.Master
	workerDir string
}

// startCluster runs a master with its API and one worker whose agent and
// the master's controller loop until the test ends.
func startCluster(t *testing.T) *cluster_ {
	t.Helper()
	m, err := master.Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM, err := m.CA.IssueServer("kontiner-api", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := api.TLSConfig(m.CA, certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	h, err := (&api.Server{M: m}).Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = cfg
	srv.StartTLS()

	tok, err := m.IssueEnrollmentToken(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	wdir := t.TempDir()
	if err := agent.Join(context.Background(), agent.JoinOptions{
		Server: srv.URL, Token: tok, NodeName: "w1", CAFinger: ca.Fingerprint(m.CA.Cert),
		Arch: "amd64", Version: version.Version, DataDir: wdir,
		Allocatable: cluster.Resources{CPUMillis: 2000, MemBytes: 4 << 30},
	}); err != nil {
		t.Fatal(err)
	}
	api_, err := agent.ConnectMaster(wdir)
	if err != nil {
		t.Fatal(err)
	}
	syncer := &agent.Syncer{API: api_, Exec: &readyExec{inst: map[string]*agent.ExecStatus{}}, Version: version.Version,
		Address: "10.0.0.1", Disk: func() (int64, bool) { return 50 << 30, false }, Log: io.Discard}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			_ = syncer.Sync(ctx)
			_ = m.Reconcile(time.Now())
			time.Sleep(20 * time.Millisecond)
		}
	}()
	t.Cleanup(func() { cancel(); wg.Wait(); srv.Close(); m.Close() })
	return &cluster_{m: m, server: srv.URL, worker: api_, workerDir: wdir, caPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: m.CA.Cert.Raw})}
}

func (c *cluster_) client(t *testing.T, name, role string) *sdk.Client {
	t.Helper()
	cert, key, err := c.m.CA.IssueClient(name, role)
	if err != nil {
		t.Fatal(err)
	}
	cl, err := sdk.New(sdk.Config{Server: c.server, CACertPEM: c.caPEM, CertPEM: cert, KeyPEM: key})
	if err != nil {
		t.Fatal(err)
	}
	return cl
}

// TestAgainstAPI drives the SDK against the real v1 API, as a program
// importing it would: apply, wait, get Box and workload, list nodes, get
// operations, typed errors, and idempotent retries.
func TestAgainstAPI(t *testing.T) {
	cl := startCluster(t)
	op := cl.client(t, "alice", ca.RoleOperator)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// The worker shows up ready.
	deadline := time.Now().Add(10 * time.Second)
	var nodes []sdk.Node
	for time.Now().Before(deadline) {
		var err error
		if nodes, err = op.ListNodes(ctx); err != nil {
			t.Fatal(err)
		}
		if len(nodes) == 1 && nodes[0].Ready(time.Now()) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(nodes) != 1 || nodes[0].Name != "w1" || !nodes[0].Ready(time.Now()) || nodes[0].Allocatable.CPUMillis != 2000 || nodes[0].Address != "10.0.0.1" {
		t.Fatalf("nodes = %+v", nodes)
	}

	// An invalid manifest lists its problems.
	_, err := op.Apply(ctx, []byte(strings.Replace(shop, "replicas: 2", "replicas: -1", 1)), sdk.ApplyOptions{})
	var ae *sdk.APIError
	if !errors.Is(err, sdk.ErrInvalid) || !errors.As(err, &ae) || len(ae.Problems) == 0 || ae.Status != 400 {
		t.Fatalf("invalid apply: %v", err)
	}
	if dry, err := op.Apply(ctx, []byte(strings.Replace(shop, "TAG", "1.0", 1)), sdk.ApplyOptions{DryRun: true}); err != nil || dry.Box != "shop" {
		t.Fatalf("dry run: %+v %v", dry, err)
	}

	// Apply, then wait.
	manifest := []byte(strings.Replace(shop, "TAG", "1.0", 1))
	res, err := op.Apply(ctx, manifest, sdk.ApplyOptions{IdempotencyKey: "deploy-abc123"})
	if err != nil {
		t.Fatal(err)
	}
	if res.OperationID == "" || res.Box != "shop" || res.Revision != 1 || !res.Changed || res.IdempotencyKey != "deploy-abc123" {
		t.Fatalf("apply = %+v", res)
	}
	var phases []string
	done, err := op.WaitOperation(ctx, res.OperationID, sdk.WaitOptions{PollInterval: 20 * time.Millisecond,
		OnChange: func(r *sdk.Result) { phases = append(phases, r.Phase) }})
	if err != nil || done.Phase != sdk.PhaseSucceeded {
		t.Fatalf("wait = %+v, %v", done, err)
	}
	if len(phases) == 0 || phases[len(phases)-1] != sdk.PhaseSucceeded || len(done.Members) != 1 || done.Members[0].Name != "web" {
		t.Errorf("phases %v, members %+v", phases, done.Members)
	}

	// The same key and manifest is the same operation; another manifest
	// under that key conflicts.
	again, err := op.Apply(ctx, manifest, sdk.ApplyOptions{IdempotencyKey: "deploy-abc123"})
	if err != nil || again.OperationID != res.OperationID {
		t.Errorf("retry with the same key: %+v %v", again, err)
	}
	if _, err := op.Apply(ctx, []byte(strings.Replace(shop, "TAG", "2.0", 1)), sdk.ApplyOptions{IdempotencyKey: "deploy-abc123"}); !errors.Is(err, sdk.ErrConflict) {
		t.Errorf("same key, other manifest: %v", err)
	}

	got, err := op.GetOperation(ctx, res.OperationID)
	if err != nil || got.Type != "apply-box" || got.Target != "box/shop" || got.Phase != sdk.PhaseSucceeded || got.CreatedAt.IsZero() {
		t.Errorf("operation = %+v %v", got, err)
	}
	box, err := op.GetBox(ctx, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if box.Revision != 1 || box.LastSucceededRevision != 1 || box.LastOperation != res.OperationID || len(box.Members) != 1 || len(box.Workloads) != 1 {
		t.Errorf("box = %+v", box)
	}
	wl, err := op.GetWorkload(ctx, "shop", "web")
	if err != nil {
		t.Fatal(err)
	}
	ready := 0
	for _, in := range wl.Instances {
		if in.Ready && in.Node == "w1" && in.Revision == 1 {
			ready++
		}
	}
	if wl.Image != "registry.lab.example/web:1.0" || wl.Replicas != 2 || ready != 2 {
		t.Errorf("workload = %+v", wl)
	}

	// Typed errors.
	if _, err := op.GetBox(ctx, "nope"); !errors.Is(err, sdk.ErrNotFound) {
		t.Errorf("unknown box: %v", err)
	}
	if _, err := op.GetWorkload(ctx, "shop", "nope"); !errors.Is(err, sdk.ErrNotFound) {
		t.Errorf("unknown workload: %v", err)
	}
	if _, err := op.GetOperation(ctx, "op-none"); !errors.Is(err, sdk.ErrNotFound) {
		t.Errorf("unknown operation: %v", err)
	}
	deployer := cl.client(t, "ci", ca.RoleDeployer)
	if _, err := deployer.ListNodes(ctx); !errors.Is(err, sdk.ErrForbidden) {
		t.Errorf("deployer lists nodes: %v", err)
	}

	// A wait bounded by its context returns the last state and the
	// context's error; the operation goes on.
	res2, err := op.Apply(ctx, []byte(strings.Replace(shop, "TAG", "2.0", 1)), sdk.ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	short, cancelShort := context.WithTimeout(ctx, time.Nanosecond)
	defer cancelShort()
	<-short.Done()
	if _, err := op.WaitOperation(short, res2.OperationID, sdk.WaitOptions{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("bounded wait: %v", err)
	}
	if fin, err := op.WaitOperation(ctx, res2.OperationID, sdk.WaitOptions{PollInterval: 20 * time.Millisecond}); err != nil || fin.Phase != sdk.PhaseSucceeded {
		t.Errorf("second rollout: %+v %v", fin, err)
	}
}

// TestPatchWorkload changes a workload through the SDK: env replaces the
// instances, replicas keeps them, a stale revision is refused.
func TestPatchWorkload(t *testing.T) {
	cl := startCluster(t)
	op := cl.client(t, "alice", ca.RoleOperator)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	wait := func(r *sdk.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if done, err := op.WaitOperation(ctx, r.OperationID, sdk.WaitOptions{PollInterval: 20 * time.Millisecond}); err != nil || done.Phase != sdk.PhaseSucceeded {
			t.Fatalf("wait %+v %v", done, err)
		}
	}
	ids := func() []string {
		t.Helper()
		wl, err := op.GetWorkload(ctx, "shop", "web")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, in := range wl.Instances {
			if !in.Stopping {
				out = append(out, in.ID)
			}
		}
		sort.Strings(out)
		return out
	}
	wait(op.Apply(ctx, []byte(strings.Replace(shop, "TAG", "1.0", 1)), sdk.ApplyOptions{}))
	first := ids()

	wait(op.SetEnv(ctx, "shop", "web", map[string]string{"MODE": "fast", "LOG": "info"}, sdk.PatchOptions{}))
	withEnv := ids()
	wl, _ := op.GetWorkload(ctx, "shop", "web")
	if len(wl.Env) != 2 || wl.Env[0].Name != "LOG" || len(withEnv) != 2 || slices.Contains(withEnv, first[0]) || slices.Contains(withEnv, first[1]) {
		t.Fatalf("after SetEnv: env %+v instances %v (were %v)", wl.Env, withEnv, first)
	}

	wait(op.Scale(ctx, "shop", "web", 3, sdk.PatchOptions{}))
	scaled := ids()
	if len(scaled) != 3 || !slices.Contains(scaled, withEnv[0]) || !slices.Contains(scaled, withEnv[1]) {
		t.Fatalf("scale restarted instances: %v -> %v", withEnv, scaled)
	}

	if _, err := op.Scale(ctx, "shop", "web", 1, sdk.PatchOptions{IfRevision: 1}); !errors.Is(err, sdk.ErrPrecondition) || !errors.Is(err, sdk.ErrConflict) {
		t.Errorf("stale revision: %v", err)
	}
	wait(op.UnsetEnv(ctx, "shop", "web", []string{"MODE"}, sdk.PatchOptions{}))
	if wl, _ := op.GetWorkload(ctx, "shop", "web"); len(wl.Env) != 1 || wl.Env[0].Name != "LOG" {
		t.Errorf("after UnsetEnv: %+v", wl.Env)
	}
	if _, err := op.PatchWorkload(ctx, "shop", "web", map[string]any{"replicas": -1}, sdk.PatchOptions{}); !errors.Is(err, sdk.ErrInvalid) {
		t.Errorf("invalid patch: %v", err)
	}
}
