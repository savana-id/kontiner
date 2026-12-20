package podnet

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
)

// How a worker forwards NodePort connections.
const (
	// NodePortProxy passes them through the agent, which tries the next
	// instance when one does not answer.
	NodePortProxy = "proxy"
	// NodePortKernel has the kernel send them straight to an instance:
	// faster, but a connection to an instance that just died fails, and
	// the host firewall sees them as forwarded, not incoming, traffic.
	NodePortKernel = "kernel"
	// NodePortAuto is the kernel, or the proxy where the host's firewall
	// filters incoming connections.
	NodePortAuto = "auto"
)

// ForwardTable is the nftables table of the kernel NodePorts.
const ForwardTable = "kontiner_nat"

// ForwardRuleset is the nftables table that sends new connections to each
// NodePort to its endpoints in turn. What it leaves out reaches the
// proxy's listener on the same port: loopback (the kernel does not route
// it to instances), IPv6, ports that need a PROXY protocol header, and
// ports without a ready endpoint. Without ports it removes the table.
//
// Instances see the worker as the client, as with the proxy; an endpoint
// on another worker could not answer the client otherwise.
func ForwardRuleset(nodePorts []NodePort) string {
	var chains strings.Builder
	var jumps []string
	for _, np := range nodePorts {
		var to []string
		for _, ep := range slices.Compact(slices.Sorted(slices.Values(np.Endpoints))) {
			if ap, err := netip.ParseAddrPort(ep); err == nil && ap.Addr().Is4() {
				to = append(to, fmt.Sprintf("%d : %s . %d", len(to), ap.Addr(), ap.Port()))
			}
		}
		if np.ProxyProtocol || len(to) == 0 {
			continue
		}
		jumps = append(jumps, fmt.Sprintf("%d : jump port%d", np.Port, np.Port))
		fmt.Fprintf(&chains, "\tchain port%d {\n\t\tcomment \"%s/%s\"\n\t\tmeta l4proto tcp ct mark set %d dnat ip to numgen inc mod %d map { %s }\n\t}\n",
			np.Port, np.Box, np.Service, ProxyMark, len(to), strings.Join(to, ", "))
	}
	head := fmt.Sprintf("table inet %[1]s\ndelete table inet %[1]s\n", ForwardTable)
	if len(jumps) == 0 {
		return head
	}
	slices.Sort(jumps)
	return head + fmt.Sprintf(`table inet %[1]s {
%[2]s	chain nodeports {
		tcp dport vmap { %[3]s }
	}
	chain prerouting {
		type nat hook prerouting priority dstnat; policy accept;
		meta nfproto ipv4 fib daddr type local jump nodeports
	}
	chain output {
		type nat hook output priority -100; policy accept;
		meta nfproto ipv4 ip daddr != 127.0.0.0/8 fib daddr type local jump nodeports
	}
	chain postrouting {
		type nat hook postrouting priority srcnat - 1; policy accept;
		ct mark %[4]d masquerade
	}
}
`, ForwardTable, chains.String(), strings.Join(jumps, ", "), ProxyMark)
}

// syncForwardLocked loads the kernel NodePorts when they or their
// endpoints change. With the proxy it removes what is left of them. In auto
// mode a kernel that refuses them is no error: the proxy takes over.
func (n *Network) syncForwardLocked(ctx context.Context) error {
	var ports []NodePort
	if n.kernelPortsLocked(ctx) {
		ports = n.plan.NodePorts
	}
	rules := ForwardRuleset(ports)
	if rules == n.badForward {
		rules = ForwardRuleset(nil)
	}
	if rules == n.forwardKey {
		return nil
	}
	if len(ports) > 0 && !n.ipForward() {
		return fmt.Errorf("kernel NodePorts: net.ipv4.ip_forward is off; connections go through the proxy until it is 1")
	}
	if _, err := n.runner.Run(ctx, rules, "nft", "-f", "-"); err != nil {
		if n.portMode != NodePortAuto || len(ports) == 0 {
			return fmt.Errorf("kernel NodePorts: %w", err)
		}
		fmt.Fprintf(n.log, "network: the kernel refused to forward NodePorts, the proxy takes them: %v\n", err)
		n.badForward, rules = rules, ForwardRuleset(nil)
		if _, err := n.runner.Run(ctx, rules, "nft", "-f", "-"); err != nil {
			return fmt.Errorf("remove kernel NodePorts: %w", err)
		}
	}
	n.forwardKey = rules
	return nil
}

// dropEndpointLocked stops sending NodePort connections to a local
// instance that is gone, before the master's next plan says so.
func (n *Network) dropEndpointLocked(ctx context.Context, ip netip.Addr) error {
	ports := slices.Clone(n.plan.NodePorts)
	for i := range ports {
		ports[i].Endpoints = slices.DeleteFunc(slices.Clone(ports[i].Endpoints), func(ep string) bool {
			ap, err := netip.ParseAddrPort(ep)
			return err == nil && ap.Addr() == ip
		})
	}
	n.plan.NodePorts = ports
	return n.syncForwardLocked(ctx)
}

// ipForward reports whether the host routes packets between interfaces.
func ipForward() bool {
	b, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward")
	return err != nil || strings.TrimSpace(string(b)) == "1"
}
