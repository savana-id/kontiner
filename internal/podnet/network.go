package podnet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Network is a worker's instance network: the subnet leases, the host
// wiring, the DNS server, and the NodePort proxy. The sync loop applies
// each plan from the master; the executor attaches every instance.
type Network struct {
	runner Runner
	hook   string // absolute path of the kontiner binary (runc hook)
	ipam   *IPAM
	dns    *DNS
	proxy  *Proxy
	log    io.Writer
	ctx    context.Context

	mu         sync.Mutex
	plan       Plan // last applied; zero until the first
	hostKey    string
	fwKey      string
	trackKey   string // tracking ruleset last loaded
	forwardKey string // forwarding ruleset last loaded
	badForward string // ruleset this kernel refused (auto mode)
	portMode   string // NodePortProxy, NodePortKernel, or NodePortAuto
	// What auto mode last found, and when: see kernelPortsLocked.
	proxyReason string
	checked     time.Time
	modeLogged  bool
	ipForward   func() bool
	readFile    func(string) ([]byte, error)
	local       map[string]member // instance ID -> its address and Box, on this worker
	gateway     netip.Addr
	stopDNS     context.CancelFunc
	listenDNS   func(addr string) (net.PacketConn, error)
}

// member is a local instance's place in the network.
type member struct {
	ip  netip.Addr
	box string
}

// Options wires a Network.
type Options struct {
	Dir        string // leases are kept in Dir/ipam.json
	HookBinary string // the kontiner binary runc runs as the network hook
	Runner     Runner // default ExecRunner
	Upstreams  []string
	Log        io.Writer
	// ListenDNS opens the DNS socket (default UDP); tests replace it.
	ListenDNS func(addr string) (net.PacketConn, error)
	// Dial is the NodePort proxy's dialer (default: marked TCP).
	Dial func(ctx context.Context, addr string) (net.Conn, error)
	// NodePortMode is NodePortProxy (default), NodePortKernel, or NodePortAuto.
	NodePortMode string
}

// New opens a worker's network. It runs until ctx ends.
func New(ctx context.Context, o Options) (*Network, error) {
	switch o.NodePortMode {
	case "":
		o.NodePortMode = NodePortProxy
	case NodePortProxy, NodePortKernel, NodePortAuto:
	default:
		return nil, fmt.Errorf("NodePort mode %q: want %s, %s, or %s", o.NodePortMode, NodePortAuto, NodePortKernel, NodePortProxy)
	}
	ipam, err := OpenIPAM(filepath.Join(o.Dir, "ipam.json"))
	if err != nil {
		return nil, err
	}
	if o.Runner == nil {
		o.Runner = ExecRunner{}
	}
	if o.Log == nil {
		o.Log = io.Discard
	}
	if o.ListenDNS == nil {
		o.ListenDNS = func(addr string) (net.PacketConn, error) { return net.ListenPacket("udp4", addr) }
	}
	n := &Network{runner: o.Runner, hook: o.HookBinary, ipam: ipam, dns: &DNS{Upstreams: o.Upstreams},
		proxy: &Proxy{Dial: o.Dial, Log: o.Log}, log: o.Log, ctx: ctx, listenDNS: o.ListenDNS, local: map[string]member{},
		portMode: o.NodePortMode, ipForward: ipForward, readFile: readHostFile}
	go func() {
		<-ctx.Done()
		n.proxy.Close()
	}()
	if n.portMode == NodePortAuto {
		go n.watchFirewall(firewallCheckEvery)
	}
	return n, nil
}

// Apply brings the worker in line with the master's plan: bridge and
// routes when they change, the firewall when Box membership changes, and
// names and NodePorts every time.
func (n *Network) Apply(ctx context.Context, p Plan) error {
	if err := p.Validate(); err != nil {
		return fmt.Errorf("network plan: %w", err)
	}
	subnet := netip.MustParsePrefix(p.Subnet)
	if err := n.ipam.SetSubnet(subnet); err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	// A worker that cannot be routed (yet) must not leave this one without
	// its firewall, DNS, and NodePorts: the host error is returned at the
	// end, and the wiring is tried again with the next plan.
	var hostErr error
	if key := p.hostKey(); key != n.hostKey {
		if hostErr = applyHost(ctx, n.runner, p); hostErr == nil {
			n.hostKey = key
			fmt.Fprintf(n.log, "network: subnet %s on %s, %d peer worker(s)\n", p.Subnet, Bridge, len(p.Peers))
		}
	}
	n.plan = p
	ports := append(append([]NodePort(nil), p.NodePorts...), p.HostPorts...)
	n.syncTrackingLocked(ctx, p, ports)
	if err := n.syncFirewallLocked(ctx); err != nil {
		return errors.Join(hostErr, err)
	}
	gw := Gateway(subnet)
	if gw != n.gateway || n.stopDNS == nil {
		if n.stopDNS != nil {
			n.stopDNS()
			n.stopDNS = nil
		}
		conn, err := n.listenDNS(netip.AddrPortFrom(gw, 53).String())
		if err != nil {
			return errors.Join(hostErr, fmt.Errorf("dns on %s: %w", gw, err))
		}
		dctx, cancel := context.WithCancel(n.ctx)
		n.stopDNS, n.gateway = cancel, gw
		go func() {
			if err := n.dns.Serve(dctx, conn); err != nil {
				fmt.Fprintf(n.log, "network: dns: %v\n", err)
			}
		}()
	}
	// The listeners first: they take what the kernel does not forward.
	proxyErr := n.proxy.Sync(ports)
	return errors.Join(hostErr, proxyErr, n.syncForwardLocked(ctx))
}

// boxes is the Box membership the firewall and DNS enforce: the master's
// view, plus this worker's own instances, which join their Box's set as
// soon as they get an address, before the master hears of them.
func (n *Network) boxesLocked() map[string][]string {
	out := map[string][]string{}
	for b, ips := range n.plan.Boxes {
		out[b] = append(out[b], ips...)
	}
	for _, m := range n.local {
		out[m.box] = append(out[m.box], m.ip.String())
	}
	return out
}

// syncFirewallLocked reloads the firewall if membership changed and gives
// the DNS server the current view. A no-op before the first plan.
func (n *Network) syncFirewallLocked(ctx context.Context) error {
	if n.plan.Subnet == "" {
		return nil
	}
	boxes := n.boxesLocked()
	f := Firewall{ClusterCIDR: n.plan.ClusterCIDR, Subnet: n.plan.Subnet, Boxes: boxes, Ingress: n.plan.Ingress, Shared: n.plan.Shared, KernelPorts: n.portMode != NodePortProxy}
	for _, peer := range n.plan.Peers {
		f.Peers = append(f.Peers, peer.Address)
	}
	if key := f.key(); key != n.fwKey {
		if err := applyFirewall(ctx, n.runner, f); err != nil {
			return err
		}
		n.fwKey = key
	}
	boxOf := map[netip.Addr]string{}
	for b, ips := range boxes {
		for _, ip := range ips {
			if a, err := netip.ParseAddr(ip); err == nil {
				boxOf[a] = b
			}
		}
	}
	n.dns.SetView(n.plan.Names, boxOf, n.plan.Shared)
	return nil
}

// NodePorts lists the ports this worker has open.
func (n *Network) NodePorts() []int { return n.proxy.Ports() }

// Attachment is how one instance joins the network.
type Attachment struct {
	IP       netip.Prefix // address with the subnet's length
	Gateway  netip.Addr
	HostVeth string
	// HookArgs is the runc createRuntime hook (argv, HookArgs[0] is the
	// binary) that wires the container's namespace.
	HookArgs []string
	// ResolvConf is a file to bind-mount at /etc/resolv.conf.
	ResolvConf string
}

// Attach leases an address for instance id of box, lets it reach (only)
// its Box's instances, and writes its resolv.conf in dir. Calling it again
// for the same id returns the same address.
func (n *Network) Attach(id, box, dir string) (Attachment, error) {
	if !labelRE.MatchString(box) {
		return Attachment{}, fmt.Errorf("instance %s: box %q is not a DNS label", id, box)
	}
	ip, subnet, err := n.ipam.Allocate(id)
	if err != nil {
		return Attachment{}, err
	}
	n.mu.Lock()
	n.local[id] = member{ip: ip, box: box}
	err = n.syncFirewallLocked(context.Background())
	if err != nil {
		delete(n.local, id)
	}
	n.mu.Unlock()
	if err != nil {
		_ = n.ipam.Release(id)
		return Attachment{}, err
	}
	gw := Gateway(subnet)
	a := Attachment{IP: netip.PrefixFrom(ip, subnet.Bits()), Gateway: gw, HostVeth: VethName(id),
		ResolvConf: filepath.Join(dir, "resolv.conf")}
	a.HookArgs = []string{n.hook, "worker", "net-attach", "--veth", a.HostVeth, "--ip", a.IP.String(), "--gateway", gw.String()}
	// Readable by the container's root, an unprivileged host UID.
	if err := os.WriteFile(a.ResolvConf, []byte(ResolvConf(gw)), 0o644); err != nil {
		_ = n.Detach(context.Background(), id)
		return Attachment{}, err
	}
	if err := os.Chmod(a.ResolvConf, 0o644); err != nil {
		_ = n.Detach(context.Background(), id)
		return Attachment{}, err
	}
	return a, nil
}

// Detach removes what is left of an instance's link, takes it out of its
// Box, and frees its address.
func (n *Network) Detach(ctx context.Context, id string) error {
	Detach(ctx, n.runner, VethName(id))
	n.mu.Lock()
	gone, had := n.local[id]
	delete(n.local, id)
	var err error
	if had {
		err = errors.Join(n.dropEndpointLocked(ctx, gone.ip), n.syncFirewallLocked(ctx))
	}
	n.mu.Unlock()
	if err != nil {
		return err
	}
	return n.ipam.Release(id)
}

// IP returns the address leased to instance id.
func (n *Network) IP(id string) (netip.Addr, bool) { return n.ipam.Lease(id) }

// VethName is the host end of an instance's veth pair: stable for the
// instance and within the 15-byte interface name limit.
func VethName(id string) string {
	sum := sha256.Sum256([]byte(id))
	return "kv" + hex.EncodeToString(sum[:5])
}
