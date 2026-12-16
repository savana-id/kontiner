package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/podnet"
	"github.com/savana-id/kontiner/internal/quantity"
	"github.com/savana-id/kontiner/internal/version"
	"github.com/savana-id/kontiner/internal/worker"
)

type labelFlag map[string]string

func (l labelFlag) String() string { return fmt.Sprint(map[string]string(l)) }
func (l labelFlag) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || k == "" {
		return fmt.Errorf("label %q is not key=value", v)
	}
	l[k] = val
	return nil
}

func runNodeJoin(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt node join", flag.ContinueOnError)
	fs.SetOutput(stderr)
	server := fs.String("server", "", "master API URL, https://host:port (required)")
	token := fs.String("token", "", "enrollment token from `kt node token create` (required; or env KONTINER_JOIN_TOKEN)")
	name := fs.String("name", "", "node name (default: hostname)")
	caFile := fs.String("ca-file", "", "cluster CA certificate (PEM), copied from the master")
	caSHA := fs.String("ca-sha256", "", "cluster CA fingerprint printed by `kt node token create`")
	dataDir := fs.String("data-dir", "/var/lib/kontiner", "worker data directory")
	cpu := fs.String("cpu", "", "allocatable CPU, e.g. 4 or 3500m (default: all CPUs)")
	mem := fs.String("memory", "", "allocatable memory, e.g. 7Gi (default: MemTotal minus 512Mi for the host)")
	labels := labelFlag{}
	fs.Var(labels, "label", "node label key=value (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *token == "" {
		*token = os.Getenv("KONTINER_JOIN_TOKEN")
	}
	if *server == "" || *token == "" {
		fmt.Fprintln(stderr, "node join: --server and --token are required")
		return 2
	}
	if *name == "" {
		h, err := os.Hostname()
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		*name = strings.ToLower(h) // host names are case-insensitive; node names are lowercase
	}
	o := agent.JoinOptions{Server: *server, Token: *token, NodeName: *name, Labels: labels, CAFinger: *caSHA,
		Arch: goruntime.GOARCH, Version: version.Version, DataDir: *dataDir}
	if *caFile != "" {
		b, err := os.ReadFile(*caFile)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		o.CAPEM = b
	}
	var err error
	if o.Allocatable, err = allocatable(*cpu, *mem); err != nil {
		fmt.Fprintln(stderr, "node join:", err)
		return 2
	}
	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := agent.Join(ctx, o); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "joined %s as node %q (cpu %dm, memory %d bytes)\nstart the agent: kt worker run --data-dir %s\n",
		*server, *name, o.Allocatable.CPUMillis, o.Allocatable.MemBytes, *dataDir)
	return 0
}

// allocatable returns what the node offers: the flags, or all CPUs and
// MemTotal less a host reserve.
func allocatable(cpu, mem string) (cluster.Resources, error) {
	var r cluster.Resources
	var err error
	if cpu != "" {
		if r.CPUMillis, err = quantity.ParseCPUMillis(cpu); err != nil {
			return r, err
		}
	} else {
		r.CPUMillis = int64(goruntime.NumCPU()) * 1000
	}
	if mem != "" {
		if r.MemBytes, err = quantity.ParseMemoryBytes(mem); err != nil {
			return r, err
		}
	} else {
		total, err := memTotal()
		if err != nil {
			return r, fmt.Errorf("detect memory (or pass --memory): %w", err)
		}
		r.MemBytes = max(total-512<<20, 0)
	}
	if r.CPUMillis <= 0 || r.MemBytes <= 0 {
		return r, errors.New("allocatable CPU and memory must be positive")
	}
	return r, nil
}

func memTotal() (int64, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var kb int64
		if n, _ := fmt.Sscanf(sc.Text(), "MemTotal: %d kB", &kb); n == 1 {
			return kb << 10, nil
		}
	}
	return 0, errors.New("MemTotal not found in /proc/meminfo")
}

// runConnected runs the sync loop of a joined worker until ctx ends.
func runConnected(ctx context.Context, m *agent.Master, dataDir, advertise string, interval time.Duration, ex agent.Executor, moves *agent.MoveCleanup, pn *podnet.Network, stdout io.Writer) error {
	if advertise == "" {
		advertise = outboundIP(m.Server)
		if m.Node == cluster.SystemWorkerName && net.ParseIP(advertise).IsLoopback() {
			// Probe the default route without sending packets. Other workers
			// cannot route to this worker through its loopback API address.
			if address := outboundIP("https://192.0.2.1"); address != "" {
				advertise = address
			}
		}
	}
	fmt.Fprintf(stdout, "worker connected mode: node %s, master %s, address %s\n", m.Node, m.Server, advertise)
	s := &agent.Syncer{API: m, Exec: ex, Version: version.Version, Address: advertise, Log: stdout, Interval: interval,
		Disk: func() (int64, bool) { return freeDisk(dataDir), false }}
	if cpu, ok := ex.(agent.CPUSource); ok {
		s.CPU = cpu
	}
	if pn != nil {
		s.Net = pn
		s.Ingress = agent.NewIngressAcker(m)
	}
	if moves != nil {
		moves.Node = m.Node
		s.Moves = moves
		if moves.Store != nil {
			s.Volumes = &agent.LocalVolumes{Store: *moves.Store, Node: m.Node}
		}
	}
	instances := worker.NewLayout(dataDir).Instances
	runcExec := agent.RuncExec{Roots: []string{filepath.Join(dataDir, "runc"), filepath.Join(dataDir, bootstrapDir, "runc")}}
	logs := &agent.LogServer{API: m, Dir: instances, Log: stdout,
		Exec: runcExec.Exec, Session: runcExec.Session}
	go logs.Run(ctx)
	s.Ship = &agent.LogShipper{Dir: instances, Node: m.Node, Log: stdout}
	go s.Ship.Run(ctx)
	return s.Run(ctx)
}

// outboundIP is the local address used to reach the master: what other
// nodes and the ingress most likely reach this node on.
func outboundIP(server string) string {
	u, err := url.Parse(server)
	if err != nil {
		return ""
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	c, err := net.Dial("udp", host)
	if err != nil {
		return ""
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

func freeDisk(dir string) int64 {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0
	}
	return int64(st.Bavail) * st.Bsize
}
