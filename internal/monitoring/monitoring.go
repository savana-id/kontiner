// Package monitoring builds the Box that kt setup monitoring installs:
// Grafana Loki, Prometheus, and Grafana from public images, configured
// through read-only workload files (no image build), each with its own
// volume. Grafana is provisioned with the Prometheus and Loki datasources
// and the built-in Kontiner dashboards. Grafana and Loki are NodePort
// Services: Grafana for people, Loki for the workers' log shipping. With a
// Grafana host, an Ingress also publishes Grafana through Traefik.
package monitoring

import (
	"bytes"
	"fmt"
	"net"
	"net/url"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/savana-id/kontiner/internal/dashboards"
	"github.com/savana-id/kontiner/internal/ingress"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
)

// Images, pinned: an upgrade of Kontiner moves them, and kt setup monitoring
// then rolls the Box forward.
const (
	LokiImage       = "docker.io/grafana/loki:3.7.11"
	PrometheusImage = "docker.io/prom/prometheus:v3.17.0"
	GrafanaImage    = "docker.io/grafana/grafana:13.4.0"
)

// Default NodePorts.
const (
	DefaultGrafanaPort = 30300
	DefaultLokiPort    = 30310
)

// DefaultGrafanaTLSRef is the Secret holding Grafana's Ingress certificate.
const DefaultGrafanaTLSRef = "grafana-tls"

// GrafanaIngress is the name of the Ingress that publishes Grafana.
const GrafanaIngress = "grafana"

// Box is the name of the monitoring Box; the master looks for its Loki.
const Box = master.MonitoringBox

// Options configure the Box.
type Options struct {
	GrafanaPassword string
	GrafanaPort     int // NodePort; 0 lets the master choose
	LokiPort        int // NodePort; 0 lets the master choose
	// GrafanaHost, when set, adds an Ingress that serves Grafana at
	// https://GrafanaHost/ through Traefik, with the certificate in the
	// Secret GrafanaTLSRef (DefaultGrafanaTLSRef when empty; the master
	// generates a self-signed one while it is missing).
	GrafanaHost   string
	GrafanaTLSRef string
	// MasterURL is the API as instances reach it (https://host:port), for
	// Prometheus to scrape the master's /metrics with the monitoring
	// identity below. Empty: Prometheus scrapes only itself.
	MasterURL string
	CA        string
	Cert      string
	Key       string
	// Scrapes are extra Prometheus jobs, such as an OpenTelemetry Collector.
	Scrapes []Scrape
}

type doc struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec any `yaml:"spec"`
}

func newDoc(kind, name string, spec any) doc {
	d := doc{APIVersion: manifest.APIVersion, Kind: kind, Spec: spec}
	d.Metadata.Name = name
	return d
}

// Manifest returns the Box manifest (YAML) for o.
func Manifest(o Options) ([]byte, error) {
	if o.GrafanaPassword == "" || strings.ContainsAny(o.GrafanaPassword, "\n\r;#\"") {
		return nil, fmt.Errorf("monitoring: the Grafana password must be set and must not contain newlines, quotes, ';' or '#'")
	}
	if o.GrafanaHost != "" {
		if o.GrafanaTLSRef == "" {
			o.GrafanaTLSRef = DefaultGrafanaTLSRef
		}
		o.GrafanaHost = strings.ToLower(o.GrafanaHost)
		if err := ingress.Validate([]ingress.Rule{{Host: o.GrafanaHost, Path: "/", Service: "grafana", TLSRef: o.GrafanaTLSRef}}); err != nil {
			return nil, fmt.Errorf("monitoring: Grafana host %q: %w", o.GrafanaHost, err)
		}
		if !manifest.ValidName(o.GrafanaTLSRef) {
			return nil, fmt.Errorf("monitoring: Grafana TLS Secret %q is not a valid name", o.GrafanaTLSRef)
		}
	}
	prom, err := prometheusConfig(o)
	if err != nil {
		return nil, err
	}
	grafanaFiles, err := grafanaFiles(o.GrafanaPassword)
	if err != nil {
		return nil, err
	}
	members := []manifest.Member{
		{Kind: "Volume", Name: "loki-data"}, {Kind: "Volume", Name: "prometheus-data"}, {Kind: "Volume", Name: "grafana-data"},
		{Kind: "Workload", Name: "loki"}, {Kind: "Workload", Name: "prometheus"}, {Kind: "Workload", Name: "grafana"},
		{Kind: "Service", Name: master.LokiService}, {Kind: "Service", Name: "prometheus"}, {Kind: "Service", Name: "grafana"},
	}
	res := func(cpu, mem, cpuMax, memMax string) manifest.Resources {
		return manifest.Resources{Requests: manifest.ResourceList{CPU: cpu, Memory: mem},
			Limits: manifest.ResourceList{CPU: cpuMax, Memory: memMax, PIDs: 512}}
	}
	docs := []doc{
		newDoc("Box", Box, map[string]any{"members": members}),
		newDoc("Workload", "loki", manifest.WorkloadSpec{
			Image: LokiImage, Replicas: 1, Resources: res("100m", "128Mi", "1000m", "1Gi"),
			Volumes:          []manifest.VolumeMount{{Name: "loki-data", MountPath: "/loki"}},
			Files:            []manifest.File{{Path: "/etc/loki/local-config.yaml", Content: lokiConfig}},
			Readiness:        &manifest.Probe{Path: "/ready", Port: 3100},
			ProgressDeadline: "10m",
		}),
		newDoc("Workload", "prometheus", manifest.WorkloadSpec{
			Image: PrometheusImage, Replicas: 1, Resources: res("100m", "128Mi", "1000m", "1Gi"),
			Volumes:          []manifest.VolumeMount{{Name: "prometheus-data", MountPath: "/prometheus"}},
			Files:            prom,
			Readiness:        &manifest.Probe{Path: "/-/ready", Port: 9090},
			ProgressDeadline: "10m",
		}),
		newDoc("Workload", "grafana", manifest.WorkloadSpec{
			Image: GrafanaImage, Replicas: 1, Resources: res("100m", "128Mi", "1000m", "1Gi"),
			Volumes:          []manifest.VolumeMount{{Name: "grafana-data", MountPath: "/var/lib/grafana"}},
			Files:            grafanaFiles,
			Readiness:        &manifest.Probe{Path: "/api/health", Port: 3000},
			ProgressDeadline: "10m",
		}),
		newDoc("Service", master.LokiService, manifest.ServiceSpec{Workload: "loki", Protocol: "http", Port: 3100, TargetPort: 3100,
			Type: manifest.ServiceTypeNodePort, NodePort: o.LokiPort}),
		newDoc("Service", "prometheus", manifest.ServiceSpec{Workload: "prometheus", Protocol: "http", Port: 9090, TargetPort: 9090}),
		newDoc("Service", "grafana", manifest.ServiceSpec{Workload: "grafana", Protocol: "http", Port: 3000, TargetPort: 3000,
			Type: manifest.ServiceTypeNodePort, NodePort: o.GrafanaPort}),
	}
	if o.GrafanaHost != "" {
		members = append(members, manifest.Member{Kind: "Ingress", Name: GrafanaIngress})
		docs[0] = newDoc("Box", Box, map[string]any{"members": members})
		docs = append(docs, newDoc("Ingress", GrafanaIngress, manifest.IngressSpec{
			Host: o.GrafanaHost, Path: "/", Service: "grafana", TLSRef: o.GrafanaTLSRef}))
	}
	var out bytes.Buffer
	out.WriteString("# Generated by kt setup monitoring; re-run it rather than editing.\n")
	for i, d := range docs {
		if i > 0 {
			out.WriteString("---\n")
		}
		enc := yaml.NewEncoder(&out)
		enc.SetIndent(2)
		if err := enc.Encode(d); err != nil {
			return nil, err
		}
		enc.Close()
	}
	// Validate here: a mistake is a bug in this package, not the user's.
	if _, err := manifest.Parse(bytes.NewReader(out.Bytes())); err != nil {
		return nil, fmt.Errorf("monitoring: generated manifest is invalid: %w", err)
	}
	return out.Bytes(), nil
}

// FileContent returns the content of the file at path in workload of a
// parsed monitoring Box ("" if absent): kt setup monitoring reads the
// current password and identity back from it.
func FileContent(b manifest.Bundle, workload, path string) string {
	for _, w := range b.Workloads {
		if w.Name != workload {
			continue
		}
		for _, f := range w.Spec.Files {
			if f.Path == path {
				return f.Content
			}
		}
	}
	return ""
}

// Paths of the files kt setup monitoring reads back.
const (
	GrafanaINI     = "/etc/grafana/grafana.ini"
	PrometheusCA   = "/etc/prometheus/kontiner/ca.crt"
	PrometheusCert = "/etc/prometheus/kontiner/client.crt"
	PrometheusKey  = "/etc/prometheus/kontiner/client.key"
)

// GrafanaPassword extracts admin_password from a grafana.ini written here.
func GrafanaPassword(ini string) string {
	for _, line := range strings.Split(ini, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "admin_password" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

const lokiConfig = `# Single-process Loki on the loki-data volume.
auth_enabled: false
server:
  http_listen_port: 3100
  grpc_listen_port: 9096
  log_level: warn
common:
  instance_addr: 127.0.0.1
  path_prefix: /loki
  storage:
    filesystem:
      chunks_directory: /loki/chunks
      rules_directory: /loki/rules
  replication_factor: 1
  ring:
    kvstore:
      store: inmemory
schema_config:
  configs:
    - from: 2024-01-01
      store: tsdb
      object_store: filesystem
      schema: v13
      index:
        prefix: index_
        period: 24h
limits_config:
  allow_structured_metadata: true
  retention_period: 168h
compactor:
  working_directory: /loki/compactor
  retention_enabled: true
  delete_request_store: filesystem
analytics:
  reporting_enabled: false
`

func prometheusConfig(o Options) ([]manifest.File, error) {
	cfg := `global:
  scrape_interval: 15s
  scrape_timeout: 10s
scrape_configs:
  - job_name: prometheus
    static_configs:
      - targets: ["127.0.0.1:9090"]
`
	files := []manifest.File{}
	if o.MasterURL != "" {
		u, err := url.Parse(o.MasterURL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || (u.Path != "" && u.Path != "/") {
			return nil, fmt.Errorf("monitoring: master URL %q must be https://HOST:PORT", o.MasterURL)
		}
		if o.CA == "" || o.Cert == "" || o.Key == "" {
			return nil, fmt.Errorf("monitoring: scraping the master needs the monitoring identity")
		}
		host := u.Host
		if u.Port() == "" {
			host = net.JoinHostPort(u.Hostname(), "443")
		}
		cfg += fmt.Sprintf(`  # The master's domain metrics, over mTLS with a monitoring identity.
  - job_name: kontiner
    scheme: https
    tls_config:
      ca_file: %s
      cert_file: %s
      key_file: %s
    static_configs:
      - targets: [%q]
        labels: {component: master}
`, PrometheusCA, PrometheusCert, PrometheusKey, host)
		files = append(files,
			manifest.File{Path: PrometheusCA, Content: o.CA},
			manifest.File{Path: PrometheusCert, Content: o.Cert},
			manifest.File{Path: PrometheusKey, Content: o.Key})
	}
	jobs, err := scrapeJobs(o.Scrapes)
	if err != nil {
		return nil, err
	}
	cfg += jobs
	return append([]manifest.File{{Path: PrometheusConfig, Content: cfg}}, files...), nil
}

func grafanaFiles(password string) ([]manifest.File, error) {
	ini := `[security]
admin_user = admin
admin_password = ` + password + `
disable_gravatar = true

[users]
allow_sign_up = false

[auth.anonymous]
enabled = false

[analytics]
reporting_enabled = false
check_for_updates = false
check_for_plugin_updates = false

[plugins]
preinstall_disabled = true

[news]
news_feed_enabled = false
`
	// Instances reach each other by WORKLOAD.BOX, answered by the worker's
	// internal DNS for instances of the same Box.
	datasources := `apiVersion: 1
datasources:
  - name: Kontiner Prometheus
    uid: ` + dashboards.PrometheusUID + `
    type: prometheus
    access: proxy
    url: http://prometheus.` + Box + `:9090
    isDefault: true
    editable: false
    version: 1
  - name: Kontiner Loki
    uid: ` + dashboards.LokiUID + `
    type: loki
    access: proxy
    url: http://loki.` + Box + `:3100
    editable: false
    version: 1
`
	provider := `apiVersion: 1
providers:
  - name: kontiner
    orgId: 1
    folder: Kontiner
    folderUid: kontiner
    type: file
    disableDeletion: true
    allowUiUpdates: false
    updateIntervalSeconds: 60
    options:
      path: /etc/grafana/dashboards/kontiner
`
	files := []manifest.File{
		{Path: GrafanaINI, Content: ini},
		{Path: "/etc/grafana/provisioning/datasources/kontiner.yml", Content: datasources},
		{Path: "/etc/grafana/provisioning/dashboards/kontiner.yml", Content: provider},
	}
	for _, d := range dashboards.All() {
		b, err := dashboards.Render(d)
		if err != nil {
			return nil, err
		}
		files = append(files, manifest.File{Path: "/etc/grafana/dashboards/kontiner/" + d.UID + ".json", Content: string(b)})
	}
	return files, nil
}
