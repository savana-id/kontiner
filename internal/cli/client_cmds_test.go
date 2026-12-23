package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/savana-id/kontiner/internal/cluster"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/logrelay"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/version"
)

const cliManifest = `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: web}
spec: {members: [{kind: Workload, name: web}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:1
  replicas: 1
  resources: {requests: {cpu: 100m, memory: 64Mi}}
`

type cliEnv struct {
	m     *master.Master
	url   string
	dir   string
	creds string
}

// startAPI runs a real API server and writes an operator identity to disk.
func startAPI(t *testing.T) *cliEnv {
	t.Helper()
	m, err := master.Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	cert, key, _ := m.CA.IssueServer("api", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	cfg, _ := api.TLSConfig(m.CA, cert, key)
	h, _ := (&api.Server{M: m}).Handler()
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = cfg
	srv.StartTLS()
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	creds := filepath.Join(dir, "ci")
	c, k, _ := m.CA.IssueClient("ci", ca.RoleOperator)
	os.MkdirAll(creds, 0o700)
	os.WriteFile(filepath.Join(creds, "client.crt"), c, 0o644)
	os.WriteFile(filepath.Join(creds, "client.key"), k, 0o600)
	os.WriteFile(filepath.Join(creds, "ca.crt"), m.CA.CertPEM(), 0o644)
	os.WriteFile(filepath.Join(dir, "web.yaml"), []byte(cliManifest), 0o644)
	t.Setenv("KONTINER_CONFIG", filepath.Join(dir, "config.json"))
	return &cliEnv{m: m, url: srv.URL, dir: dir, creds: creds}
}

func run(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestApplyWaitContract(t *testing.T) {
	e := startAPI(t)
	defer func(p time.Duration) { pollInterval = p }(pollInterval)
	pollInterval = 10 * time.Millisecond
	file := filepath.Join(e.dir, "web.yaml")

	// No server configured: unreachable, nothing applied.
	if code, _, stderr := run("apply", "-f", file); code != deploy.ExitUnreachable || !strings.Contains(stderr, "context add") {
		t.Fatalf("no server: %d %s", code, stderr)
	}
	if code, out, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatalf("context add: %d %s %s", code, out, stderr)
	}
	if raw, _ := os.ReadFile(filepath.Join(e.dir, "config.json")); !strings.Contains(string(raw), `"current": "lab"`) {
		t.Errorf("config: %s", raw)
	}
	if fi, _ := os.Stat(filepath.Join(e.dir, "config.json")); fi.Mode().Perm() != 0o600 {
		t.Errorf("config mode %v", fi.Mode())
	}
	// Invalid locally: exit 2, no request needed.
	bad := filepath.Join(e.dir, "bad.yaml")
	os.WriteFile(bad, []byte(strings.Replace(cliManifest, "replicas", "replica", 1)), 0o644)
	if code, _, stderr := run("apply", "-f", bad); code != deploy.ExitInvalid || !strings.Contains(stderr, "replica") {
		t.Errorf("invalid: %d %s", code, stderr)
	}
	if code, out, _ := run("apply", "-f", file, "--dry-run"); code != 0 || !strings.Contains(out, "nothing applied") {
		t.Errorf("dry run: %d %s", code, out)
	}

	// Timeout: exit 3, Result printed, operation still running.
	code, out, stderr := run("apply", "-f", file, "--wait", "--timeout", "50ms", "--output", "json")
	res, err := deploy.Parse([]byte(out))
	if code != deploy.ExitTimeout || err != nil || res.Phase != "Pending" || !strings.Contains(stderr, "kt operation wait "+res.OperationID) {
		t.Fatalf("timeout: %d %q %q %v", code, out, stderr, err)
	}
	// Busy Box: exit 5.
	if code, _, stderr := run("apply", "-f", file); code != deploy.ExitConflict {
		t.Errorf("busy: %d %s", code, stderr)
	}

	// A controller finishes the operation while the CLI waits.
	go func() {
		time.Sleep(50 * time.Millisecond)
		e.m.Operations.Advance(res.OperationID, operation.Running, "")
		time.Sleep(50 * time.Millisecond)
		e.m.Operations.Advance(res.OperationID, operation.Succeeded, "")
	}()
	code, out, stderr = run("operation", "wait", res.OperationID, "--output", "json", "--timeout", "10s")
	final, err := deploy.Parse([]byte(out))
	if code != deploy.ExitSucceeded || err != nil || final.Phase != "Succeeded" || final.Revision != 1 {
		t.Fatalf("wait: %d %q %q", code, out, stderr)
	}

	// A failed operation exits 1 with the result.
	code, out, _ = run("apply", "-f", file, "--output", "json")
	var r2 deploy.Result
	json.Unmarshal([]byte(out), &r2)
	e.m.Operations.Advance(r2.OperationID, operation.Failed, "image pull failed")
	code, out, _ = run("operation", "wait", r2.OperationID)
	if code != deploy.ExitFailed || !strings.Contains(out, "image pull failed") {
		t.Errorf("failed: %d %s", code, out)
	}

	// Explicit flags override the context; a non-operator identity is refused (4).
	mon := filepath.Join(e.dir, "mon")
	c, k, _ := e.m.CA.IssueClient("prom", ca.RoleMonitoring)
	os.MkdirAll(mon, 0o700)
	os.WriteFile(filepath.Join(mon, "c.crt"), c, 0o644)
	os.WriteFile(filepath.Join(mon, "c.key"), k, 0o600)
	if code, _, stderr := run("get", "nodes", "--cert-file", filepath.Join(mon, "c.crt"), "--key-file", filepath.Join(mon, "c.key")); code != deploy.ExitUnreachable || !strings.Contains(stderr, "forbidden") {
		t.Errorf("monitoring get nodes: %d %s", code, stderr)
	}
	if code, out, _ := run("get", "nodes"); code != 0 || !strings.HasPrefix(out, "NAME") {
		t.Errorf("get nodes: %d %s", code, out)
	}
}

func TestApplyRejectsHTTP(t *testing.T) {
	e := startAPI(t)
	code, _, stderr := run("apply", "-f", filepath.Join(e.dir, "web.yaml"), "--server", "http://127.0.0.1:1",
		"--ca-file", filepath.Join(e.creds, "ca.crt"), "--cert-file", filepath.Join(e.creds, "client.crt"), "--key-file", filepath.Join(e.creds, "client.key"))
	if code != deploy.ExitUnreachable || !strings.Contains(stderr, "https://") {
		t.Errorf("http server: %d %s", code, stderr)
	}
}

func TestNodeStatus(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339Nano) }
	cases := []struct {
		n          map[string]any
		status, hb string
	}{
		{map[string]any{"lastHeartbeat": ago(3 * time.Second)}, "Ready", "3s ago"},
		{map[string]any{}, "NotReady", "never"},
		{map[string]any{"lastHeartbeat": "0001-01-01T00:00:00Z"}, "NotReady", "never"},
		{map[string]any{"lastHeartbeat": ago(2 * time.Minute)}, "NotReady", "2m0s ago"},
		{map[string]any{"lastHeartbeat": ago(time.Second), "cordoned": true}, "cordoned", "1s ago"},
		{map[string]any{"lastHeartbeat": ago(time.Hour), "fenced": true}, "NotReady,fenced", "1h0m0s ago"},
	}
	for _, c := range cases {
		if s, hb := nodeStatus(c.n, now); s != c.status || hb != c.hb {
			t.Errorf("%v: %q %q, want %q %q", c.n, s, hb, c.status, c.hb)
		}
	}
}

func TestContextRemove(t *testing.T) {
	e := startAPI(t)
	for _, n := range []string{"lab", "prod"} {
		if code, _, stderr := run("context", "add", n, "--server", e.url, "--credentials", e.creds); code != 0 {
			t.Fatalf("add %s: %s", n, stderr)
		}
	}
	if code, _, _ := run("context", "remove", "prod"); code != 0 {
		t.Fatal("remove prod")
	}
	if _, out, _ := run("context", "list"); strings.Contains(out, "prod") || !strings.Contains(out, "* lab") {
		t.Errorf("after removing prod: %q", out)
	}
	if code, out, _ := run("context", "rm", "lab"); code != 0 || !strings.Contains(out, "removed the current context") {
		t.Errorf("remove current: %d %q", code, out)
	}
	if raw, _ := os.ReadFile(filepath.Join(e.dir, "config.json")); strings.Contains(string(raw), `"lab"`) {
		t.Errorf("config still has lab: %s", raw)
	}
	if _, err := os.Stat(filepath.Join(e.creds, "client.key")); err != nil {
		t.Error("credentials deleted with the context")
	}
	if code, _, stderr := run("context", "remove", "nope"); code != 1 || !strings.Contains(stderr, "not found") {
		t.Errorf("unknown: %d %s", code, stderr)
	}
}

func TestGetBoxes(t *testing.T) {
	e := startAPI(t)
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	if code, _, stderr := run("get", "boxes"); code != 0 || !strings.Contains(stderr, "no boxes") {
		t.Errorf("empty: %d %s", code, stderr)
	}
	if code, _, stderr := run("apply", "-f", filepath.Join(e.dir, "web.yaml")); code != 0 {
		t.Fatalf("apply: %s", stderr)
	}
	code, out, _ := run("get", "boxes")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 2 || !strings.HasPrefix(lines[0], "NAME") || !strings.HasPrefix(lines[1], "web ") {
		t.Errorf("table: %d %q", code, out)
	}
	code, out, _ = run("get", "boxes", "--output", "json")
	var items []map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &items) != nil || len(items) != 1 || items[0]["name"] != "web" {
		t.Errorf("json: %d %q", code, out)
	}
}

func TestDeleteBoxCLI(t *testing.T) {
	e := startAPI(t)
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	if code, _, stderr := run("delete", "box", "web"); code == 0 || !strings.Contains(stderr, "not found") {
		t.Errorf("unknown box: %d %s", code, stderr)
	}
	if code, out, stderr := run("apply", "-f", filepath.Join(e.dir, "web.yaml")); code != 0 {
		t.Fatalf("apply: %s %s", out, stderr)
	}
	// The apply cannot finish without workers: abort it, then delete.
	_, out, _ := run("get", "boxes", "--output", "json")
	var boxes []map[string]any
	json.Unmarshal([]byte(out), &boxes)
	if len(boxes) != 1 {
		t.Fatalf("boxes: %s", out)
	}
	run("operation", "abort", boxes[0]["lastOperation"].(string))
	for i := 0; i < 3; i++ {
		e.m.Reconcile(time.Now())
	}
	code, out, stderr := run("delete", "box", "web")
	if code != 0 || !strings.Contains(out, "box web: deleting (volumes are kept); operation") {
		t.Fatalf("delete: %d %q %s", code, out, stderr)
	}
	if _, out, _ := run("get", "boxes", "--output", "json"); strings.TrimSpace(out) != "[]" {
		t.Errorf("still listed: %s", out)
	}
	if code, _, stderr := run("delete", "box"); code != 2 || !strings.Contains(stderr, "Usage") {
		t.Errorf("usage: %d %s", code, stderr)
	}
}

func TestGetKindsAndAliases(t *testing.T) {
	e := startAPI(t)
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	if code, _, stderr := run("apply", "-f", filepath.Join(e.dir, "web.yaml")); code != 0 {
		t.Fatal(stderr)
	}
	e.m.Reconcile(time.Now())
	// Every spelling of a kind gives the same table.
	for _, spellings := range [][]string{
		{"nodes", "node", "no", "NODE"}, {"boxes", "box", "bx"}, {"workloads", "workload", "wl"},
		{"services", "service", "svc"}, {"ingresses", "ingress", "ing"}, {"volumes", "volume", "vol"},
		{"instances", "instance", "inst", "ins"}, {"operations", "operation", "op", "ops"},
		{"cronjobs", "cronjob", "cj", "cron"},
	} {
		_, want, wantErr := run("get", spellings[0])
		for _, s := range spellings[1:] {
			if code, out, errOut := run("get", s); code != 0 || out != want || errOut != wantErr {
				t.Errorf("get %s = %d %q %q; get %s = %q %q", s, code, out, errOut, spellings[0], want, wantErr)
			}
		}
	}
	if _, out, _ := run("get", "wl"); !strings.HasPrefix(out, "BOX") || !strings.Contains(out, "web") {
		t.Errorf("workloads table: %q", out)
	}
	if _, out, _ := run("get", "op"); !strings.HasPrefix(out, "ID") || !strings.Contains(out, "apply-box") {
		t.Errorf("operations table: %q", out)
	}
	if _, _, errOut := run("get", "svc"); !strings.Contains(errOut, "no services") {
		t.Errorf("empty services: %q", errOut)
	}
	if code, _, errOut := run("get", "pods"); code != 2 || !strings.Contains(errOut, `unknown kind "pods"`) || !strings.Contains(errOut, "svc") {
		t.Errorf("unknown kind: %d %q", code, errOut)
	}
	if code, out, _ := run("describe", "bx", "web"); code != 0 || !strings.Contains(out, "web") {
		t.Errorf("describe bx: %d %q", code, out)
	}
	if code, out, _ := run("get", "ing", "--output", "json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Errorf("json: %d %q", code, out)
	}

	// Filters: by Box (every Box-owned kind) and by Workload.
	_, allInst, _ := run("get", "inst")
	for _, args := range [][]string{{"get", "inst", "--box", "web"}, {"get", "ins", "-b", "web"}, {"get", "inst", "-w", "web"}, {"get", "inst", "-b", "web", "--workload", "web"}} {
		if code, out, _ := run(args...); code != 0 || out != allInst {
			t.Errorf("%v: %d %q, want %q", args, code, out, allInst)
		}
	}
	if code, out, errOut := run("get", "inst", "--box", "other"); code != 0 || out != "" || !strings.Contains(errOut, "no instances in box other") {
		t.Errorf("other box: %d %q %q", code, out, errOut)
	}
	if code, _, errOut := run("get", "wl", "-b", "nope"); code != 0 || !strings.Contains(errOut, "no workloads in box nope") {
		t.Errorf("workloads of another box: %d %q", code, errOut)
	}
	_, allWl, _ := run("get", "wl")
	if code, out, _ := run("get", "wl", "-b", "web"); code != 0 || out != allWl || !strings.Contains(out, "web") {
		t.Errorf("workloads of box web: %d %q", code, out)
	}
	if code, out, _ := run("get", "wl", "-b", "web", "--output", "json"); code != 0 || !strings.Contains(out, `"box": "web"`) {
		t.Errorf("json filter: %d %q", code, out)
	}
	if code, _, errOut := run("get", "wl", "--workload", "web"); code != 2 || !strings.Contains(errOut, "-workload") {
		t.Errorf("--workload on workloads must be refused: %d %q", code, errOut)
	}
	if code, _, errOut := run("get", "inst", "web"); code != 1 || !strings.Contains(errOut, "--box NAME or --workload NAME") {
		t.Errorf("positional filter: %d %q", code, errOut)
	}
}

func TestPrintDescribe(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	raw := `{"name":"redis","revision":1,"lastOperation":"67e5fb705efea015bbd7797f","lastOperationPhase":"Failed",
	"lastOperationReason":"workload redis: no node fits: insufficient memory",
	"members":[{"kind":"Workload","name":"redis","phase":"Failed","reason":"no node fits"},{"kind":"Volume","name":"redis-data","phase":"Succeeded"}],
	"instances":[],
	"events":[{"time":"2026-12-14T11:55:00Z","operation":"67e5fb705efea015bbd7797f","message":"apply-box started by ops/alice"},
	{"time":"2026-12-14T11:59:30Z","operation":"67e5fb705efea015bbd7797f","message":"Failed: workload redis: no node fits"}]}`
	var b strings.Builder
	printDescribe(&b, []byte(raw), now)
	out := b.String()
	for _, want := range []string{
		"Reason:           workload redis: no node fits: insufficient memory",
		"Workload  redis       Failed     no node fits",
		"Volume    redis-data  Succeeded  -",
		"Instances:\n  none",
		"5m   67e5fb70   apply-box started by ops/alice",
		"30s  67e5fb70   Failed: workload redis: no node fits",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestVolumeCreateCLI(t *testing.T) {
	e := startAPI(t)
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	node := "w1"
	if err := e.m.Nodes.Register(cluster.Node{Name: node}); err != nil {
		t.Fatal(err)
	}
	if code, out, stderr := run("volume", "create", "redis-data", "--node", node); code != 0 || out != "volume redis-data requested on node "+node+"\n" {
		t.Fatalf("create: %d %q %s", code, out, stderr)
	}
	if code, _, stderr := run("volume", "create", "redis-data", "--node", node); code != 0 {
		t.Errorf("repeat: %d %s", code, stderr)
	}
	if _, out, _ := run("get", "vol"); !strings.Contains(out, "redis-data") || !strings.Contains(out, "Creating on "+node) {
		t.Errorf("get vol: %q", out)
	}
	if code, _, stderr := run("volume", "create", "redis-data", "--node", "other"); code == 0 || !strings.Contains(stderr, "not found") {
		t.Errorf("unknown node: %d %s", code, stderr)
	}
	if code, _, stderr := run("volume", "create", "Bad_Name", "--node", node); code == 0 || !strings.Contains(stderr, "invalid volume name") {
		t.Errorf("bad name: %d %s", code, stderr)
	}
	if code, _, stderr := run("volume", "create", "x"); code != 2 || !strings.Contains(stderr, "--node is required") {
		t.Errorf("no node: %d %s", code, stderr)
	}
	volumePoll = time.Millisecond
	if code, _, stderr := run("volume", "create", "redis-data", "--node", node, "--wait", "--timeout", "20ms"); code != 3 || !strings.Contains(stderr, "not created yet") {
		t.Errorf("wait timeout: %d %s", code, stderr)
	}
}

// kt logs reads recent logs from the worker through the master: no Loki
// and no --local-dir.
func TestLogsFromWorker(t *testing.T) {
	e := startAPI(t)
	t.Setenv("KONTINER_LOKI_URL", "")
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	w, data := joinWorker(t, e, "w1")
	if code, _, stderr := run("apply", "-f", filepath.Join(e.dir, "web.yaml")); code != 0 {
		t.Fatal(stderr)
	}
	e.m.Reconcile(time.Now())
	ins, _ := e.m.ListInstances()
	if len(ins) != 1 {
		t.Fatalf("instances: %+v", ins)
	}
	id := ins[0].ID
	logs := filepath.Join(data, "instances", id, "logs")
	os.MkdirAll(logs, 0o700)
	os.WriteFile(filepath.Join(logs, "console.log"), []byte("2026-01-01T00:00:00.000Z stdout: hello\n2026-01-01T00:00:01.000Z stderr: oops\n"), 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go (&agent.LogServer{API: w, Dir: filepath.Join(data, "instances")}).Run(ctx)

	want := "[" + id + "] 2026-01-01T00:00:00.000Z stdout: hello\n[" + id + "] 2026-01-01T00:00:01.000Z stderr: oops\n"
	for _, args := range [][]string{{"logs", "web"}, {"logs", "box", "web"}, {"logs", "wk", "web"}, {"logs", "workload", "web"}} {
		if code, out, stderr := run(args...); code != 0 || out != want || stderr != "" {
			t.Errorf("%v: %d %q %q", args, code, out, stderr)
		}
	}
	if code, out, _ := run("logs", "ins", id, "--limit", "1"); code != 0 || out != "2026-01-01T00:00:01.000Z stderr: oops\n" {
		t.Errorf("instance: %d %q", code, out)
	}
	// A bare NAME that is no Box is tried as an instance ID, as kt get
	// instances shows it.
	if code, out, _ := run("logs", id, "--limit", "1"); code != 0 || out != "2026-01-01T00:00:01.000Z stderr: oops\n" {
		t.Fatalf("logs ID: code %d, out %q", code, out)
	}
	if code, _, stderr := run("logs", "nope"); code != 1 || !strings.Contains(stderr, "box nope has no instances") {
		t.Errorf("unknown box: %d %q", code, stderr)
	}
}

// kt exec runs a command in an instance on its worker, through the master,
// and exits with the command's exit code.
func TestExecOnWorker(t *testing.T) {
	e := startAPI(t)
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	w, data := joinWorker(t, e, "w1")
	if code, _, stderr := run("apply", "-f", filepath.Join(e.dir, "web.yaml")); code != 0 {
		t.Fatal(stderr)
	}
	e.m.Reconcile(time.Now())
	ins, _ := e.m.ListInstances()
	if len(ins) != 1 {
		t.Fatalf("instances: %+v", ins)
	}
	id := ins[0].ID

	// Without an exec hook the worker answers with an error.
	ctx1, cancel1 := context.WithCancel(context.Background())
	go (&agent.LogServer{API: w, Dir: filepath.Join(data, "instances")}).Run(ctx1)
	if code, _, stderr := run("exec", id, "--", "true"); code == 0 || !strings.Contains(stderr, "does not run commands") {
		t.Errorf("no exec hook: %d %q", code, stderr)
	}
	cancel1()

	got := make(chan logrelay.ExecRequest, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go (&agent.LogServer{API: w, Dir: filepath.Join(data, "instances"), Exec: func(_ context.Context, r logrelay.ExecRequest) logrelay.ExecResult {
		got <- r
		return logrelay.ExecResult{ExitCode: 3, Stdout: []byte("out\x00\n"), Stderr: []byte("err\n")}
	}}).Run(ctx)
	code, out, stderr := run("exec", "--timeout", "5s", id, "--", "wget", "-qO-", "http://bar:8080/")
	if code != 3 || out != "out\x00\n" || stderr != "err\n" {
		t.Errorf("exec: %d %q %q", code, out, stderr)
	}
	select {
	case r := <-got:
		if r.Instance != id || strings.Join(r.Command, " ") != "wget -qO- http://bar:8080/" || r.TimeoutSeconds != 5 {
			t.Errorf("worker got %+v", r)
		}
	default:
		t.Error("the worker was not asked")
	}
	// Without "--" the command starts after the instance.
	if code, _, _ := run("exec", id, "ls", "-l"); code != 3 {
		t.Errorf("without --: %d", code)
	}
	if r := <-got; strings.Join(r.Command, " ") != "ls -l" {
		t.Errorf("without --: %+v", r)
	}

	if code, _, stderr := run("exec", "nope", "--", "true"); code == 0 || !strings.Contains(stderr, "instance nope not found") {
		t.Errorf("unknown instance: %d %q", code, stderr)
	}
	if code, _, _ := run("exec", id); code != deploy.ExitInvalid {
		t.Errorf("no command: %d", code)
	}
	if code, _, stderr := run("exec", "--timeout", "11m", id, "--", "true"); code != deploy.ExitInvalid || !strings.Contains(stderr, "between 1s and 10m") {
		t.Errorf("long timeout: %d %q", code, stderr)
	}
}

// kt setup monitoring installs the monitoring Box once; a re-run keeps the
// password and identity, so nothing changes.
func TestSetupMonitoring(t *testing.T) {
	e := startAPI(t)
	defer func(p time.Duration) { pollInterval = p }(pollInterval)
	pollInterval = 10 * time.Millisecond
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	if code, out, stderr := run("setup", "monitoring", "--print", "--master-url", "https://10.0.0.5:9443"); code != 0 || !strings.Contains(out, "kind: Box") {
		t.Fatalf("print: %d %s %s", code, out, stderr)
	}
	if _, err := e.m.BoxState("monitoring"); err != nil {
		t.Fatal(err)
	}
	if list, _ := e.m.ListBoxes(); len(list) != 0 {
		t.Fatal("--print applied the Box")
	}
	joinWorker(t, e, "w1")
	// Nothing reports instances ready: the wait times out, the Box is recorded.
	code, out, stderr := run("setup", "monitoring", "--master-url", "https://10.0.0.5:9443", "--timeout", "50ms")
	if code != deploy.ExitTimeout || !strings.Contains(out, "revision 1 recorded") {
		t.Fatalf("first run: %d %s %s", code, out, stderr)
	}
	e.m.Reconcile(time.Now()) // the rollout reserves the NodePorts
	if port, err := e.m.LokiNodePort(); err != nil || port != 30310 {
		t.Errorf("loki node port = %d, %v", port, err)
	}
	_, out, _ = run("get", "boxes", "--output", "json")
	var boxes []map[string]any
	json.Unmarshal([]byte(out), &boxes)
	if len(boxes) != 1 {
		t.Fatalf("boxes: %s", out)
	}
	run("operation", "abort", boxes[0]["lastOperation"].(string))
	for i := 0; i < 3; i++ {
		e.m.Reconcile(time.Now())
	}
	code, out, stderr = run("setup", "monitoring", "--master-url", "https://10.0.0.5:9443", "--timeout", "50ms")
	if !strings.Contains(out, "no changes") {
		t.Fatalf("re-run changed the Box: %d %s %s", code, out, stderr)
	}

	// Extra scrape jobs: recorded, kept by a run without the flag, replaced
	// by one with it, and removed by an empty one.
	setup := func(args ...string) string {
		t.Helper()
		// End the previous run's operation, which nothing completes here.
		var ops []map[string]any
		_, list, _ := run("get", "boxes", "--output", "json")
		json.Unmarshal([]byte(list), &ops)
		run("operation", "abort", ops[0]["lastOperation"].(string))
		for i := 0; i < 3; i++ {
			e.m.Reconcile(time.Now())
		}
		_, out, stderr := run(append([]string{"setup", "monitoring", "--master-url", "https://10.0.0.5:9443", "--timeout", "50ms"}, args...)...)
		if !strings.Contains(out, "box monitoring:") {
			t.Fatalf("setup %v: %s %s", args, out, stderr)
		}
		return out
	}
	printed := func() string {
		t.Helper()
		code, out, stderr := run("setup", "monitoring", "--print", "--master-url", "https://10.0.0.5:9443")
		if code != 0 {
			t.Fatalf("print: %d %s", code, stderr)
		}
		return out
	}
	if out := setup("--scrape", "otel=metrics.otel:8889"); !strings.Contains(out, "recorded") {
		t.Errorf("--scrape changed nothing: %s", out)
	}
	if out := setup(); !strings.Contains(out, "no changes") || !strings.Contains(printed(), "metrics.otel:8889") {
		t.Errorf("the scrape job was not kept: %s", out)
	}
	setup("--scrape", "shop=api.shop:8080/stats")
	if out := printed(); strings.Contains(out, "metrics.otel") || !strings.Contains(out, "api.shop:8080") {
		t.Error("--scrape did not replace the jobs")
	}
	setup("--scrape", "")
	if strings.Contains(printed(), "api.shop:8080") {
		t.Error("--scrape \"\" did not remove the jobs")
	}
	if code, _, stderr := run("setup", "monitoring", "--print", "--scrape", "kontiner=a:1"); code != deploy.ExitInvalid || !strings.Contains(stderr, "built-in") {
		t.Errorf("reserved name: %d %s", code, stderr)
	}
}

// joinWorker enrolls a worker and sends its first heartbeat.
func joinWorker(t *testing.T, e *cliEnv, name string) (*agent.Master, string) {
	t.Helper()
	tok, _ := e.m.IssueEnrollmentToken(time.Hour)
	data := t.TempDir()
	if err := agent.Join(context.Background(), agent.JoinOptions{Server: e.url, Token: tok, NodeName: name,
		CAFinger: ca.Fingerprint(e.m.CA.Cert), Arch: "amd64", Version: version.Version, DataDir: data,
		Allocatable: cluster.Resources{CPUMillis: 4000, MemBytes: 8 << 30}}); err != nil {
		t.Fatal(err)
	}
	w, err := agent.ConnectMaster(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.ReportStatus(context.Background(), api.StatusReport{AgentVersion: version.Version, FreeDiskBytes: 50 << 30, Volumes: []string{}}); err != nil {
		t.Fatal(err)
	}
	return w, data
}

// kt get cronjobs shows a Box's CronJob with its schedule and next run.
func TestGetCronJobs(t *testing.T) {
	e := startAPI(t)
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	doc := `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: shop}
spec: {members: [{kind: CronJob, name: backup}]}
---
apiVersion: kontiner.io/v1alpha1
kind: CronJob
metadata: {name: backup}
spec:
  schedule: "0 2 * * *"
  timeZone: Asia/Jakarta
  job:
    image: registry.lab.example/backup:1
    command: [/bin/sh, -c, "echo backup"]
    resources: {requests: {cpu: 100m, memory: 32Mi}}
`
	path := filepath.Join(t.TempDir(), "shop.yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := run("apply", "-f", path); code != 0 {
		t.Fatal(stderr)
	}
	e.m.Reconcile(time.Now())
	code, out, stderr := run("get", "cj")
	if code != 0 || !strings.HasPrefix(out, "BOX") || !strings.Contains(out, "backup") ||
		!strings.Contains(out, "0 2 * * * (Asia/Jakarta)") || !strings.Contains(out, " in ") {
		t.Fatalf("get cj = %d %q %q", code, out, stderr)
	}
}

func TestGetExternalSecretsAndSecrets(t *testing.T) {
	e := startAPI(t)
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	doc := `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: notes}
spec: {members: [{kind: ExternalSecret, name: app-config}]}
---
apiVersion: kontiner.io/v1alpha1
kind: ExternalSecret
metadata: {name: app-config}
spec: {}
`
	path := filepath.Join(e.dir, "external-secret.yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := run("apply", "-f", path); code != 0 {
		t.Fatal(stderr)
	}
	for _, alias := range []string{"externalsecret", "external-secret", "external-secrets", "es"} {
		if code, out, stderr := run("get", alias, "-b", "notes", "--output", "json"); code != 0 || !strings.Contains(out, `"vaultPath": "app-config"`) {
			t.Fatalf("get %s = %d %q %q", alias, code, out, stderr)
		}
	}
	if code, out, stderr := run("get", "secret", "-b", "notes"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("a declaration should not appear as a stored Secret: %d %q %q", code, out, stderr)
	}
	if code, _, stderr := run("secret", "set", "notes", "app-config", "--from-literal", "TOKEN=private-value"); code != 0 {
		t.Fatal(stderr)
	}
	for _, args := range [][]string{{"get", "secret"}, {"get", "secrets", "--box", "notes"}, {"get", "secret", "-b", "notes", "--output", "text"}} {
		if code, out, stderr := run(args...); code != 0 || !strings.Contains(out, "app-config") || !strings.Contains(out, "TOKEN") || strings.Contains(out, "private-value") {
			t.Fatalf("%v = %d %q %q", args, code, out, stderr)
		}
	}
}
