package monitoring

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/manifest"
)

func TestParseScrape(t *testing.T) {
	for in, want := range map[string]Scrape{
		"otel=metrics.otel:8889":           {Name: "otel", Target: "metrics.otel:8889"},
		"otel=metrics.otel:8889/metrics":   {Name: "otel", Target: "metrics.otel:8889"},
		"shop=api.shop:8080/actuator/prom": {Name: "shop", Target: "api.shop:8080", Path: "/actuator/prom"},
		"host=10.0.0.7:9100":               {Name: "host", Target: "10.0.0.7:9100"},
		"six=[fd00::1]:9100":               {Name: "six", Target: "[fd00::1]:9100"},
	} {
		if got, err := ParseScrape(in); err != nil || got != want {
			t.Errorf("%s: %+v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "otel", "otel=", "=a:1", "otel=collector.otel", "otel=:8889", "otel=a:0", "otel=a:70000",
		"otel=http://a:1", "Bad Name=a:1", "kontiner=a:1", "prometheus=a:1", "otel=a b:1", "otel=a:1/x?y=z", "otel=a:1/x\ny"} {
		if s, err := ParseScrape(in); err == nil {
			t.Errorf("accepted %q as %+v", in, s)
		}
	}
}

func TestManifestScrapes(t *testing.T) {
	want := []Scrape{{Name: "otel", Target: "metrics.otel:8889"}, {Name: "shop", Target: "api.shop:8080", Path: "/stats"}}
	raw, err := Manifest(Options{GrafanaPassword: "pw", MasterURL: "https://10.0.0.5:9443", CA: "x", Cert: "x", Key: "x", Scrapes: want})
	if err != nil {
		t.Fatal(err)
	}
	b, err := manifest.Parse(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	cfg := FileContent(*b, "prometheus", PrometheusConfig)
	got, other, err := Scrapes(cfg)
	if err != nil || len(other) != 0 || !reflect.DeepEqual(got, want) {
		t.Errorf("read back %+v, other %v, %v from:\n%s", got, other, err, cfg)
	}
	if !strings.Contains(cfg, "job_name: kontiner") {
		t.Errorf("built-in job missing:\n%s", cfg)
	}
	if _, err := Manifest(Options{GrafanaPassword: "pw", Scrapes: []Scrape{want[0], want[0]}}); err == nil {
		t.Error("accepted a duplicate name")
	}
	if _, err := Manifest(Options{GrafanaPassword: "pw", Scrapes: []Scrape{{Name: "kontiner", Target: "a:1"}}}); err == nil {
		t.Error("accepted a built-in job name")
	}
}

// Jobs edited in by hand are kept only when nothing of them would be lost.
func TestScrapesHandEdited(t *testing.T) {
	got, other, err := Scrapes(`scrape_configs:
  - job_name: same
    honor_labels: true
    static_configs: [{targets: ["a:1"]}]
  - job_name: interval
    honor_labels: true
    scrape_interval: 5s
    static_configs: [{targets: ["a:1"]}]
  - job_name: two
    honor_labels: true
    static_configs: [{targets: ["a:1", "b:1"]}]
`)
	if err != nil || !reflect.DeepEqual(got, []Scrape{{Name: "same", Target: "a:1"}}) || !reflect.DeepEqual(other, []string{"interval", "two"}) {
		t.Errorf("%+v %v %v", got, other, err)
	}
	if _, _, err := Scrapes("\t:"); err == nil {
		t.Error("accepted invalid YAML")
	}
}
