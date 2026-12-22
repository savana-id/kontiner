package master

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"
	"strconv"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

// Backend is one ready instance behind an ingress route.
type Backend struct {
	Address  string `json:"address"` // host:port
	Instance string `json:"instance"`
	Revision int64  `json:"revision"`
}

// IngressRoute is one Ingress of one Box with its ready backends.
type IngressRoute struct {
	Box      string    `json:"box"`
	Ingress  string    `json:"ingress"`
	Host     string    `json:"host"`
	Path     string    `json:"path"`
	Service  string    `json:"service"`
	TLSRef   string    `json:"tlsRef"`
	Backends []Backend `json:"backends"`
}

// IngressConfig is the route table the ingress controller applies.
// Generation increases whenever the routes or backends change.
type IngressConfig struct {
	Generation uint64         `json:"generation"`
	Digest     string         `json:"digest"`
	Routes     []IngressRoute `json:"routes"`
}

const ingressConfigKey, ingressAckKey = "ingress/config", "ingress/ack"

func endpointAddr(n cluster.Node, port int) string {
	host := n.Address
	if host == "" {
		host = n.Name // resolvable by name in the lab until workers report an address
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// buildRoutes derives routes from every Box's desired revision. Backends are
// ready instances of the Service's workload of any revision still assigned
// (old replicas keep serving during a rollout), each on the target port of
// its own revision.
func (m *Master) buildRoutes() ([]IngressRoute, error) {
	boxes, err := m.KV.List("boxes/")
	if err != nil {
		return nil, err
	}
	all, _, err := m.assignments()
	if err != nil {
		return nil, err
	}
	nodes, _, err := m.nodeMap()
	if err != nil {
		return nil, err
	}
	withdrawn := m.withdrawn(all, nodes)
	revCache := map[string]BoxRecord{}
	portOf := func(box string, rev int64, service string) int {
		key := fmt.Sprintf("%s@%d", box, rev)
		rec, ok := revCache[key]
		if !ok {
			rec, _ = m.BoxRevision(box, rev)
			revCache[key] = rec
		}
		for _, s := range rec.Bundle.Services {
			if s.Name == service {
				return s.Spec.TargetPort
			}
		}
		return 0
	}
	var routes []IngressRoute
	for _, it := range boxes {
		var rec BoxRecord
		if err := json.Unmarshal(it.Value, &rec); err != nil {
			return nil, err
		}
		services := map[string]manifest.ServiceSpec{}
		for _, s := range rec.Bundle.Services {
			services[s.Name] = s.Spec
		}
		for _, in := range rec.Bundle.Ingresses {
			r := IngressRoute{Box: rec.Name, Ingress: in.Name, Host: in.Spec.Host, Path: in.Spec.Path,
				Service: in.Spec.Service, TLSRef: in.Spec.TLSRef, Backends: []Backend{}}
			svc := services[in.Spec.Service]
			for _, a := range all {
				if a.Box != rec.Name || a.Workload != svc.Workload || a.Stop || !ready(a, nodes) || withdrawn[a.InstanceID] {
					continue
				}
				if port := portOf(rec.Name, a.RevisionNum, in.Spec.Service); port > 0 {
					addr := endpointAddr(nodes[a.Node], port)
					if ip := instanceIP(a, nodes); ip != "" {
						addr = net.JoinHostPort(ip, strconv.Itoa(port)) // on the instance network
					}
					r.Backends = append(r.Backends, Backend{addr, a.InstanceID, a.RevisionNum})
				}
			}
			sort.Slice(r.Backends, func(i, j int) bool { return r.Backends[i].Address < r.Backends[j].Address })
			routes = append(routes, r)
		}
	}
	sort.Slice(routes, func(i, j int) bool {
		return routes[i].Box+"/"+routes[i].Ingress < routes[j].Box+"/"+routes[j].Ingress
	})
	return routes, nil
}

// refreshIngress recomputes the route table and bumps its generation when
// it changed.
func (m *Master) refreshIngress() error {
	routes, err := m.buildRoutes()
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(routes)
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	cur, rev, err := m.ingressConfig()
	if err != nil {
		return err
	}
	if cur.Digest == digest {
		return nil
	}
	next := IngressConfig{Generation: cur.Generation + 1, Digest: digest, Routes: routes}
	b, _ := json.Marshal(next)
	_, err = m.KV.Put(ingressConfigKey, b, rev)
	if errors.Is(err, store.ErrConflict) {
		return nil // refreshed concurrently
	}
	return err
}

func (m *Master) ingressConfig() (IngressConfig, int64, error) {
	it, err := m.KV.Get(ingressConfigKey)
	if errors.Is(err, store.ErrNotFound) {
		return IngressConfig{Routes: []IngressRoute{}}, 0, nil
	}
	if err != nil {
		return IngressConfig{}, 0, err
	}
	var c IngressConfig
	err = json.Unmarshal(it.Value, &c)
	return c, it.Revision, err
}

// IngressConfig returns the current route table for the ingress controller.
func (m *Master) IngressConfig() (IngressConfig, error) {
	if err := m.refreshIngress(); err != nil {
		return IngressConfig{}, err
	}
	c, _, err := m.ingressConfig()
	return c, err
}

// ErrFutureGeneration means an ingress controller acknowledged a generation
// the master never issued.
var ErrFutureGeneration = errors.New("master: acknowledged ingress generation was never issued")

// AckIngress records that the ingress controller applied generation gen.
// Acknowledgements only move forward.
func (m *Master) AckIngress(gen uint64) (uint64, error) {
	c, _, err := m.ingressConfig()
	if err != nil {
		return 0, err
	}
	if gen > c.Generation {
		return 0, ErrFutureGeneration
	}
	for {
		cur, rev, err := m.ingressAck()
		if err != nil {
			return 0, err
		}
		if gen <= cur {
			return cur, nil
		}
		_, err = m.KV.Put(ingressAckKey, []byte(strconv.FormatUint(gen, 10)), rev)
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		return gen, err
	}
}

func (m *Master) ingressAck() (uint64, int64, error) {
	it, err := m.KV.Get(ingressAckKey)
	if errors.Is(err, store.ErrNotFound) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	n, err := strconv.ParseUint(string(it.Value), 10, 64)
	return n, it.Revision, err
}

// ingressStatus: an Ingress is ready once the ingress controller acknowledged
// a configuration that routes it to a ready backend of rec's revision.
func (m *Master) ingressStatus(rec BoxRecord, in manifest.Named[manifest.IngressSpec], st *RolloutState, servicesReady bool) deploy.Member {
	mem := deploy.Member{Kind: "Ingress", Name: in.Name, Phase: string(operation.Running)}
	if st.IngressGen == nil {
		st.IngressGen = map[string]uint64{}
	}
	need := st.IngressGen[in.Name]
	if need == 0 {
		c, _, err := m.ingressConfig()
		if err != nil {
			mem.Reason = err.Error()
			return mem
		}
		for _, r := range c.Routes {
			if r.Box != rec.Name || r.Ingress != in.Name {
				continue
			}
			all, _, err := m.assignments()
			if err != nil {
				mem.Reason = err.Error()
				return mem
			}
			for _, b := range r.Backends {
				if a, ok := all[b.Instance]; ok && rec.current(a) {
					need = c.Generation
				}
			}
		}
		if need == 0 {
			mem.Reason = fmt.Sprintf("waiting for a ready backend of revision %d", rec.Revision)
			return mem
		}
		st.IngressGen[in.Name] = need
	}
	acked, _, err := m.ingressAck()
	if err != nil {
		mem.Reason = err.Error()
		return mem
	}
	if acked < need {
		mem.Reason = fmt.Sprintf("waiting for the ingress controller to apply configuration generation %d (applied: %d)", need, acked)
		return mem
	}
	mem.Phase, mem.Reason = string(operation.Succeeded), fmt.Sprintf("routed; generation %d applied", acked)
	return mem
}

// TLSPair is the certificate and key of one Ingress host.
type TLSPair struct {
	Host string
	Cert []byte
	Key  []byte
}

// TLS secret keys: a Secret named by an Ingress's tlsRef holds both.
const (
	TLSCertKey = "tls.crt"
	TLSKeyKey  = "tls.key"
)

// IngressTLS returns the certificate of every routed host whose tlsRef
// Secret holds tls.crt and tls.key, and a note for each that does not (the
// host is then served with the controller's default certificate). A tlsRef
// Secret that does not exist is created first with a self-signed
// certificate for its hosts.
func (m *Master) IngressTLS(routes []IngressRoute) ([]TLSPair, []string) {
	var out []TLSPair
	var notes []string
	type ref struct{ box, name string }
	hosts := map[ref][]string{}
	var refs []ref
	for _, r := range routes {
		if r.TLSRef == "" || !manifest.ValidName(r.TLSRef) {
			continue
		}
		k := ref{r.Box, r.TLSRef}
		if _, ok := hosts[k]; !ok {
			refs = append(refs, k)
		}
		if !slices.Contains(hosts[k], r.Host) {
			hosts[k] = append(hosts[k], r.Host)
		}
	}
	for _, k := range refs {
		if err := m.ensureIngressCert(k.box, k.name, hosts[k]); err != nil {
			notes = append(notes, fmt.Sprintf("%s: generating Secret %s: %v", k.box, k.name, err))
		}
	}
	seen := map[string]bool{}
	for _, r := range routes {
		if r.TLSRef == "" || seen[r.Host] {
			continue
		}
		seen[r.Host] = true
		if !manifest.ValidName(r.TLSRef) {
			notes = append(notes, fmt.Sprintf("%s/%s: tlsRef %q is not a Secret name", r.Box, r.Ingress, r.TLSRef))
			continue
		}
		v, err := m.SecretValues(r.Box, r.TLSRef)
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s/%s: Secret %s: %v", r.Box, r.Ingress, r.TLSRef, err))
			continue
		}
		if len(v[TLSCertKey]) == 0 || len(v[TLSKeyKey]) == 0 {
			notes = append(notes, fmt.Sprintf("%s/%s: Secret %s needs keys %s and %s", r.Box, r.Ingress, r.TLSRef, TLSCertKey, TLSKeyKey))
			continue
		}
		out = append(out, TLSPair{Host: r.Host, Cert: v[TLSCertKey], Key: v[TLSKeyKey]})
	}
	return out, notes
}
