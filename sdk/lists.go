package sdk

import (
	"context"
	"net/http"
	"time"
)

// Items for a deployer identity are limited to the Boxes it may use, in
// every list below.

// BoxSummary is a Box as ListBoxes returns it; GetBox has its details.
type BoxSummary struct {
	Name                  string `json:"name"`
	Revision              int64  `json:"revision"`
	LastSucceededRevision int64  `json:"lastSucceededRevision,omitempty"`
	LastOperation         string `json:"lastOperation,omitempty"` // an operation ID
	LastOperationPhase    string `json:"lastOperationPhase,omitempty"`
	// Instances and Ready count the Box's instances.
	Instances int       `json:"instances"`
	Ready     int       `json:"ready"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// WorkloadSummary is a workload of a Box's desired revision; GetWorkload
// has its details.
type WorkloadSummary struct {
	Box       string `json:"box"`
	Name      string `json:"name"`
	Image     string `json:"image"`
	Replicas  int    `json:"replicas"`  // wanted
	Instances int    `json:"instances"` // placed
	Ready     int    `json:"ready"`
	Revision  int64  `json:"revision"`
}

// Service is a Service of a Box's desired revision.
type Service struct {
	Box        string `json:"box"`
	Name       string `json:"name"`
	Workload   string `json:"workload"`
	Protocol   string `json:"protocol"`
	Port       int    `json:"port"`
	TargetPort int    `json:"targetPort"`
	Endpoints  int    `json:"endpoints"` // ready instances it reaches
	Type       string `json:"type"`      // ClusterIP or NodePort
	NodePort   int    `json:"nodePort,omitempty"`
	// ShareWith are the other Boxes that may reach the Service.
	ShareWith []string `json:"shareWith,omitempty"`
}

// Ingress is an Ingress of a Box's desired revision.
type Ingress struct {
	Box      string `json:"box"`
	Name     string `json:"name"`
	Host     string `json:"host"`
	Path     string `json:"path"`
	Service  string `json:"service"`
	TLSRef   string `json:"tlsRef,omitempty"`
	Backends int    `json:"backends"` // ready instances behind it
}

// Statuses of a Volume.
const (
	VolumeReady    = "Ready"
	VolumeCreating = "Creating"
	VolumeMissing  = "Missing" // declared, but no node has it
)

// Volume is a named volume. It outlives the Box that declares it.
type Volume struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	// RequestedOn is the node a new volume was requested on.
	RequestedOn string   `json:"requestedOn,omitempty"`
	Box         string   `json:"box,omitempty"` // the Box that declares it, if any
	Nodes       []string `json:"nodes"`         // nodes that hold a copy
	// Owner and Generation are set once the volume has been moved.
	Owner      string `json:"owner,omitempty"`
	Generation uint64 `json:"generation,omitempty"`
	UsedBy     string `json:"usedBy,omitempty"` // the running instance that mounts it
}

// ListBoxes returns every Box the identity may use, sorted by name.
func (c *Client) ListBoxes(ctx context.Context) ([]BoxSummary, error) {
	return listOf[BoxSummary](ctx, c, "boxes")
}

// ListWorkloads returns the workloads of the Boxes the identity may use.
func (c *Client) ListWorkloads(ctx context.Context) ([]WorkloadSummary, error) {
	return listOf[WorkloadSummary](ctx, c, "workloads")
}

// ListServices returns the Services of the Boxes the identity may use.
func (c *Client) ListServices(ctx context.Context) ([]Service, error) {
	return listOf[Service](ctx, c, "services")
}

// ListIngresses returns the Ingresses of the Boxes the identity may use.
func (c *Client) ListIngresses(ctx context.Context) ([]Ingress, error) {
	return listOf[Ingress](ctx, c, "ingresses")
}

// ListVolumes returns the volumes. A deployer identity sees only those
// that one of its Boxes declares.
func (c *Client) ListVolumes(ctx context.Context) ([]Volume, error) {
	return listOf[Volume](ctx, c, "volumes")
}

func listOf[T any](ctx context.Context, c *Client, resource string) ([]T, error) {
	var list struct {
		Items []T `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/"+APIVersion+"/"+resource, nil, nil, &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}
