package master

import (
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/operation"
)

const webIngress = `---
apiVersion: kontiner.io/v1alpha1
kind: Ingress
metadata: {name: web}
spec: {host: shop.lab.example, path: /, service: web, tlsRef: shop/tls}
`

// A node that stops reporting gets no traffic while another one has a ready
// instance, keeps its place in the firewall, and returns with its heartbeat.
func TestSilentNodeGetsNoTraffic(t *testing.T) {
	a, b := node("a", 4000), node("b", 4000)
	a.Address, b.Address = "192.168.1.20", "192.168.1.21"
	l := newLab(t, a, b)
	doc := strings.Replace(web("shop", ""), "{kind: Service, name: web}]", "{kind: Service, name: web}, {kind: Ingress, name: web}]", 1) + webIngress
	if op := l.until(l.applyDoc(doc).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
	now := l.now
	l.m.started, l.m.clock = now.Add(-time.Hour), func() time.Time { return now }
	check := func(when string, want int) {
		t.Helper()
		p, err := l.m.NetworkPlan("a")
		if err != nil {
			t.Fatal(err)
		}
		c, err := l.m.IngressConfig()
		if err != nil {
			t.Fatal(err)
		}
		if n, e, r := len(p.Names["web.shop"]), len(p.NodePorts[0].Endpoints), len(c.Routes[0].Backends); n != want || e != want || r != want {
			t.Errorf("%s: %d names, %d endpoints, %d ingress backends, want %d", when, n, e, r, want)
		}
		if len(p.Boxes["shop"]) != 2 || len(p.Peers) != 1 {
			t.Errorf("%s: firewall members %v, peers %v", when, p.Boxes, p.Peers)
		}
	}
	beat := func(name string) {
		t.Helper()
		if _, err := l.m.Nodes.Heartbeat(name, now); err != nil {
			t.Fatal(err)
		}
	}
	beat("a")
	beat("b")
	check("both report", 2)
	now = now.Add(HeartbeatGrace)
	beat("a")
	check("b silent for the grace period", 2)
	now = now.Add(time.Second)
	check("b silent for longer", 1)

	// After a restart, the master waits for the workers before it judges.
	l.m.started = now
	check("master just started", 2)
	l.m.started = now.Add(-time.Hour)

	// With nothing better, instances on silent nodes stay in use.
	now = now.Add(HeartbeatGrace)
	check("both silent", 2)

	beat("a")
	check("a is back", 1)
	beat("b")
	check("b is back", 2)
}
