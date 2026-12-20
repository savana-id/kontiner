package podnet

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRunner records commands; fail makes the first command containing it fail.
type fakeRunner struct {
	mu     sync.Mutex
	calls  []string
	stdin  []string
	fail   string
	routes string // output of `ip -j route show proto 201`
	links  map[string]bool
	// offLink maps a worker address to the router `ip route get` reaches it
	// through; other addresses are on the local network.
	offLink map[string]string
}

func (f *fakeRunner) Run(_ context.Context, stdin, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)
	if stdin != "" {
		f.stdin = append(f.stdin, stdin)
	}
	if f.fail != "" && strings.Contains(call, f.fail) {
		return nil, errors.New("boom")
	}
	if strings.HasPrefix(call, "ip -j route show") {
		return []byte(f.routes), nil
	}
	if strings.HasPrefix(call, "ip -j route get ") {
		if gw := f.offLink[args[3]]; gw != "" {
			return []byte(`[{"dst":"` + args[3] + `","gateway":"` + gw + `","dev":"eth0"}]`), nil
		}
		return []byte(`[{"dst":"` + args[3] + `","dev":"eth0"}]`), nil
	}
	if strings.HasPrefix(call, "ip link show ") {
		if !f.links[args[2]] {
			return nil, errors.New("no such device")
		}
	}
	return nil, nil
}

func plan() Plan {
	return Plan{ClusterCIDR: "10.88.0.0/16", Subnet: "10.88.1.0/24",
		Peers: []Peer{{Node: "b", Address: "192.168.1.21", Subnet: "10.88.2.0/24"}},
		Names: map[string][]string{"redis.redis": {"10.88.1.2"}}}
}

func TestSubnetAt(t *testing.T) {
	for i, want := range map[int]string{0: "10.88.0.0/24", 1: "10.88.1.0/24", 255: "10.88.255.0/24"} {
		got, err := SubnetAt(DefaultClusterCIDR, i)
		if err != nil || got.String() != want {
			t.Errorf("SubnetAt(%d) = %v %v, want %s", i, got, err, want)
		}
	}
	if _, err := SubnetAt(DefaultClusterCIDR, 256); err == nil {
		t.Error("a /16 holds only 256 worker subnets")
	}
}

func TestPlanValidate(t *testing.T) {
	if err := plan().Validate(); err != nil {
		t.Fatal(err)
	}
	bad := map[string]func(*Plan){
		"subnet outside":   func(p *Plan) { p.Subnet = "192.168.0.0/24" },
		"subnet size":      func(p *Plan) { p.Subnet = "10.88.0.0/23" },
		"peer outside":     func(p *Plan) { p.Peers[0].Subnet = "172.16.0.0/24" },
		"peer addr inside": func(p *Plan) { p.Peers[0].Address = "10.88.9.9" },
		"name":             func(p *Plan) { p.Names = map[string][]string{"Redis": {"10.88.1.2"}} },
		"name ip outside":  func(p *Plan) { p.Names = map[string][]string{"a.b": {"8.8.8.8"}} },
		"box name":         func(p *Plan) { p.Boxes = map[string][]string{"a.b": {"10.88.1.2"}} },
		"box ip outside":   func(p *Plan) { p.Boxes = map[string][]string{"a": {"192.168.0.1"}} },
		"nodeport range":   func(p *Plan) { p.NodePorts = []NodePort{{Port: 80}} },
		"endpoint outside": func(p *Plan) { p.NodePorts = []NodePort{{Port: 30001, Endpoints: []string{"127.0.0.1:6379"}}} },
	}
	for name, mut := range bad {
		p := plan()
		mut(&p)
		if p.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestIPAM(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ipam.json")
	m, _ := OpenIPAM(path)
	if _, _, err := m.Allocate("a"); err == nil {
		t.Fatal("allocated without a subnet")
	}
	sn := netip.MustParsePrefix("10.88.1.0/24")
	if err := m.SetSubnet(sn); err != nil {
		t.Fatal(err)
	}
	a, _, _ := m.Allocate("a")
	b, _, _ := m.Allocate("b")
	if a.String() != "10.88.1.2" || b.String() != "10.88.1.3" {
		t.Fatalf("got %s %s; the gateway .1 is never leased", a, b)
	}
	if again, _, _ := m.Allocate("a"); again != a {
		t.Errorf("same instance got another address: %s", again)
	}
	// Survives a restart.
	m2, _ := OpenIPAM(path)
	if ip, ok := m2.Lease("b"); !ok || ip != b {
		t.Errorf("lease lost on reopen: %v %v", ip, ok)
	}
	_ = m2.Release("a")
	if c, _, _ := m2.Allocate("c"); c != a {
		t.Errorf("freed address not reused: %s", c)
	}
	// Full subnet: .2 .. .254 is 253 instances.
	for i := 0; i < 251; i++ { // b and c hold two of the 253
		if _, _, err := m2.Allocate("x" + string(rune('a'+i%26)) + string(rune('a'+i/26))); err != nil {
			t.Fatalf("allocation %d: %v", i, err)
		}
	}
	if _, _, err := m2.Allocate("one-too-many"); err == nil || !strings.Contains(err.Error(), "full") {
		t.Errorf("full subnet: %v", err)
	}
	// Another subnet drops the old leases.
	_ = m2.SetSubnet(netip.MustParsePrefix("10.88.7.0/24"))
	if d, _, _ := m2.Allocate("d"); d.String() != "10.88.7.2" {
		t.Errorf("new subnet: %s", d)
	}
}

func TestRuleset(t *testing.T) {
	rs := Ruleset(Firewall{ClusterCIDR: "10.88.0.0/16", Subnet: "10.88.1.0/24", Peers: []string{"192.168.1.22", "192.168.1.21"},
		Boxes: map[string][]string{"shop": {"10.88.1.3", "10.88.2.4"}, "db": {"10.88.1.2"}, "empty": nil}})
	for _, want := range []string{
		"delete table inet kontiner",
		"delete table bridge kontiner",
		"elements = { 192.168.1.21, 192.168.1.22 }",
		// One set per Box (sorted: db, shop), in both tables.
		"set box0 {\n\t\ttype ipv4_addr\n\t\tcomment \"box db\"\n\t\telements = { 10.88.1.2 }",
		"comment \"box shop\"\n\t\telements = { 10.88.1.3, 10.88.2.4 }",
		"ip saddr @box0 ip daddr @box0 accept\n\t\tip saddr @box1 ip daddr @box1 accept\n\t\tip daddr 10.88.0.0/16 drop",
		"ip saddr @box1 ip daddr @box1 accept\n\t\tip saddr 10.88.0.0/16 ip daddr 10.88.0.0/16 drop",
		"ip saddr @peers ip daddr 10.88.1.0/24 accept",
		"ether type ip6 drop", // no IPv6 between instances, not even link-local
		"meta mark 19278 ip daddr 10.88.0.0/16 accept",
		"ip saddr 10.88.0.0/16 ip daddr != 10.88.0.0/16 masquerade",
		// The tunnel takes packets only from workers, and only for instances.
		"meta l4proto 4 ip saddr != @peers drop",
		"iifname \"tunl0\" ip saddr != 10.88.0.0/16 drop",
		"oifname \"tunl0\" tcp flags syn tcp option maxseg size set rt mtu",
	} {
		if !strings.Contains(rs, want) {
			t.Errorf("ruleset lacks %q:\n%s", want, rs)
		}
	}
	// Instances of different Boxes are never accepted together.
	if strings.Contains(rs, "ip saddr 10.88.0.0/16 ip daddr 10.88.0.0/16 accept") || strings.Contains(rs, "box2") {
		t.Errorf("cross-Box traffic allowed, or an empty Box got a set:\n%s", rs)
	}
	if strings.Contains(Ruleset(Firewall{ClusterCIDR: "10.88.0.0/16", Subnet: "10.88.1.0/24"}), "elements") {
		t.Error("empty sets must not list elements")
	}
}

func TestApplyHostAndRoutes(t *testing.T) {
	r := &fakeRunner{routes: `[{"dst":"10.88.2.0/24","gateway":"192.168.1.99"},{"dst":"10.88.5.0/24","gateway":"192.168.1.30"}]`}
	if err := applyHost(context.Background(), r, plan()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"ip link show kontiner0",
		"ip link add kontiner0 type bridge",
		"ip addr replace 10.88.1.1/24 dev kontiner0",
		"ip link set kontiner0 up",
		"ip -j route get 192.168.1.21",
		"ip -j route show proto 201",
		"ip route del 10.88.2.0/24 proto 201", // gateway moved
		"ip route del 10.88.5.0/24 proto 201", // worker gone
		"ip route replace 10.88.2.0/24 via 192.168.1.21 proto 201",
		"iptables -n -L DOCKER-USER", // Docker present; rules already there
		"iptables -C DOCKER-USER -s 10.88.0.0/16 -j ACCEPT",
		"iptables -C DOCKER-USER -d 10.88.0.0/16 -j ACCEPT",
	}
	if !reflect.DeepEqual(r.calls, want) {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(r.calls, "\n"), strings.Join(want, "\n"))
	}
}

// A worker behind a router is reached through the IP-in-IP tunnel; one on
// the local network keeps its direct route, and a route that moved
// between the two is replaced.
func TestRoutesThroughTunnel(t *testing.T) {
	r := &fakeRunner{offLink: map[string]string{"192.168.13.2": "192.168.11.254"},
		routes: `[{"dst":"10.88.0.0/24","gateway":"192.168.13.2","dev":"eth0"},{"dst":"10.88.2.0/24","gateway":"192.168.11.30","dev":"eth0"}]`}
	err := syncRoutes(context.Background(), r, map[string]string{"10.88.0.0/24": "192.168.13.2", "10.88.2.0/24": "192.168.11.30"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"ip -j route get 192.168.11.30",
		"ip -j route get 192.168.13.2",
		"ip link show tunl0",
		"modprobe ipip",
		"ip link set tunl0 mtu 1480 up",
		"ip -j route show proto 201",
		"ip route del 10.88.0.0/24 proto 201", // was direct, now tunnelled
		"ip route replace 10.88.0.0/24 via 192.168.13.2 dev tunl0 onlink proto 201",
		"ip route replace 10.88.2.0/24 via 192.168.11.30 proto 201",
	}
	got := append([]string(nil), r.calls...)
	sort.Strings(got[:2]) // peers are looked up in map order
	if !reflect.DeepEqual(got, want) {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Already tunnelled: left alone.
	r = &fakeRunner{offLink: r.offLink, links: map[string]bool{"tunl0": true},
		routes: `[{"dst":"10.88.0.0/24","gateway":"192.168.13.2","dev":"tunl0","flags":["onlink"]}]`}
	if err := syncRoutes(context.Background(), r, map[string]string{"10.88.0.0/24": "192.168.13.2"}); err != nil {
		t.Fatal(err)
	}
	if joined := strings.Join(r.calls, "\n"); strings.Contains(joined, "route del") || strings.Contains(joined, "modprobe") {
		t.Errorf("tunnelled route touched again:\n%s", joined)
	}

	// No ipip module: the direct peer is still routed, the error reported.
	r = &fakeRunner{offLink: r.offLink, fail: "modprobe"}
	err = syncRoutes(context.Background(), r, map[string]string{"10.88.0.0/24": "192.168.13.2", "10.88.2.0/24": "192.168.11.30"})
	if err == nil || !strings.Contains(err.Error(), "IP-in-IP") {
		t.Errorf("missing tunnel not reported: %v", err)
	}
	joined := strings.Join(r.calls, "\n")
	if !strings.Contains(joined, "ip route replace 10.88.2.0/24 via 192.168.11.30 proto 201") || strings.Contains(joined, "10.88.0.0/24 via") {
		t.Errorf("routes without the tunnel:\n%s", joined)
	}
}

// A worker that cannot be routed leaves this one with its firewall and
// DNS: instances on this worker still find and reach each other.
func TestApplyKeepsDNSWhenARouteFails(t *testing.T) {
	r := &fakeRunner{links: map[string]bool{}, fail: "ip route replace"}
	n, dnsAddr := newTestNetwork(t, r)
	if err := n.Apply(context.Background(), plan()); err == nil {
		t.Fatal("route failure not reported")
	}
	if *dnsAddr != "10.88.1.1:53" {
		t.Errorf("dns not started after a route failure (listening on %q)", *dnsAddr)
	}
	if fw := r.lastFirewall(); !strings.Contains(fw, "table inet kontiner") {
		t.Error("firewall not loaded after a route failure")
	}
	// Retried with the next plan, and then done.
	r.fail = ""
	if err := n.Apply(context.Background(), plan()); err != nil {
		t.Fatal(err)
	}
	calls := len(r.calls)
	if err := n.Apply(context.Background(), plan()); err != nil || len(r.calls) != calls {
		t.Errorf("host wired again after success: %v %v", err, r.calls[calls:])
	}
}

func TestDockerForwardRules(t *testing.T) {
	// Docker present, rules missing: inserted.
	r := &fakeRunner{fail: "iptables -C"}
	if err := allowThroughDocker(context.Background(), r, "10.88.0.0/16"); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(r.calls, "\n")
	if !strings.Contains(joined, "iptables -I DOCKER-USER -s 10.88.0.0/16 -j ACCEPT") || !strings.Contains(joined, "iptables -I DOCKER-USER -d 10.88.0.0/16 -j ACCEPT") {
		t.Errorf("rules not inserted:\n%s", joined)
	}
	// No Docker: nothing touched.
	r = &fakeRunner{fail: "DOCKER-USER"}
	if err := allowThroughDocker(context.Background(), r, "10.88.0.0/16"); err != nil || len(r.calls) != 1 {
		t.Errorf("without Docker: %v %v", err, r.calls)
	}
}

func TestAttachCleansUpOnFailure(t *testing.T) {
	r := &fakeRunner{}
	ip := netip.MustParsePrefix("10.88.1.2/24")
	if err := Attach(context.Background(), r, 4242, "kv0011223344", ip, netip.MustParseAddr("10.88.1.1")); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(r.calls, "\n")
	for _, want := range []string{
		"ip link add kv0011223344 type veth peer name kp0011223344 address 0a:58:0a:58:01:02",
		"ip link set kp0011223344 netns 4242",
		"nsenter --net=/proc/4242/ns/net ip addr add 10.88.1.2/24 dev eth0",
		"nsenter --net=/proc/4242/ns/net ip route add default via 10.88.1.1",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
	r = &fakeRunner{fail: "ip addr add"}
	if err := Attach(context.Background(), r, 4242, "kv0011223344", ip, netip.MustParseAddr("10.88.1.1")); err == nil {
		t.Fatal("failure not reported")
	}
	if last := r.calls[len(r.calls)-1]; last != "ip link del kv0011223344" {
		t.Errorf("veth not removed after failure; last call %q", last)
	}
}

func newTestNetwork(t *testing.T, r *fakeRunner) (*Network, *string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var dnsAddr string
	n, err := New(ctx, Options{Dir: t.TempDir(), HookBinary: "/usr/local/bin/kt", Runner: r,
		ListenDNS: func(addr string) (net.PacketConn, error) {
			dnsAddr = addr
			return net.ListenPacket("udp4", "127.0.0.1:0")
		}})
	if err != nil {
		t.Fatal(err)
	}
	return n, &dnsAddr
}

// lastFirewall is the last ruleset loaded.
func (f *fakeRunner) lastFirewall() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range slices.Backward(f.stdin) {
		if strings.Contains(s, "table bridge kontiner") {
			return s
		}
	}
	return ""
}

func TestNetworkAttachAndApply(t *testing.T) {
	ctx := context.Background()
	r := &fakeRunner{links: map[string]bool{}}
	n, dnsAddr := newTestNetwork(t, r)
	dir := t.TempDir()
	if _, err := n.Attach("redis-redis-1", "redis", dir); err == nil {
		t.Fatal("attached before the plan gave a subnet")
	}
	p := plan()
	if err := n.Apply(ctx, p); err != nil {
		t.Fatal(err)
	}
	if *dnsAddr != "10.88.1.1:53" {
		t.Errorf("dns listens on %q, want the gateway", *dnsAddr)
	}
	if fw := r.lastFirewall(); !strings.Contains(fw, "192.168.1.21") {
		t.Errorf("firewall not loaded with the peer:\n%s", fw)
	}
	calls := len(r.calls)
	if err := n.Apply(ctx, p); err != nil || len(r.calls) != calls {
		t.Errorf("unchanged plan touched the host again: %v %v", err, r.calls[calls:])
	}
	a, err := n.Attach("redis-redis-1", "redis", dir)
	if err != nil {
		t.Fatal(err)
	}
	if a.IP.String() != "10.88.1.2/24" || a.Gateway.String() != "10.88.1.1" || len(a.HostVeth) > 15 {
		t.Errorf("attachment %+v", a)
	}
	if strings.Join(a.HookArgs, " ") != "/usr/local/bin/kt worker net-attach --veth "+a.HostVeth+" --ip 10.88.1.2/24 --gateway 10.88.1.1" {
		t.Errorf("hook %q", a.HookArgs)
	}
	// It joined its Box's set before its process could start.
	if fw := r.lastFirewall(); !strings.Contains(fw, `comment "box redis"`) || !strings.Contains(fw, "elements = { 10.88.1.2 }") {
		t.Errorf("new instance not in its Box's set:\n%s", fw)
	}
	if err := n.Detach(ctx, "redis-redis-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := n.IP("redis-redis-1"); ok {
		t.Error("address kept after detach")
	}
	if fw := r.lastFirewall(); strings.Contains(fw, "10.88.1.2") {
		t.Errorf("detached instance still in a set:\n%s", fw)
	}
	if _, err := n.Attach("x", "Bad_Box", dir); err == nil {
		t.Error("invalid box accepted")
	}
	bad := plan()
	bad.Subnet = "8.8.8.0/24"
	if err := n.Apply(ctx, bad); err == nil {
		t.Error("invalid plan applied")
	}
}

// A firewall that cannot be loaded fails the attach and frees the address.
func TestAttachFailsWithoutFirewall(t *testing.T) {
	r := &fakeRunner{links: map[string]bool{}}
	n, _ := newTestNetwork(t, r)
	if err := n.Apply(context.Background(), plan()); err != nil {
		t.Fatal(err)
	}
	r.fail = "nft"
	if _, err := n.Attach("a-b-1", "b", t.TempDir()); err == nil {
		t.Fatal("attached without isolating the instance")
	}
	if _, ok := n.IP("a-b-1"); ok {
		t.Error("address leased after a failed attach")
	}
}

// query builds a DNS query for name and qtype.
func query(id uint16, name string, qtype uint16) []byte {
	q := []byte{byte(id >> 8), byte(id), 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, l := range strings.Split(name, ".") {
		q = append(q, byte(len(l)))
		q = append(q, l...)
	}
	q = append(q, 0, byte(qtype>>8), byte(qtype), 0, 1)
	return q
}

func TestDNS(t *testing.T) {
	// An upstream that answers everything with rcode 0 and a marker.
	up, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	defer up.Close()
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := up.ReadFrom(buf)
			if err != nil {
				return
			}
			resp := append([]byte(nil), buf[:n]...)
			resp[2] |= 0x80
			resp = append(resp, 'U', 'P')
			_, _ = up.WriteTo(resp, from)
		}
	}()
	d := &DNS{Upstreams: []string{up.LocalAddr().String()}}
	redisIP, webIP, outsider := netip.MustParseAddr("10.88.1.2"), netip.MustParseAddr("10.88.1.9"), netip.MustParseAddr("10.88.1.50")
	d.SetView(map[string][]string{"redis.redis": {"10.88.1.2", "10.88.2.7"}, "web.shop": {"10.88.1.9"}},
		map[netip.Addr]string{redisIP: "redis", netip.MustParseAddr("10.88.2.7"): "redis", webIP: "shop",
			netip.MustParseAddr("127.0.0.1"): "redis"}, nil)
	ctx := context.Background()

	check := func(from netip.Addr, name string, qtype uint16, rcode byte, answers int) []byte {
		t.Helper()
		r := d.answer(ctx, query(0x1234, name, qtype), from)
		if len(r) < 12 || r[0] != 0x12 || r[1] != 0x34 || r[2]&0x80 == 0 {
			t.Fatalf("%s from %s: bad reply %x", name, from, r)
		}
		if got := r[3] & 0x0f; got != rcode {
			t.Errorf("%s from %s: rcode %d, want %d", name, from, got, rcode)
		}
		if got := int(binary.BigEndian.Uint16(r[6:])); got != answers {
			t.Errorf("%s from %s: %d answers, want %d", name, from, got, answers)
		}
		return r
	}
	// Inside its own Box: full name, suffix, and short name.
	r := check(redisIP, "redis.redis", typeA, rcodeOK, 2)
	if ip := r[len(r)-4:]; !reflect.DeepEqual(ip, []byte{10, 88, 2, 7}) {
		t.Errorf("last answer %v", ip)
	}
	check(redisIP, "REDIS.redis.kontiner.internal", typeA, rcodeOK, 2) // case-insensitive, suffix
	check(redisIP, "redis", typeA, rcodeOK, 2)                         // short name in the own Box
	check(redisIP, "redis.kontiner.internal", typeA, rcodeOK, 2)       // via the search domain
	check(redisIP, "redis.redis", 28, rcodeOK, 0)                      // AAAA: name exists, no record
	check(redisIP, "nope.redis.kontiner.internal", typeA, rcodeNXName, 0)

	// Another Box's names do not exist for it, in any form.
	check(webIP, "redis.redis.kontiner.internal", typeA, rcodeNXName, 0)
	check(webIP, "redis.kontiner.internal", typeA, rcodeNXName, 0)
	check(webIP, "web", typeA, rcodeOK, 1) // its own
	if r := d.answer(ctx, query(1, "redis.redis", typeA), webIP); !strings.HasSuffix(string(r), "UP") {
		t.Errorf("another Box's bare name must be treated as an outside name (relayed): %q", r)
	}
	// An address in no Box (the host, a stranger) gets no internal names.
	check(outsider, "redis.redis.kontiner.internal", typeA, rcodeNXName, 0)

	if r := d.answer(ctx, query(1, "example.com", typeA), redisIP); !strings.HasSuffix(string(r), "UP") {
		t.Errorf("other names not relayed upstream: %q", r)
	}
	d.Upstreams = nil
	check(redisIP, "example.com", typeA, rcodeFail, 0)
	if d.answer(ctx, []byte{1, 2, 3}, redisIP) != nil {
		t.Error("garbage answered")
	}

	// Over a real socket: the asker is identified by its source address.
	conn, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go d.Serve(sctx, conn)
	c, _ := net.Dial("udp4", conn.LocalAddr().String())
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = c.Write(query(7, "redis", typeA))
	buf := make([]byte, 512)
	if n, err := c.Read(buf); err != nil || binary.BigEndian.Uint16(buf[6:n]) != 2 {
		t.Errorf("served answer: %v %x", err, buf[:n])
	}
}

func TestHostResolvers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resolv.conf")
	_ = writeFile(path, "# x\nnameserver 127.0.0.53\nnameserver 2001:db8::1\nsearch lan\n")
	if got := HostResolvers(path); !reflect.DeepEqual(got, []string{"127.0.0.53:53", "[2001:db8::1]:53"}) {
		t.Errorf("got %v", got)
	}
	if !strings.Contains(ResolvConf(netip.MustParseAddr("10.88.1.1")), "nameserver 10.88.1.1\nsearch kontiner.internal") {
		t.Error("resolv.conf")
	}
}

func TestProxy(t *testing.T) {
	// Two backends that identify themselves.
	backend := func(id string) string {
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_, _ = io.WriteString(c, id)
				c.Close()
			}
		}()
		return ln.Addr().String()
	}
	a, b := backend("A"), backend("B")
	dead := "127.0.0.1:1" // refuses
	p := &Proxy{ListenHost: "127.0.0.1", Dial: func(ctx context.Context, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}}
	defer p.Close()
	port := freePort(t)
	if err := p.Sync([]NodePort{{Port: port, Box: "redis", Service: "redis", Endpoints: []string{a, b, dead}}}); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for i := 0; i < 6; i++ {
		seen[get(t, port)]++
	}
	if seen["A"] == 0 || seen["B"] == 0 || seen[""] != 0 {
		t.Errorf("round robin over live endpoints, skipping the dead one: %v", seen)
	}
	// Endpoints change without reopening the port.
	_ = p.Sync([]NodePort{{Port: port, Box: "redis", Service: "redis", Endpoints: []string{b}}})
	if got := get(t, port); got != "B" {
		t.Errorf("after update got %q", got)
	}
	// Gone from the plan: closed.
	_ = p.Sync(nil)
	if len(p.Ports()) != 0 {
		t.Errorf("ports still open: %v", p.Ports())
	}
	if c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", itoa(port)), time.Second); err == nil {
		c.Close()
		t.Error("closed NodePort still accepts")
	}
}

func get(t *testing.T, port int) string {
	t.Helper()
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", itoa(port)), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	b, _ := io.ReadAll(c)
	return string(b)
}
