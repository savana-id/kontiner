package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/version"
)

const defaultReleases = "https://github.com/savana-id/kontiner/releases"

// upgrader upgrades the Kontiner service installed on this host with the
// installer of the wanted release. The installer verifies and replaces the
// binary; the checks and the backup before it, and the wait after it, are
// here. Tests replace the fields.
type upgrader struct {
	configDir string // /etc/kontiner
	backupDir string
	releases  string
	installed string // version of this binary
	http      *http.Client
	// run executes a command with its output on out.
	run      func(ctx context.Context, out io.Writer, name string, args ...string) error
	in       io.Reader
	terminal bool
	stdout   io.Writer
	stderr   io.Writer
	wait     time.Duration // how long the node may take to report the new version
	poll     time.Duration
	now      func() time.Time
}

type upgradeOptions struct {
	version    string
	yes        bool
	noFirewall bool
}

func runUpgrade(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt upgrade", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: sudo kt upgrade [--version vX.Y.Z] [--yes] [--no-firewall]\n\n"+
			"Upgrades the master or worker installed on this host. Upgrade the master first,\n"+
			"then the workers one at a time. Every container on the host restarts.")
		fs.PrintDefaults()
	}
	var o upgradeOptions
	fs.StringVar(&o.version, "version", "", "release to install (default: the latest one on the master, the master's version on a worker)")
	fs.BoolVar(&o.yes, "yes", false, "do not ask before restarting the services")
	fs.BoolVar(&o.noFirewall, "no-firewall", false, "leave an active ufw unchanged, as when installing")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintln(stderr, "kt upgrade changes system services: run it with sudo")
		return 1
	}
	releases := os.Getenv("KONTINER_RELEASES_URL")
	if releases == "" {
		releases = defaultReleases
	}
	u := &upgrader{configDir: "/etc/kontiner", backupDir: "/var/backups/kontiner-master", releases: strings.TrimRight(releases, "/"),
		installed: version.Version, http: &http.Client{Timeout: time.Minute, CheckRedirect: httpsOnly},
		run: func(ctx context.Context, out io.Writer, name string, args ...string) error {
			c := exec.CommandContext(ctx, name, args...)
			c.Stdin, c.Stdout, c.Stderr = os.Stdin, out, stderr
			return c.Run()
		},
		in: os.Stdin, terminal: isTerminal(os.Stdin), stdout: stdout, stderr: stderr,
		wait: 2 * time.Minute, poll: time.Second, now: time.Now}
	// Interrupting the installer halfway is worse than letting it end, so
	// only the terminal's own signal reaches it.
	if err := u.upgrade(context.Background(), o); err != nil {
		fmt.Fprintln(stderr, "kt upgrade:", err)
		return 1
	}
	return 0
}

func httpsOnly(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("refusing a redirect to %s", req.URL.Redacted())
	}
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	return nil
}

func (u *upgrader) upgrade(ctx context.Context, o upgradeOptions) error {
	if !strings.HasPrefix(u.releases, "https://") {
		return errors.New("KONTINER_RELEASES_URL must be an https:// URL")
	}
	role, err := u.role(ctx)
	if err != nil {
		return err
	}
	var target version.V
	if role == "master" {
		target, err = u.masterTarget(ctx, o)
	} else {
		target, err = u.workerTarget(ctx, o)
	}
	if err != nil {
		return err
	}
	// After an upgrade that stopped halfway the binary is new but the node
	// has not reported it: install again.
	if got, err := u.reported(ctx, role); target.String() == u.installed && err == nil && got == u.installed {
		fmt.Fprintf(u.stdout, "This %s already runs %s.\n", role, u.installed)
		return nil
	}

	// Fetch the installer first: an unknown release must fail before
	// anything else happens.
	work, err := os.MkdirTemp("", "kt-upgrade-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	installer := filepath.Join(work, "install.sh")
	if err := u.download(ctx, u.installerURL(target.String()), installer); err != nil {
		return err
	}

	fmt.Fprintf(u.stdout, "Upgrade this %s from %s to %s.\n", role, u.installed, target)
	if role == "master" {
		fmt.Fprintln(u.stdout, "The state is backed up first. The API, and every container on this host (such as Traefik), restart.")
	} else {
		fmt.Fprintln(u.stdout, "Every container on this host restarts. Volumes are kept.")
	}
	if err := u.confirm(o.yes); err != nil {
		return err
	}
	if role == "master" {
		if err := u.backup(ctx, target); err != nil {
			return fmt.Errorf("backup failed, nothing was upgraded: %w", err)
		}
	}
	args := []string{installer, role, "--version", "v" + target.String()}
	if o.noFirewall {
		args = append(args, "--no-firewall")
	}
	// The master's closing text has a live token for new workers.
	out := &untilLine{w: u.stdout, prefix: "Kontiner master "}
	if err := u.run(ctx, out, "sh", args...); err != nil {
		return u.failed(role, target, fmt.Errorf("the installer failed: %w", err))
	}
	fmt.Fprintf(u.stdout, "Waiting for the node to report %s...\n", target)
	if err := u.waitReported(ctx, role, target.String()); err != nil {
		return u.failed(role, target, err)
	}
	fmt.Fprintf(u.stdout, "This %s now runs %s and reports to the master.\n", role, target)
	if role == "master" {
		fmt.Fprintln(u.stdout, "Next, on each worker, one at a time: sudo kt upgrade")
	} else {
		fmt.Fprintln(u.stdout, "Its containers are starting; check them with: kt get instances")
	}
	return nil
}

// role finds which Kontiner service this host runs.
func (u *upgrader) role(ctx context.Context) (string, error) {
	has := func(unit string) bool {
		return u.run(ctx, io.Discard, "systemctl", "is-enabled", "--quiet", unit) == nil ||
			u.run(ctx, io.Discard, "systemctl", "is-active", "--quiet", unit) == nil
	}
	m, w := has("kontiner-control-plane.target"), has("kontiner-worker.service")
	switch {
	case m && w:
		return "", errors.New("this host has both the master and a separate worker service; upgrade it with install.sh")
	case m:
		return "master", nil
	case w:
		return "worker", nil
	}
	return "", errors.New("no Kontiner service is installed here; to upgrade only the kt command, rerun install.sh")
}

// masterTarget is the release to install on the master. It must suit every
// worker: they are upgraded after it.
func (u *upgrader) masterTarget(ctx context.Context, o upgradeOptions) (version.V, error) {
	want := o.version
	if want == "" {
		var err error
		if want, err = u.latest(ctx); err != nil {
			return version.V{}, err
		}
	}
	target, err := version.Parse(want)
	if err != nil {
		return target, err
	}
	if cur, err := version.Parse(u.installed); err == nil && o.version == "" && target.Compare(cur) < 0 {
		return target, fmt.Errorf("the latest release %s is older than the installed %s; pass --version to go back", target, cur)
	}
	nodes, err := u.nodes(ctx)
	if err != nil {
		if o.yes {
			return target, fmt.Errorf("cannot check the workers' versions: %w", err)
		}
		fmt.Fprintf(u.stderr, "warning: cannot check the workers' versions: %v\n", err)
		return target, nil
	}
	for _, n := range nodes {
		if n.SystemWorker || n.Fenced || n.AgentVersion == "" {
			continue
		}
		if err := workerFits(target.String(), n.AgentVersion); err != nil {
			return target, fmt.Errorf("worker %s would be cut off: %w", n.Name, err)
		}
	}
	return target, nil
}

// workerFits is version.CheckSkew plus the installation rule that a worker
// is not newer than its master, patch versions included.
func workerFits(master, worker string) error {
	if err := version.CheckSkew(master, worker); err != nil {
		return err
	}
	m, _ := version.Parse(master)
	w, _ := version.Parse(worker)
	if w.Compare(m) > 0 {
		return fmt.Errorf("worker %s would be newer than master %s", w, m)
	}
	return nil
}

func (u *upgrader) workerTarget(ctx context.Context, o upgradeOptions) (version.V, error) {
	m, err := agent.ConnectMaster(u.workerDir())
	if err != nil {
		return version.V{}, err
	}
	l, err := m.Assignments(ctx)
	if err != nil {
		return version.V{}, fmt.Errorf("ask the master for its version: %w", err)
	}
	if l.MasterVersion == "" {
		return version.V{}, errors.New("the master is too old to tell its version; upgrade it first")
	}
	want := o.version
	if want == "" {
		want = l.MasterVersion
	}
	target, err := version.Parse(want)
	if err != nil {
		return target, err
	}
	if err := workerFits(l.MasterVersion, target.String()); err != nil {
		return target, fmt.Errorf("%w; upgrade the master first", err)
	}
	if cur, err := version.Parse(u.installed); err == nil && o.version == "" && target.Compare(cur) < 0 {
		return target, fmt.Errorf("the master runs %s, older than this worker's %s; upgrade the master first", target, cur)
	}
	return target, nil
}

func (u *upgrader) workerDir() string {
	return u.setting("worker.env", "KONTINER_WORKER_DATA_DIR", "/var/lib/kontiner")
}

// setting reads one value of a systemd EnvironmentFile, as install.sh does.
func (u *upgrader) setting(file, key, def string) string {
	raw, err := os.ReadFile(filepath.Join(u.configDir, file))
	if err != nil {
		return def
	}
	value := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == key {
			v = strings.TrimSpace(v)
			if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
				v = v[1 : len(v)-1]
			}
			value = v
		}
	}
	if value == "" {
		return def
	}
	return value
}

// nodes lists the cluster's nodes with the admin identity install.sh made.
func (u *upgrader) nodes(ctx context.Context) ([]cluster.Node, error) {
	opts, err := client.Options{ConfigPath: filepath.Join(u.configDir, "admin-context.json")}.Resolve()
	if err != nil {
		return nil, err
	}
	c, err := client.New(opts)
	if err != nil {
		return nil, err
	}
	var l struct{ Items []cluster.Node }
	err = c.Do(ctx, http.MethodGet, "/api/v1/nodes", nil, nil, &l)
	return l.Items, err
}

// backup writes the control-plane state next to the earlier backups, as the
// master's own user: the state is not root's.
func (u *upgrader) backup(ctx context.Context, target version.V) error {
	const user = "kontiner-master"
	if err := u.run(ctx, u.stdout, "install", "-d", "-m", "0700", "-o", user, "-g", user, u.backupDir); err != nil {
		return err
	}
	out := filepath.Join(u.backupDir, fmt.Sprintf("before-%s-%s.json", target, u.now().Format("20060102-150405")))
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"-u", user, "--", exe, "master", "backup",
		"--data-dir", u.setting("master.env", "KONTINER_MASTER_DATA_DIR", "/var/lib/kontiner-master"), "--out", out}
	args = append(args, etcdArgs(u.setting("master.env", "KONTINER_MASTER_EXTRA_ARGS", ""))...)
	return u.run(ctx, u.stdout, "runuser", args...)
}

// etcdArgs picks the external etcd flags out of the master's extra flags.
func etcdArgs(extra string) []string {
	var out []string
	f := strings.Fields(extra)
	for i := 0; i < len(f); i++ {
		if !strings.HasPrefix(strings.TrimLeft(f[i], "-"), "etcd-") || f[i][0] != '-' {
			continue
		}
		out = append(out, f[i])
		if !strings.Contains(f[i], "=") && i+1 < len(f) {
			i++
			out = append(out, f[i])
		}
	}
	return out
}

func (u *upgrader) confirm(yes bool) error {
	if yes {
		return nil
	}
	if !u.terminal {
		return errors.New("no terminal to confirm on: pass --yes")
	}
	fmt.Fprint(u.stdout, "Continue? [y/N] ")
	line, _ := bufio.NewReader(u.in).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	}
	return errors.New("cancelled, nothing was changed")
}

// waitReported waits until the master has heard from this node's new agent.
func (u *upgrader) waitReported(ctx context.Context, role, want string) error {
	ctx, cancel := context.WithTimeout(ctx, u.wait)
	defer cancel()
	for {
		got, err := u.reported(ctx, role)
		if err == nil && got == want {
			return nil
		}
		if err == nil {
			err = fmt.Errorf("the master last heard version %q from it", got)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s was installed, but the node did not report it within %s: %w", want, u.wait, err)
		case <-time.After(u.poll):
		}
	}
}

// reported is the agent version the master has recorded for this node.
func (u *upgrader) reported(ctx context.Context, role string) (string, error) {
	if role == "master" {
		nodes, err := u.nodes(ctx)
		if err != nil {
			return "", err
		}
		for _, n := range nodes {
			if n.SystemWorker {
				return n.AgentVersion, nil
			}
		}
		return "", errors.New("the master has no system worker")
	}
	m, err := agent.ConnectMaster(u.workerDir())
	if err != nil {
		return "", err
	}
	l, err := m.Assignments(ctx)
	return l.AgentVersion, err
}

// failed adds what to look at, and the way back to the earlier release.
func (u *upgrader) failed(role string, target version.V, err error) error {
	unit := "kontiner-worker"
	if role == "master" {
		unit = "kontiner-master -u kontiner-master-worker"
	}
	msg := "\nCheck the logs: sudo journalctl -u " + unit + " -n 50"
	if v, perr := version.Parse(u.installed); perr == nil && v.Suffix == "" && v != target {
		msg += fmt.Sprintf("\nGo back to %s: curl -fsSL %s | sudo sh -s -- %s --version v%s", v, u.installerURL(v.String()), role, v)
	}
	return fmt.Errorf("%w%s", err, msg)
}

func (u *upgrader) installerURL(v string) string {
	return u.releases + "/download/v" + v + "/install.sh"
}

func (u *upgrader) get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := u.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return resp, nil
}

// latest is the tag the releases page redirects "latest" to.
func (u *upgrader) latest(ctx context.Context) (string, error) {
	resp, err := u.get(ctx, u.releases+"/latest")
	if err != nil {
		return "", fmt.Errorf("find the latest release: %w", err)
	}
	resp.Body.Close()
	tag := path.Base(resp.Request.URL.Path)
	if _, err := version.Parse(tag); err != nil {
		return "", fmt.Errorf("find the latest release: %s led to %q, not a release", u.releases, tag)
	}
	return tag, nil
}

func (u *upgrader) download(ctx context.Context, url, file string) error {
	resp, err := u.get(ctx, url)
	if err != nil {
		return fmt.Errorf("download the installer: %w", err)
	}
	defer resp.Body.Close()
	const limit = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return fmt.Errorf("download the installer: %w", err)
	}
	if len(raw) > limit || !bytes.HasPrefix(raw, []byte("#!/bin/sh")) {
		return fmt.Errorf("%s is not an installer", url)
	}
	return os.WriteFile(file, raw, 0o600)
}

// untilLine passes on whole lines until one starts with prefix, and drops
// that line and the rest.
type untilLine struct {
	w      io.Writer
	prefix string
	buf    []byte
	done   bool
}

func (t *untilLine) Write(p []byte) (int, error) {
	if t.done {
		return len(p), nil
	}
	t.buf = append(t.buf, p...)
	for {
		i := bytes.IndexByte(t.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := t.buf[:i+1]
		if bytes.HasPrefix(line, []byte(t.prefix)) {
			t.done, t.buf = true, nil
			return len(p), nil
		}
		if _, err := t.w.Write(line); err != nil {
			return 0, err
		}
		t.buf = t.buf[i+1:]
	}
}
