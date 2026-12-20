package master

import (
	"bytes"
	"crypto/tls"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/podnet"
	"github.com/savana-id/kontiner/sdk"
)

func TestNodeSubnets(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 4000), node("c", 4000))
	seen := map[string]string{}
	for _, n := range []string{"a", "b", "c", "a"} {
		sn, err := l.m.NodeSubnet(n)
		if err != nil {
			t.Fatal(err)
		}
		if prev, ok := seen[n]; ok && prev != sn {
			t.Errorf("%s moved from %s to %s", n, prev, sn)
		}
		for other, s := range seen {
			if other != n && s == sn {
				t.Errorf("%s and %s share %s", n, other, sn)
			}
		}
		seen[n] = sn
	}
	if seen["a"] != "10.88.0.0/24" || seen["b"] != "10.88.1.0/24" || seen["c"] != "10.88.2.0/24" {
		t.Errorf("subnets %v", seen)
	}
}

// web is a Box with a NodePort Service.
func web(box, nodePort string) string {
	return `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: ` + box + `}
spec: {members: [{kind: Workload, name: web}, {kind: Service, name: web}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:1
  replicas: 2
  resources: {requests: {cpu: 100m, memory: 64Mi}}
---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata: {name: web}
spec: {workload: web, protocol: tcp, port: 80, targetPort: 8080, type: NodePort` + nodePort + `}
`
}

func TestNetworkPlan(t *testing.T) {
	a, b := node("a", 4000), node("b", 4000)
	a.Address, b.Address = "192.168.1.20", "192.168.1.21"
	l := newLab(t, a, b)
	if op := l.until(l.applyDoc(web("shop", "")).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
	p, err := l.m.NetworkPlan("a")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("plan does not validate: %v\n%+v", err, p)
	}
	if p.Subnet != "10.88.0.0/24" || !reflect.DeepEqual(p.Peers, []podnet.Peer{{Node: "b", Address: "192.168.1.21", Subnet: "10.88.1.0/24"}}) {
		t.Errorf("subnet %s peers %+v", p.Subnet, p.Peers)
	}
	ips := p.Names["web.shop"]
	if len(ips) != 2 {
		t.Fatalf("names %v", p.Names)
	}
	if len(p.NodePorts) != 1 || p.NodePorts[0].Port != podnet.NodePortMin || len(p.NodePorts[0].Endpoints) != 2 ||
		!strings.HasSuffix(p.NodePorts[0].Endpoints[0], ":8080") {
		t.Errorf("nodePorts %+v", p.NodePorts)
	}
	if got := p.Boxes["shop"]; !reflect.DeepEqual(got, ips) {
		t.Errorf("box membership %v, want the instances %v", p.Boxes, ips)
	}
	// Every worker opens the NodePort, wherever the instances run.
	if pb, _ := l.m.NetworkPlan("b"); len(pb.NodePorts) != 1 || pb.Peers[0].Node != "a" {
		t.Errorf("b's plan %+v", pb)
	}
	// The listing shows addresses and the port.
	insts, _ := l.m.ListInstances()
	for _, in := range insts {
		if in.IP == "" {
			t.Errorf("instance %s has no IP in the listing", in.ID)
		}
	}
	svcs, _ := l.m.ListServices()
	if len(svcs) != 1 || svcs[0].Type != "NodePort" || svcs[0].NodePort != podnet.NodePortMin {
		t.Errorf("services %+v", svcs)
	}

	// A stopped instance leaves the name at once.
	all, revs, _ := l.m.assignments()
	for id, as := range all {
		_ = l.m.stop(as, revs[id])
		break
	}
	if p, _ := l.m.NetworkPlan("a"); len(p.Names["web.shop"]) != 1 || len(p.NodePorts[0].Endpoints) != 1 {
		t.Errorf("stopping instance still served: %v %v", p.Names, p.NodePorts)
	}
}

func TestNodePortReservation(t *testing.T) {
	l := newLab(t, node("a", 8000))
	if op := l.until(l.applyDoc(web("one", ", nodePort: 30080")).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply one: %s %s", op.Phase, op.Reason)
	}
	// Another Box asking for the same port fails, naming the owner.
	op := l.until(l.applyDoc(web("two", ", nodePort: 30080")).ID, nil)
	if op.Phase != operation.Failed || !strings.Contains(op.Reason, "nodePort 30080 is used by Service one/web") {
		t.Fatalf("conflict: %s %s", op.Phase, op.Reason)
	}
	// Without a port it gets the lowest free one.
	if op := l.until(l.applyDoc(web("two", "")).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply two: %s %s", op.Phase, op.Reason)
	}
	ports, _ := l.m.nodePorts()
	if !reflect.DeepEqual(ports, map[string]int{"one/web": 30080, "two/web": 30000}) {
		t.Fatalf("ports %v", ports)
	}
	// The port stays across updates; changing it frees the old one.
	l.until(l.applyDoc(web("two", "")).ID, nil)
	l.until(l.applyDoc(web("one", ", nodePort: 30090")).ID, nil)
	if ports, _ = l.m.nodePorts(); !reflect.DeepEqual(ports, map[string]int{"one/web": 30090, "two/web": 30000}) {
		t.Fatalf("after change %v", ports)
	}
	// No longer NodePort: freed. Box deleted: freed.
	l.until(l.applyDoc(strings.Replace(web("one", ""), ", type: NodePort", "", 1)).ID, nil)
	del, err := l.m.DeleteBox("two", "", "ops")
	if err != nil {
		t.Fatal(err)
	}
	l.until(del.ID, nil)
	if ports, _ = l.m.nodePorts(); len(ports) != 0 {
		t.Errorf("ports left %v", ports)
	}
}

// Node addresses must be reported before a worker is routed to.
func TestNetworkPlanSkipsPeersWithoutAddress(t *testing.T) {
	l := newLab(t, node("a", 4000), cluster.Node{Name: "b", Allocatable: cluster.Resources{CPUMillis: 1000, MemBytes: 1 << 30}})
	_, _ = l.m.NodeSubnet("b")
	if p, err := l.m.NetworkPlan("a"); err != nil || len(p.Peers) != 0 {
		t.Errorf("peer without an address routed: %+v %v", p.Peers, err)
	}
}

// Two Boxes: each instance address is in exactly its own Box's set, and
// a not-yet-ready instance is a member (it must reach its database) but
// has no name.
func TestNetworkPlanBoxMembership(t *testing.T) {
	l := newLab(t, node("a", 8000))
	if op := l.until(l.applyDoc(web("one", "")).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply one: %s %s", op.Phase, op.Reason)
	}
	l.behave["slow"] = "slow" // never ready
	l.applyDoc(strings.Replace(web("two", ""), "web:1", "web:slow", 1))
	for i := 0; i < 4; i++ {
		l.step()
	}
	p, err := l.m.NetworkPlan("a")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Boxes["one"]) != 2 || len(p.Boxes["two"]) != 2 {
		t.Fatalf("boxes %v", p.Boxes)
	}
	for _, ip := range p.Boxes["one"] {
		if slices.Contains(p.Boxes["two"], ip) {
			t.Errorf("%s in both Boxes", ip)
		}
	}
	if _, ok := p.Names["web.two"]; ok {
		t.Errorf("not-ready instances named: %v", p.Names)
	}
}

// ingressBox is a minimal version of what kt setup traefik applies.
const ingressBox = `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: traefik}
spec: {members: [{kind: Workload, name: traefik}, {kind: Service, name: web}, {kind: Service, name: websecure}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: traefik}
spec:
  image: docker.io/library/traefik:v3.6
  replicas: 1
  resources: {requests: {cpu: 100m, memory: 64Mi}}
---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata: {name: web}
spec: {workload: traefik, protocol: tcp, port: 8000, targetPort: 8000, type: HostPort, hostPort: 80}
---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata: {name: websecure}
spec: {workload: traefik, protocol: tcp, port: 8443, targetPort: 8443, type: HostPort, hostPort: 443}
`

func TestNetworkPlanIngress(t *testing.T) {
	a, b := node("a", 4000), node("b", 4000)
	a.Address, b.Address = "192.168.1.20", "192.168.1.21"
	a.SystemWorker = true // the master's own worker: system Boxes go there
	l := newLab(t, a, b)
	if !SystemBox(IngressBox) {
		t.Fatal("the ingress Box must be a system Box")
	}
	doc := strings.Replace(shop("1", 2, ""), "{kind: Service, name: web}]", "{kind: Service, name: web}, {kind: Ingress, name: web}]", 1) +
		"---\napiVersion: kontiner.io/v1alpha1\nkind: Ingress\nmetadata: {name: web}\nspec: {host: shop.lab.example, path: /, service: web, tlsRef: shop-tls}\n"
	// Without a controller: no host ports, no exception to Box isolation.
	if op := l.until(l.applyDoc(doc).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply shop: %s %s", op.Phase, op.Reason)
	}
	if p, _ := l.m.NetworkPlan("a"); p.Ingress != nil || len(p.HostPorts) != 0 {
		t.Fatalf("no controller yet, but plan has %+v %+v", p.Ingress, p.HostPorts)
	}
	if op := l.until(l.applyDoc(ingressBox).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply traefik: %s %s", op.Phase, op.Reason)
	}
	pa, err := l.m.NetworkPlan("a")
	if err != nil {
		t.Fatal(err)
	}
	if err := pa.Validate(); err != nil {
		t.Fatalf("plan does not validate: %v\n%+v", err, pa)
	}
	// Traefik runs on the system worker a: a opens 80 and 443 with the
	// PROXY protocol, to Traefik's ports.
	if len(pa.HostPorts) != 2 || pa.HostPorts[0].Port != 80 || pa.HostPorts[1].Port != 443 || !pa.HostPorts[0].ProxyProtocol ||
		len(pa.HostPorts[0].Endpoints) != 1 || !strings.HasSuffix(pa.HostPorts[1].Endpoints[0], ":8443") {
		t.Errorf("host ports %+v", pa.HostPorts)
	}
	// Traefik may reach exactly the Ingress backends, on every worker.
	traefikIPs := pa.Boxes[IngressBox]
	if pa.Ingress == nil || !reflect.DeepEqual(pa.Ingress.Sources, traefikIPs) || len(pa.Ingress.Backends) != 2 {
		t.Fatalf("ingress access %+v (traefik %v)", pa.Ingress, traefikIPs)
	}
	for _, be := range pa.Ingress.Backends {
		if !strings.HasSuffix(be, ":8080") {
			t.Errorf("backend %s is not on the Service's targetPort", be)
		}
	}
	pb, _ := l.m.NetworkPlan("b")
	if len(pb.HostPorts) != 0 || pb.Ingress == nil || len(pb.Ingress.Backends) != 2 {
		t.Errorf("b runs no Traefik: no host ports, but the same access: %+v %+v", pb.HostPorts, pb.Ingress)
	}
}

func TestIngressTLS(t *testing.T) {
	l := newLab(t, node("a", 4000))
	routes := []IngressRoute{
		{Box: "shop", Ingress: "web", Host: "shop.lab.example", TLSRef: "shop-tls"},
		{Box: "shop", Ingress: "api", Host: "shop.lab.example", TLSRef: "shop-tls"}, // same host: once
		{Box: "blog", Ingress: "web", Host: "blog.lab.example", TLSRef: "missing"},
		{Box: "plain", Ingress: "web", Host: "plain.lab.example"},
	}
	if _, err := l.m.PutSecret("shop", "shop-tls", "ops", sdk.SecretUpdate{Values: map[string][]byte{TLSCertKey: []byte("CERT"), TLSKeyKey: []byte("KEY")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.m.PutSecret("news", "news-tls", "ops", sdk.SecretUpdate{Values: map[string][]byte{"other": []byte("x")}}); err != nil {
		t.Fatal(err)
	}
	routes = append(routes, IngressRoute{Box: "news", Ingress: "web", Host: "news.lab.example", TLSRef: "news-tls"})
	pairs, notes := l.m.IngressTLS(routes)
	// shop keeps its own pair; blog's missing Secret is generated; news's
	// existing Secret without the keys is not touched.
	if len(pairs) != 2 || pairs[0].Host != "shop.lab.example" || string(pairs[0].Cert) != "CERT" || string(pairs[0].Key) != "KEY" {
		t.Fatalf("pairs %+v", pairs)
	}
	if pairs[1].Host != "blog.lab.example" || !certCovers(pairs[1].Cert, []string{"blog.lab.example"}, time.Now()) {
		t.Errorf("blog pair %+v", pairs[1])
	}
	if _, err := tls.X509KeyPair(pairs[1].Cert, pairs[1].Key); err != nil {
		t.Errorf("generated pair: %v", err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "news/web") {
		t.Errorf("notes %v", notes)
	}

	// Unchanged on the next poll.
	again, _ := l.m.IngressTLS(routes)
	if !bytes.Equal(again[1].Cert, pairs[1].Cert) {
		t.Error("generated certificate regenerated without need")
	}
	// A new host on the same tlsRef renews it to cover both.
	routes = append(routes, IngressRoute{Box: "blog", Ingress: "www", Host: "www.blog.lab.example", TLSRef: "missing"})
	again, _ = l.m.IngressTLS(routes)
	if !certCovers(again[1].Cert, []string{"blog.lab.example", "www.blog.lab.example"}, time.Now()) {
		t.Error("generated certificate does not cover the new host")
	}
	// A plugin sync replaces the generated Secret, which then stays.
	if _, err := l.m.PutSecret("blog", "missing", "box:vault", sdk.SecretUpdate{Values: map[string][]byte{TLSCertKey: []byte("VC"), TLSKeyKey: []byte("VK")}, Source: "v", SourceVersion: 1}); err != nil {
		t.Fatal(err)
	}
	again, _ = l.m.IngressTLS(routes)
	if string(again[1].Cert) != "VC" {
		t.Errorf("plugin certificate replaced: %q", again[1].Cert)
	}
}

// dataBox shares its postgres Service with shareWith, and keeps its
// backup workload private.
func dataBox(shareWith string) string {
	return `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: data}
spec: {members: [{kind: Workload, name: postgres}, {kind: Workload, name: backup}, {kind: Service, name: db}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: postgres}
spec:
  image: docker.io/library/postgres:17
  replicas: 1
  resources: {requests: {cpu: 100m, memory: 64Mi}}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: backup}
spec:
  image: registry.lab.example/backup:1
  replicas: 1
  resources: {requests: {cpu: 100m, memory: 64Mi}}
---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata: {name: db}
spec: {workload: postgres, protocol: tcp, port: 5432, targetPort: 5432` + shareWith + `}
`
}

func TestNetworkPlanSharedService(t *testing.T) {
	a, b := node("a", 8000), node("b", 8000)
	a.Address, b.Address = "192.168.1.20", "192.168.1.21"
	l := newLab(t, a, b)
	if op := l.until(l.applyDoc(dataBox("")).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply data: %s %s", op.Phase, op.Reason)
	}
	if p, _ := l.m.NetworkPlan("a"); len(p.Shared) != 0 {
		t.Fatalf("nothing shared yet: %+v", p.Shared)
	}
	if op := l.until(l.applyDoc(dataBox(", shareWith: [shop, blog]")).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("share data: %s %s", op.Phase, op.Reason)
	}
	for _, n := range []string{"a", "b"} { // every worker gets it
		p, err := l.m.NetworkPlan(n)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Validate(); err != nil {
			t.Fatalf("plan does not validate: %v\n%+v", err, p.Shared)
		}
		if len(p.Shared) != 1 {
			t.Fatalf("%s: shared %+v", n, p.Shared)
		}
		sh := p.Shared[0]
		if sh.Name() != "db.data" || sh.Port != 5432 || !reflect.DeepEqual(sh.Clients, []string{"blog", "shop"}) {
			t.Errorf("%s: shared %+v", n, sh)
		}
		// Only the postgres instance, not the backup workload's.
		if want := p.Names["postgres.data"]; len(want) != 1 || !reflect.DeepEqual(sh.Ready, want) || !reflect.DeepEqual(sh.Addresses, want) {
			t.Errorf("%s: shared addresses %v ready %v, want %v (backup %v)", n, sh.Addresses, sh.Ready, want, p.Names["backup.data"])
		}
	}
}

// During a rolling update the NodePort keeps sending to the old instances,
// on the port of their own revision, while new ones take over.
func TestNodePortServesThroughUpdate(t *testing.T) {
	l := newLab(t, node("a", 4000))
	if op := l.until(l.applyDoc(web("shop", "")).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
	endpoints := func() []string {
		t.Helper()
		p, err := l.m.NetworkPlan("a")
		if err != nil {
			t.Fatal(err)
		}
		return p.NodePorts[0].Endpoints
	}
	before := endpoints()
	op := l.applyDoc(strings.NewReplacer("web:1", "web:2", "targetPort: 8080", "targetPort: 9090").Replace(web("shop", "")))
	if got := endpoints(); len(before) != 2 || !reflect.DeepEqual(got, before) {
		t.Errorf("endpoints right after the update began: %v, want the old %v", got, before)
	}
	if op := l.until(op.ID, func() {
		if len(endpoints()) == 0 {
			t.Error("no endpoint during the update")
		}
	}); op.Phase != operation.Succeeded {
		t.Fatalf("update: %s %s", op.Phase, op.Reason)
	}
	if got := endpoints(); len(got) != 2 || !strings.HasSuffix(got[0], ":9090") || !strings.HasSuffix(got[1], ":9090") {
		t.Errorf("endpoints after the update %v", got)
	}
}
