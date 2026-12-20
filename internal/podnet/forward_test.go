package podnet

import (
	"context"
	"net"
	"strings"
	"testing"
)

func kernelNetwork(t *testing.T, mode string) (*Network, *fakeRunner) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r := &fakeRunner{links: map[string]bool{}}
	n, err := New(ctx, Options{Dir: t.TempDir(), HookBinary: "/usr/local/bin/kt", Runner: r, NodePortMode: mode,
		ListenDNS: func(string) (net.PacketConn, error) { return net.ListenPacket("udp4", "127.0.0.1:0") }})
	if err != nil {
		t.Fatal(err)
	}
	n.proxy.ListenHost = "127.0.0.1"
	n.ipForward = func() bool { return true }
	return n, r
}

func (f *fakeRunner) lastForward() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	last := ""
	for _, s := range f.stdin {
		if strings.Contains(s, "table inet "+ForwardTable) {
			last = s
		}
	}
	return last
}

func TestForwardRuleset(t *testing.T) {
	rules := ForwardRuleset([]NodePort{
		{Port: 30080, Box: "web", Service: "web", Endpoints: []string{"10.88.2.3:8080", "10.88.1.2:8080"}},
		{Port: 30081, Box: "web", Service: "none"},
		{Port: 443, Box: "ingress", Service: "https", Endpoints: []string{"10.88.1.4:8443"}, ProxyProtocol: true},
	})
	for _, want := range []string{
		"numgen inc mod 2 map { 0 : 10.88.1.2 . 8080, 1 : 10.88.2.3 . 8080 }",
		"tcp dport vmap { 30080 : jump port30080 }",
		"ip daddr != 127.0.0.0/8",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("missing %q in:\n%s", want, rules)
		}
	}
	// The proxy keeps ports without endpoints and PROXY protocol ports.
	if strings.Contains(rules, "30081") || strings.Contains(rules, "8443") {
		t.Errorf("forwards a port the proxy must handle:\n%s", rules)
	}
	if empty := ForwardRuleset(nil); strings.Contains(empty, "chain") {
		t.Errorf("no ports must remove the table:\n%s", empty)
	}
}

// A local instance leaves the kernel's rotation when it is detached, not
// with the master's next plan; the listener stays as the fallback.
func TestKernelNodePorts(t *testing.T) {
	ctx := context.Background()
	n, r := kernelNetwork(t, NodePortKernel)
	p := plan()
	if err := n.Apply(ctx, p); err != nil {
		t.Fatal(err)
	}
	a, err := n.Attach("web-web-1", "web", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	port, local := freeNodePort(t), a.IP.Addr().String()
	p.NodePorts = []NodePort{{Port: port, Box: "web", Service: "web", Endpoints: []string{local + ":80", "10.88.2.9:80"}}}
	if err := n.Apply(ctx, p); err != nil {
		t.Fatal(err)
	}
	if fw := r.lastForward(); !strings.Contains(fw, local+" . 80") || !strings.Contains(fw, "10.88.2.9 . 80") {
		t.Errorf("endpoints not forwarded:\n%s", fw)
	}
	if strings.Count(r.lastFirewall(), "ct status dnat") != 2 {
		t.Errorf("firewall does not let forwarded connections in:\n%s", r.lastFirewall())
	}
	if got := n.NodePorts(); len(got) != 1 || got[0] != port {
		t.Errorf("listeners %v, want %d", got, port)
	}
	if err := n.Detach(ctx, "web-web-1"); err != nil {
		t.Fatal(err)
	}
	if fw := r.lastForward(); strings.Contains(fw, local+" . 80") || !strings.Contains(fw, "10.88.2.9 . 80") {
		t.Errorf("detached instance still in rotation:\n%s", fw)
	}
	if len(p.NodePorts[0].Endpoints) != 2 {
		t.Error("changed the caller's plan")
	}
	// A failed load is reported and tried again.
	r.fail = "nft"
	p.NodePorts = nil
	if err := n.Apply(ctx, p); err == nil {
		t.Error("failed load not reported")
	}
	r.fail = ""
	if err := n.Apply(ctx, p); err != nil || strings.Contains(r.lastForward(), "chain") {
		t.Errorf("ports not removed: %v\n%s", err, r.lastForward())
	}
}

// Proxy mode forwards nothing in the kernel and clears an earlier run's table.
func TestProxyModeClearsKernelNodePorts(t *testing.T) {
	n, r := kernelNetwork(t, "")
	p := plan()
	p.NodePorts = []NodePort{{Port: freeNodePort(t), Box: "web", Service: "web", Endpoints: []string{"10.88.2.9:80"}}}
	if err := n.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if fw := r.lastForward(); !strings.Contains(fw, "delete table") || strings.Contains(fw, "chain") {
		t.Errorf("forwarding table:\n%s", fw)
	}
	if strings.Contains(r.lastFirewall(), "ct status dnat") {
		t.Error("firewall accepts forwarded connections in proxy mode")
	}
	if _, err := New(context.Background(), Options{Dir: t.TempDir(), NodePortMode: "fast"}); err == nil {
		t.Error("unknown mode accepted")
	}
}

// Without IP forwarding the kernel would drop clients from other hosts, so
// the proxy keeps the ports until it is turned on.
func TestKernelNodePortsNeedForwarding(t *testing.T) {
	n, r := kernelNetwork(t, NodePortKernel)
	n.ipForward = func() bool { return false }
	p := plan()
	p.NodePorts = []NodePort{{Port: freeNodePort(t), Box: "web", Service: "web", Endpoints: []string{"10.88.2.9:80"}}}
	if err := n.Apply(context.Background(), p); err == nil || r.lastForward() != "" || len(n.NodePorts()) != 1 {
		t.Errorf("err %v, listeners %v, rules:\n%s", err, n.NodePorts(), r.lastForward())
	}
	n.ipForward = func() bool { return true }
	if err := n.Apply(context.Background(), p); err != nil || !strings.Contains(r.lastForward(), "10.88.2.9") {
		t.Errorf("not forwarded once enabled: %v", err)
	}
}
