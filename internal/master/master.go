// Package master bootstraps the Kontiner control plane's local state: the
// data-directory layout, the cluster CA, and the enrollment token store.
// Running etcd and the API as bootstrap containers is a separate runtime
// concern (like the registry) and is not handled here.
package master

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"github.com/savana-id/kontiner/internal/hpa"
	"github.com/savana-id/kontiner/internal/version"
	"github.com/savana-id/kontiner/internal/vertical"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/enroll"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

const caCommonName = "kontiner-ca"

// MaxTokenTTL caps how long an enrollment token may be valid.
const MaxTokenTTL = 24 * time.Hour

// Master holds the bootstrapped control-plane state.
type Master struct {
	DataDir    string
	CA         *ca.CA
	Tokens     *enroll.Store
	Nodes      *cluster.NodeRegistry
	Operations *operation.Store
	// KV is the control-plane store backing the registries above.
	KV store.KV
	// Autoscaler is the horizontal autoscaler's state; the Controller
	// drives it (ScaleWorkloads) and metrics read it. Bootstrap creates it;
	// nil disables autoscaling and the HPA series.
	Autoscaler *hpa.Autoscaler
	// Vertical holds the latest vertical recommendations for display. Nil
	// until the recommendation controller runs.
	Vertical *vertical.Board
	// Version is the master's build version for the worker skew check.
	// Bootstrap sets it to version.Version.
	Version string
	// CACreated reports whether this bootstrap created the CA (vs. loaded one).
	CACreated bool

	// sched serializes placement: choosing nodes reads the free capacity
	// of every node, so two Boxes placed at once must not both take it.
	sched sync.Mutex
	// kick, when a Controller runs, queues a Box whose state changed.
	kick atomic.Pointer[func(box string)]
	// objWatch wakes the watchers of plugin objects (WatchObjects).
	objWatch notifier
	// changes wakes the workers waiting for new work (WatchChanges).
	changes changeFeed
	// revocations caches the revoked client identities for the API.
	revocations revocationCache
	// started is when this process opened the state, and clock the time
	// silentNodes compares heartbeats with (nil: time.Now).
	started time.Time
	clock   func() time.Time
}

// notify tells the running Controller, if any, that box needs work.
func (m *Master) notify(box string) {
	if f := m.kick.Load(); f != nil && box != "" {
		(*f)(box)
	}
}

func pkiDir(dataDir string) string     { return filepath.Join(dataDir, "master", "pki") }
func tokensPath(dataDir string) string { return filepath.Join(dataDir, "master", "tokens.json") }
func statePath(dataDir string) string  { return filepath.Join(dataDir, "master", "state.json") }

// OpenAuthority loads only the CA and the enrollment token store, without
// the control-plane state, so offline commands (issuing identities and
// tokens) work while `master serve` holds the state. The token store has its
// own cross-process lock. Bootstrap must have run first.
func OpenAuthority(dataDir string) (*Master, error) {
	authority, existed, err := ca.LoadFrom(pkiDir(dataDir))
	if err != nil {
		return nil, err
	}
	if !existed {
		return nil, fmt.Errorf("no cluster CA in %s: run `kt master init` first", pkiDir(dataDir))
	}
	return &Master{DataDir: dataDir, CA: authority, Tokens: enroll.NewStore(tokensPath(dataDir)), Version: version.Version}, nil
}

// Close releases the control-plane state (and its single-writer lock).
func (m *Master) Close() error {
	if m == nil {
		return nil // a failed Bootstrap in a test cleanup
	}
	if c, ok := m.KV.(interface{ Close() error }); ok {
		return c.Close()
	}
	return nil
}

// etcdDir is the embedded etcd's data directory.
func etcdDir(dataDir string) string { return filepath.Join(dataDir, "master", "etcd") }

// StoreOptions selects the control-plane store: the etcd embedded in the
// master (data in <data-dir>/master/etcd) unless EtcdEndpoints name an
// external etcd cluster.
type StoreOptions struct {
	EtcdEndpoints []string
	EtcdTLS       *tls.Config
}

func (o StoreOptions) etcd(dataDir string) store.EtcdOptions {
	return store.EtcdOptions{Dir: etcdDir(dataDir), Endpoints: o.EtcdEndpoints, TLS: o.EtcdTLS}
}

// Backup writes a verified copy of the control-plane state to w. It works
// while the master runs. The CA and tokens are backed up separately (see
// docs/setup-master.md): the CA key never goes into the state backup.
func Backup(dataDir string, w io.Writer) error { return BackupWith(dataDir, StoreOptions{}, w) }

// BackupWith is Backup for the store o selects. A running master's
// embedded etcd is read through its private socket.
func BackupWith(dataDir string, o StoreOptions, w io.Writer) error {
	kv, err := OpenAdminState(dataDir, o)
	if err != nil {
		return err
	}
	defer kv.Close()
	return kv.Backup(w)
}

// OpenAdminState opens the control-plane state for an administrative
// command on the master host, whether or not the master runs: a running
// master's embedded etcd is reached through its private socket.
func OpenAdminState(dataDir string, o StoreOptions) (*store.EtcdKV, error) {
	if len(o.EtcdEndpoints) == 0 && store.EmbeddedRunning(etcdDir(dataDir)) {
		return store.DialEmbedded(etcdDir(dataDir), "")
	}
	return openState(dataDir, o)
}

// Restore replaces the control-plane state from a backup while the master is
// stopped, and returns the new control-plane epoch.
func Restore(dataDir string, r io.Reader) (int64, error) {
	return RestoreWith(dataDir, StoreOptions{}, r)
}

// RestoreWith is Restore for the store o selects. With an external etcd
// cluster, every master must be stopped first: that cannot be checked here.
func RestoreWith(dataDir string, o StoreOptions, r io.Reader) (int64, error) {
	return RestoreChecked(dataDir, o, r, RestoreOptions{})
}

// RestoreOptions tune a restore.
type RestoreOptions struct {
	// Force restores even when CheckRestore finds agents that cannot take
	// part safely (the operator has upgraded or stopped them).
	Force bool
}

// RestoreChecked validates the backup and the agents it records
// (CheckRestore), replaces the state, and starts the restore hold: workloads
// with volumes stay inactive and no volume copy is deleted until every
// worker has resynced and reported its copies (see RestoreHold).
func RestoreChecked(dataDir string, o StoreOptions, r io.Reader, ro RestoreOptions) (int64, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	if problems, err := CheckRestore(bytes.NewReader(raw)); err != nil {
		return 0, err
	} else if len(problems) > 0 && !ro.Force {
		return 0, fmt.Errorf("%w:\n  %s\nupgrade (or stop and fence) these workers, or pass --force", ErrRestoreUnsafe, strings.Join(problems, "\n  "))
	}
	kv, err := openState(dataDir, o)
	if err != nil {
		return 0, err
	}
	defer kv.Close()
	epoch, err := kv.Import(bytes.NewReader(raw), false)
	if err != nil {
		return 0, err
	}
	if err := beginRestoreHold(kv, epoch, time.Now()); err != nil {
		return epoch, fmt.Errorf("restored, but the restore hold was not recorded: %w", err)
	}
	return epoch, nil
}

// ErrRestoreUnsafe means the backup records workers that cannot take part in
// a restore safely.
var ErrRestoreUnsafe = errors.New("master: restore would be unsafe")

// CheckRestore verifies a backup (format and checksum) and lists the workers
// it records that could act on the restored state unsafely: any unfenced
// node whose agent has run must be compatible with this master and honour
// the restore hold (cluster.FeatureRestoreHold); otherwise it could start a
// workload with volumes on a stale copy before ownership is reconciled.
func CheckRestore(r io.Reader) ([]string, error) {
	snap := store.NewMemKV()
	if err := snap.Restore(r); err != nil {
		return nil, err
	}
	nodes, err := cluster.NewNodeRegistry(snap).List()
	if err != nil {
		return nil, err
	}
	var problems []string
	for _, n := range nodes {
		if n.Fenced || n.LastHeartbeat.IsZero() {
			continue
		}
		if n.AgentVersion == "" {
			problems = append(problems, fmt.Sprintf("%s: agent version unknown", n.Name))
			continue
		}
		if err := version.CheckSkew(version.Version, n.AgentVersion); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", n.Name, err))
			continue
		}
		if !n.HasFeature(cluster.FeatureRestoreHold) {
			problems = append(problems, fmt.Sprintf("%s: agent %s does not support the restore hold", n.Name, n.AgentVersion))
		}
	}
	return problems, nil
}

// openState opens the control-plane store, moving the state of a master
// that kept it in master/state.json (before etcd) into etcd on first use.
func openState(dataDir string, o StoreOptions) (*store.EtcdKV, error) {
	kv, err := store.OpenEtcd(o.etcd(dataDir))
	if errors.Is(err, store.ErrLocked) {
		return nil, fmt.Errorf("%w: stop it, or use the API", err)
	}
	if err != nil {
		return nil, err
	}
	if err := migrateFileState(dataDir, kv); err != nil {
		kv.Close()
		return nil, err
	}
	return kv, nil
}

// migrateFileState imports master/state.json into etcd once, keeping the
// control-plane epoch (workers carry on), then renames the file. It is safe
// to repeat after a crash: a marker file says an import was under way, and
// an import replaces whatever a previous attempt left.
func migrateFileState(dataDir string, kv *store.EtcdKV) error {
	path := statePath(dataDir)
	marker := path + ".migrating"
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	// A master of the previous version still running on this state would
	// keep writing to it.
	unlock, err := store.LockFile(path + ".lock")
	if err != nil {
		return fmt.Errorf("move %s into etcd: %w", path, err)
	}
	defer unlock()
	_, statErr := os.Stat(marker)
	empty, err := kv.Empty()
	if err != nil {
		return err
	}
	if !empty && statErr != nil {
		return fmt.Errorf("%s exists but etcd already holds state: move one of them aside (the file is the state from before etcd)", path)
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	_, err = kv.Import(f, true)
	f.Close()
	if err != nil {
		return fmt.Errorf("move %s into etcd: %w", path, err)
	}
	if err := os.Rename(path, path+".moved-to-etcd"); err != nil {
		return err
	}
	return os.Remove(marker)
}

// Bootstrap prepares the master data directory, loading the cluster CA if one
// exists or creating and persisting it otherwise, and opens the enrollment
// token store. It is idempotent: a second call reuses the existing CA.
func Bootstrap(dataDir string) (*Master, error) { return BootstrapWith(dataDir, StoreOptions{}) }

// BootstrapWith is Bootstrap with the control-plane store o selects.
func BootstrapWith(dataDir string, o StoreOptions) (*Master, error) {
	authority, existed, err := ca.LoadFrom(pkiDir(dataDir))
	if err != nil {
		return nil, err
	}
	created := false
	if !existed {
		authority, err = ca.Generate(caCommonName)
		if err != nil {
			return nil, err
		}
		if err := authority.SaveTo(pkiDir(dataDir)); err != nil {
			return nil, err
		}
		created = true
	}
	// The control-plane state lives in etcd: embedded in this process for a
	// single master, or an external cluster.
	kv, err := openState(dataDir, o)
	if err != nil {
		return nil, err
	}
	return &Master{
		started:    time.Now(),
		DataDir:    dataDir,
		CA:         authority,
		Tokens:     enroll.NewStore(tokensPath(dataDir)),
		Nodes:      cluster.NewNodeRegistry(kv),
		Operations: operation.NewStore(kv),
		KV:         kv,
		CACreated:  created,
		Version:    version.Version,
		Autoscaler: hpa.New(),
	}, nil
}

// IssueEnrollmentToken issues a one-time worker enrollment token valid for ttl
// and returns the token string ("id.secret"). ttl must be positive and at most
// MaxTokenTTL.
func (m *Master) IssueEnrollmentToken(ttl time.Duration) (string, error) {
	if ttl <= 0 {
		return "", fmt.Errorf("token ttl must be positive")
	}
	if ttl > MaxTokenTTL {
		return "", fmt.Errorf("token ttl %s exceeds maximum %s", ttl, MaxTokenTTL)
	}
	tokenString, _, err := m.Tokens.Issue(ttl)
	return tokenString, err
}
