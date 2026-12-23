package monitoring

import (
	"fmt"
	"net"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/savana-id/kontiner/internal/manifest"
)

// PrometheusConfig is the path of Prometheus's configuration, which holds
// the extra scrape jobs kt setup monitoring reads back.
const PrometheusConfig = "/etc/prometheus/prometheus.yml"

// builtinJobs are the scrape jobs prometheusConfig writes itself.
var builtinJobs = map[string]bool{"prometheus": true, "kontiner": true}

var (
	scrapeHostRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.\-]*[A-Za-z0-9])?$`)
	scrapePathRE = regexp.MustCompile(`^/[A-Za-z0-9._~/\-]*$`)
)

// Scrape is an extra Prometheus job: a metrics endpoint scraped over HTTP.
type Scrape struct {
	Name   string // job name
	Target string // host:port, for example metrics.otel:8889
	Path   string // metrics path; empty is /metrics
}

// String is the form ParseScrape reads.
func (s Scrape) String() string { return s.Name + "=" + s.Target + s.Path }

// ParseScrape reads NAME=HOST:PORT[/PATH].
func ParseScrape(v string) (Scrape, error) {
	name, rest, ok := strings.Cut(v, "=")
	if !ok {
		return Scrape{}, fmt.Errorf("scrape %q must be NAME=HOST:PORT[/PATH]", v)
	}
	s := Scrape{Name: name, Target: rest}
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		s.Target, s.Path = rest[:i], rest[i:]
	}
	if s.Path == "/metrics" {
		s.Path = "" // the default
	}
	return s, s.validate()
}

func (s Scrape) validate() error {
	if !manifest.ValidName(s.Name) {
		return fmt.Errorf("scrape %q: %q is not a valid name", s, s.Name)
	}
	if builtinJobs[s.Name] {
		return fmt.Errorf("scrape %q: the name %q is used by a built-in job", s, s.Name)
	}
	host, port, err := net.SplitHostPort(s.Target)
	if err != nil {
		return fmt.Errorf("scrape %q must be NAME=HOST:PORT[/PATH]", s)
	}
	if !scrapeHostRE.MatchString(host) && net.ParseIP(host) == nil {
		return fmt.Errorf("scrape %q: %q is not a host name or IP address", s, host)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("scrape %q: the port must be between 1 and 65535", s)
	}
	if s.Path != "" && !scrapePathRE.MatchString(s.Path) {
		return fmt.Errorf("scrape %q: %q is not a valid metrics path", s, s.Path)
	}
	return nil
}

// job renders s as an item of scrape_configs. honor_labels keeps the job and
// instance labels a collector exposes for the applications behind it.
func (s Scrape) job() string {
	out := fmt.Sprintf("  - job_name: %q\n    honor_labels: true\n", s.Name)
	if s.Path != "" {
		out += fmt.Sprintf("    metrics_path: %q\n", s.Path)
	}
	return out + fmt.Sprintf("    static_configs:\n      - targets: [%q]\n", s.Target)
}

// scrapeJobs renders the extra jobs in the order given.
func scrapeJobs(scrapes []Scrape) (string, error) {
	seen := map[string]bool{}
	var out strings.Builder
	for _, s := range scrapes {
		if err := s.validate(); err != nil {
			return "", fmt.Errorf("monitoring: %w", err)
		}
		if seen[s.Name] {
			return "", fmt.Errorf("monitoring: scrape name %q is used twice", s.Name)
		}
		seen[s.Name] = true
		out.WriteString(s.job())
	}
	return out.String(), nil
}

// Scrapes reads the extra jobs back from a prometheus.yml. other names the
// jobs that were edited in by hand and that a Scrape cannot express, which
// generating the configuration again would lose.
func Scrapes(config string) (scrapes []Scrape, other []string, err error) {
	var cfg struct {
		Jobs []map[string]any `yaml:"scrape_configs"`
	}
	if err := yaml.Unmarshal([]byte(config), &cfg); err != nil {
		return nil, nil, fmt.Errorf("monitoring: reading the current Prometheus configuration: %w", err)
	}
	for _, job := range cfg.Jobs {
		name, _ := job["job_name"].(string)
		if builtinJobs[name] {
			continue
		}
		if s, ok := scrapeOf(name, job); ok {
			scrapes = append(scrapes, s)
		} else {
			other = append(other, name)
		}
	}
	return scrapes, other, nil
}

// scrapeOf returns the Scrape that renders exactly as job, if there is one.
func scrapeOf(name string, job map[string]any) (Scrape, bool) {
	var j struct {
		Path   string `yaml:"metrics_path"`
		Static []struct {
			Targets []string `yaml:"targets"`
		} `yaml:"static_configs"`
	}
	raw, err := yaml.Marshal(job)
	if err != nil || yaml.Unmarshal(raw, &j) != nil || len(j.Static) != 1 || len(j.Static[0].Targets) != 1 {
		return Scrape{}, false
	}
	s := Scrape{Name: name, Target: j.Static[0].Targets[0], Path: j.Path}
	var again []map[string]any
	if s.validate() != nil || yaml.Unmarshal([]byte(s.job()), &again) != nil || len(again) != 1 {
		return Scrape{}, false
	}
	return s, reflect.DeepEqual(again[0], job)
}
