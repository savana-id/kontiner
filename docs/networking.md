# Networking and Services

**Status**: Internal instance IPs, internal DNS, NodePort Services, and Services shared between Boxes are available (✅, KON-3.4/3.5). Ingress is served by a single Traefik installed with `kt setup traefik` (see [Ingress](#ingress-public-and-tls)); it has not been tested on a real cluster yet. Service-name DNS (`*.svc.kontiner.internal`) is still a design; see [DESIGN.md](../DESIGN.md).

How this is built from bridges, network namespaces, veth pairs, routes, and nftables, with the Linux commands to inspect each part: [Network internals](network-internals.md).

## Internal instance IPs

Every instance gets an internal IP automatically when it starts:

- The master splits the cluster range `10.88.0.0/16` into one `/24` subnet per worker (`10.88.0.0/24` for the first worker, `10.88.1.0/24` for the second, and so on), so IPs never clash across workers. One worker holds up to 253 instances.
- The worker creates a `kontiner0` bridge with the subnet's first address as the gateway (for example `10.88.0.1`). Each instance is connected to the bridge with a veth pair and gets the next free address. The address is released when the instance stops.
- The network is set up by the runc hook `kt worker net-attach` before the application process starts, so the application has its IP from the beginning.

To see the IPs:

```sh
kt get inst -b redis     # IP column; -b/--box: only the redis Box, -w/--workload: one Workload
kt describe box redis    # the Instances section, IP column
```

### Who can connect

By default **a Box is a network boundary**: an instance can only connect to other instances in the same Box.

| From | To an instance's internal IP |
| --- | --- |
| Another instance in the **same Box** (any worker) | ✅ allowed |
| An instance from another Box, even on the same worker | ❌ blocked, unless a Service is [shared](#sharing-a-service-with-other-boxes) with that Box (then only that Service's port) |
| The worker host (an ordinary process, `curl 10.88.0.2`) | ❌ blocked |
| Outside networks (LAN, internet) and other clusters | ❌ blocked |
| A NodePort Service (the proxy on the worker) | ✅ forwarded to ready instances |

To connect two applications, put them in one Box, [share a Service](#sharing-a-service-with-other-boxes) of one with the other's Box, or expose one of them through a NodePort.

Instances can still reach outside networks (for example for downloads) through masquerading on the worker.

These rules are installed as two nftables tables that are replaced whole (atomically) whenever Box membership changes: `bridge kontiner` filters traffic between instances on the same worker (across the bridge), and `inet kontiner` filters traffic between workers and from the host. Each Box has its own address set. A new instance joins its Box's set before its process starts and leaves it when it stops. On other workers, a new instance becomes reachable once that worker receives the next network plan from the master (a few seconds). IPv6 between instances is blocked. On hosts running Docker, the agent adds an exception for `10.88.0.0/16` in the `DOCKER-USER` chain, because Docker's `FORWARD DROP` policy would otherwise block instance traffic. Isolation is still decided by the `kontiner` tables.

### Between workers

A worker routes other workers' subnets through those workers' addresses. A worker's address is the one it reports to the master (`--advertise`, by default the local address used to reach the master).

- Workers on the same local network (L2/subnet) are routed directly (`ip route … via <worker address> proto 201`).
- Workers on different subnets, behind a router, are connected with an IP-in-IP tunnel (`tunl0`, the `ipip` kernel module). Routers and firewalls in between must pass IP protocol 4 between the worker addresses, without NAT. On the hosts themselves, see [Host firewall](#host-firewall).

### Internal DNS

The agent runs DNS on the bridge gateway (`10.88.x.1:53`), and every instance's `/etc/resolv.conf` points to it. From inside a Box, each of that Box's workloads has a name:

```
WORKLOAD                          # for example redis
WORKLOAD.BOX                      # redis.redis
WORKLOAD.BOX.kontiner.internal    # the full form
```

The name resolves to the IPs of every **ready** instance of that workload, on any worker, so applications don't depend on IPs that change when instances are replaced.

Names only work **inside their own Box**. The DNS server identifies the client by its source address. Workload names of other Boxes are answered as if they did not exist (NXDOMAIN), so a Box cannot even learn which other Boxes are running. Other names are forwarded to the host's resolver. The Box's own names are checked first, so a workload named like a public host (for example `github` in a Box `com`) hides that name inside that Box.

### Host requirements

`ip` (iproute2), `nft` (nftables), `nsenter` (util-linux), and `net.ipv4.ip_forward=1`. `kt worker preflight` checks all of them. Without `nft` or `nsenter`, run the worker with `--network=false`: instances only get loopback, as before. Standalone mode (no master) does not use this network.

### Host firewall

ufw's default policy (`deny` for incoming and routed) blocks three things instances need: DNS queries to the bridge gateway (the symptom is `EAI_AGAIN` inside the instance), traffic forwarded to and from instances, and IP-in-IP (IP protocol 4) from workers on other subnets. When ufw is active, `install.sh master|worker` adds the rules below, plus the API port on the master:

```sh
ufw allow 9433/tcp comment 'Kontiner API'                         # master only
ufw allow in on kontiner0 to any port 53 comment 'Kontiner instance DNS'
ufw route allow in on kontiner0 comment 'Kontiner instance traffic'
ufw route allow out on kontiner0 comment 'Kontiner instance traffic'
# in /etc/ufw/before.rules, before COMMIT in the *filter table, then ufw reload:
-A ufw-before-input -p 4 -j ACCEPT
```

IP-in-IP is accepted from any source because the `inet kontiner` table already limits it to known workers. Add `--open-nodeports` to open `30000-32767/tcp`, or `--no-firewall` if you manage the firewall yourself. `kt worker preflight` warns when ufw is active without these rules. For firewalld, the installer only prints a warning; open the same things by hand.

## Service (private)

A Service gives a stable private name to a set of ready replicas.

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata:
  name: notes
spec:
  workload: notes
  protocol: http
  port: 8080
  targetPort: 3000
```

- Traefik load-balances round-robin across the backends, then to the application port in the container.
- Only ready instances become backends. With no ready backend, Traefik returns HTTP 503.
- Private DNS points `notes.svc.kontiner.internal` to the private ingress address (design).

## Sharing a Service with other Boxes

One Box can serve many: a `data` Box runs PostgreSQL and Redis once, and the `shop` and `blog` Boxes use them. Add `shareWith` to the Services that other Boxes may use:

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata:
  name: postgres
spec:
  workload: postgres
  protocol: tcp
  port: 5432
  targetPort: 5432
  shareWith: [shop, blog]   # these Boxes; ["*"] for every Box
```

Instances of `shop` and `blog`, on any worker, can now connect to `postgres.data:5432` (or `postgres.data.kontiner.internal`). Nothing else opens up:

- **Only the shared Service.** Clients reach the instances of the Service's workload on its `targetPort`, over TCP. Other workloads of the `data` Box, such as a backup job, and other ports stay blocked.
- **Only the named Boxes.** For any other Box the name does not exist (NXDOMAIN) and the firewall drops its connections. `shareWith: ["*"]` shares with every Box, including ones created later.
- **Name and port.** The name is `SERVICE.BOX`, resolving to the ready instances of the workload, like workload names do inside a Box. Clients connect straight to the instances, so they use the **`targetPort`**. Keep `port` and `targetPort` the same for shared Services to avoid confusion.
- **Changes apply without restarts.** A new client instance is let through as soon as it starts on its worker. Other workers let it through once they get the next network plan, within a few seconds. Removing a Box from `shareWith`, or deleting the Service, closes access the same way for new connections. A connection that is already open between two workers can stay open until it ends (the firewall lets established connections finish), so restart the client workload if it must be cut at once.
- `kt get svc` shows the Boxes in the SHARED column.

The client side needs nothing in its manifest: the connection string is just the name, for example `DATABASE_URL=postgres://app@postgres.data:5432/shop`. Passwords are still each Box's own business: put them in a Secret of the client Box (`kt secret set`). Sharing opens the network path, not the credentials. See [examples/shared-data](../examples/shared-data) for a complete example, a `global` Box shared by others.

Shared Services are a network exception, not a security boundary inside the database: give each client Box its own database user, and share with named Boxes rather than `"*"` when you can.

`shareWith` is a separate field, not a Service `type`, so it combines with any type. The default type with `shareWith` is reachable from other Boxes, on any worker, but never from outside the cluster. `type: NodePort` with `shareWith` is public on the workers' addresses and also reachable by the named Boxes over the instance network.

### Adding a Service to a shared Box

A Box is applied as a whole: the manifest lists every member, and `kt apply` removes the members it does not list. To add a Service to a shared Box such as `global`, edit the Box's full manifest, add the new members to `spec.members` and their documents below, and apply the whole file again. Applying a file with only the new Service would remove the Box's other members.

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Box
metadata:
  name: global
spec:
  members:
    # ... existing members, unchanged ...
    - { kind: Workload, name: billing-api }   # new
    - { kind: Service, name: billing-api }    # new
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata:
  name: billing-api
spec:
  image: ghcr.io/acme/billing-api:1.0.0
  imagePullSecrets:          # a Secret of the global Box; see private-registry.md
    - ref: ghcr
  replicas: 2
  resources:
    requests: { cpu: 100m, memory: 128Mi }
---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata:
  name: billing-api
spec:
  workload: billing-api
  protocol: tcp
  port: 8080
  targetPort: 8080
  shareWith: [shop, blog]    # or ["*"]
```

```sh
# Secrets the new Workload uses must exist first, in the shared Box:
printf %s "$GHCR_PULL_TOKEN" > /tmp/token
kt secret set global ghcr --from-literal registry=ghcr.io \
  --from-literal username=deploy-bot --from-file password=/tmp/token
rm /tmp/token

kt apply -f global.yaml --dry-run
kt apply -f global.yaml --wait
kt get svc -b global          # SHARED column
```

- **Running members keep running.** Instances whose Workload spec did not change are kept, so the existing databases do not restart. Only the new members roll out.
- **Secrets belong to the shared Box.** The new Workload's `imagePullSecrets`, `secrets`, and `secretEnvFrom` name Secrets of `global`, not of the client Boxes. Credentials the clients use to connect (a database password, an API token) go in each client Box's own Secrets. See [Images from a private registry](private-registry.md) for the pull Secret keys and for rotation.
- **Clients change nothing.** `shop` and `blog` reach `billing-api.global:8080` as soon as its instances are ready.
- **Keep one copy of the manifest**, in git for example. Applying an older copy removes Services that were added since.

## NodePort Service (access from outside the cluster)

To reach a Service from the local host or the LAN, use `type: NodePort`:

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata:
  name: redis
spec:
  workload: redis
  protocol: tcp
  port: 6379
  targetPort: 6379     # the application port inside the instance
  type: NodePort
  nodePort: 30379      # optional; without it the master picks the lowest free port
```

- `nodePort` must be in the range 30000–32767 and unique across the cluster. If the requested port is already used by another Service, the apply fails and names the owner.
- **Every worker** opens the port on all its addresses and forwards TCP connections to ready instances (round-robin, trying the next instance if one does not answer), including instances on other workers.
- The port stays the same when instances are replaced or the Box is updated, and is released when the Service is deleted, stops being a NodePort, or the Box is deleted.
- `kt get svc` shows the TYPE and NODEPORT columns.

```sh
redis-cli -h 127.0.0.1 -p 30379 ping      # from the worker host
redis-cli -h <worker-address> -p 30379 ping   # from the LAN
```

The worker also makes the kernel forget finished NodePort connections after a few seconds instead of up to two minutes (nftables table `inet kontiner_ct`), so many short connections do not fill the host's connection tracking table. This covers both the worker that takes the connection and the one running the instance. Open connections and other traffic keep the host's timeouts. If the kernel does not support this, the worker logs it and NodePorts work with the host's timeouts.

During a rolling update a NodePort sends connections to every ready instance, old and new, each on the target port of its own revision, so it keeps answering throughout.

#### NodePort modes: kernel and proxy

Connections go to the ready instances in turn, and instances see the worker as the client. There are two ways they get there, chosen per worker with `kt worker run --nodeport-mode`:

- **`kernel`**: nftables forwards them straight to an instance (table `inet kontiner_nat`). Faster.
- **`proxy`**: the worker process accepts each connection and opens another to an instance.
- **`auto`** (default): the kernel, or the proxy where the host has a firewall.

`auto` matters because a host firewall's rules for *incoming* traffic do not see connections the kernel *forwards*: with ufw, every NodePort would be reachable, even ones it blocks. So `auto` uses the proxy when ufw is enabled, when another table filters incoming or forwarded connections (a default drop, or any rule that does more than accept; Docker's own forward chain is fine), when legacy iptables filter rules are loaded, when `net.ipv4.ip_forward` is off, or when it cannot tell. It checks every 10 seconds, so after a firewall is turned on, blocked NodePorts can stay reachable that long, and connections already open stay open. The worker logs the mode and the reason:

```
network: NodePorts are forwarded by the kernel
network: NodePorts go through the worker's proxy: ufw is enabled
```

`auto` does not look at filters in raw or mangle chains, or outside the host. With `--nodeport-mode kernel` nothing is checked: use it only where every NodePort may be reached.

When an instance crashes, the proxy tries the next one; the kernel does not, so connections to it fail until the worker takes it out, normally within a second. An update takes an instance out before stopping it. On several workers, the others may hear of it a moment later, and in either mode a few connections can fail.

Loopback (`127.0.0.1`), IPv6, and the ingress controller's host ports always use the proxy.

A NodePort is the only path from the host, or from another Box, to an internal IP: its connections carry a mark the firewall allows. Instances of other Boxes can also reach a NodePort through the worker's address, because that is the same as access from outside.

If the host runs ufw, the NodePort must be allowed too, for example `ufw allow 30080/tcp`, or install the worker with `--open-nodeports`.

## Ingress (public) and TLS

An Ingress maps a public hostname/path to a Service and handles TLS.

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Ingress
metadata:
  name: notes
spec:
  host: notes.lab.example
  path: /
  service: notes
  tlsRef: notes-tls
```

### Installing Traefik

A single Traefik serves **every** Ingress of every Box. Install it once from an operator's machine:

```sh
kt setup traefik                     # host ports 80 and 443
kt setup traefik --http-port 8080 --https-port 8443
kt setup traefik --print             # print the manifest without applying it
```

- Traefik runs in the system Box `traefik` (operators only), on `master-worker-node` if the cluster has one.
- The worker running Traefik opens the HTTP and HTTPS ports on its address and forwards them to Traefik with a PROXY protocol header, so Traefik's logs record the real client address. Point the DNS of every Ingress host at that worker's address.
- Traefik reads its routes from the master (`GET /api/v1/ingress/traefik`, Traefik's HTTP provider, mTLS with an `ingress` role identity that may only read those routes). New Ingresses, changed backends, and new certificates take effect without a restart, within a few seconds.
- Safe to rerun: the identity and ports from the previous install are kept, and an unchanged Box restarts nothing. If the API in your context uses a loopback address, pass `--master-url https://ADDRESS:9433`.

### Choosing or changing the Traefik ports

`kt setup traefik` serves HTTP on host port `80` and HTTPS on `443` of the worker running Traefik. Use `--http-port` and `--https-port` to pick other ports, for example when something else on that worker already uses 80/443:

```sh
kt setup traefik --http-port 8080 --https-port 8443
```

To change the ports of a Traefik that is already installed, run the same command again with the new ports. Nothing else changes: the identity and routes are kept, the `traefik` Box gets a new revision, and the worker closes the old ports and opens the new ones. A port you leave out keeps its current value, so `kt setup traefik --https-port 8443` changes only HTTPS. To go back to the defaults, pass them explicitly: `--http-port 80 --https-port 443`.

Check the result:

```sh
kt get services -b traefik        # the web and websecure Services and their host ports
curl -I http://WORKER-ADDRESS:8080/ -H 'Host: notes.lab.example'
```

Then let the traffic through to the new ports:

- **Host firewall:** the installer opens only the API port (and NodePorts with `--open-nodeports`), not the Traefik ports. With ufw on the worker running Traefik (`master-worker-node`, usually the master host):

  ```sh
  sudo ufw allow 8080/tcp comment 'Kontiner Traefik HTTP'
  sudo ufw allow 8443/tcp comment 'Kontiner Traefik HTTPS'
  sudo ufw delete allow 80/tcp     # the old ports, if they were opened
  sudo ufw delete allow 443/tcp
  ```

- **Router or cloud:** forward or allow the new ports to that worker's address (a port forward on the router, a security group rule in the cloud). You can also keep public ports 80/443 and forward them to the new host ports, for example public `443` → worker `8443`, so URLs need no port number.

- **Redirect to HTTPS:** for a host with `tlsRef`, Traefik redirects HTTP to `https://HOST/` without a port, that is to 443. With another HTTPS port, either forward public 443 to it as above, or use URLs with the port (`https://notes.lab.example:8443/`).

Use `--print` to see the manifest with the chosen ports without applying it.

### TLS

`tlsRef` is the name of a Kontiner Secret in the same Box, with the keys `tls.crt` and `tls.key` (PEM). If the source is Vault, the plugin syncs that pair into the Secret store.

- A host with a certificate is served over HTTPS, and HTTP for that host is redirected (301) to HTTPS.
- A host without `tlsRef` is served over HTTP only.
- If the Secret does not exist, the master creates it with a **self-signed** certificate (ECDSA P-256, valid one year) for every host that uses that `tlsRef`, and logs it. Browsers warn about it, so it is a placeholder: replace it with a trusted certificate by writing the Secret (`tls.crt`/`tls.key`) yourself or letting the Vault plugin sync it. Any such write replaces the generated Secret, and the master never touches it again. While the Secret is still the generated one, the master renews it 30 days before it expires and when a new host joins the `tlsRef`. Its source shows as `self-signed` in the Secret list.
- If the Secret exists but lacks either key, the host is served with Traefik's default certificate and the master logs the reason.

Hostname/path conflicts are validated at apply time.

### Traffic path and isolation

Boxes are isolated from each other on the instance network. Besides [shared Services](#sharing-a-service-with-other-boxes), the only exception is Traefik: every worker's firewall lets the Traefik instance open connections to Ingress backends (the IP:port of instances behind the Service an Ingress refers to), and only to those ports. Other backends and Services without an Ingress stay unreachable from the `traefik` Box.

### Configuration acknowledgement

Every route change raises a generation number. The agent on the worker running Traefik reads from Traefik's API which generation is active, then acknowledges it to the master. A Box rollout with a new Ingress is `Succeeded` once the generation that routes that Ingress is active in Traefik.

## During a move

A Service's address stays stable when a workload moves to another worker. The old endpoint is removed from the backends before the new instance is published; the new backend appears after readiness.

## Ingress HA (optional)

This version runs a single Traefik. For two Traefiks later, both read the same routes from the master, and a floating IP or an external load balancer picks a healthy one. The first version supports HTTP(S).
