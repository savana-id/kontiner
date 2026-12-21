package sdk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Operation phases.
const (
	PhasePending   = "Pending"
	PhaseRunning   = "Running"
	PhaseSucceeded = "Succeeded"
	PhaseFailed    = "Failed"
	PhaseAborted   = "Aborted"
)

// Terminal reports whether an operation phase is final.
func Terminal(phase string) bool {
	return phase == PhaseSucceeded || phase == PhaseFailed || phase == PhaseAborted
}

// ApplyOptions tune Apply.
type ApplyOptions struct {
	// IdempotencyKey identifies this apply (at most 128 characters).
	// Empty: a random key, reused for the retries of this call. Reusing a
	// key with a different manifest fails with ErrConflict.
	IdempotencyKey string
	// DryRun validates the manifest without recording anything.
	DryRun bool
}

// Result is an apply operation's progress: what Apply, OperationResult
// and WaitOperation return.
type Result struct {
	OperationID string `json:"operationId"`
	Box         string `json:"box"`
	// Revision is the Box revision the operation rolls out.
	Revision int64    `json:"revision,omitempty"`
	Phase    string   `json:"phase"`
	Reason   string   `json:"reason,omitempty"`
	Members  []Member `json:"members,omitempty"`
	// Changed (Apply only) is false when the manifest matched the current
	// revision and nothing new was recorded.
	Changed bool `json:"changed,omitempty"`
	// IdempotencyKey (Apply only) is the key the apply was sent with.
	IdempotencyKey string `json:"-"`
}

// Member is one Box member's progress in an operation.
type Member struct {
	Kind   string `json:"kind"` // Workload, Volume, Service, Ingress
	Name   string `json:"name"`
	Phase  string `json:"phase"`
	Reason string `json:"reason,omitempty"`
}

// Apply submits a Box manifest (YAML, one Box with its members) and
// returns at once with the operation rolling it out; follow it with
// WaitOperation. An invalid manifest fails with ErrInvalid and lists every
// problem in APIError.Problems.
func (c *Client) Apply(ctx context.Context, manifest []byte, o ApplyOptions) (*Result, error) {
	key := o.IdempotencyKey
	if key == "" {
		key = NewIdempotencyKey()
	}
	if len(key) > 128 {
		return nil, fmt.Errorf("sdk: idempotency key longer than 128 characters")
	}
	path := "/api/" + APIVersion + "/apply"
	h := http.Header{"Content-Type": {"application/yaml"}, "Idempotency-Key": {key}}
	if o.DryRun {
		var dry struct {
			Box string `json:"box"`
		}
		if err := c.do(ctx, http.MethodPost, path+"?dryRun=true", h, manifest, &dry); err != nil {
			return nil, err
		}
		return &Result{Box: dry.Box, IdempotencyKey: key}, nil
	}
	var r Result
	if err := c.do(ctx, http.MethodPost, path, h, manifest, &r); err != nil {
		return nil, err
	}
	r.IdempotencyKey = key
	return &r, nil
}

// Operation is an asynchronous operation (apply, rollback, move, ...).
type Operation struct {
	ID        string     `json:"id"`
	Type      string     `json:"type"`   // e.g. apply-box
	Target    string     `json:"target"` // e.g. box/shop
	Phase     string     `json:"phase"`
	Reason    string     `json:"reason,omitempty"`
	Progress  []Progress `json:"progress,omitempty"`
	Caller    string     `json:"caller,omitempty"`
	Ref       string     `json:"ref,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
	UpdatedAt time.Time  `json:"updatedAt"`
}

// Progress is one timestamped progress message.
type Progress struct {
	Time    time.Time `json:"time"`
	Message string    `json:"message"`
}

// GetOperation returns an operation.
func (c *Client) GetOperation(ctx context.Context, id string) (*Operation, error) {
	var op Operation
	if err := c.do(ctx, http.MethodGet, "/api/"+APIVersion+"/operations/"+url.PathEscape(id), nil, nil, &op); err != nil {
		return nil, err
	}
	return &op, nil
}

// OperationResult returns an operation's progress per Box member.
func (c *Client) OperationResult(ctx context.Context, id string) (*Result, error) {
	var r Result
	if err := c.do(ctx, http.MethodGet, "/api/"+APIVersion+"/operations/"+url.PathEscape(id)+"/result", nil, nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// WaitOptions tune WaitOperation.
type WaitOptions struct {
	// PollInterval is the time between polls (default 2s).
	PollInterval time.Duration
	// OnChange, if set, is called with each new phase seen.
	OnChange func(*Result)
}

// WaitOperation polls an operation until it is Succeeded, Failed, or
// Aborted, and returns its last result; check Result.Phase. A failed
// operation is not an error. Bound the wait with ctx: when it ends, the
// last known result is returned with ctx's error, and the operation keeps
// running on the master. Transport failures while polling are retried;
// API errors (an unknown ID, a revoked identity) end the wait.
func (c *Client) WaitOperation(ctx context.Context, id string, o WaitOptions) (*Result, error) {
	every := o.PollInterval
	if every <= 0 {
		every = 2 * time.Second
	}
	var last *Result
	seen := ""
	for {
		r, err := c.OperationResult(ctx, id)
		var te *TransportError
		switch {
		case err == nil:
			last = r
			if r.Phase != seen {
				seen = r.Phase
				if o.OnChange != nil {
					o.OnChange(r)
				}
			}
			if Terminal(r.Phase) {
				return r, nil
			}
		case errors.As(err, &te):
			// Keep the last known state and poll again.
		case ctx.Err() != nil:
			return last, ctx.Err()
		default:
			return last, err
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(every):
		}
	}
}

// Box is a Box's desired revision, last successful revision, latest
// operation, and its instances.
type Box struct {
	Name     string    `json:"name"`
	Revision int64     `json:"revision"`
	Digest   string    `json:"digest"`
	Updated  time.Time `json:"updatedAt"`
	// LastSucceededRevision is the revision last rolled out completely.
	LastSucceededRevision int64       `json:"lastSucceededRevision,omitempty"`
	LastOperation         string      `json:"lastOperation,omitempty"`
	LastOperationPhase    string      `json:"lastOperationPhase,omitempty"`
	Members               []BoxMember `json:"-"`
	Workloads             []Workload  `json:"-"`
	Instances             []Instance  `json:"instances"`
}

// BoxMember is a member of a Box's desired revision.
type BoxMember struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// Workload is one workload of a Box: its desired spec and its instances.
type Workload struct {
	Box       string
	Name      string
	Image     string
	Replicas  int
	Env       []EnvVar
	Volumes   []string // volume names mounted
	Instances []Instance
}

// Instance is one copy of a workload, or one run of a CronJob. A finished
// CronJob run shows its outcome as its Phase (Succeeded or Failed).
type Instance struct {
	ID       string `json:"id"`
	Box      string `json:"box,omitempty"`
	Workload string `json:"workload"` // or the CronJob's name
	Revision int64  `json:"revision"`
	Node     string `json:"node"`
	Phase    string `json:"phase"`
	Ready    bool   `json:"ready"`
	Stopping bool   `json:"stopping,omitempty"`
	// Reason is what the worker last reported, e.g. why the instance
	// failed (GetBox and GetWorkload only).
	Reason string `json:"reason,omitempty"`
	// IP is the internal address, once reported.
	IP string `json:"ip,omitempty"`
	// CreatedAt is when the instance was placed (ListInstances only).
	CreatedAt time.Time `json:"createdAt,omitempty"`
}

// boxWire is the API's Box status; the bundle is decoded only as far as
// the SDK exposes it.
type boxWire struct {
	Box
	Bundle struct {
		Members   []BoxMember `json:"members"`
		Workloads []struct {
			Name string `json:"name"`
			Spec struct {
				Image    string   `json:"image"`
				Replicas int      `json:"replicas"`
				Env      []EnvVar `json:"env"`
				Volumes  []struct {
					Name string `json:"name"`
				} `json:"volumes"`
			} `json:"spec"`
		} `json:"workloads"`
	} `json:"bundle"`
}

// GetBox returns a Box. A Box that was never applied is ErrNotFound.
func (c *Client) GetBox(ctx context.Context, name string) (*Box, error) {
	var w boxWire
	if err := c.do(ctx, http.MethodGet, "/api/"+APIVersion+"/boxes/"+url.PathEscape(name), nil, nil, &w); err != nil {
		return nil, err
	}
	b := w.Box
	b.Members = w.Bundle.Members
	for i := range b.Instances {
		b.Instances[i].Box = b.Name
	}
	for _, wl := range w.Bundle.Workloads {
		x := Workload{Box: b.Name, Name: wl.Name, Image: wl.Spec.Image, Replicas: wl.Spec.Replicas, Env: wl.Spec.Env}
		for _, v := range wl.Spec.Volumes {
			x.Volumes = append(x.Volumes, v.Name)
		}
		for _, in := range b.Instances {
			if in.Workload == wl.Name {
				x.Instances = append(x.Instances, in)
			}
		}
		b.Workloads = append(b.Workloads, x)
	}
	return &b, nil
}

// GetWorkload returns one workload of a Box; ErrNotFound when the Box's
// desired revision has no such workload.
func (c *Client) GetWorkload(ctx context.Context, box, workload string) (*Workload, error) {
	b, err := c.GetBox(ctx, box)
	if err != nil {
		return nil, err
	}
	for i := range b.Workloads {
		if b.Workloads[i].Name == workload {
			return &b.Workloads[i], nil
		}
	}
	return nil, &APIError{Status: http.StatusNotFound, Code: "not_found", Message: fmt.Sprintf("box %s has no workload %s", box, workload)}
}

// Node is a worker.
type Node struct {
	Name          string            `json:"name"`
	Arch          string            `json:"arch"`
	Labels        map[string]string `json:"labels,omitempty"`
	Cordoned      bool              `json:"cordoned"`
	Draining      bool              `json:"draining"`
	Fenced        bool              `json:"fenced"`
	LastHeartbeat time.Time         `json:"lastHeartbeat"`
	Allocatable   Resources         `json:"allocatable"`
	Allocated     Resources         `json:"allocated"`
	FreeDiskBytes int64             `json:"freeDiskBytes"`
	DiskPressure  bool              `json:"diskPressure,omitempty"`
	AgentVersion  string            `json:"agentVersion,omitempty"`
	Address       string            `json:"address,omitempty"`
	Volumes       []string          `json:"volumes,omitempty"`
}

// Resources are CPU (millicores) and memory (bytes).
type Resources struct {
	CPUMillis int64 `json:"cpuMillis"`
	MemBytes  int64 `json:"memBytes"`
}

// HeartbeatGrace is how long after its last heartbeat a node counts as
// ready (as `kt get nodes` shows it).
const HeartbeatGrace = 30 * time.Second

// Ready reports whether the node reported within HeartbeatGrace of now and
// is not fenced.
func (n Node) Ready(now time.Time) bool {
	return !n.Fenced && !n.LastHeartbeat.IsZero() && now.Sub(n.LastHeartbeat) <= HeartbeatGrace
}

// ListNodes returns the workers (operator identity only).
func (c *Client) ListNodes(ctx context.Context) ([]Node, error) {
	var list struct {
		Items []Node `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/"+APIVersion+"/nodes", nil, nil, &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}
