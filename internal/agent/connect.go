// Package agent connects a worker to its master: enrollment (join), the
// mTLS client for the node API, and the sync loop that runs assignments
// through an Executor and reports instance status.
package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/savana-id/kontiner/internal/logrelay"
	"github.com/savana-id/kontiner/internal/worker"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
)

// ClusterInfo is how a joined worker reaches its master, saved at join.
type ClusterInfo struct {
	Server   string    `json:"server"`
	NodeName string    `json:"nodeName"`
	JoinedAt time.Time `json:"joinedAt"`
}

func clusterPath(dataDir string) string { return filepath.Join(dataDir, "cluster.json") }

// LoadCluster returns the saved cluster connection, or os.ErrNotExist when
// the worker has not joined a cluster.
func LoadCluster(dataDir string) (ClusterInfo, error) {
	b, err := os.ReadFile(clusterPath(dataDir))
	if err != nil {
		return ClusterInfo{}, err
	}
	var c ClusterInfo
	if err := json.Unmarshal(b, &c); err != nil {
		return ClusterInfo{}, fmt.Errorf("read %s: %w", clusterPath(dataDir), err)
	}
	return c, nil
}

// JoinOptions describe an enrollment.
type JoinOptions struct {
	Server   string // https://host:port of the master API
	Token    string // one-time enrollment token
	NodeName string
	Labels   map[string]string
	// The cluster CA is trusted by exactly one of: its PEM (copied out of
	// band) or its fingerprint (ca.Fingerprint, printed by `node token create`).
	CAPEM       []byte
	CAFinger    string
	Arch        string
	Version     string
	Allocatable cluster.Resources
	DataDir     string
}

// Join enrolls this worker: it trusts the master only through the pinned
// CA, sends a CSR (the private key never leaves the worker), checks the
// issued certificate, and saves the identity and the server address.
func Join(ctx context.Context, o JoinOptions) error {
	server, host, err := parseServer(o.Server)
	if err != nil {
		return fmt.Errorf("join: %w", err)
	}
	o.Server = server
	if err := cluster.ValidateNodeName(o.NodeName); err != nil {
		return fmt.Errorf("join: %w", err)
	}
	if (len(o.CAPEM) == 0) == (o.CAFinger == "") {
		return errors.New("join: give exactly one of --ca-file or --ca-sha256 to trust the cluster CA")
	}
	// One join at a time per data dir: a second process must not replace
	// the pending key after the master has bound the token to the first.
	unlock, err := joinLock(o.DataDir)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := LoadCluster(o.DataDir); err == nil {
		return fmt.Errorf("join: this worker already joined a cluster (%s); remove it before joining again", clusterPath(o.DataDir))
	}
	var tlsConf *tls.Config
	if len(o.CAPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(o.CAPEM) {
			return errors.New("join: --ca-file holds no PEM certificate")
		}
		tlsConf = &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool}
	} else {
		tlsConf = pinnedTLS(o.CAFinger, host)
	}
	keyPEM, csrPEM, err := pendingKey(o.DataDir, o.NodeName)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(api.EnrollRequest{
		Token: o.Token, Name: o.NodeName, CSR: string(csrPEM), AgentVersion: o.Version,
		Arch: o.Arch, Labels: o.Labels, Allocatable: o.Allocatable,
	})
	hc := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: tlsConf}, CheckRedirect: noRedirect}
	var resp api.CertificateResponse
	if err := call(ctx, hc, http.MethodPost, o.Server+"/api/v1/enroll", body, &resp); err != nil {
		return fmt.Errorf("join: %w", err)
	}
	caPEM := []byte(resp.CACertificate)
	return saveJoin(o, keyPEM, []byte(resp.Certificate), caPEM)
}

// JoinSystemWorker saves an identity issued by the local master authority.
// The same pending key is used if bootstrap was interrupted.
func JoinSystemWorker(o JoinOptions, issue func([]byte) ([]byte, error)) error {
	server, _, err := parseServer(o.Server)
	if err != nil {
		return err
	}
	o.Server, o.NodeName = server, cluster.SystemWorkerName
	unlock, err := joinLock(o.DataDir)
	if err != nil {
		return err
	}
	defer unlock()
	if current, err := LoadCluster(o.DataDir); err == nil {
		if current.NodeName != o.NodeName {
			return errors.New("system worker data directory belongs to another node")
		}
		key, cert, authority, err := worker.LoadIdentity(o.DataDir)
		if err != nil {
			return err
		}
		if err := checkIssued(authority, cert, key, o); err != nil {
			return err
		}
		if current.Server == o.Server {
			return nil
		}
		// The master host's address changed (install.sh master moves it when
		// the old one is gone). The identity was checked against the local
		// authority's CA above, so only the URL is updated.
		current.Server = o.Server
		info, _ := json.MarshalIndent(current, "", "  ")
		return writeFile(clusterPath(o.DataDir), info, 0o600)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	key, csr, err := pendingKey(o.DataDir, o.NodeName)
	if err != nil {
		return err
	}
	cert, err := issue(csr)
	if err != nil {
		return err
	}
	return saveJoin(o, key, cert, o.CAPEM)
}

func saveJoin(o JoinOptions, keyPEM, certPEM, caPEM []byte) error {
	if err := checkIssued(caPEM, certPEM, keyPEM, o); err != nil {
		return fmt.Errorf("join: %w", err)
	}
	if err := worker.SaveIdentity(o.DataDir, keyPEM, certPEM, caPEM); err != nil {
		return err
	}
	info, _ := json.MarshalIndent(ClusterInfo{Server: o.Server, NodeName: o.NodeName, JoinedAt: time.Now().UTC()}, "", "  ")
	if err := writeFile(clusterPath(o.DataDir), info, 0o600); err != nil {
		return err
	}
	return os.Remove(pendingPath(o.DataDir, o.NodeName))
}

// pendingPath names the pending key by a digest of the node name: a node
// name may be 253 bytes, more than a file name may hold.
func pendingPath(dataDir, node string) string {
	sum := sha256.Sum256([]byte(node))
	return filepath.Join(dataDir, "pki", "pending-"+hex.EncodeToString(sum[:])+".key")
}

// ErrJoinInProgress means another `node join` holds this data dir.
var ErrJoinInProgress = errors.New("join: another node join is running for this data dir")

// joinLock takes an exclusive, non-blocking lock on <data-dir>/pki/join.lock
// for the whole join. The kernel drops it if the process dies.
func joinLock(dataDir string) (func(), error) {
	dir := filepath.Join(dataDir, "pki")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "join.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrJoinInProgress
		}
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// pendingKey returns the key for this join, saved before the first attempt.
// Re-running the join after a lost response reuses it, so the master can
// recognise the retry (same token, node, and key) and sign it again.
func pendingKey(dataDir, node string) (keyPEM, csrPEM []byte, err error) {
	path := pendingPath(dataDir, node)
	if keyPEM, err = os.ReadFile(path); err == nil {
		csrPEM, err = worker.CSRForKey(node, keyPEM)
		return keyPEM, csrPEM, err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	if keyPEM, csrPEM, err = worker.GenerateCSR(node); err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, nil, err
	}
	return keyPEM, csrPEM, writeFile(path, keyPEM, 0o600)
}

// parseServer checks the master URL and returns it without a trailing slash,
// with the host (name or IP) the server certificate must be valid for.
func parseServer(raw string) (server, host string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", "", errors.New("--server must be an https:// URL with a host")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return "", "", errors.New("--server must be only https://host[:port], without user, path, query or fragment")
	}
	return "https://" + u.Host, u.Hostname(), nil
}

// noRedirect refuses every redirect: the enrollment token and the node's
// requests go only to the server the operator named.
func noRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("refusing redirect to %s", req.URL.Redacted())
}

// pinnedTLS trusts the server only if it presents, after its leaf, a CA
// certificate with the pinned fingerprint that signed a leaf valid for host:
// the name or IP from the --server URL, not the SNI (which is empty for an
// IP address).
func pinnedTLS(fingerprint, host string) *tls.Config {
	want := strings.ToLower(strings.TrimSpace(fingerprint))
	if !strings.HasPrefix(want, "sha256:") {
		want = "sha256:" + want
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // replaced by VerifyConnection below
		VerifyConnection: func(cs tls.ConnectionState) error {
			if host == "" {
				return errors.New("no expected server host to verify")
			}
			if len(cs.PeerCertificates) == 0 {
				return errors.New("the server presented no certificate")
			}
			for _, c := range cs.PeerCertificates[1:] {
				if subtle.ConstantTimeCompare([]byte(ca.Fingerprint(c)), []byte(want)) != 1 {
					continue
				}
				pool := x509.NewCertPool()
				pool.AddCert(c)
				_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: pool, DNSName: host, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
				return err
			}
			return fmt.Errorf("the server did not present the cluster CA %s", want)
		},
	}
}

// checkIssued verifies the enrollment answer: the CA matches what was
// trusted, and the certificate is a worker identity for this node, for our
// key, signed by that CA.
func checkIssued(caPEM, certPEM, keyPEM []byte, o JoinOptions) error {
	caCert, err := parseCert(caPEM)
	if err != nil {
		return fmt.Errorf("CA certificate in response: %w", err)
	}
	if o.CAFinger != "" && !strings.EqualFold(ca.Fingerprint(caCert), strings.TrimSpace(withPrefix(o.CAFinger))) {
		return errors.New("the master returned a CA that differs from the pinned one")
	}
	if len(o.CAPEM) > 0 {
		pinned, err := parseCert(o.CAPEM)
		if err != nil || !pinned.Equal(caCert) {
			return errors.New("the master returned a CA that differs from --ca-file")
		}
	}
	cert, err := parseCert(certPEM)
	if err != nil {
		return fmt.Errorf("issued certificate: %w", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return fmt.Errorf("issued certificate does not chain to the cluster CA: %w", err)
	}
	if cert.Subject.CommonName != o.NodeName || ca.RoleOf(cert) != ca.RoleWorker {
		return fmt.Errorf("issued certificate is for %q (%s), not worker %q", cert.Subject.CommonName, ca.RoleOf(cert), o.NodeName)
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return fmt.Errorf("issued certificate does not match this worker's key: %w", err)
	}
	return nil
}

func withPrefix(f string) string {
	if strings.HasPrefix(strings.ToLower(f), "sha256:") {
		return f
	}
	return "sha256:" + f
}

func parseCert(p []byte) (*x509.Certificate, error) {
	b, _ := pem.Decode(p)
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, errors.New("not a PEM certificate")
	}
	return x509.ParseCertificate(b.Bytes)
}

// Master is the worker's mTLS client for its own node's API.
type Master struct {
	Server        string
	Node          string
	HTTP          *http.Client
	materialEpoch atomic.Int64
}

// ConnectMaster builds the client from the saved identity and cluster info.
func ConnectMaster(dataDir string) (*Master, error) {
	info, err := LoadCluster(dataDir)
	if err != nil {
		return nil, fmt.Errorf("this worker has not joined a cluster (run kt node join): %w", err)
	}
	keyPEM, certPEM, caPEM, err := worker.LoadIdentity(dataDir)
	if err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("worker identity has no CA certificate")
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, Certificates: []tls.Certificate{pair}}}
	return &Master{Server: info.Server, Node: info.NodeName, HTTP: &http.Client{Timeout: 30 * time.Second, Transport: tr, CheckRedirect: noRedirect}}, nil
}

func (m *Master) nodeURL(suffix string) string {
	return m.Server + "/api/v1/nodes/" + url.PathEscape(m.Node) + suffix
}

// ReportStatus sends the heartbeat.
func (m *Master) ReportStatus(ctx context.Context, r api.StatusReport) error {
	b, _ := json.Marshal(r)
	return call(ctx, m.HTTP, http.MethodPost, m.nodeURL("/status"), b, nil)
}

// Assignments returns what this node must run.
func (m *Master) Assignments(ctx context.Context) (api.AssignmentList, error) {
	var l api.AssignmentList
	err := call(ctx, m.HTTP, http.MethodGet, m.nodeURL("/assignments"), nil, &l)
	if err == nil {
		m.materialEpoch.Store(l.ControlPlaneEpoch)
	}
	return l, err
}

// Changes waits until the master has a change since the given version (0: the
// current one) and returns the new version; after 20s it returns since.
func (m *Master) Changes(ctx context.Context, since uint64) (uint64, error) {
	var c api.NodeChanges
	err := call(ctx, m.HTTP, http.MethodGet, m.nodeURL(fmt.Sprintf("/changes?wait=20s&since=%d", since)), nil, &c)
	return c.Version, err
}

// InstanceMaterial fetches Secret values and optionally exchanges an instance CSR.
func (m *Master) InstanceMaterial(ctx context.Context, instance string, generation uint64, csr string) (api.InstanceMaterial, error) {
	body, _ := json.Marshal(api.InstanceMaterialRequest{PlacementGeneration: generation, ControlPlaneEpoch: m.materialEpoch.Load(), CSR: csr})
	var out api.InstanceMaterial
	err := call(ctx, m.HTTP, http.MethodPost, m.nodeURL("/instance-material/"+url.PathEscape(instance)), body, &out)
	return out, err
}

// ReportInstances sends instance statuses and returns those the master
// rejected (the agent must stop them).
func (m *Master) ReportInstances(ctx context.Context, r api.InstanceReport) (api.InstanceReportResult, error) {
	b, _ := json.Marshal(r)
	var res api.InstanceReportResult
	err := call(ctx, m.HTTP, http.MethodPost, m.nodeURL("/instances"), b, &res)
	return res, err
}

// LogRequests long-polls the master for log requests for this node.
func (m *Master) LogRequests(ctx context.Context) ([]logrelay.Request, error) {
	var l struct {
		Items []logrelay.Request `json:"items"`
	}
	err := call(ctx, m.HTTP, http.MethodGet, m.nodeURL("/log-requests?wait=20s"), nil, &l)
	return l.Items, err
}

// LogReply answers a log request.
func (m *Master) LogReply(ctx context.Context, r logrelay.Reply) error {
	b, _ := json.Marshal(r)
	return call(ctx, m.HTTP, http.MethodPost, m.nodeURL("/log-replies"), b, nil)
}

// APIError is an error answer from the master.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("master: %s (%d %s)", e.Message, e.Status, e.Code)
}

// Fenced reports whether the master refused because this node is fenced.
func Fenced(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusForbidden && strings.Contains(ae.Message, "fenced")
}

// StaleEpoch reports a refusal for a stale control-plane epoch: the
// master's state was restored; fetch assignments again.
func StaleEpoch(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusConflict && ae.Code == api.CodeStaleEpoch
}

func call(ctx context.Context, hc *http.Client, method, u string, body []byte, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode/100 != 2 {
		ae := &APIError{Status: resp.StatusCode, Message: strings.TrimSpace(string(data))}
		var eb struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		if json.Unmarshal(data, &eb) == nil && eb.Error.Message != "" {
			ae.Code, ae.Message = eb.Error.Code, eb.Error.Message
		}
		return ae
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode %s: %w", u, err)
		}
	}
	return nil
}

// writeFile writes data durably: temp file, fsync, rename, fsync dir.
func writeFile(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// VolumeState returns the ownership records of the named volumes and the
// running moves.
func (m *Master) VolumeState(ctx context.Context, r api.VolumeStateRequest) (api.VolumeState, error) {
	b, _ := json.Marshal(r)
	var vs api.VolumeState
	err := call(ctx, m.HTTP, http.MethodPost, m.nodeURL("/volume-state"), b, &vs)
	return vs, err
}

// AttachSession joins the interactive exec session id that the master
// announced: out (the command's output frames) streams as the request
// body, and the returned body streams the client's input frames. Both stay
// open for the whole session, so the call has no overall timeout; ctx
// ends it.
func (m *Master) AttachSession(ctx context.Context, id string, out io.Reader) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.nodeURL("/exec-sessions/"+url.PathEscape(id)), out)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-kontiner-exec")
	hc := &http.Client{Transport: m.HTTP.Transport, CheckRedirect: noRedirect}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		ae := &APIError{Status: resp.StatusCode, Message: strings.TrimSpace(string(data))}
		var eb struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		if json.Unmarshal(data, &eb) == nil && eb.Error.Message != "" {
			ae.Code, ae.Message = eb.Error.Code, eb.Error.Message
		}
		return nil, ae
	}
	return resp.Body, nil
}
