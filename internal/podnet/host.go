package podnet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"slices"
	"sort"
	"strings"
)

// Bridge is the worker's instance bridge.
const Bridge = "kontiner0"

// ProxyMark is the packet mark of NodePort proxy connections: the firewall
// lets them (and only them) open connections from the host to instances.
const ProxyMark = 0x4b4e

// routeProto tags the routes to other workers' subnets, so stale ones can
// be found and removed without touching anyone else's routes.
const routeProto = "201"

// Tunnel is the kernel's IP-in-IP device (from the ipip module). A worker
// on this host's own network is reached directly; one behind a router is
// reached by wrapping instance packets in IP-in-IP to its address, since
// the routers between them know nothing of the instance range.
const Tunnel = "tunl0"

// TunnelMTU leaves room for the 20-byte outer header on a 1500-byte link.
const TunnelMTU = 1480

// Runner runs a host command (ip, nft, nsenter); stdin may be nil.
type Runner interface {
	Run(ctx context.Context, stdin string, name string, args ...string) ([]byte, error)
}

// ExecRunner runs commands on the host.
type ExecRunner struct{}

// Run runs name with args and returns its output; a failure includes stderr.
func (ExecRunner) Run(ctx context.Context, stdin string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// Firewall is what the kontiner tables enforce.
type Firewall struct {
	ClusterCIDR string
	Subnet      string              // this worker's
	Peers       []string            // other workers' addresses
	Boxes       map[string][]string // Box -> its instances' addresses, cluster-wide
	Ingress     *IngressAccess      // the ingress controller's way to the backends
	Shared      []SharedService     // Services other Boxes may reach
	KernelPorts bool                // the kernel forwards NodePorts to instances
}

// key identifies a firewall, so an unchanged one is not reloaded.
func (f Firewall) key() string { return Ruleset(f) }

// Ruleset is the nftables tables that isolate instances. Applying it
// replaces both tables in one transaction.
//
//   - an instance reaches only instances of its own Box: on this worker
//     (the bridge table filters frames between bridge ports) and on others
//     (the inet table filters routed packets);
//   - the ingress controller's instances reach the Ingress backends, on
//     their ports only (and the backends answer them);
//   - instances of the Boxes a Service is shared with reach its instances,
//     on its target port only (and those instances answer them);
//   - other workers reach this worker's instances (NodePort proxy hops),
//     directly or through the IP-in-IP tunnel, which accepts packets only
//     from them;
//   - instances reach other networks through masquerade;
//   - connections the kernel forwards from a NodePort reach instances, if
//     it does (KernelPorts);
//   - nothing else opens connections to instances: not this host (except
//     the marked NodePort proxy), not other networks.
func Ruleset(f Firewall) string {
	peers := append([]string(nil), f.Peers...)
	sort.Strings(peers)
	boxes := make([]string, 0, len(f.Boxes))
	for b, ips := range f.Boxes {
		if len(ips) > 0 {
			boxes = append(boxes, b)
		}
	}
	sort.Strings(boxes)
	var sets, sameBox strings.Builder
	for i, b := range boxes {
		ips := append([]string(nil), f.Boxes[b]...)
		sort.Strings(ips)
		ips = slices.Compact(ips)
		fmt.Fprintf(&sets, "\tset box%d {\n\t\ttype ipv4_addr\n\t\tcomment \"box %s\"\n\t\telements = { %s }\n\t}\n", i, b, strings.Join(ips, ", "))
		fmt.Fprintf(&sameBox, "\t\tip saddr @box%d ip daddr @box%d accept\n", i, i)
	}
	if in := f.Ingress; in != nil && len(in.Sources) > 0 && len(in.Backends) > 0 {
		src := slices.Compact(slices.Sorted(slices.Values(in.Sources)))
		var dst []string
		for _, ep := range in.Backends {
			if ap, err := netip.ParseAddrPort(ep); err == nil {
				dst = append(dst, fmt.Sprintf("%s . %d", ap.Addr(), ap.Port()))
			}
		}
		sort.Strings(dst)
		dst = slices.Compact(dst)
		if len(dst) > 0 {
			fmt.Fprintf(&sets, "\tset ingress_src {\n\t\ttype ipv4_addr\n\t\tcomment \"ingress controller\"\n\t\telements = { %s }\n\t}\n", strings.Join(src, ", "))
			fmt.Fprintf(&sets, "\tset ingress_dst {\n\t\ttype ipv4_addr . inet_service\n\t\tcomment \"ingress backends\"\n\t\telements = { %s }\n\t}\n", strings.Join(dst, ", "))
			sameBox.WriteString("\t\tip saddr @ingress_src ip daddr . tcp dport @ingress_dst accept\n")
			sameBox.WriteString("\t\tip saddr . tcp sport @ingress_dst ip daddr @ingress_src accept\n")
		}
	}
	open, pairs := sharedAccess(f)
	if len(open) > 0 {
		fmt.Fprintf(&sets, "\tset shared_open {\n\t\ttype ipv4_addr . inet_service\n\t\tcomment \"services shared with every box\"\n\t\telements = { %s }\n\t}\n", strings.Join(open, ", "))
		fmt.Fprintf(&sameBox, "\t\tip saddr %[1]s ip daddr . tcp dport @shared_open accept\n\t\tip saddr . tcp sport @shared_open ip daddr %[1]s accept\n", f.ClusterCIDR)
	}
	if len(pairs) > 0 {
		fmt.Fprintf(&sets, "\tset shared_pairs {\n\t\ttype ipv4_addr . ipv4_addr . inet_service\n\t\tcomment \"client . shared service\"\n\t\telements = { %s }\n\t}\n", strings.Join(pairs, ", "))
		sameBox.WriteString("\t\tip saddr . ip daddr . tcp dport @shared_pairs accept\n\t\tip daddr . ip saddr . tcp sport @shared_pairs accept\n")
	}
	elements := ""
	if len(peers) > 0 {
		elements = "\n\t\telements = { " + strings.Join(peers, ", ") + " }"
	}
	kernel := ""
	if f.KernelPorts {
		kernel = fmt.Sprintf("\t\tct mark %d ct status dnat ip daddr %s accept\n", ProxyMark, f.ClusterCIDR)
	}
	c := f.ClusterCIDR
	return fmt.Sprintf(`table inet kontiner
delete table inet kontiner
table inet kontiner {
	set peers {
		type ipv4_addr%[4]s
	}
%[5]s	chain input {
		type filter hook input priority filter; policy accept;
		meta l4proto 4 ip saddr != @peers drop # IP-in-IP (not "ipip": that name is protocol 94)
	}
	chain forward {
		type filter hook forward priority filter; policy accept;
		oifname "%[7]s" tcp flags syn tcp option maxseg size set rt mtu
		iifname "%[7]s" ip saddr != %[1]s drop
		ip daddr %[1]s ct state established,related accept
		ip saddr @peers ip daddr %[2]s accept
%[6]s%[8]s		ip daddr %[1]s drop
	}
	chain output {
		type filter hook output priority filter; policy accept;
		ip daddr %[1]s ct state established,related accept
		fib daddr type local accept
		meta mark %[3]d ip daddr %[1]s accept
%[8]s		ip daddr %[1]s drop
	}
	chain postrouting {
		type nat hook postrouting priority srcnat; policy accept;
		ip saddr %[1]s ip daddr != %[1]s masquerade
	}
}
table bridge kontiner
delete table bridge kontiner
table bridge kontiner {
%[5]s	chain forward {
		type filter hook forward priority filter; policy accept;
		ether type ip6 drop
%[6]s		ip saddr %[1]s ip daddr %[1]s drop
	}
}
`, c, f.Subnet, ProxyMark, elements, sets.String(), sameBox.String(), Tunnel, kernel)
}

// sharedAccess lists the firewall elements of the shared Services: open
// holds "IP . port" of Services shared with every Box, pairs holds
// "client . IP . port" for those shared with some Boxes, a client being
// any instance of an allowed Box (as f.Boxes knows them).
func sharedAccess(f Firewall) (open, pairs []string) {
	for _, sh := range f.Shared {
		if sh.Port < 1 || sh.Port > 65535 {
			continue
		}
		var dst []string
		for _, ip := range sh.Addresses {
			if a, err := netip.ParseAddr(ip); err == nil && a.Is4() {
				dst = append(dst, fmt.Sprintf("%s . %d", a, sh.Port))
			}
		}
		if slices.Contains(sh.Clients, AllBoxes) {
			open = append(open, dst...)
			continue
		}
		for _, c := range sh.Clients {
			if c == sh.Box {
				continue // its own Box is already allowed in
			}
			for _, ip := range f.Boxes[c] {
				if a, err := netip.ParseAddr(ip); err == nil && a.Is4() {
					for _, d := range dst {
						pairs = append(pairs, a.String()+" . "+d)
					}
				}
			}
		}
	}
	sort.Strings(open)
	sort.Strings(pairs)
	return slices.Compact(open), slices.Compact(pairs)
}

// applyHost brings the bridge and routes in line with p.
func applyHost(ctx context.Context, r Runner, p Plan) error {
	subnet := netip.MustParsePrefix(p.Subnet)
	gw := netip.PrefixFrom(Gateway(subnet), subnet.Bits())
	if _, err := r.Run(ctx, "", "ip", "link", "show", Bridge); err != nil {
		if _, err := r.Run(ctx, "", "ip", "link", "add", Bridge, "type", "bridge"); err != nil {
			return err
		}
	}
	if _, err := r.Run(ctx, "", "ip", "addr", "replace", gw.String(), "dev", Bridge); err != nil {
		return err
	}
	if _, err := r.Run(ctx, "", "ip", "link", "set", Bridge, "up"); err != nil {
		return err
	}
	want := map[string]string{}
	for _, peer := range p.Peers {
		want[peer.Subnet] = peer.Address
	}
	routeErr := syncRoutes(ctx, r, want)
	return errors.Join(routeErr, allowThroughDocker(ctx, r, p.ClusterCIDR))
}

// applyFirewall loads f, replacing the kontiner tables.
func applyFirewall(ctx context.Context, r Runner, f Firewall) error {
	if _, err := r.Run(ctx, Ruleset(f), "nft", "-f", "-"); err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	return nil
}

// allowThroughDocker lets instance traffic through Docker's iptables
// FORWARD chain (policy DROP) on hosts that run Docker, using the
// DOCKER-USER chain Docker leaves for this. Every base chain must accept a
// packet, so the kontiner table still decides what reaches instances.
func allowThroughDocker(ctx context.Context, r Runner, clusterCIDR string) error {
	if _, err := r.Run(ctx, "", "iptables", "-n", "-L", "DOCKER-USER"); err != nil {
		return nil // no Docker (or no iptables): nothing to do
	}
	for _, rule := range [][]string{{"-s", clusterCIDR, "-j", "ACCEPT"}, {"-d", clusterCIDR, "-j", "ACCEPT"}} {
		if _, err := r.Run(ctx, "", "iptables", append([]string{"-C", "DOCKER-USER"}, rule...)...); err == nil {
			continue
		}
		if _, err := r.Run(ctx, "", "iptables", append([]string{"-I", "DOCKER-USER"}, rule...)...); err != nil {
			return fmt.Errorf("allow instance traffic through Docker's FORWARD chain: %w", err)
		}
	}
	return nil
}

// route is how a peer worker's subnet is reached: via its address, on
// the local network or (tunnel) through the IP-in-IP device.
type route struct {
	via    string
	tunnel bool
}

// syncRoutes routes each peer subnet via its worker and removes the routes
// this agent added for subnets no longer in the plan. A worker on a
// directly connected network gets a plain route; one behind a router gets
// a route through the tunnel. A peer that cannot be routed does not keep
// the others from being routed: every failure is returned together.
func syncRoutes(ctx context.Context, r Runner, peers map[string]string) error {
	var errs []error
	want := map[string]route{}
	tunnel := false
	for subnet, addr := range peers {
		onLink, err := directlyConnected(ctx, r, addr)
		if err != nil {
			errs = append(errs, fmt.Errorf("route to worker %s: %w", addr, err))
			continue
		}
		want[subnet] = route{via: addr, tunnel: !onLink}
		tunnel = tunnel || !onLink
	}
	if tunnel {
		if err := ensureTunnel(ctx, r); err != nil {
			// Without the device no tunnel route can be added.
			errs = append(errs, err)
			for s, rt := range want {
				if rt.tunnel {
					delete(want, s)
				}
			}
		}
	}
	out, err := r.Run(ctx, "", "ip", "-j", "route", "show", "proto", routeProto)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	var have []struct {
		Dst     string `json:"dst"`
		Gateway string `json:"gateway"`
		Dev     string `json:"dev"`
	}
	if len(strings.TrimSpace(string(out))) > 0 {
		if err := json.Unmarshal(out, &have); err != nil {
			return errors.Join(append(errs, fmt.Errorf("read routes: %w", err))...)
		}
	}
	for _, rt := range have {
		w, ok := want[rt.Dst]
		if ok && w.via == rt.Gateway && w.tunnel == (rt.Dev == Tunnel) {
			continue
		}
		if _, err := r.Run(ctx, "", "ip", "route", "del", rt.Dst, "proto", routeProto); err != nil {
			errs = append(errs, err)
		}
	}
	subnets := make([]string, 0, len(want))
	for s := range want {
		subnets = append(subnets, s)
	}
	sort.Strings(subnets)
	for _, s := range subnets {
		args := []string{"route", "replace", s, "via", want[s].via}
		if want[s].tunnel {
			args = append(args, "dev", Tunnel, "onlink")
		}
		if _, err := r.Run(ctx, "", "ip", append(args, "proto", routeProto)...); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// directlyConnected reports whether addr is on one of this host's networks
// (the kernel's route to it has no gateway).
func directlyConnected(ctx context.Context, r Runner, addr string) (bool, error) {
	out, err := r.Run(ctx, "", "ip", "-j", "route", "get", addr)
	if err != nil {
		return false, err
	}
	var rts []struct {
		Gateway string `json:"gateway"`
		Dev     string `json:"dev"`
	}
	if err := json.Unmarshal(out, &rts); err != nil || len(rts) == 0 {
		return false, fmt.Errorf("no route to %s", addr)
	}
	return rts[0].Gateway == "", nil
}

// ensureTunnel brings up the IP-in-IP device, loading the ipip module the
// first time.
func ensureTunnel(ctx context.Context, r Runner) error {
	if _, err := r.Run(ctx, "", "ip", "link", "show", Tunnel); err != nil {
		if _, merr := r.Run(ctx, "", "modprobe", "ipip"); merr != nil {
			return fmt.Errorf("IP-in-IP tunnel to workers on other networks: %w", merr)
		}
	}
	if _, err := r.Run(ctx, "", "ip", "link", "set", Tunnel, "mtu", fmt.Sprint(TunnelMTU), "up"); err != nil {
		return fmt.Errorf("IP-in-IP tunnel to workers on other networks: %w", err)
	}
	return nil
}

// hardwareAddr is the MAC address of the instance at ip. It follows from
// the address because addresses are reused: with a random one, the host and
// the other instances would keep sending to the MAC of the instance that had
// the address before, for seconds, until they ask again.
func hardwareAddr(ip netip.Addr) string {
	a := ip.As4()
	return fmt.Sprintf("0a:58:%02x:%02x:%02x:%02x", a[0], a[1], a[2], a[3])
}

// Attach is run by the runc createRuntime hook, in the host's namespaces,
// once the container's network namespace exists and before its process
// starts: it links the namespace of pid to the bridge with a veth pair and
// gives it ip, with the bridge as default route. On failure it removes
// what it created, so the container fails to start and nothing leaks.
func Attach(ctx context.Context, r Runner, pid int, hostVeth string, ip netip.Prefix, gateway netip.Addr) (err error) {
	peer := "kp" + strings.TrimPrefix(hostVeth, "kv")
	ns := fmt.Sprintf("--net=/proc/%d/ns/net", pid)
	steps := [][]string{
		{"ip", "link", "add", hostVeth, "type", "veth", "peer", "name", peer, "address", hardwareAddr(ip.Addr())},
		{"ip", "link", "set", hostVeth, "master", Bridge, "up"},
		{"ip", "link", "set", peer, "netns", fmt.Sprint(pid)},
		{"nsenter", ns, "ip", "link", "set", peer, "name", "eth0"},
		{"nsenter", ns, "ip", "addr", "add", ip.String(), "dev", "eth0"},
		{"nsenter", ns, "ip", "link", "set", "eth0", "up"},
		{"nsenter", ns, "ip", "link", "set", "lo", "up"},
		{"nsenter", ns, "ip", "route", "add", "default", "via", gateway.String()},
	}
	defer func() {
		if err != nil {
			// The host end goes with its peer, wherever the peer is.
			_, _ = r.Run(context.Background(), "", "ip", "link", "del", hostVeth)
		}
	}()
	for _, s := range steps {
		if _, err := r.Run(ctx, "", s[0], s[1:]...); err != nil {
			return err
		}
	}
	return nil
}

// Detach removes an instance's host veth if it is still there (the
// container's exit normally removes the pair with its namespace).
func Detach(ctx context.Context, r Runner, hostVeth string) {
	if _, err := r.Run(ctx, "", "ip", "link", "show", hostVeth); err == nil {
		_, _ = r.Run(ctx, "", "ip", "link", "del", hostVeth)
	}
}
