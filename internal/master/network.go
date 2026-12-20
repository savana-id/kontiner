package master

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/podnet"
	"github.com/savana-id/kontiner/internal/store"
)

// The instance network: the master splits the cluster range into one /24
// per worker, names every workload WORKLOAD.BOX, and reserves a NodePort
// for each Service of type NodePort. Workers get all of it in their plan.

func subnetKey(node string) string { return "netsubnet/" + node }
func subnetIndexKey(i int) string  { return fmt.Sprintf("netsubnetidx/%05d", i) }
func nodePortKey(port int) string  { return "nodeport/" + strconv.Itoa(port) }

// ClusterCIDR is the private range instance addresses come from.
func (m *Master) ClusterCIDR() string { return podnet.DefaultClusterCIDR }

// NodeSubnet returns node's instance subnet, giving it the lowest free one
// the first time. Each subnet is claimed with a create-only write, so two
// nodes never share one.
func (m *Master) NodeSubnet(node string) (string, error) {
	if it, err := m.KV.Get(subnetKey(node)); err == nil {
		return string(it.Value), nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	taken, err := m.KV.List("netsubnetidx/")
	if err != nil {
		return "", err
	}
	for i := 0; ; i++ {
		sn, err := podnet.SubnetAt(m.ClusterCIDR(), i)
		if err != nil {
			return "", fmt.Errorf("no free worker subnet left: %w", err)
		}
		if _, ok := taken[subnetIndexKey(i)]; ok {
			continue
		}
		if _, err := m.KV.Put(subnetIndexKey(i), []byte(node), 0); errors.Is(err, store.ErrConflict) {
			continue // claimed meanwhile
		} else if err != nil {
			return "", err
		}
		if _, err := m.KV.Put(subnetKey(node), []byte(sn.String()), 0); err != nil {
			_ = m.KV.Delete(subnetIndexKey(i), -1)
			if errors.Is(err, store.ErrConflict) { // a concurrent call for this node won
				return m.NodeSubnet(node)
			}
			return "", err
		}
		return sn.String(), nil
	}
}

// NetworkPlan is what node needs to wire its instances.
func (m *Master) NetworkPlan(node string) (podnet.Plan, error) {
	subnet, err := m.NodeSubnet(node)
	if err != nil {
		return podnet.Plan{}, err
	}
	p := podnet.Plan{ClusterCIDR: m.ClusterCIDR(), Subnet: subnet, Names: map[string][]string{}, Boxes: map[string][]string{}}
	subnets, err := m.KV.List("netsubnet/")
	if err != nil {
		return p, err
	}
	nodes, _, err := m.nodeMap()
	if err != nil {
		return p, err
	}
	for k, it := range subnets {
		name := strings.TrimPrefix(k, "netsubnet/")
		n, ok := nodes[name]
		if name == node || !ok || n.Address == "" {
			continue // a worker that never reported an address has no route yet
		}
		if a, err := netip.ParseAddr(n.Address); err != nil || !a.Is4() {
			continue
		}
		p.Peers = append(p.Peers, podnet.Peer{Node: name, Address: n.Address, Subnet: string(it.Value)})
	}
	sort.Slice(p.Peers, func(i, j int) bool { return p.Peers[i].Node < p.Peers[j].Node })

	s, err := m.snapshot()
	if err != nil {
		return p, err
	}
	for _, a := range s.all {
		if ip := instanceIP(a, s.nodes); ip != "" {
			name := podnet.Name(a.Workload, a.Box)
			p.Names[name] = append(p.Names[name], ip)
		}
		// Box membership counts every running instance, ready or not: one
		// that is starting must already reach its database.
		if ip := runningIP(a, s.nodes); ip != "" {
			p.Boxes[a.Box] = append(p.Boxes[a.Box], ip)
		}
	}
	for _, ips := range p.Names {
		sort.Strings(ips)
	}
	for _, ips := range p.Boxes {
		sort.Strings(ips)
	}
	ports, err := m.nodePorts()
	if err != nil {
		return p, err
	}
	for _, rec := range s.boxes {
		for _, sv := range rec.Bundle.Services {
			port, ok := ports[rec.Name+"/"+sv.Name]
			if !ok || sv.Spec.Type != manifest.ServiceTypeNodePort {
				continue
			}
			np := podnet.NodePort{Port: port, Box: rec.Name, Service: sv.Name, Endpoints: m.serviceEndpoints(rec, sv, s)}
			p.NodePorts = append(p.NodePorts, np)
		}
	}
	sort.Slice(p.NodePorts, func(i, j int) bool { return p.NodePorts[i].Port < p.NodePorts[j].Port })
	p.Shared = sharedServices(s)
	if err := m.ingressPlan(&p, node, s); err != nil {
		return p, err
	}
	return p, nil
}

// sharedServices lists the Services shared with other Boxes and their
// instances: running ones for the firewall (a starting replica is let
// through before it is ready, as within its own Box), ready ones for DNS.
func sharedServices(s snapshot) []podnet.SharedService {
	var out []podnet.SharedService
	for _, rec := range s.boxes {
		for _, sv := range rec.Bundle.Services {
			if len(sv.Spec.ShareWith) == 0 || sv.Spec.Type == manifest.ServiceTypeHostPort {
				continue
			}
			sh := podnet.SharedService{Box: rec.Name, Service: sv.Name, Port: sv.Spec.TargetPort,
				Clients: slices.Sorted(slices.Values(sv.Spec.ShareWith)), Addresses: []string{}, Ready: []string{}}
			for _, a := range s.all {
				if a.Box != rec.Name || a.Workload != sv.Spec.Workload {
					continue
				}
				if ip := runningIP(a, s.nodes); ip != "" {
					sh.Addresses = append(sh.Addresses, ip)
				}
				if ip := instanceIP(a, s.nodes); ip != "" {
					sh.Ready = append(sh.Ready, ip)
				}
			}
			sort.Strings(sh.Addresses)
			sort.Strings(sh.Ready)
			out = append(out, sh)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// ingressPlan adds the ingress controller's part of node's plan: its
// HostPorts, on the workers that run it, and its way through the firewall
// to the Ingress backends, on every worker.
func (m *Master) ingressPlan(p *podnet.Plan, node string, s snapshot) error {
	i := slices.IndexFunc(s.boxes, func(r BoxRecord) bool { return r.Name == IngressBox })
	if i < 0 {
		return nil
	}
	rec := s.boxes[i]
	here := false
	var sources []string
	for _, a := range s.all {
		if a.Box != IngressBox || a.Workload != IngressWorkload {
			continue
		}
		if ip := runningIP(a, s.nodes); ip != "" {
			sources = append(sources, ip)
		}
		here = here || (a.Node == node && !a.Stop)
	}
	if here {
		for _, sv := range rec.Bundle.Services {
			if sv.Spec.Type != manifest.ServiceTypeHostPort {
				continue
			}
			hp := podnet.NodePort{Port: sv.Spec.HostPort, Box: rec.Name, Service: sv.Name, Endpoints: m.serviceEndpoints(rec, sv, s), ProxyProtocol: true}
			p.HostPorts = append(p.HostPorts, hp)
		}
		sort.Slice(p.HostPorts, func(i, j int) bool { return p.HostPorts[i].Port < p.HostPorts[j].Port })
	}
	if len(sources) == 0 {
		return nil
	}
	routes, err := m.buildRoutes()
	if err != nil {
		return err
	}
	in := &podnet.IngressAccess{Sources: sources, Backends: []string{}}
	for _, r := range routes {
		for _, b := range r.Backends {
			if ap, err := netip.ParseAddrPort(b.Address); err == nil && ap.Addr().Is4() {
				in.Backends = append(in.Backends, b.Address)
			}
		}
	}
	sort.Strings(in.Sources)
	sort.Strings(in.Backends)
	in.Backends = slices.Compact(in.Backends)
	p.Ingress = in
	return nil
}

// serviceEndpoints are the IP:targetPort of the Service's ready instances of
// any revision, as for an Ingress: old replicas keep serving during a
// rollout, each on the target port of its own revision.
func (m *Master) serviceEndpoints(rec BoxRecord, sv manifest.Named[manifest.ServiceSpec], s snapshot) []string {
	ports := map[int64]int{} // target port by revision; 0 if it had no such Service
	out := []string{}
	for _, a := range s.all {
		if a.Box != rec.Name || a.Workload != sv.Spec.Workload || a.Job != "" {
			continue
		}
		ip := instanceIP(a, s.nodes)
		if ip == "" {
			continue
		}
		port := sv.Spec.TargetPort
		if !rec.current(a) {
			p, ok := ports[a.RevisionNum]
			if !ok {
				old, _ := m.BoxRevision(rec.Name, a.RevisionNum)
				for _, o := range old.Bundle.Services {
					if o.Name == sv.Name {
						p = o.Spec.TargetPort
					}
				}
				ports[a.RevisionNum] = p
			}
			port = p
		}
		if port > 0 {
			out = append(out, netip.AddrPortFrom(netip.MustParseAddr(ip), uint16(port)).String())
		}
	}
	sort.Strings(out)
	return out
}

// instanceIP is the internal address of a ready, running instance that a
// name or Service may send traffic to, or "".
func instanceIP(a Assignment, nodes map[string]cluster.Node) string {
	if a.Stop || !ready(a, nodes) {
		return ""
	}
	st := trusted(a, nodes)
	if st == nil || st.IP == "" {
		return ""
	}
	if _, err := netip.ParseAddr(st.IP); err != nil {
		return ""
	}
	return st.IP
}

// runningIP is the internal address of an instance that is not stopping
// and not finished, or "".
func runningIP(a Assignment, nodes map[string]cluster.Node) string {
	st := trusted(a, nodes)
	if a.Stop || st == nil || st.IP == "" || st.Phase.Terminal() {
		return ""
	}
	if _, err := netip.ParseAddr(st.IP); err != nil {
		return ""
	}
	return st.IP
}

// nodePorts maps "box/service" to its reserved NodePort.
func (m *Master) nodePorts() (map[string]int, error) {
	items, err := m.KV.List("nodeport/")
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for k, it := range items {
		if port, err := strconv.Atoi(strings.TrimPrefix(k, "nodeport/")); err == nil {
			out[string(it.Value)] = port
		}
	}
	return out, nil
}

// reserveNodePorts gives every NodePort Service of rec its port (the one in
// the manifest, else the one it has, else the lowest free) and frees the
// ports of the Box's Services that are gone or no longer NodePort. It
// returns a failure when a requested port belongs to another Service.
func (m *Master) reserveNodePorts(rec BoxRecord) (string, error) {
	ports, err := m.nodePorts()
	if err != nil {
		return "", err
	}
	owner := map[int]string{}
	for svc, port := range ports {
		owner[port] = svc
	}
	keep := map[string]bool{}
	var failures []string
	for _, sv := range rec.Bundle.Services {
		if sv.Spec.Type != manifest.ServiceTypeNodePort {
			continue
		}
		key := rec.Name + "/" + sv.Name
		keep[key] = true
		have, has := ports[key]
		want := sv.Spec.NodePort
		switch {
		case has && (want == 0 || want == have):
			continue
		case want != 0:
			if o := owner[want]; o != "" && o != key {
				failures = append(failures, fmt.Sprintf("Service/%s: nodePort %d is used by Service %s", sv.Name, want, o))
				continue
			}
			if _, err := m.KV.Put(nodePortKey(want), []byte(key), 0); err != nil {
				if errors.Is(err, store.ErrConflict) {
					failures = append(failures, fmt.Sprintf("Service/%s: nodePort %d was just taken", sv.Name, want))
					continue
				}
				return "", err
			}
			owner[want] = key
			if has {
				if err := m.KV.Delete(nodePortKey(have), -1); err != nil && !errors.Is(err, store.ErrNotFound) {
					return "", err
				}
			}
		default:
			port, err := m.claimFreeNodePort(key, owner)
			if err != nil {
				failures = append(failures, fmt.Sprintf("Service/%s: %v", sv.Name, err))
				continue
			}
			owner[port] = key
		}
	}
	if err := m.releaseNodePorts(rec.Name, keep); err != nil {
		return "", err
	}
	return strings.Join(failures, "; "), nil
}

func (m *Master) claimFreeNodePort(key string, owner map[int]string) (int, error) {
	for port := podnet.NodePortMin; port <= podnet.NodePortMax; port++ {
		if owner[port] != "" {
			continue
		}
		if _, err := m.KV.Put(nodePortKey(port), []byte(key), 0); err == nil {
			return port, nil
		} else if !errors.Is(err, store.ErrConflict) {
			return 0, err
		}
	}
	return 0, fmt.Errorf("no free nodePort in %d-%d", podnet.NodePortMin, podnet.NodePortMax)
}

// releaseNodePorts frees the NodePorts of box's Services not in keep.
func (m *Master) releaseNodePorts(box string, keep map[string]bool) error {
	items, err := m.KV.List("nodeport/")
	if err != nil {
		return err
	}
	for k, it := range items {
		svc := string(it.Value)
		if strings.HasPrefix(svc, box+"/") && !keep[svc] {
			if err := m.KV.Delete(k, it.Revision); err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrConflict) {
				return err
			}
		}
	}
	return nil
}
