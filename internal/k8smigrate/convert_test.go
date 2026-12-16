package k8smigrate

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/manifest"
)

func convertFile(t *testing.T, path string, opt Options) []Box {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	boxes, err := Convert([]Input{{Name: path, Reader: f}}, opt)
	if err != nil {
		t.Fatal(err)
	}
	return boxes
}

func convertString(t *testing.T, y string, opt Options) []Box {
	t.Helper()
	boxes, err := Convert([]Input{{Name: "test", Reader: strings.NewReader(y)}}, opt)
	if err != nil {
		t.Fatal(err)
	}
	return boxes
}

func hasNote(b Box, sub string) bool {
	for _, n := range b.Notes {
		if strings.Contains(n, sub) {
			return true
		}
	}
	return false
}

// The sample namespace converts to a Box the real parser accepts, with
// every resource mapped as documented.
func TestConvertShop(t *testing.T) {
	boxes := convertFile(t, "testdata/shop.yaml", Options{})
	if len(boxes) != 1 {
		t.Fatalf("%d boxes", len(boxes))
	}
	b := boxes[0]
	if b.Name != "shop" || len(b.Problems) > 0 {
		t.Fatalf("box %s problems: %v\n%s", b.Name, b.Problems, b.Manifest)
	}
	bundle, err := manifest.Parse(bytes.NewReader(b.Manifest))
	if err != nil {
		t.Fatal(err)
	}
	wl := map[string]manifest.WorkloadSpec{}
	for _, w := range bundle.Workloads {
		wl[w.Name] = w.Spec
	}
	env := func(w, name string) string {
		for _, e := range wl[w].Env {
			if e.Name == name {
				return e.Value
			}
		}
		return "<unset>"
	}

	// The workload takes its Service's name, so DNS names keep working.
	pg, web := wl["postgres"], wl["web"]
	if pg.Image != "docker.io/library/postgres:17-alpine" || pg.User != "70:70" || pg.Replicas != 1 {
		t.Errorf("postgres: %+v", pg)
	}
	if pg.Resources.Requests.Memory != "1536Mi" || pg.Resources.Requests.CPU != "1" {
		t.Errorf("postgres requests from limits: %+v", pg.Resources)
	}
	if len(pg.Volumes) != 1 || pg.Volumes[0].Name != "shop-data-postgres" || bundle.Volumes[0] != "shop-data-postgres" {
		t.Errorf("claim template volume: %+v %v", pg.Volumes, bundle.Volumes)
	}
	// Secrets: a file, and NAME_FILE, never the value in env.
	if env("postgres", "POSTGRES_PASSWORD") != "<unset>" || env("postgres", "POSTGRES_PASSWORD_FILE") != "/run/secrets/db-credentials/password" {
		t.Errorf("secret env: %+v", pg.Env)
	}
	if bytes.Contains(b.Manifest, []byte("supersecret")) {
		t.Error("a Secret value is in the manifest")
	}
	// Service addresses point at the workload and the port it listens on.
	if env("web", "DB_HOST") != "postgres" || env("web", "app.json") != "<unset>" {
		t.Errorf("web env: %+v", web.Env)
	}
	if web.Args[0] != "--listen=:8080" {
		t.Errorf("$(PORT) not expanded: %v", web.Args)
	}
	if len(web.Files) != 1 || web.Files[0].Path != "/etc/shop/app.json" || web.Files[0].Content != `{"api": "http://web:8080/api"}` {
		t.Errorf("configMap subPath file: %+v", web.Files)
	}
	if web.Readiness == nil || web.Readiness.Port != 8080 || web.Readiness.Path != "/ready" {
		t.Errorf("readiness with a named port: %+v", web.Readiness)
	}
	if s := web.Scaling; s.Mode != "horizontal" || s.MinReplicas != 2 || s.MaxReplicas != 6 || s.TargetCPUUtilization != 0.7 {
		t.Errorf("hpa: %+v", s)
	}
	if web.Rollout.Surge() != 1 || web.Rollout.Unavailable() != 0 {
		t.Errorf("25%% of 3 surges 1: %+v", web.Rollout)
	}
	if _, ok := wl["web-metrics"]; !ok {
		t.Error("sidecar not split into its own workload")
	}

	svc := map[string]manifest.ServiceSpec{}
	for _, s := range bundle.Services {
		svc[s.Name] = s.Spec
	}
	if s := svc["web-http"]; s.Workload != "web" || s.Protocol != "http" || s.Port != 80 || s.TargetPort != 8080 || s.Type != "NodePort" {
		t.Errorf("web-http: %+v", s)
	}
	if s := svc["web-metrics"]; s.Workload != "web-metrics" || s.Protocol != "tcp" {
		t.Errorf("a port served by the sidecar targets it: %+v", s)
	}
	if _, ok := svc["postgres"]; ok {
		t.Error("headless Service converted")
	}
	if in := bundle.Ingresses[0].Spec; in.Host != "shop.example.com" || in.Service != "web-http" || in.TLSRef != "shop-tls" {
		t.Errorf("ingress: %+v", in)
	}
	cj := bundle.CronJobs[0].Spec
	if cj.Schedule != "0 0 * * *" || cj.TimeZone != "Asia/Jakarta" || cj.ActiveDeadline != "30m" || *cj.History != 3 {
		t.Errorf("cronjob: %+v", cj)
	}
	if cj.Job.Env[0].Value != "postgres:5432" {
		t.Errorf("cronjob env: %+v", cj.Job.Env)
	}

	if len(b.Secrets) != 2 || b.Secrets[0].Name != "db-credentials" || string(b.Secrets[0].Data["password"]) != "supersecret" {
		t.Errorf("secrets: %+v", b.Secrets)
	}
	if len(b.Volumes) != 1 || b.Volumes[0].Size != "10Gi" || b.Volumes[0].Claim != "data-postgres-0" || b.Volumes[0].Writer != "postgres" {
		t.Errorf("volumes: %+v", b.Volumes)
	}
	for _, want := range []string{"subPath \"pg\"", "imagePullSecret \"ghcr\"", "emptyDir tmp", "LoadBalancer becomes NodePort",
		"NetworkPolicy/deny-all", "liveness", "key \"app.json\" is not an environment variable name"} {
		if !hasNote(b, want) {
			t.Errorf("no note about %q in:\n%s", want, strings.Join(b.Notes, "\n"))
		}
	}
}

// What Kontiner cannot run is reported as a problem, not hidden.
func TestPrivilegedPortIsAProblem(t *testing.T) {
	b := convertString(t, `
apiVersion: apps/v1
kind: Deployment
metadata: {name: nginx}
spec:
  replicas: 2
  template:
    metadata: {labels: {app: nginx}}
    spec:
      containers: [{name: nginx, image: nginx:1.27, ports: [{containerPort: 80}]}]
---
apiVersion: v1
kind: Service
metadata: {name: nginx}
spec: {selector: {app: nginx}, ports: [{port: 80}]}
`, Options{})[0]
	if b.Name != "default" || len(b.Problems) == 0 || !strings.Contains(b.Problems[0], "targetPort 80 is privileged") {
		t.Errorf("problems: %v", b.Problems)
	}
	if !hasNote(b, "cannot bind below 1024") {
		t.Errorf("notes: %v", b.Notes)
	}
}

func TestNamespaces(t *testing.T) {
	y := `
apiVersion: v1
kind: ConfigMap
metadata: {name: a, namespace: one}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: b, namespace: two}
`
	if boxes := convertString(t, y, Options{}); len(boxes) != 2 || boxes[0].Name != "one" || boxes[1].Name != "two" {
		t.Errorf("one Box per namespace: %+v", boxes)
	}
	if boxes := convertString(t, y, Options{Namespace: "two", Box: "shop"}); len(boxes) != 1 || boxes[0].Name != "shop" {
		t.Errorf("--namespace and --box: %+v", boxes)
	}
	if _, err := Convert([]Input{{Name: "t", Reader: strings.NewReader(y)}}, Options{Box: "shop"}); err == nil {
		t.Error("--box accepted with two namespaces")
	}
}

func TestRewrite(t *testing.T) {
	c := newConv("shop", "shop", nil, Options{})
	c.targets = map[string]target{
		"postgres-svc": {workload: "postgres", ports: map[int]int{5432: 5432}},
		"api":          {workload: "api", ports: map[int]int{80: 8080}},
	}
	for in, want := range map[string]string{
		"postgres-svc.shop.svc.cluster.local":           "postgres",
		"postgres-svc.shop.svc:5432":                    "postgres:5432",
		"http://api:80/v1":                              "http://api:8080/v1",
		"http://api.shop:80,http://api.shop.svc:80":     "http://api:8080,http://api:8080",
		"redis://api-cache:80":                          "redis://api-cache:80", // another name
		"api":                                           "api",                  // a bare word may not be the Service
		"x.api.shop.svc":                                "x.api.shop.svc",
		"host=postgres-svc.shop.svc.cluster.local port": "host=postgres port",
	} {
		if got := c.rewrite("t", in); got != want {
			t.Errorf("rewrite(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHelpers(t *testing.T) {
	for in, want := range map[string]string{
		"nginx": "docker.io/library/nginx", "bitnami/redis:7": "docker.io/bitnami/redis:7",
		"ghcr.io/a/b:1": "ghcr.io/a/b:1", "localhost/x": "localhost/x", "reg:5000/x": "reg:5000/x",
	} {
		if got := normalizeImage(in); got != want {
			t.Errorf("normalizeImage(%q) = %q", in, got)
		}
	}
	c := newConv("b", "b", nil, Options{DefaultMemory: "128Mi"})
	for in, want := range map[string]string{"1.5Gi": "1536Mi", "512M": "500000Ki", "1G": "1000000000", "1Gi": "1Gi", "129e6": "129000000"} {
		if got := c.memory("t", in); got != want {
			t.Errorf("memory(%q) = %q, want %q", in, got, want)
		}
	}
	vars := map[string]string{"A": "1"}
	for in, want := range map[string]string{"$(A)-$(B)": "1-$(B)", "$$(A)": "$(A)", "x": "x"} {
		if got := expand(in, vars); got != want {
			t.Errorf("expand(%q) = %q", in, got)
		}
	}
	for in, want := range map[string]string{"My.Service_Name": "my-service-name", strings.Repeat("a", 70): strings.Repeat("a", 63)} {
		if got := dnsLabel(in); got != want {
			t.Errorf("dnsLabel(%q) = %q", in, got)
		}
	}
	if seconds(5400) != "90m" || seconds(3600) != "1h" || seconds(90) != "90s" {
		t.Error("seconds")
	}
}
