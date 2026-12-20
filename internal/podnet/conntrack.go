package podnet

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// TrackingTable is the nftables table that shortens how long the kernel
// remembers finished NodePort connections.
const TrackingTable = "kontiner_ct"

// TrackingRuleset is the nftables table for the proxied ports. The proxy
// ends every connection itself, so each one takes two entries in the
// kernel's connection tracking table (client to proxy, proxy to instance),
// and the kernel keeps a finished one for up to two minutes. A few hundred
// new connections a second would fill the table, and the kernel then drops
// packets of every new connection on the host. Finished connections of
// the proxy are forgotten after seconds instead; open ones, and all other
// traffic, keep the host's timeouts. Connections the kernel forwards itself
// (ForwardRuleset) carry the mark and are treated the same.
//
// It is a table of its own because the firewall's tables are replaced
// whenever an instance comes or goes.
func TrackingRuleset(ports []int) string {
	ports = slices.Compact(slices.Sorted(slices.Values(ports)))
	var b strings.Builder
	fmt.Fprintf(&b, "table inet %[1]s\ndelete table inet %[1]s\n", TrackingTable)
	if len(ports) == 0 {
		return b.String()
	}
	list := strings.Trim(strings.ReplaceAll(fmt.Sprint(ports), " ", ", "), "[]")
	fmt.Fprintf(&b, `table inet %[1]s {
	ct timeout proxied4 {
		protocol tcp; l3proto ip;
		policy = { last_ack: 5, time_wait: 2, close: 2 };
	}
	ct timeout proxied6 {
		protocol tcp; l3proto ip6;
		policy = { last_ack: 5, time_wait: 2, close: 2 };
	}
	set ports {
		type inet_service
		elements = { %[2]s }
	}
	chain prerouting {
		type filter hook prerouting priority filter - 1; policy accept;
		ct state new fib daddr type local tcp dport @ports meta nfproto ipv4 ct timeout set "proxied4"
		ct state new fib daddr type local tcp dport @ports meta nfproto ipv6 ct timeout set "proxied6"
	}
	chain forward {
		type filter hook forward priority filter - 1; policy accept;
		ct state new meta l4proto tcp ct mark %[3]d ct timeout set "proxied4"
	}
	chain output {
		type filter hook output priority filter - 1; policy accept;
		ct state new meta l4proto tcp ct mark %[3]d ct timeout set "proxied4"
		ct state new meta l4proto tcp meta mark %[3]d ct timeout set "proxied4"
		ct state new fib daddr type local tcp dport @ports meta nfproto ipv4 ct timeout set "proxied4"
		ct state new fib daddr type local tcp dport @ports meta nfproto ipv6 ct timeout set "proxied6"
	}
}
`, TrackingTable, list, ProxyMark)
	return b.String()
}

// syncTrackingLocked loads the tracking table when the proxied ports
// change. It only tunes the host, so a kernel without support for it is
// logged, not an error: NodePorts work with the host's timeouts.
func (n *Network) syncTrackingLocked(ctx context.Context, nodePorts []NodePort) {
	ports := make([]int, 0, len(nodePorts))
	for _, np := range nodePorts {
		ports = append(ports, np.Port)
	}
	rules := TrackingRuleset(ports)
	if rules == n.trackKey {
		return
	}
	n.trackKey = rules
	if _, err := n.runner.Run(ctx, rules, "nft", "-f", "-"); err != nil {
		fmt.Fprintf(n.log, "network: finished NodePort connections keep the host's tracking timeouts: %v\n", err)
	}
}
