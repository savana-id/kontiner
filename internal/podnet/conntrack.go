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
// (ForwardRuleset) carry the mark and are treated the same. The mark stays on
// the worker that took the connection, so the worker running the instance
// recognizes it by its source: only a NodePort connection comes from another
// worker's own address.
//
// An unanswered connection is forgotten too (after two minutes by default):
// its entry holds the instance it was sent to, so when that instance's node
// is gone, a retry, or a new connection from the same client port, would
// still go there after the instance left the NodePort.
//
// It is a table of its own because the firewall's tables are replaced
// whenever an instance comes or goes.
func TrackingRuleset(ports []int, subnet string, peers []string) string {
	ports = slices.Compact(slices.Sorted(slices.Values(ports)))
	var b strings.Builder
	fmt.Fprintf(&b, "table inet %[1]s\ndelete table inet %[1]s\n", TrackingTable)
	if len(ports) == 0 {
		return b.String()
	}
	list := strings.Trim(strings.ReplaceAll(fmt.Sprint(ports), " ", ", "), "[]")
	fromPeers := ""
	if len(peers) > 0 {
		fromPeers = fmt.Sprintf("\t\tct state new ip saddr { %s } ip daddr %s meta l4proto tcp ct timeout set \"proxied4\"\n",
			strings.Join(slices.Compact(slices.Sorted(slices.Values(peers))), ", "), subnet)
	}
	fmt.Fprintf(&b, `table inet %[1]s {
	ct timeout proxied4 {
		protocol tcp; l3proto ip;
		policy = { syn_sent: 3, last_ack: 5, time_wait: 2, close: 2 };
	}
	ct timeout proxied6 {
		protocol tcp; l3proto ip6;
		policy = { syn_sent: 3, last_ack: 5, time_wait: 2, close: 2 };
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
%[4]s	}
	chain output {
		type filter hook output priority filter - 1; policy accept;
		ct state new meta l4proto tcp ct mark %[3]d ct timeout set "proxied4"
		ct state new meta l4proto tcp meta mark %[3]d ct timeout set "proxied4"
		ct state new fib daddr type local tcp dport @ports meta nfproto ipv4 ct timeout set "proxied4"
		ct state new fib daddr type local tcp dport @ports meta nfproto ipv6 ct timeout set "proxied6"
	}
}
`, TrackingTable, list, ProxyMark, fromPeers)
	return b.String()
}

// syncTrackingLocked loads the tracking table when the proxied ports
// or the other workers change. It only tunes the host, so a kernel without support for it is
// logged, not an error: NodePorts work with the host's timeouts.
func (n *Network) syncTrackingLocked(ctx context.Context, p Plan, nodePorts []NodePort) {
	ports := make([]int, 0, len(nodePorts))
	for _, np := range nodePorts {
		ports = append(ports, np.Port)
	}
	peers := make([]string, 0, len(p.Peers))
	for _, peer := range p.Peers {
		peers = append(peers, peer.Address)
	}
	rules := TrackingRuleset(ports, p.Subnet, peers)
	if rules == n.trackKey {
		return
	}
	n.trackKey = rules
	if _, err := n.runner.Run(ctx, rules, "nft", "-f", "-"); err != nil {
		fmt.Fprintf(n.log, "network: finished NodePort connections keep the host's tracking timeouts: %v\n", err)
	}
}
