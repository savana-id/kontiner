package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
)

// upgradeHost is a host with one Kontiner service, a releases site whose
// latest release is v1.3.0, and a master at 1.2.0.
type upgradeHost struct {
	*upgrader
	out   *bytes.Buffer
	calls []string
	fail  string // command that fails
	// onInstall runs when the installer does.
	onInstall func()
	latestTag string
}

func newUpgradeHost(t *testing.T, role string, e *cliEnv, workerDir string) *upgradeHost {
	t.Helper()
	h := &upgradeHost{out: &bytes.Buffer{}, latestTag: "v1.3.0", onInstall: func() {}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/tag/"+h.latestTag, http.StatusFound)
	})
	mux.HandleFunc("GET /tag/{tag}", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /download/{tag}/install.sh", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("tag") == "v1.2.9" {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, "#!/bin/sh\n")
	})
	site := httptest.NewTLSServer(mux)
	t.Cleanup(site.Close)

	conf := t.TempDir()
	os.WriteFile(filepath.Join(conf, "worker.env"), []byte("KONTINER_WORKER_DATA_DIR="+workerDir+"\n"), 0o644)
	os.WriteFile(filepath.Join(conf, "master.env"), []byte("KONTINER_MASTER_DATA_DIR=/srv/master\nKONTINER_MASTER_EXTRA_ARGS=--public-listen :9443 --etcd-endpoints https://e1:2379 --etcd-ca-file=/e/ca\n"), 0o644)
	t.Setenv("KONTINER_CONFIG", filepath.Join(conf, "admin-context.json"))
	if code, _, stderr := run("context", "add", "master", "--server", e.url, "--credentials", e.creds, "--use"); code != 0 {
		t.Fatal(stderr)
	}
	e.m.Version = "1.2.0"
	h.upgrader = &upgrader{configDir: conf, backupDir: "/backups", releases: site.URL, installed: "1.2.0", http: site.Client(),
		in: strings.NewReader("y\n"), terminal: true, stdout: h.out, stderr: h.out, wait: 100 * time.Millisecond, poll: time.Millisecond, now: time.Now}
	h.http.CheckRedirect = httpsOnly
	unit := map[string]string{"master": "kontiner-control-plane.target", "worker": "kontiner-worker.service"}[role]
	h.run = func(_ context.Context, out io.Writer, name string, args ...string) error {
		if name == "systemctl" {
			if args[len(args)-1] == unit {
				return nil
			}
			return errors.New("no such unit")
		}
		h.calls = append(h.calls, name+" "+strings.Join(args, " "))
		if name == h.fail {
			return errors.New("exit status 1")
		}
		if name == "sh" {
			io.WriteString(out, "kt install: upgraded\n\nKontiner master 1.3.0 is ready.\n  KONTINER_JOIN_TOKEN=s3cret\n")
			h.onInstall()
		}
		return nil
	}
	return h
}

func (h *upgradeHost) installs() int {
	return len(slices.DeleteFunc(slices.Clone(h.calls), func(c string) bool { return !strings.HasPrefix(c, "sh ") }))
}

func report(t *testing.T, e *cliEnv, node, v string) {
	t.Helper()
	if _, err := e.m.ReportStatus(node, cluster.Report{AgentVersion: v, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// refused runs an upgrade that must stop, with msg, before the installer.
func (h *upgradeHost) refused(t *testing.T, msg string, o upgradeOptions) {
	t.Helper()
	h.calls = nil
	err := h.upgrade(context.Background(), o)
	if err == nil || !strings.Contains(err.Error(), msg) {
		t.Errorf("%+v: error %v, want %q", o, err, msg)
	}
	if h.installs() != 0 {
		t.Errorf("%+v: the installer ran: %v", o, h.calls)
	}
}

func TestUpgradeMaster(t *testing.T) {
	e := startAPI(t)
	if err := e.m.Nodes.Register(cluster.Node{Name: cluster.SystemWorkerName, SystemWorker: true, AgentVersion: "1.2.0"}); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Nodes.Register(cluster.Node{Name: "w1", AgentVersion: "1.2.0"}); err != nil {
		t.Fatal(err)
	}
	h := newUpgradeHost(t, "master", e, t.TempDir())

	h.in = strings.NewReader("\n")
	h.refused(t, "cancelled", upgradeOptions{})
	h.in, h.terminal = strings.NewReader(""), false
	h.refused(t, "pass --yes", upgradeOptions{})
	h.refused(t, "404", upgradeOptions{version: "v1.2.9", yes: true})
	h.refused(t, "worker w1 would be cut off", upgradeOptions{version: "v1.4.0", yes: true})
	h.refused(t, "worker w1 would be cut off", upgradeOptions{version: "v1.1.0", yes: true})
	h.latestTag = "v1.1.9"
	h.refused(t, "older than the installed", upgradeOptions{yes: true})
	h.latestTag = "v1.3.0"
	h.fail = "runuser"
	h.refused(t, "backup failed, nothing was upgraded", upgradeOptions{yes: true})
	h.fail = ""

	// The backup comes before the installer, and the token stays hidden.
	h.calls = nil
	h.onInstall = func() { report(t, e, cluster.SystemWorkerName, "1.3.0") }
	e.m.Version = "1.3.0"
	if err := h.upgrade(context.Background(), upgradeOptions{yes: true, noFirewall: true}); err != nil {
		t.Fatalf("%v\n%s", err, h.out)
	}
	if len(h.calls) != 3 || !strings.HasPrefix(h.calls[0], "install -d -m 0700 -o kontiner-master") ||
		!strings.Contains(h.calls[1], "master backup --data-dir /srv/master --out /backups/before-1.3.0-") ||
		!strings.HasSuffix(h.calls[1], "--etcd-endpoints https://e1:2379 --etcd-ca-file=/e/ca") ||
		!strings.HasSuffix(h.calls[2], "install.sh master --version v1.3.0 --no-firewall") {
		t.Errorf("calls:\n%s", strings.Join(h.calls, "\n"))
	}
	if out := h.out.String(); strings.Contains(out, "s3cret") || !strings.Contains(out, "kt install: upgraded") || !strings.Contains(out, "now runs 1.3.0") {
		t.Errorf("output:\n%s", out)
	}
}

func TestUpgradeWorker(t *testing.T) {
	e := startAPI(t)
	w, dir := joinWorker(t, e, "w1")
	h := newUpgradeHost(t, "worker", e, dir)
	report(t, e, "w1", "1.2.0")
	if l, err := w.Assignments(context.Background()); err != nil || l.MasterVersion != "1.2.0" || l.AgentVersion != "1.2.0" {
		t.Fatalf("versions %q %q %v", l.MasterVersion, l.AgentVersion, err)
	}

	// Without --version a worker follows its master, not the latest release.
	if err := h.upgrade(context.Background(), upgradeOptions{}); err != nil || !strings.Contains(h.out.String(), "already runs 1.2.0") || len(h.calls) != 0 {
		t.Fatalf("up to date: %v %v\n%s", err, h.calls, h.out)
	}
	// The binary is in place but its agent never reported: not done yet.
	report(t, e, "w1", "1.1.0")
	h.onInstall = func() { report(t, e, "w1", "1.2.0") }
	if err := h.upgrade(context.Background(), upgradeOptions{yes: true}); err != nil || h.installs() != 1 {
		t.Errorf("halfway upgrade: %v %v", err, h.calls)
	}
	h.onInstall = func() {}
	h.refused(t, "upgrade the master first", upgradeOptions{version: "v1.2.1", yes: true})
	h.refused(t, "upgrade the master first", upgradeOptions{version: "v1.3.0", yes: true})

	e.m.Version = "1.3.0"
	err := h.upgrade(context.Background(), upgradeOptions{yes: true})
	if err == nil || !strings.Contains(err.Error(), "did not report it") || !strings.Contains(err.Error(), "/download/v1.2.0/install.sh | sudo sh -s -- worker --version v1.2.0") {
		t.Errorf("silent node: %v", err)
	}
	h.onInstall = func() { report(t, e, "w1", "1.3.0") }
	h.calls = nil
	if err := h.upgrade(context.Background(), upgradeOptions{}); err != nil {
		t.Fatalf("%v\n%s", err, h.out)
	}
	if len(h.calls) != 1 || !strings.HasSuffix(h.calls[0], "install.sh worker --version v1.3.0") {
		t.Errorf("calls: %v", h.calls)
	}
}

func TestUpgradeNeedsHTTPS(t *testing.T) {
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	site := httptest.NewTLSServer(http.RedirectHandler(plain.URL, http.StatusFound))
	defer site.Close()
	u := &upgrader{releases: site.URL, http: site.Client()}
	u.http.CheckRedirect = httpsOnly
	if _, err := u.latest(context.Background()); err == nil || !strings.Contains(err.Error(), "refusing a redirect") {
		t.Errorf("redirect to http: %v", err)
	}
	u.releases = plain.URL
	if err := u.upgrade(context.Background(), upgradeOptions{}); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Errorf("http releases: %v", err)
	}
}
