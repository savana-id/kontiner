# Network internals: the Linux commands underneath

[Networking and Services](networking.md) explains what the instance network does. This page shows how it is built: the kernel objects the worker agent creates (a bridge, veth pairs, network namespaces, routes, an IP-in-IP tunnel, nftables tables) and the `ip`, `nsenter`, and `nft` commands that create and inspect them.

The agent runs these commands itself. You never need to run the commands that change anything; the inspection commands are safe on a live worker. Run them as root.

## The example cluster

Two nodes on different subnets, joined through a router:

| Node | Host address | Instance subnet | Bridge gateway | Runs |
| --- | --- | --- | --- | --- |
| `master-worker-node` | `192.168.1.10` | `10.88.0.0/24` | `10.88.0.1` | Traefik `10.88.0.3`, monitoring |
| `worker-1` | `192.168.2.20` | `10.88.1.0/24` | `10.88.1.1` | Box `shop`: web `10.88.1.5`, postgres `10.88.1.12`; Box `blog`: web `10.88.1.7` |

```
 master-worker-node (192.168.1.10)                     worker-1 (192.168.2.20)
 ┌──────────────────────────────────┐                  ┌──────────────────────────────────────────┐
 │ netns traefik      netns grafana │                  │ netns shop-web  netns shop-pg  netns blog │
 │ eth0 10.88.0.3     eth0 10.88.0.5│                  │ eth0 .1.5       eth0 .1.12     eth0 .1.7  │
 │     │ veth             │ veth    │                  │     │ veth          │ veth         │ veth  │
 │ ┌───┴──────────────────┴───────┐ │                  │ ┌───┴───────────────┴──────────────┴────┐ │
 │ │ kontiner0  10.88.0.1/24      │ │                  │ │ kontiner0  10.88.1.1/24               │ │
 │ └──────────────┬───────────────┘ │                  │ └──────────────┬────────────────────────┘ │
 │   route 10.88.1.0/24 via         │   IP-in-IP       │   route 10.88.0.0/24 via                  │
 │   192.168.2.20 dev tunl0  ───────┼── protocol 4 ────┼── 192.168.1.10 dev tunl0                  │
 │ eth0 192.168.1.10                │  (via router)    │ eth0 192.168.2.20                         │
 └──────────────────────────────────┘                  └──────────────────────────────────────────┘
```

Each layer is described below in the order the agent builds it.

One worker: every instance has its own network namespace, joined to the host's bridge by a veth pair. The firewall lets instances of the same Box talk and blocks the rest.

![One worker: two instances, shop-web (10.88.1.5) of Box shop and blog-web (10.88.1.7) of Box blog, each in its own network namespace with eth0. Each eth0 is one end of a veth pair whose host end (kv…) is a port of the bridge kontiner0 (10.88.1.1/24). The bridge is routed to the host's eth0 (192.168.2.20). The agent serves DNS on 10.88.1.1:53; the nftables table bridge kontiner accepts shop to shop and drops shop to blog.](images/network-node.svg)

Two workers: a packet from `shop-web` to `shop-cache` on the other node leaves through `kontiner0`, is routed into `tunl0`, wrapped in IP-in-IP, and sent from `eth0` across the network.

![Two workers, master-worker-node (192.168.1.10, subnet 10.88.0.0/24) and worker-1 (192.168.2.20, subnet 10.88.1.0/24). On each, the instance's eth0 connects through a veth to kontiner0, then tunl0 (IP-in-IP, MTU 1480), then the host's eth0 and the network. Each node routes the other's subnet via the other's address on tunl0 with proto 201. shop-web on worker-1 and shop-cache on master-worker-node, both in Box shop, reach each other this way.](images/network-two-nodes.svg)

## 1. Address plan

The master splits the cluster range `10.88.0.0/16` into one `/24` per worker and sends each agent a *network plan*: its subnet, the other workers (their subnets and addresses), and the addresses of every Box's instances. The first address of the subnet is the bridge gateway; instances get the next free ones, up to 253 per worker. Leases survive agent restarts in `<data-dir>/net/ipam.json` (`/var/lib/kontiner/net/ipam.json` with the default data directory).

```sh
cat /var/lib/kontiner/net/ipam.json     # instance ID -> address on this worker
kt get inst                             # the same addresses, cluster-wide (IP column)
```

## 2. The bridge `kontiner0`

Every worker has one Linux bridge, the L2 switch all its instances plug into. The host's address on it is the instances' default gateway. The agent runs:

```sh
ip link add kontiner0 type bridge          # only if it does not exist
ip addr replace 10.88.1.1/24 dev kontiner0
ip link set kontiner0 up
```

The `/24` on the bridge gives the host a connected route to its own instances:

```console
# ip -4 addr show kontiner0
6220: kontiner0: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 qdisc noqueue state UP group default qlen 1000
    inet 10.88.1.1/24 scope global kontiner0
# ip route show dev kontiner0
10.88.1.0/24 proto kernel scope link src 10.88.1.1
```

Inspect it:

```sh
ip -d link show kontiner0                  # bridge details (STP off, ageing time, ...)
bridge link | grep 'master kontiner0'      # the ports: one veth per running instance
bridge fdb show br kontiner0               # MAC addresses learned on each port
```

## 3. One instance: network namespace and veth pair

runc creates a new **network namespace** for every container. A fresh namespace has only a loopback device, which is down. Before the application starts, runc runs the `createRuntime` hook `kt worker net-attach`, in the host's namespaces, with the container's state (including the PID of its init process) on stdin. The hook links that namespace to the bridge with a **veth pair**, a virtual cable whose two ends can live in different namespaces.

For instance `shop-web-f643bdb4` with init PID `1425866` and address `10.88.1.5`, the hook runs:

```sh
# 1. Create the cable. The instance end gets a MAC derived from its IP.
ip link add kv2271f7d77f type veth peer name kp2271f7d77f address 0a:58:0a:58:01:05
# 2. Plug the host end into the bridge.
ip link set kv2271f7d77f master kontiner0 up
# 3. Move the other end into the container's namespace.
ip link set kp2271f7d77f netns 1425866
# 4. Configure it from inside that namespace.
nsenter --net=/proc/1425866/ns/net ip link set kp2271f7d77f name eth0
nsenter --net=/proc/1425866/ns/net ip addr add 10.88.1.5/24 dev eth0
nsenter --net=/proc/1425866/ns/net ip link set eth0 up
nsenter --net=/proc/1425866/ns/net ip link set lo up
nsenter --net=/proc/1425866/ns/net ip route add default via 10.88.1.1
```

If a step fails, the hook deletes the host end (which removes the pair), runc aborts the container, and nothing leaks.

- **Names.** The host end is `kv` plus the first 10 hex digits of the SHA-256 of the instance ID: `printf %s shop-web-f643bdb4 | sha256sum | cut -c1-10`. This fits Linux's 15-character limit for interface names and is the same every time for the same instance.
- **MAC address.** `0a:58` followed by the four bytes of the IP (`10.88.1.5` → `0a:58:0a:58:01:05`). Addresses are reused when instances are replaced. With a random MAC, the gateway and the other instances would keep sending to the old MAC for seconds, until their ARP entries expired.
- **Cleanup.** When the container exits, its namespace is destroyed, which deletes `eth0` and with it the host end. If the host end is still there, the agent removes it (`ip link del kv…`).

Look inside a running instance. runc's namespaces are not registered under `/run/netns`, so `ip netns` does not list them; use `nsenter` with the container's PID:

```sh
# The PID of the instance's init process:
runc --root /var/lib/kontiner/runc state shop-web-f643bdb4 | grep '"pid"'

nsenter -t 1425866 -n ip addr        # eth0 10.88.1.5/24 and lo
nsenter -t 1425866 -n ip route       # default via 10.88.1.1
nsenter -t 1425866 -n ip neigh       # ARP entries: the gateway and peers it talked to
nsenter -t 1425866 -n ss -tnp        # the instance's TCP connections
```

```console
# nsenter -t 1425866 -n ip route
default via 10.88.1.1 dev eth0
10.88.1.0/24 dev eth0 proto kernel scope link src 10.88.1.5
```

To find which host interface is an instance's other end, read the peer index from `eth0@ifN` inside the namespace, then look that index up on the host:

```console
# nsenter -t 1425866 -n ip -o link show eth0
8520: eth0@if8521: <BROADCAST,MULTICAST,UP,LOWER_UP> ...
# ip -o link | grep '^8521:'
8521: kv2271f7d77f@if8520: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 ... master kontiner0 state UP
```

To list every network namespace on the host with one process in it:

```sh
lsns -t net
```

## 4. DNS on the gateway

The agent serves DNS itself, on UDP port 53 of the bridge gateway, and writes the instance's `/etc/resolv.conf`:

```console
# cat /proc/1425866/root/etc/resolv.conf
nameserver 10.88.1.1
search kontiner.internal
options ndots:1
# ss -lunp | grep ':53 '
UNCONN 0  0   10.88.1.1:53   0.0.0.0:*   users:(("kt",pid=1425150,fd=9))
```

It identifies the asking Box by the source address of the query, answers names of that Box's workloads, and forwards other names to the resolvers in the host's `/etc/resolv.conf`. Test it from inside an instance:

```sh
nsenter -t 1425866 -n dig @10.88.1.1 postgres.shop.kontiner.internal +short
```

`dig` runs from the host's filesystem but in the instance's network namespace, so the query really comes from `10.88.1.5`.

## 5. Routes to the other workers

To reach instances on other workers, each agent adds one route per peer subnet, tagged with routing protocol number `201` so it can find and remove only its own routes later. How depends on where the peer is (`ip -j route get <peer>`):

- **Same subnet as this host** (the route to the peer has no gateway): a plain route via the peer's address.

  ```sh
  ip route replace 10.88.0.0/24 via 192.168.1.10 proto 201
  ```

- **Behind a router** (the route to the peer goes through a gateway): routers know nothing of `10.88.0.0/16`, so instance packets are wrapped in an outer IPv4 header addressed to the peer, through the kernel's IP-in-IP device `tunl0`. That is the case in the example.

  ```sh
  modprobe ipip                                  # creates tunl0, the first time
  ip link set tunl0 mtu 1480 up                  # 1500 minus the 20-byte outer header
  ip route replace 10.88.0.0/24 via 192.168.1.10 dev tunl0 onlink proto 201
  ```

  `onlink` tells the kernel to treat `192.168.1.10` as directly reachable through `tunl0` even though it is not on a tunnel subnet; the outer packet then follows the host's normal route to `192.168.1.10`.

Inspect them on `worker-1`:

```console
# ip route show proto 201
10.88.0.0/24 via 192.168.1.10 dev tunl0 onlink
# ip -d link show tunl0
6243: tunl0@NONE: <NOARP,UP,LOWER_UP> mtu 1480 qdisc noqueue state UNKNOWN mode DEFAULT group default qlen 1000
    link/ipip 0.0.0.0 brd 0.0.0.0 promiscuity 0 ...
    ipip any remote any local any ttl inherit nopmtudisc ...
# ip route get 10.88.0.3 from 10.88.1.5 iif kontiner0     # how an instance's packet leaves
10.88.0.3 from 10.88.1.5 via 192.168.1.10 dev tunl0
    cache expires 492sec mtu 1480 iif kontiner0
# ip route get 192.168.1.10                                # how the outer packet leaves
192.168.1.10 via 192.168.2.1 dev eth0 src 192.168.2.20
    cache mtu 1500
```

Routing between `kontiner0`, `tunl0`, and the uplink requires `net.ipv4.ip_forward = 1` (`kt worker preflight` checks it):

```sh
sysctl net.ipv4.ip_forward
```

## 6. The firewall: nftables tables

Isolation is not done by the topology (all instances of a worker share one bridge) but by nftables. The agent owns these tables and replaces each one whole, in one transaction, with `nft -f -`; it never edits single rules. Every ruleset starts with `table … / delete table …`, so loading it replaces the old table atomically.

```console
# nft list tables
table inet kontiner          # routed traffic: other workers, the host, masquerade
table bridge kontiner        # frames between instances on this worker's bridge
table inet kontiner_ct       # short conntrack timeouts for NodePort connections
table inet kontiner_nat      # only with kernel NodePorts (section 7)
```

### `inet kontiner`: routed and host traffic

From `worker-1` (sets shortened):

```
table inet kontiner {
	set peers { type ipv4_addr; elements = { 192.168.1.10 } }
	set box0  { type ipv4_addr; comment "box blog"; elements = { 10.88.1.7 } }
	set box1  { type ipv4_addr; comment "box shop"; elements = { 10.88.1.5, 10.88.1.12 } }
	set box2  { type ipv4_addr; comment "box traefik"; elements = { 10.88.0.3 } }
	set ingress_src { type ipv4_addr; comment "ingress controller"; elements = { 10.88.0.3 } }
	set ingress_dst { type ipv4_addr . inet_service; comment "ingress backends"; elements = { 10.88.1.5 . 3000, 10.88.1.7 . 8080 } }

	chain input {
		type filter hook input priority filter; policy accept;
		meta l4proto ipencap ip saddr != @peers drop          # IP-in-IP only from known workers
	}
	chain forward {
		type filter hook forward priority filter; policy accept;
		oifname "tunl0" tcp flags syn tcp option maxseg size set rt mtu   # MSS fits the tunnel MTU
		iifname "tunl0" ip saddr != 10.88.0.0/16 drop         # the tunnel only carries instance traffic
		ip daddr 10.88.0.0/16 ct state established,related accept         # replies
		ip saddr @peers ip daddr 10.88.1.0/24 accept          # other workers' NodePort hops
		ip saddr @box0 ip daddr @box0 accept                  # same Box: allowed
		ip saddr @box1 ip daddr @box1 accept
		ip saddr @box2 ip daddr @box2 accept
		ip saddr @ingress_src ip daddr . tcp dport @ingress_dst accept    # Traefik -> Ingress backends
		ip saddr . tcp sport @ingress_dst ip daddr @ingress_src accept
		ip daddr 10.88.0.0/16 drop                            # everything else to an instance
	}
	chain output {
		type filter hook output priority filter; policy accept;
		ip daddr 10.88.0.0/16 ct state established,related accept
		fib daddr type local accept                           # the host to its own addresses (DNS on 10.88.1.1)
		meta mark 0x00004b4e ip daddr 10.88.0.0/16 accept     # the agent's NodePort proxy
		ip daddr 10.88.0.0/16 drop                            # any other host process
	}
	chain postrouting {
		type nat hook postrouting priority srcnat; policy accept;
		ip saddr 10.88.0.0/16 ip daddr != 10.88.0.0/16 masquerade   # instances -> LAN/internet
	}
}
```

- **Box sets.** Each Box has a set with the addresses of its instances on **every** worker. A new instance is added to its Box's set on its own worker before its process starts; other workers learn of it with the next plan from the master, a few seconds later.
- **The output chain** stops ordinary host processes (`curl 10.88.1.5` on the worker) from reaching instances. The only exception is traffic carrying packet mark `0x4b4e`: the agent's NodePort proxy sets it on its sockets (`SO_MARK`).
- **Masquerade** rewrites the source of outgoing instance traffic to the host's address, so the LAN and the internet never see `10.88.x.x`.
- **MSS clamping** shrinks the maximum segment size in TCP handshakes leaving through `tunl0`, so TCP never sends packets too big for the 1480-byte tunnel.
- **Shared Services** add the sets `shared_open` and `shared_pairs` and their accept rules in the same place as the ingress rules.

### `bridge kontiner`: instances on the same worker

Two instances on the same worker talk through the bridge at L2. Their packets are not routed, so the `inet` forward chain is not the right place to filter them. The `bridge` family filters frames between bridge ports, with the same Box sets:

```
table bridge kontiner {
	set box0 { ... }   # the same Box sets as above
	chain forward {
		type filter hook forward priority filter; policy accept;
		ether type ip6 drop                                  # no IPv6 between instances
		ip saddr @box0 ip daddr @box0 accept
		ip saddr @box1 ip daddr @box1 accept
		ip saddr @ingress_src ip daddr . tcp dport @ingress_dst accept
		ip saddr . tcp sport @ingress_dst ip daddr @ingress_src accept
		ip saddr 10.88.0.0/16 ip daddr 10.88.0.0/16 drop    # instance to instance, other Box
	}
}
```

So `shop-web` (`10.88.1.5`) can reach `shop-postgres` (`10.88.1.12`), but `blog-web` (`10.88.1.7`) on the same bridge cannot.

Inspect and watch the rules:

```sh
nft list table inet kontiner
nft list table bridge kontiner
nft list set inet kontiner box1          # the addresses of one Box
nft -a list chain inet kontiner forward  # with rule handles
nft monitor                              # see the agent replace the tables when instances come and go
```

### Hosts with Docker

Docker's iptables `FORWARD` chain has a default `DROP` policy, and a packet must be accepted by every base chain on its hook. On hosts with Docker, the agent therefore adds two rules to Docker's `DOCKER-USER` chain. They only let instance traffic past Docker's chain; isolation is still decided by the `kontiner` tables.

```console
# iptables -S DOCKER-USER
-N DOCKER-USER
-A DOCKER-USER -d 10.88.0.0/16 -j ACCEPT
-A DOCKER-USER -s 10.88.0.0/16 -j ACCEPT
```

## 7. NodePorts

A NodePort is open on every worker. There are two ways connections reach an instance; the agent logs which one it uses:

```
network: NodePorts go through the worker's proxy: ufw is enabled
```

**Proxy** (with ufw, or `--nodeport-mode proxy`). The agent itself listens on the port and opens a second connection to a ready instance, with mark `0x4b4e` on the socket so the `output` chain lets it through:

```console
# ss -ltnp | grep ':30080 '
LISTEN 0  4096  *:30080  *:*  users:(("kt",pid=1425150,fd=10))
```

**Kernel** (`--nodeport-mode kernel`, or `auto` on hosts without a filtering firewall). The table `inet kontiner_nat` rewrites the destination of new connections in the kernel (DNAT), round-robin over the ready endpoints with `numgen`, and masquerades them, so instances see the worker as the client:

```
table inet kontiner_nat {
	chain port30080 {
		comment "shop/web"
		meta l4proto tcp ct mark set 0x4b4e dnat ip to numgen inc mod 2 map { 0 : 10.88.1.5 . 3000, 1 : 10.88.1.6 . 3000 }
	}
	chain nodeports { tcp dport vmap { 30080 : jump port30080 } }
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
		ct mark 0x4b4e masquerade
	}
}
```

**Connection tracking.** In both modes, every NodePort connection uses entries in the kernel's connection tracking table, and the kernel keeps a finished one for up to two minutes. Many short connections could fill the table, and the kernel then drops new connections on the whole host. The table `inet kontiner_ct` gives finished NodePort connections a timeout of a few seconds instead (`ct timeout set "proxied4"`, with `time_wait: 2s`), on the worker that takes the connection and on the one running the instance. Unanswered connections are forgotten after 3 seconds (`syn_sent: 3s`), so that a retry is not sent to an instance whose node is gone. See how full the table is:

```sh
cat /proc/sys/net/netfilter/nf_conntrack_count /proc/sys/net/netfilter/nf_conntrack_max
conntrack -L -p tcp --dport 30080        # entries of one NodePort (conntrack-tools)
```

## 8. Traefik and its host ports

Traefik runs as an instance like any other (`10.88.0.3` on `master-worker-node`). Its host ports 80 and 443 are opened only on that worker, by the same proxy, which sends a PROXY protocol header first so Traefik sees the real client address. From Traefik to an application, the firewall rules on `ingress_src`/`ingress_dst` allow exactly the IP:port of Ingress backends and nothing else of their Boxes.

## Packet walks

**`shop-web` → `shop-postgres`, same worker.**
`eth0` (10.88.1.5) → veth → `kontiner0` → bridge forward: `bridge kontiner` accepts (both in `box1`) → veth → `eth0` (10.88.1.12). Not routed, no NAT.

**`shop-web` on `worker-1` → a `shop` instance on `master-worker-node` (say `10.88.0.6`).**
`eth0` → `kontiner0` → routed: `10.88.0.0/24 via 192.168.1.10 dev tunl0` → `inet kontiner` forward on `worker-1`: both addresses are in the `shop` set, accepted (and the SYN's MSS is clamped) → `tunl0` wraps it in an outer IPv4 header `192.168.2.20 → 192.168.1.10`, protocol 4 → through the router → `master-worker-node` `input`: protocol 4 from `@peers`, accepted → unwrapped, it arrives on `tunl0` → `forward`: source is in `10.88.0.0/16` and in the same Box, accepted → `kontiner0` → the instance.

The same packet to `grafana` (Box `monitoring`) stops at the first `forward` check on `worker-1`: `ip daddr 10.88.0.0/16 drop`. It never reaches the wire.

**End user → `https://shop.example.com` → `shop-web`.**
Client → `192.168.1.10:443` → the agent's proxy on `master-worker-node` → Traefik `10.88.0.3:443` (with a PROXY header) → TLS ends in Traefik, which picks a backend from its routes → new connection `10.88.0.3 → 10.88.1.5:3000` → route via `tunl0` to `192.168.2.20` → `worker-1` `forward`: `ingress_src` → `ingress_dst` accepts → `kontiner0` → `shop-web`.

**`shop-web` → the internet.**
`eth0` → `kontiner0` → routed out of the uplink → `postrouting` masquerade: source becomes `192.168.2.20` → internet. Replies are matched by conntrack, un-NATed, and accepted by `ct state established,related`.

## Watching traffic

```sh
tcpdump -ni kontiner0 host 10.88.1.5               # an instance's traffic on the bridge
tcpdump -ni eth0 ip proto 4                         # IP-in-IP packets between workers (outer headers)
tcpdump -ni tunl0                                   # the same packets, unwrapped
nsenter -t 1425866 -n tcpdump -ni eth0 port 5432    # from inside one instance's namespace
```

To see which rule drops a packet, trace it with nftables. Add a temporary trace in a table of your own, never in the `kontiner` tables (the agent replaces them), and remove it afterwards:

```sh
nft add table inet debug
nft add chain inet debug pre '{ type filter hook prerouting priority -350; }'
nft add rule inet debug pre ip saddr 10.88.1.7 ip daddr 10.88.1.5 meta nftrace set 1
nft monitor trace            # shows each chain and rule the packet passes, and the verdict
nft delete table inet debug
```

## Build it by hand (lab only)

The same pieces, built with `ip netns` on a spare Linux machine **without** Kontiner, help to understand them or test a firewall idea. Two "instances" of two Boxes on one bridge:

```sh
ip link add kontiner0 type bridge
ip addr add 10.88.9.1/24 dev kontiner0
ip link set kontiner0 up
for n in 2 3; do
  ip netns add inst$n
  ip link add kv$n type veth peer name kp$n
  ip link set kv$n master kontiner0 up
  ip link set kp$n netns inst$n
  ip -n inst$n link set kp$n name eth0
  ip -n inst$n addr add 10.88.9.$n/24 dev eth0
  ip -n inst$n link set eth0 up
  ip -n inst$n link set lo up
  ip -n inst$n route add default via 10.88.9.1
done
ip netns exec inst2 ping -c1 10.88.9.3        # works: no firewall yet

nft -f - <<'EOF'
table bridge lab {
	set boxA { type ipv4_addr; elements = { 10.88.9.2 } }
	set boxB { type ipv4_addr; elements = { 10.88.9.3 } }
	chain forward {
		type filter hook forward priority filter; policy accept;
		ip saddr @boxA ip daddr @boxA accept
		ip saddr @boxB ip daddr @boxB accept
		ip saddr 10.88.9.0/24 ip daddr 10.88.9.0/24 drop
	}
}
EOF
ip netns exec inst2 ping -c1 -W1 10.88.9.3    # now fails: different Boxes

# Clean up
nft delete table bridge lab
ip netns del inst2; ip netns del inst3
ip link del kontiner0
```

## Compared with Kubernetes

The building blocks are the same as a basic Kubernetes pod network (a bridge such as `cbr0`, one veth pair per pod, one subnet per node). What differs:

| | Kubernetes | Kontiner |
| --- | --- | --- |
| Unit with its own network namespace | A pod. A `pause` container holds the namespace, and the pod's containers share it and talk over `localhost`. | An instance: one container, with its own namespace from runc. No `pause` container and no sidecars. Workloads that must talk run in one Box and use DNS names. For metrics, see [Application metrics with OpenTelemetry](observability.md#application-metrics-with-opentelemetry). |
| Node bridge and veth | `cbr0` (or the CNI plugin's bridge), one veth per pod | `kontiner0`, one veth per instance (`kv…`) |
| Addresses | A pod CIDR per node | A `/24` per worker, from `10.88.0.0/16` |
| Who may connect | Every pod reaches every pod; NetworkPolicy restricts it | Only instances of the same Box; shared Services, Traefik to Ingress backends, and NodePorts are the exceptions |
| Between nodes | A CNI plugin (Flannel, Calico, ...) | Built in: plain routes on the same subnet, IP-in-IP (`tunl0`) across routers |
| Services | A virtual ClusterIP, load-balanced by kube-proxy (iptables or IPVS) | No virtual IP: DNS answers with the ready instances' addresses; NodePorts go through the agent's proxy or nftables DNAT |
| DNS | CoreDNS, as pods | The worker agent, on each bridge gateway |

## Command summary

| What | Inspect | Created by the agent with |
| --- | --- | --- |
| Bridge | `ip -d link show kontiner0`, `bridge link` | `ip link add kontiner0 type bridge`, `ip addr replace`, `ip link set up` |
| Instance namespace | `lsns -t net`, `nsenter -t PID -n ip addr` | runc (new network namespace) |
| veth pair | `ip -o link`, `eth0@ifN` ↔ `kv…@ifM` | `ip link add … type veth peer …`, `ip link set … netns PID`, `nsenter … ip addr/route` |
| DNS | `ss -lunp`, `cat /proc/PID/root/etc/resolv.conf` | the agent (UDP `gateway:53`) |
| Routes to workers | `ip route show proto 201`, `ip route get` | `ip route replace … proto 201` |
| IP-in-IP | `ip -d link show tunl0` | `modprobe ipip`, `ip link set tunl0 mtu 1480 up` |
| Firewall | `nft list table inet kontiner`, `nft list table bridge kontiner` | `nft -f -` (whole tables) |
| NodePorts | `ss -ltnp`, `nft list table inet kontiner_nat` | the agent's proxy, or `nft -f -` |
| Conntrack | `nf_conntrack_count`, `conntrack -L` | `nft -f -` (table `inet kontiner_ct`) |
| Docker | `iptables -S DOCKER-USER` | `iptables -I DOCKER-USER …` |

The code is in `internal/podnet` (`host.go`: bridge, routes, tunnel, firewall; `network.go`: the veth hook; `forward.go` and `conntrack.go`: NodePort tables) and `internal/cli/netattach.go` (the runc hook).
