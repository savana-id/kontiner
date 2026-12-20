// Package api is the master's HTTPS API (v1). Every route except enrollment
// requires a client certificate from the cluster CA; authorization is by the
// role in that certificate (see ca.Role*):
//
//	POST /api/v1/enroll                    none (enrollment token)   join a worker
//	POST /api/v1/renew                     worker                     rotate own certificate
//	POST /api/v1/nodes/{name}/status       worker (own node only)     heartbeat, disk, version
//	GET  /api/v1/nodes                     operator                   list nodes
//	GET  /api/v1/nodes/{name}              operator
//	POST /api/v1/nodes/{name}/cordon       operator
//	POST /api/v1/nodes/{name}/uncordon     operator
//	POST /api/v1/nodes/{name}/drain        operator                   cordon, move stateless instances away
//	GET  /api/v1/nodes/{name}/drain        operator                   what is left on the node
//	POST /api/v1/nodes/{name}/fence        operator                   isolate a suspected-failed node
//	POST /api/v1/nodes/{name}/unfence      operator                   with stop evidence (stays cordoned)
//	GET  /api/v1/restore-hold              operator                   hold after a control-plane restore
//	POST /api/v1/restore-hold/release      operator                   lift it (force: despite conflicts)
//	POST /api/v1/enrollment-tokens         operator                   issue a join token
//	GET  /api/v1/operations/{id}           operator
//	GET  /api/v1/nodes/{name}/assignments  worker (own node, unfenced) what to run
//	GET  /api/v1/nodes/{name}/changes      worker (own node)       long poll for a change to sync
//	POST /api/v1/nodes/{name}/instances    worker (own node, unfenced) instance statuses
//	GET  /api/v1/operations/{id}/result    operator                   CI view (deploy.Result)
//	POST /api/v1/operations/{id}/abort     operator
//	POST /api/v1/apply[?dryRun=true]       operator                   YAML Box manifest; Idempotency-Key header
//	GET  /api/v1/boxes/{name}              operator, deployer         desired, last successful, actual
//	POST /api/v1/boxes/{name}/rollback     operator, deployer         re-apply an earlier revision
//	PATCH /api/v1/boxes/{name}/workloads/{workload} operator, deployer  merge-patch a workload spec (new revision)
//	POST /api/v1/boxes/{name}/workloads/{workload}/restart operator, deployer  rolling restart (new revision)
//	DELETE /api/v1/instances/{id}          operator, deployer         replace one instance (rolling)
//	GET  /api/v1/configs                   operator, deployer         every Config (keys, no values)
//	GET|PUT|DELETE /api/v1/boxes/{name}/configs/{config} operator, deployer  read, set (rolls out its users), delete
//	GET  /api/v1/ingress/config            worker (ingress agent)     routes + generation
//	POST /api/v1/ingress/ack               worker (ingress agent)     generation applied
//	GET  /api/v1/ingress/traefik           ingress, operator          the routes as Traefik dynamic config
//	POST /api/v1/ingress/credentials       operator                   ingress identity for Traefik
//	GET  /api/v1/logs?box=|workload=|instance= operator, deployer  recent logs, read from the workers
//	GET  /api/v1/nodes/{name}/log-requests worker (own node)       long poll for log requests
//	POST /api/v1/nodes/{name}/log-replies  worker (own node)       answer a log request
//	POST /api/v1/exec                      operator                   run a command in an instance (kt exec)
//	POST /api/v1/exec/session              operator                   interactive kt exec -i/-t (streams both ways)
//	POST /api/v1/nodes/{name}/exec-sessions/{id} worker (own node)  join an interactive exec session
//	POST /api/v1/monitoring/credentials    operator                   monitoring identity for Prometheus
//	GET  /metrics, /api/v1/metrics/targets operator, monitoring
//
// Errors are JSON {"error":{"code":"...","message":"..."}} with stable codes.
package api

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/logrelay"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/metrics"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/internal/version"
)

// maxBody bounds request bodies.
const maxBody = 1 << 20

// Error codes.
const (
	CodeInvalid         = "invalid"
	CodeUnauthenticated = "unauthenticated"
	CodeForbidden       = "forbidden"
	CodeNotFound        = "not_found"
	CodeConflict        = "conflict"
	CodeIncompatible    = "incompatible_version"
	CodeInternal        = "internal"
	// CodeStaleEpoch: a worker report under a control-plane epoch from
	// before a restore; fetch assignments again.
	CodeStaleEpoch = "stale_epoch"
)

// Server serves the v1 API for a master.
type Server struct {
	M       *master.Master
	Targets []metrics.Target // operator-configured scrape targets
	Now     func() time.Time

	logs     logrelay.Relay // log requests waiting for workers (kt logs)
	sessions sessions       // interactive kt exec sessions
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// TLSConfig returns the server TLS configuration: TLS 1.3, the API server
// certificate, and optional client certificates verified against the cluster
// CA (optional at the TLS layer only so that enrollment works; every other
// route requires one).
func TLSConfig(authority *ca.CA, serverCertPEM, serverKeyPEM []byte) (*tls.Config, error) {
	cert, err := tls.X509KeyPair(serverCertPEM, serverKeyPEM)
	if err != nil {
		return nil, err
	}
	// Send the CA after the leaf so a joining worker can check it against the
	// pinned fingerprint before it holds the CA certificate.
	cert.Certificate = append(cert.Certificate, authority.Cert.Raw)
	pool := x509.NewCertPool()
	pool.AddCert(authority.Cert)
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.VerifyClientCertIfGiven,
		ClientCAs:    pool,
	}, nil
}

// Handler returns the API routes.
func (s *Server) Handler() (http.Handler, error) {
	metricsHandler, err := s.M.MetricsHandler(s.Targets)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/enroll", s.enroll)
	mux.HandleFunc("POST /api/v1/renew", s.requireID(s.renew, ca.RoleWorker))
	mux.HandleFunc("POST /api/v1/nodes/{name}/status", s.requireID(s.nodeStatus, ca.RoleWorker))
	mux.HandleFunc("GET /api/v1/nodes", s.require(s.listNodes, ca.RoleOperator))
	mux.HandleFunc("GET /api/v1/nodes/{name}", s.require(s.getNode, ca.RoleOperator))
	mux.HandleFunc("POST /api/v1/nodes/{name}/cordon", s.require(s.nodeAction(s.M.Nodes.Cordon), ca.RoleOperator))
	mux.HandleFunc("POST /api/v1/nodes/{name}/uncordon", s.require(s.nodeAction(s.M.Nodes.Uncordon), ca.RoleOperator))
	s.nodeOpRoutes(mux)
	mux.HandleFunc("POST /api/v1/enrollment-tokens", s.require(s.createToken, ca.RoleOperator))
	mux.HandleFunc("GET /api/v1/operations/{id}", s.requireID(s.getOperation, ca.RoleOperator, ca.RoleDeployer))
	mux.HandleFunc("GET /api/v1/nodes/{name}/assignments", s.requireID(s.nodeAssignments, ca.RoleWorker))
	mux.HandleFunc("GET /api/v1/nodes/{name}/changes", s.requireID(s.nodeChanges, ca.RoleWorker))
	mux.HandleFunc("POST /api/v1/nodes/{name}/instances", s.requireID(s.reportInstances, ca.RoleWorker))
	mux.HandleFunc("POST /api/v1/nodes/{name}/volume-state", s.requireID(s.volumeState, ca.RoleWorker))
	mux.HandleFunc("GET /api/v1/operations/{id}/result", s.requireID(s.operationResult, ca.RoleOperator, ca.RoleDeployer))
	mux.HandleFunc("POST /api/v1/operations/{id}/abort", s.requireID(s.abort, ca.RoleOperator, ca.RoleDeployer))
	mux.HandleFunc("POST /api/v1/apply", s.requireID(s.apply, ca.RoleOperator, ca.RoleDeployer))
	mux.HandleFunc("GET /api/v1/boxes", s.requireID(s.listBoxes, ca.RoleOperator, ca.RoleDeployer))
	s.resourceRoutes(mux)
	s.secretRoutes(mux)
	s.configRoutes(mux)
	s.logRoutes(mux)
	s.execRoutes(mux)
	s.kindRoutes(mux)
	s.sessionRoutes(mux)
	mux.HandleFunc("POST /api/v1/monitoring/credentials", s.require(s.monitoringCredentials, ca.RoleOperator))
	mux.HandleFunc("GET /api/v1/boxes/{name}", s.requireID(s.getBox, ca.RoleOperator, ca.RoleDeployer))
	mux.HandleFunc("DELETE /api/v1/boxes/{name}", s.requireID(s.deleteBox, ca.RoleOperator))
	mux.HandleFunc("POST /api/v1/boxes/{name}/rollback", s.requireID(s.rollback, ca.RoleOperator, ca.RoleDeployer))
	mux.HandleFunc("PATCH /api/v1/boxes/{name}/workloads/{workload}", s.requireID(s.patchWorkload, ca.RoleOperator, ca.RoleDeployer))
	mux.HandleFunc("POST /api/v1/boxes/{name}/workloads/{workload}/restart", s.requireID(s.restartWorkload, ca.RoleOperator, ca.RoleDeployer))
	mux.HandleFunc("DELETE /api/v1/instances/{id}", s.requireID(s.replaceInstance, ca.RoleOperator, ca.RoleDeployer))
	mux.HandleFunc("GET /api/v1/ingress/config", s.require(s.ingressConfig, ca.RoleWorker))
	mux.HandleFunc("POST /api/v1/ingress/ack", s.require(s.ingressAck, ca.RoleWorker))
	mux.HandleFunc("GET /api/v1/ingress/traefik", s.require(s.traefikConfig, ca.RoleIngress, ca.RoleOperator))
	mux.HandleFunc("POST /api/v1/ingress/credentials", s.require(s.ingressCredentials, ca.RoleOperator))
	scrape := s.require(metricsHandler.ServeHTTP, ca.RoleOperator, ca.RoleMonitoring)
	mux.HandleFunc("GET /metrics", scrape)
	mux.HandleFunc("GET /api/v1/metrics/targets", scrape)
	return mux, nil
}

// --- identity and errors ---

type ctxIdentity struct{}

// Identity is the authenticated caller.
type Identity struct {
	Name string
	Role string
	Cert *x509.Certificate
	// Boxes limits a deployer to these Boxes; nil means every Box.
	Boxes []string
}

// MayUseBox reports whether the caller may apply, read, or roll back box.
// A system Box (master.SystemBox) is for operators only.
func (id Identity) MayUseBox(box string) bool {
	if master.SystemBox(box) {
		return id.Role == ca.RoleOperator
	}
	if id.Role != ca.RoleDeployer || id.Boxes == nil {
		return true
	}
	return slices.Contains(id.Boxes, box)
}

// Caller is the identity recorded on operations: role and name, so the same
// name under another role is a different caller.
func (id Identity) Caller() string { return id.Role + "/" + id.Name }

func identity(r *http.Request) (Identity, bool) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
		return Identity{}, false
	}
	leaf := r.TLS.VerifiedChains[0][0]
	role := ca.RoleOf(leaf)
	if role == "" || leaf.Subject.CommonName == "" {
		return Identity{}, false
	}
	boxes, ok := ca.BoxScope(leaf)
	if !ok {
		return Identity{}, false
	}
	return Identity{Name: leaf.Subject.CommonName, Role: role, Cert: leaf, Boxes: boxes}, true
}

// authorize returns the caller if it has one of roles, writing the error
// response otherwise.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request, roles []string) (Identity, bool) {
	id, ok := identity(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, CodeUnauthenticated, "a client certificate from the cluster CA with a Kontiner role is required")
		return Identity{}, false
	}
	if !s.notRevoked(w, id) {
		return Identity{}, false
	}
	for _, role := range roles {
		if id.Role == role {
			return id, true
		}
	}
	writeErr(w, http.StatusForbidden, CodeForbidden, fmt.Sprintf("role %s may not call this endpoint", id.Role))
	return Identity{}, false
}

// require guards a handler that does not need the caller's identity.
func (s *Server) require(h http.HandlerFunc, roles ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.authorize(w, r, roles); ok {
			h(w, r)
		}
	}
}

// requireID guards a handler that needs the caller's identity.
func (s *Server) requireID(h func(http.ResponseWriter, *http.Request, Identity), roles ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if id, ok := s.authorize(w, r, roles); ok {
			h(w, r, id)
		}
	}
}

type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	var b errorBody
	b.Error.Code, b.Error.Message = code, msg
	writeJSON(w, status, b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// fromError maps domain errors to HTTP responses.
func fromError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, CodeNotFound, err.Error())
	case errors.Is(err, store.ErrConflict):
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
	case errors.Is(err, version.ErrIncompatible):
		writeErr(w, http.StatusConflict, CodeIncompatible, err.Error())
	case errors.Is(err, ca.ErrRenewalDenied):
		writeErr(w, http.StatusForbidden, CodeForbidden, err.Error())
	case errors.Is(err, cluster.ErrFenced):
		writeErr(w, http.StatusForbidden, CodeForbidden, "node is fenced or the fence epoch is stale: stop instances, provide stop evidence, and use the epoch from the latest assignment list")
	default:
		writeErr(w, http.StatusInternalServerError, CodeInternal, "internal error")
	}
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBody+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

// --- handlers ---

// EnrollRequest joins a worker.
type EnrollRequest struct {
	Token        string            `json:"token"`
	Name         string            `json:"name"`
	CSR          string            `json:"csr"`
	AgentVersion string            `json:"agentVersion"`
	Arch         string            `json:"arch"`
	Labels       map[string]string `json:"labels,omitempty"`
	Allocatable  cluster.Resources `json:"allocatable"`
}

// CertificateResponse carries an issued certificate.
type CertificateResponse struct {
	Certificate   string `json:"certificate"`
	CACertificate string `json:"caCertificate"`
}

func (s *Server) enroll(w http.ResponseWriter, r *http.Request) {
	var req EnrollRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Token == "" || req.Name == "" || req.CSR == "" {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "token, name, and csr are required")
		return
	}
	res, err := s.M.Enroll(req.Token, req.Name, []byte(req.CSR), cluster.Node{
		Arch: req.Arch, Labels: req.Labels, Allocatable: req.Allocatable, AgentVersion: req.AgentVersion,
	})
	if err != nil {
		s.enrollError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, CertificateResponse{string(res.ClientCertPEM), string(res.CACertPEM)})
}

// enrollError keeps enrollment failures from revealing which nodes exist or
// why a token failed, except for actionable version errors.
func (s *Server) enrollError(w http.ResponseWriter, err error) {
	if errors.Is(err, version.ErrIncompatible) {
		fromError(w, err)
		return
	}
	writeErr(w, http.StatusForbidden, CodeForbidden, "enrollment refused: check the token, node name, and CSR")
}

// RenewRequest carries a CSR for a new key.
type RenewRequest struct {
	CSR string `json:"csr"`
}

func (s *Server) renew(w http.ResponseWriter, r *http.Request, id Identity) {
	var req RenewRequest
	if !decode(w, r, &req) {
		return
	}
	presented := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: id.Cert.Raw})
	res, err := s.M.Renew(presented, []byte(req.CSR), s.now())
	if err != nil {
		if errors.Is(err, ca.ErrRenewalDenied) {
			fromError(w, err)
			return
		}
		writeErr(w, http.StatusBadRequest, CodeInvalid, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, CertificateResponse{string(res.ClientCertPEM), string(res.CACertPEM)})
}

// StatusReport is a worker heartbeat.
type StatusReport struct {
	// FenceEpoch is the token from the latest assignment list (0 until fenced
	// once); a stale one is refused.
	FenceEpoch uint64 `json:"fenceEpoch"`
	// ControlPlaneEpoch is from the latest assignment list (see
	// AssignmentList).
	ControlPlaneEpoch int64  `json:"controlPlaneEpoch"`
	AgentVersion      string `json:"agentVersion"`
	// Address is how the ingress and other nodes reach this worker.
	Address       string `json:"address,omitempty"`
	FreeDiskBytes int64  `json:"freeDiskBytes"`
	DiskPressure  bool   `json:"diskPressure"`
	// Volumes are the named volumes on the worker. Absent (an older agent)
	// keeps what the master recorded; an empty list means none.
	Volumes []string `json:"volumes"`
	// Features are the protocol features the agent supports (see
	// cluster.FeatureRestoreHold).
	Features []string `json:"features,omitempty"`
}

func (s *Server) nodeStatus(w http.ResponseWriter, r *http.Request, id Identity) {
	name := r.PathValue("name")
	if name != id.Name {
		writeErr(w, http.StatusForbidden, CodeForbidden, "a worker may only report its own status")
		return
	}
	var rep StatusReport
	if !decode(w, r, &rep) {
		return
	}
	if !s.currentEpoch(w, rep.ControlPlaneEpoch) {
		return
	}
	n, err := s.M.ReportStatus(name, cluster.Report{FenceEpoch: rep.FenceEpoch, AgentVersion: rep.AgentVersion, Address: rep.Address,
		FreeDiskBytes: rep.FreeDiskBytes, DiskPressure: rep.DiskPressure, At: s.now(), Volumes: rep.Volumes, Features: rep.Features})
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, n)
}

func (s *Server) listNodes(w http.ResponseWriter, _ *http.Request) {
	ns, err := s.M.Nodes.List()
	if err != nil {
		fromError(w, err)
		return
	}
	if ns == nil {
		ns = []cluster.Node{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": ns})
}

func (s *Server) getNode(w http.ResponseWriter, r *http.Request) {
	n, err := s.M.Nodes.Get(r.PathValue("name"))
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, n)
}

func (s *Server) nodeAction(fn func(string) (cluster.Node, error)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		n, err := fn(r.PathValue("name"))
		if err != nil {
			fromError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, n)
	}
}

// TokenRequest asks for an enrollment token.
type TokenRequest struct {
	TTL string `json:"ttl"` // Go duration, default 1h, at most 24h
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request) {
	var req TokenRequest
	if !decode(w, r, &req) {
		return
	}
	ttl := time.Hour
	if req.TTL != "" {
		d, err := time.ParseDuration(req.TTL)
		if err != nil || d <= 0 || d > 24*time.Hour {
			writeErr(w, http.StatusBadRequest, CodeInvalid, "ttl must be a duration between 0 and 24h")
			return
		}
		ttl = d
	}
	token, err := s.M.IssueEnrollmentToken(ttl)
	if err != nil {
		fromError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]string{"token": token, "expiresIn": ttl.String()})
}

// OperationView is the API form of an operation (without the client's
// idempotency key).
type OperationView struct {
	ID        string               `json:"id"`
	Type      string               `json:"type"`
	Target    string               `json:"target"`
	Phase     operation.Phase      `json:"phase"`
	Reason    string               `json:"reason,omitempty"`
	Progress  []operation.Progress `json:"progress,omitempty"`
	Caller    string               `json:"caller,omitempty"` // role/name that started it
	Ref       string               `json:"ref,omitempty"`    // e.g. the Box revision it rolls out
	CreatedAt time.Time            `json:"createdAt"`
	UpdatedAt time.Time            `json:"updatedAt"`
}

func viewOf(op operation.Operation) OperationView {
	return OperationView{ID: op.ID, Type: op.Type, Target: op.Target, Phase: op.Phase, Reason: op.Reason,
		Progress: op.Progress, Caller: op.Caller, Ref: op.Ref, CreatedAt: op.CreatedAt, UpdatedAt: op.UpdatedAt}
}

func (s *Server) getOperation(w http.ResponseWriter, r *http.Request, id Identity) {
	op, ok := s.visibleOperation(w, r, id)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, viewOf(op))
}
