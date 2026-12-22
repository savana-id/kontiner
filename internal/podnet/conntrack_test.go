package podnet

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

// tracking lists the tracking rulesets loaded.
func (f *fakeRunner) tracking() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range f.stdin {
		if strings.Contains(s, "table inet "+TrackingTable) {
			out = append(out, s)
		}
	}
	return out
}

// The tracking table follows the proxied ports and is left alone while
// they stay the same, even when endpoints change.
func TestTrackingFollowsPorts(t *testing.T) {
	ctx := context.Background()
	r := &fakeRunner{links: map[string]bool{}}
	n, _ := newTestNetwork(t, r)
	n.proxy.ListenHost = "127.0.0.1"
	p := plan()
	p.NodePorts, p.HostPorts = nil, nil
	apply := func(want int) string {
		t.Helper()
		if err := n.Apply(ctx, p); err != nil {
			t.Fatal(err)
		}
		got := r.tracking()
		if len(got) != want {
			t.Fatalf("tracking loaded %d times, want %d", len(got), want)
		}
		return got[want-1]
	}
	apply(1) // clears what an earlier run left
	port := freeNodePort(t)
	p.NodePorts = []NodePort{{Port: port, Box: "redis", Service: "redis", Endpoints: []string{"10.88.1.2:6379"}}}
	if rules := apply(2); !strings.Contains(rules, "elements = { "+itoa(port)+" }") {
		t.Errorf("port not in the ruleset:\n%s", rules)
	}
	if rules := apply(2); strings.Count(rules, "syn_sent: 3,") != 2 {
		t.Errorf("unanswered connections stick to their instance:\n%s", rules)
	}
	p.NodePorts = []NodePort{{Port: port, Box: "redis", Service: "redis", Endpoints: []string{"10.88.1.3:6379"}}}
	apply(2)
	// A worker that joins forwards NodePort connections to instances here.
	p.Peers = append(p.Peers, Peer{Node: "c", Address: "192.168.1.22", Subnet: "10.88.3.0/24"})
	if rules := apply(3); !strings.Contains(rules, `ct state new ip saddr { 192.168.1.21, 192.168.1.22 } ip daddr `+p.Subnet+` meta l4proto tcp ct timeout set "proxied4"`) {
		t.Errorf("connections from other workers keep the host's timeouts:\n%s", rules)
	}
	p.Peers = nil
	if rules := apply(4); strings.Contains(rules, "ip saddr") {
		t.Errorf("rule for other workers without any:\n%s", rules)
	}
	p.NodePorts = nil
	if rules := apply(5); strings.Contains(rules, "chain") {
		t.Errorf("table not removed with the last port:\n%s", rules)
	}
}

// A kernel that cannot shorten the timeouts still gets its firewall and
// NodePorts.
func TestTrackingIsOptional(t *testing.T) {
	r := &fakeRunner{links: map[string]bool{}}
	n, _ := newTestNetwork(t, r)
	n.runner = noTracking{r}
	n.proxy.ListenHost = "127.0.0.1"
	p := plan()
	port := freeNodePort(t)
	p.NodePorts = []NodePort{{Port: port, Box: "redis", Service: "redis", Endpoints: []string{"10.88.1.2:6379"}}}
	if err := n.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if got := n.NodePorts(); len(got) != 1 || got[0] != port {
		t.Errorf("ports %v, want %d", got, port)
	}
	if !strings.Contains(r.lastFirewall(), "table inet kontiner {") {
		t.Error("firewall not loaded")
	}
}

type noTracking struct{ *fakeRunner }

func (f noTracking) Run(ctx context.Context, stdin, name string, args ...string) ([]byte, error) {
	if strings.Contains(stdin, TrackingTable) {
		return nil, exec.ErrNotFound
	}
	return f.fakeRunner.Run(ctx, stdin, name, args...)
}
