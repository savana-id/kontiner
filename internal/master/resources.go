package master

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/manifest"
)

// Read-only listings behind `kt get KIND`. Each reads every kind of
// record it needs once.

// WorkloadSummary is one Workload of one Box.
type WorkloadSummary struct {
	Box       string `json:"box"`
	Name      string `json:"name"`
	Image     string `json:"image"`
	Replicas  int    `json:"replicas"`
	Instances int    `json:"instances"`
	Ready     int    `json:"ready"`
	Revision  int64  `json:"revision"`
}

type ExternalSecretSummary struct {
	Box       string `json:"box"`
	Name      string `json:"name"`
	VaultPath string `json:"vaultPath"`
}

// ListExternalSecrets reads the declarations from each Box's desired revision.
func (m *Master) ListExternalSecrets() ([]ExternalSecretSummary, error) {
	records, err := m.KV.List("boxes/")
	if err != nil {
		return nil, err
	}
	var out []ExternalSecretSummary
	for _, item := range records {
		var box BoxRecord
		if err = json.Unmarshal(item.Value, &box); err != nil {
			return nil, err
		}
		for _, secret := range box.Bundle.ExternalSecrets {
			path := secret.Spec.VaultPath
			if path == "" {
				path = secret.Name
			}
			out = append(out, ExternalSecretSummary{Box: box.Name, Name: secret.Name, VaultPath: path})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Box != out[j].Box {
			return out[i].Box < out[j].Box
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// ServiceSummary is one Service of one Box.
type ServiceSummary struct {
	Box        string `json:"box"`
	Name       string `json:"name"`
	Workload   string `json:"workload"`
	Protocol   string `json:"protocol"`
	Port       int    `json:"port"`
	TargetPort int    `json:"targetPort"`
	Endpoints  int    `json:"endpoints"` // ready instances it reaches
	Type       string `json:"type"`      // ClusterIP or NodePort
	NodePort   int    `json:"nodePort,omitempty"`
	// ShareWith are the other Boxes that reach it at NAME.BOX ("*": all).
	ShareWith []string `json:"shareWith,omitempty"`
}

// IngressSummary is one Ingress of one Box.
type IngressSummary struct {
	Box      string `json:"box"`
	Name     string `json:"name"`
	Host     string `json:"host"`
	Path     string `json:"path"`
	Service  string `json:"service"`
	TLSRef   string `json:"tlsRef,omitempty"`
	Backends int    `json:"backends"`
}

// VolumeSummary is one named volume as the control plane knows it.
type VolumeSummary struct {
	Name       string   `json:"name"`
	Status     string   `json:"status"`                // Ready, Creating, or Missing
	Requested  string   `json:"requestedOn,omitempty"` // node of kt volume create
	Box        string   `json:"box,omitempty"`         // Box that declares it
	Nodes      []string `json:"nodes"`                 // nodes reporting a copy
	Owner      string   `json:"owner,omitempty"`       // ownership record (moved volumes)
	Generation uint64   `json:"generation,omitempty"`  // of the ownership record
	UsedBy     string   `json:"usedBy,omitempty"`      // running instance that mounts it
}

// InstanceSummary is one assigned instance.
type InstanceSummary struct {
	ID        string    `json:"id"`
	Box       string    `json:"box"`
	Workload  string    `json:"workload"`
	Revision  int64     `json:"revision"`
	Node      string    `json:"node"`
	Phase     string    `json:"phase"`
	Ready     bool      `json:"ready"`
	Stopping  bool      `json:"stopping,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	IP        string    `json:"ip,omitempty"` // internal address, once reported
}

// OperationSummary is one operation, newest first in lists.
type OperationSummary struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	Target    string    `json:"target"`
	Phase     string    `json:"phase"`
	Reason    string    `json:"reason,omitempty"`
	Caller    string    `json:"caller,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type snapshot struct {
	boxes []BoxRecord
	all   map[string]Assignment
	nodes map[string]cluster.Node
	list  []cluster.Node
	// withdrawn instances get no new traffic (see Master.withdrawn).
	withdrawn map[string]bool
}

// trafficIP is the address names and Services send traffic for a to, or "".
func (s snapshot) trafficIP(a Assignment) string {
	if s.withdrawn[a.InstanceID] {
		return ""
	}
	return instanceIP(a, s.nodes)
}

func (m *Master) snapshot() (snapshot, error) {
	var s snapshot
	recs, err := m.KV.List("boxes/")
	if err != nil {
		return s, err
	}
	for _, it := range recs {
		var rec BoxRecord
		if err := json.Unmarshal(it.Value, &rec); err != nil {
			return s, err
		}
		s.boxes = append(s.boxes, rec)
	}
	sort.Slice(s.boxes, func(i, j int) bool { return s.boxes[i].Name < s.boxes[j].Name })
	if s.all, _, err = m.assignments(); err != nil {
		return s, err
	}
	if s.nodes, s.list, err = m.nodeMap(); err != nil {
		return s, err
	}
	s.withdrawn = m.withdrawn(s.all, s.nodes)
	return s, nil
}

// ListWorkloads lists every Workload of every Box.
func (m *Master) ListWorkloads() ([]WorkloadSummary, error) {
	s, err := m.snapshot()
	if err != nil {
		return nil, err
	}
	out := []WorkloadSummary{}
	for _, rec := range s.boxes {
		for _, w := range rec.Bundle.Workloads {
			ws := WorkloadSummary{Box: rec.Name, Name: w.Name, Image: w.Spec.Image, Replicas: w.Spec.Replicas, Revision: rec.Revision}
			for _, a := range s.all {
				if a.Box == rec.Name && a.Workload == w.Name && !a.Stop {
					ws.Instances++
					if ready(a, s.nodes) {
						ws.Ready++
					}
				}
			}
			out = append(out, ws)
		}
	}
	return out, nil
}

// ListServices lists every Service of every Box.
func (m *Master) ListServices() ([]ServiceSummary, error) {
	s, err := m.snapshot()
	if err != nil {
		return nil, err
	}
	ports, err := m.nodePorts()
	if err != nil {
		return nil, err
	}
	out := []ServiceSummary{}
	for _, rec := range s.boxes {
		for _, sv := range rec.Bundle.Services {
			ss := ServiceSummary{Box: rec.Name, Name: sv.Name, Workload: sv.Spec.Workload, Protocol: sv.Spec.Protocol,
				Port: sv.Spec.Port, TargetPort: sv.Spec.TargetPort, Endpoints: len(m.endpoints(rec, sv.Spec, s.all, s.nodes)),
				Type: "ClusterIP", ShareWith: sv.Spec.ShareWith}
			if sv.Spec.Type == manifest.ServiceTypeNodePort {
				ss.Type, ss.NodePort = manifest.ServiceTypeNodePort, ports[rec.Name+"/"+sv.Name]
			}
			out = append(out, ss)
		}
	}
	return out, nil
}

// ListIngresses lists every Ingress with the backends it routes to now.
func (m *Master) ListIngresses() ([]IngressSummary, error) {
	routes, err := m.buildRoutes()
	if err != nil {
		return nil, err
	}
	out := []IngressSummary{}
	for _, r := range routes {
		out = append(out, IngressSummary{Box: r.Box, Name: r.Ingress, Host: r.Host, Path: r.Path, Service: r.Service,
			TLSRef: r.TLSRef, Backends: len(r.Backends)})
	}
	return out, nil
}

// ListVolumes lists volumes declared by Boxes, reported by nodes, or with
// an ownership record, sorted by name.
func (m *Master) ListVolumes() ([]VolumeSummary, error) {
	s, err := m.snapshot()
	if err != nil {
		return nil, err
	}
	vols := map[string]*VolumeSummary{}
	get := func(name string) *VolumeSummary {
		if v, ok := vols[name]; ok {
			return v
		}
		v := &VolumeSummary{Name: name, Nodes: []string{}}
		vols[name] = v
		return v
	}
	for _, rec := range s.boxes {
		for _, v := range rec.Bundle.Volumes {
			get(v).Box = rec.Name
		}
	}
	for _, n := range s.list {
		for _, v := range n.Volumes {
			vs := get(v)
			vs.Nodes = append(vs.Nodes, n.Name)
		}
	}
	owners, err := m.KV.List("volumeowner/")
	if err != nil {
		return nil, err
	}
	for k, it := range owners {
		var o struct {
			Owner      string `json:"owner"`
			Generation uint64 `json:"generation"`
		}
		if json.Unmarshal(it.Value, &o) == nil {
			vs := get(strings.TrimPrefix(k, "volumeowner/"))
			vs.Owner, vs.Generation = o.Owner, o.Generation
		}
	}
	reqs, err := m.volumeRequests()
	if err != nil {
		return nil, err
	}
	for name, r := range reqs {
		get(name).Requested = r.Node
	}
	for _, a := range s.all {
		if a.Stop {
			continue
		}
		for _, v := range a.Volumes {
			get(v).UsedBy = a.InstanceID
		}
	}
	out := make([]VolumeSummary, 0, len(vols))
	for _, v := range vols {
		sort.Strings(v.Nodes)
		switch {
		case len(v.Nodes) > 0:
			v.Status = "Ready"
		case v.Requested != "":
			v.Status = "Creating"
		default:
			v.Status = "Missing" // declared by a Box but on no node
		}
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ListInstances lists every assigned instance, by Box then ID.
func (m *Master) ListInstances() ([]InstanceSummary, error) {
	s, err := m.snapshot()
	if err != nil {
		return nil, err
	}
	finished, err := m.finishedRuns()
	if err != nil {
		return nil, err
	}
	out := make([]InstanceSummary, 0, len(s.all))
	for _, a := range s.all {
		is := InstanceSummary{ID: a.InstanceID, Box: a.Box, Workload: a.Workload, Revision: a.RevisionNum, Node: a.Node,
			Phase: "Assigned", Ready: ready(a, s.nodes), Stopping: a.Stop && !a.Keep, CreatedAt: a.CreatedAt}
		if st := trusted(a, s.nodes); st != nil {
			is.Phase, _ = shownPhase(a, st, finished)
			is.IP = st.IP
		}
		out = append(out, is)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Box != out[j].Box {
			return out[i].Box < out[j].Box
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// ListOperations lists operations, newest first.
func (m *Master) ListOperations() ([]OperationSummary, error) {
	ops, err := m.Operations.List()
	if err != nil {
		return nil, err
	}
	out := make([]OperationSummary, 0, len(ops))
	for _, op := range ops {
		out = append(out, OperationSummary{ID: op.ID, Type: op.Type, Target: op.Target, Phase: string(op.Phase),
			Reason: op.Reason, Caller: op.Caller, CreatedAt: op.CreatedAt, UpdatedAt: op.UpdatedAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}
