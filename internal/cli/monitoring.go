package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/monitoring"
)

// renewBefore: a monitoring identity closer to expiry than this is replaced.
const renewBefore = 30 * 24 * time.Hour

func runSetup(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: kt setup monitoring [flags] | kt setup traefik [flags] | kt setup PLUGIN [flags]")
		return deploy.ExitInvalid
	}
	switch args[0] {
	case "monitoring":
		return runSetupMonitoring(args[1:], stdout, stderr)
	case "traefik":
		return runSetupTraefik(args[1:], stdout, stderr)
	}
	return runSetupPlugin(args[0], args[1:], stdout, stderr)
}

func runSetupMonitoring(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt setup monitoring", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, `Usage: kt setup monitoring [--master-url https://HOST:PORT] [--grafana-port 30300] [--loki-port 30310]
                          [--grafana-host HOST [--grafana-tls-ref SECRET]]
                          [--scrape NAME=HOST:PORT[/PATH]]...

Installs or upgrades the monitoring Box: Grafana Loki, Prometheus, and
Grafana with the Kontiner datasources and dashboards. Workers then ship every
instance's logs to Loki on their own. With --grafana-host, an Ingress also
serves Grafana at https://HOST/ through Traefik (kt setup traefik). Safe to
re-run: the Grafana password, Prometheus identity, Grafana host, and scrape
jobs are kept, and an unchanged Box restarts nothing; --grafana-host ""
removes the Ingress.

--scrape makes Prometheus also scrape a metrics endpoint over HTTP, for example
--scrape otel=metrics.otel:8889 for a Service shared with the monitoring Box
(shareWith: [monitoring]). Repeat it for more. The --scrape flags of a run
replace all earlier ones; --scrape "" removes them.

`)
		fs.PrintDefaults()
	}
	masterURL := fs.String("master-url", "", "API address instances can reach, for Prometheus to scrape the master (default: the context's server unless it is loopback)")
	grafanaPort := fs.Int("grafana-port", monitoring.DefaultGrafanaPort, "NodePort for Grafana (30000-32767)")
	lokiPort := fs.Int("loki-port", monitoring.DefaultLokiPort, "NodePort for Loki, where the workers ship logs")
	grafanaHost := fs.String("grafana-host", "", "public host name for an Ingress serving Grafana over HTTPS through Traefik (default: keep the current one; \"\" removes it)")
	grafanaTLSRef := fs.String("grafana-tls-ref", monitoring.DefaultGrafanaTLSRef, "Secret in the monitoring Box with tls.crt and tls.key for the Grafana host; a self-signed one is generated while it is missing")
	var scrapes []monitoring.Scrape
	fs.Func("scrape", "extra metrics endpoint for Prometheus, `NAME=HOST:PORT[/PATH]`; repeatable (default: keep the current ones; \"\" removes them)", func(v string) error {
		if v == "" {
			scrapes = nil
			return nil
		}
		s, err := monitoring.ParseScrape(v)
		if err == nil {
			scrapes = append(scrapes, s)
		}
		return err
	})
	timeout := fs.Duration("timeout", 15*time.Minute, "stop waiting after this long (the rollout keeps going)")
	printOnly := fs.Bool("print", false, "print the generated manifest instead of applying it")
	o := connFlags(fs)
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return deploy.ExitInvalid
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return deploy.ExitInvalid
	}
	r, err := o.Resolve()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitUnreachable
	}
	c, err := client.New(r)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitUnreachable
	}
	ctx := context.Background()

	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	opts := monitoring.Options{GrafanaPort: *grafanaPort, LokiPort: *lokiPort, MasterURL: *masterURL,
		GrafanaHost: *grafanaHost, GrafanaTLSRef: *grafanaTLSRef, Scrapes: scrapes}
	if opts.MasterURL == "" {
		if loopback(r.Server) {
			fmt.Fprintf(stderr, "note: the API server %s is a loopback address that instances cannot reach; Prometheus will not scrape the master (pass --master-url https://HOST:PORT with an address in the master certificate)\n", r.Server)
		} else {
			opts.MasterURL = r.Server
		}
	}

	// Reuse what an earlier run set up: same password, same identity.
	var current struct {
		Bundle *manifest.Bundle `json:"bundle"`
	}
	existing := false
	err = c.JSON(ctx, "GET", "/api/v1/boxes/"+monitoring.Box, nil, &current)
	var ae *client.APIError
	switch {
	case err == nil:
		existing = true
	case errors.As(err, &ae) && ae.Status == http.StatusNotFound:
	default:
		return apiExit(err, stderr)
	}
	if existing && current.Bundle != nil {
		b := *current.Bundle
		opts.GrafanaPassword = monitoring.GrafanaPassword(monitoring.FileContent(b, "grafana", monitoring.GrafanaINI))
		kept, other, err := monitoring.Scrapes(monitoring.FileContent(b, "prometheus", monitoring.PrometheusConfig))
		if err != nil {
			fmt.Fprintln(stderr, err)
			return deploy.ExitInvalid
		}
		if !set["scrape"] {
			opts.Scrapes = kept
		}
		if len(other) > 0 {
			fmt.Fprintf(stderr, "warning: scrape jobs edited into the Prometheus configuration by hand are not kept: %s\n", strings.Join(other, ", "))
		}
		for _, in := range b.Ingresses {
			if in.Name != monitoring.GrafanaIngress {
				continue
			}
			if !set["grafana-host"] {
				opts.GrafanaHost = in.Spec.Host
			}
			if !set["grafana-tls-ref"] {
				opts.GrafanaTLSRef = in.Spec.TLSRef
			}
		}
		if opts.MasterURL != "" {
			cert := monitoring.FileContent(b, "prometheus", monitoring.PrometheusCert)
			if validFor(cert) > renewBefore {
				opts.CA = monitoring.FileContent(b, "prometheus", monitoring.PrometheusCA)
				opts.Cert, opts.Key = cert, monitoring.FileContent(b, "prometheus", monitoring.PrometheusKey)
			}
		}
	}
	newPassword := opts.GrafanaPassword == ""
	if newPassword {
		opts.GrafanaPassword = randomPassword()
	}
	if opts.MasterURL != "" && opts.Cert == "" {
		var creds api.MonitoringCredentials
		if err := c.JSON(ctx, "POST", "/api/v1/monitoring/credentials", nil, &creds); err != nil {
			return apiExit(err, stderr)
		}
		opts.CA, opts.Cert, opts.Key = creds.CA, creds.Certificate, creds.Key
	}
	raw, err := monitoring.Manifest(opts)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitInvalid
	}
	if *printOnly {
		_, _ = stdout.Write(raw)
		return 0
	}

	hdr := http.Header{"Content-Type": {"application/yaml"}, "Idempotency-Key": {newKey()}}
	var res applyResponse
	if err := c.Do(ctx, "POST", "/api/v1/apply", hdr, bytes.NewReader(raw), &res); err != nil {
		return apiExit(err, stderr)
	}
	change := "no changes"
	if res.Changed {
		change = fmt.Sprintf("revision %d recorded", res.Revision)
	}
	fmt.Fprintf(stdout, "box %s: %s; operation %s %s\n", res.Box, change, res.OperationID, res.Phase)
	fmt.Fprintln(stdout, "pulling the images and starting Loki, Prometheus, and Grafana can take a few minutes on first install")
	if code := waitFor(ctx, c, res.Result, *timeout, "text", stdout, stderr); code != deploy.ExitSucceeded {
		return code
	}
	printMonitoringAccess(ctx, c, opts, newPassword, stdout)
	return 0
}

// printMonitoringAccess tells how to open Grafana: every worker serves the
// NodePort.
func printMonitoringAccess(ctx context.Context, c *client.Client, opts monitoring.Options, newPassword bool, stdout io.Writer) {
	port := opts.GrafanaPort
	var svcs struct {
		Items []master.ServiceSummary `json:"items"`
	}
	if c.JSON(ctx, "GET", "/api/v1/services", nil, &svcs) == nil {
		for _, s := range svcs.Items {
			if s.Box == monitoring.Box && s.Name == "grafana" && s.NodePort > 0 {
				port = s.NodePort
			}
		}
	}
	var nodes struct {
		Items []struct {
			Name    string `json:"name"`
			Address string `json:"address"`
		} `json:"items"`
	}
	fmt.Fprintln(stdout)
	if opts.GrafanaHost != "" {
		fmt.Fprintln(stdout, "Grafana through Traefik (point the host's DNS at the Traefik worker; needs kt setup traefik):")
		fmt.Fprintf(stdout, "  https://%s/   (TLS Secret %s; self-signed while you have not written your own)\n", opts.GrafanaHost, opts.GrafanaTLSRef)
	}
	fmt.Fprintln(stdout, "Grafana (every worker serves it):")
	shown := 0
	if c.JSON(ctx, "GET", "/api/v1/nodes", nil, &nodes) == nil {
		for _, n := range nodes.Items {
			if n.Address != "" {
				fmt.Fprintf(stdout, "  http://%s   (worker %s)\n", net.JoinHostPort(n.Address, strconv.Itoa(port)), n.Name)
				shown++
			}
		}
	}
	if shown == 0 {
		fmt.Fprintf(stdout, "  http://WORKER-ADDRESS:%d\n", port)
	}
	fmt.Fprintf(stdout, "  user: admin\n  password: %s\n", opts.GrafanaPassword)
	if !newPassword {
		fmt.Fprintln(stdout, "  (the password set at first install; a password changed in Grafana itself is not shown here)")
	}
	fmt.Fprintln(stdout, "\nWorkers now ship every instance's logs to Loki; dashboards are in the Kontiner folder.")
	fmt.Fprintln(stdout, "Recent logs: kt logs NAME   (Box; also kt logs wk NAME, kt logs ins ID)")
}

// loopback reports whether the API URL's host is a loopback address or
// localhost, which an instance would take to mean itself.
func loopback(server string) bool {
	u, err := url.Parse(server)
	if err != nil {
		return true
	}
	h := u.Hostname()
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// validFor is how long a PEM certificate remains valid (0 if unreadable).
func validFor(certPEM string) time.Duration {
	b, _ := pem.Decode([]byte(certPEM))
	if b == nil {
		return 0
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return 0
	}
	return time.Until(c.NotAfter)
}

func randomPassword() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
