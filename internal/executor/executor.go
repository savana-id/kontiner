// Package executor runs assigned instances as OCI containers with runc: it
// pulls the image by digest, prepares a disposable rootfs, reserves and binds
// named volumes, writes the bundle with Kontiner's secure defaults, runs the
// container in the foreground (stdout/stderr into the local log buffer, exit
// status from runc), probes readiness inside the container's network
// namespace, and on stop or exit tears everything down before it reports the
// volumes unmounted.
package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/cgroupstat"
	"github.com/savana-id/kontiner/internal/image"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/logbuf"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/podnet"
	"github.com/savana-id/kontiner/internal/quantity"
	"github.com/savana-id/kontiner/internal/runtime"
	"github.com/savana-id/kontiner/internal/secretenv"
	"github.com/savana-id/kontiner/internal/volume"
	"golang.org/x/sys/unix"
)

// Runtime is the OCI runtime (runtime.Runc).
type Runtime interface {
	RunCommand(id, bundleDir string) *exec.Cmd
	Kill(ctx context.Context, id, signal string) error
	Delete(ctx context.Context, id string, force bool) error
	State(ctx context.Context, id string) (runtime.State, error)
	List(ctx context.Context) ([]string, error)
}

// ProbeFunc checks readiness of the container whose init is pid.
type ProbeFunc func(ctx context.Context, pid int, get instance.HTTPGet) error

// Defaults.
const (
	DefaultStopGrace = 10 * time.Second
	DefaultPids      = 4096
	killWait         = 10 * time.Second
	// firstProbeWait separates the first two readiness probes; each later
	// wait is half as long again, up to Config.ProbeInterval.
	firstProbeWait = 50 * time.Millisecond
)

// Config wires an Executor.
type Config struct {
	Dir      string // instance directories live in Dir/<instance>
	Runtime  Runtime
	Puller   image.Puller
	RootFS   image.RootFS
	Platform image.Platform
	// Volumes is the worker's volume store; nil fails workloads with volumes.
	Volumes *volume.Store
	Node    string
	// UserNS maps container IDs to the worker's host range; nil runs
	// without a user namespace.
	UserNS    *runtime.IDMap
	StopGrace time.Duration
	// ProbeInterval is the longest wait between readiness probes (default
	// 1s); a starting instance is probed more often.
	ProbeInterval time.Duration
	// Probe defaults to an HTTP GET from inside the container's network
	// namespace.
	Probe ProbeFunc
	// NetnsDial opens a connection from inside the network namespace of
	// pid (default: setns into it). Used by Dial.
	NetnsDial func(ctx context.Context, pid int, network, addr string) (net.Conn, error)
	// CgroupParent holds each instance's cgroup (default /kontiner), so
	// executors sharing a host keep their cgroups apart.
	CgroupParent string
	// CgroupRoot is where the cgroup v2 hierarchy is mounted (default
	// /sys/fs/cgroup); CPU sampling reads CgroupRoot/CgroupParent/<id>.
	CgroupRoot string
	// Net, when set, gives every instance an internal IP on the worker's
	// bridge; nil leaves instances with only loopback.
	Net        Network
	Material   materialSource
	LogOptions logbuf.Options
	Log        io.Writer
}

// Network attaches instances to the worker's instance network
// (podnet.Network).
type Network interface {
	Attach(id, box, dir string) (podnet.Attachment, error)
	Detach(ctx context.Context, id string) error
}

// Executor implements agent.Executor.
type Executor struct {
	cfg  Config
	mu   sync.Mutex
	inst map[string]*inst
	// changed holds a token while a phase change waits to be reported.
	changed chan struct{}
	cpu     *cgroupstat.Sampler
	// mem holds each instance's memory use at its latest CPU sample.
	memMu sync.Mutex
	mem   map[string]uint64
}

type inst struct {
	a        master.Assignment
	st       agent.ExecStatus
	cancel   context.CancelFunc
	stopping bool
	started  bool          // the runc process was started
	exited   chan struct{} // closed when the runc process has exited
	done     chan struct{} // closed when the instance is torn down
	// cleanupErr keeps a failed teardown so Stop can retry it.
	cleanupErr error
	material   *instanceMaterial
	envPipe    *secretEnvPipe
	// reason is the terminal reason without the teardown note.
	reason string
	// logs takes the instance's events while its process runs; nil before
	// and after. Guarded by Executor.mu.
	logs *logbuf.InstanceLog
}

// event records an event in the instance's log (e.mu held).
func (in *inst) event(format string, args ...any) {
	if in.logs != nil {
		_ = in.logs.Event(fmt.Sprintf(format, args...))
	}
}

var _ agent.Executor = (*Executor)(nil)

// New returns an executor. Call Recover before the first Start.
func New(cfg Config) *Executor {
	if cfg.StopGrace <= 0 {
		cfg.StopGrace = DefaultStopGrace
	}
	if cfg.ProbeInterval <= 0 {
		cfg.ProbeInterval = time.Second
	}
	if cfg.Probe == nil {
		cfg.Probe = netnsHTTPProbe
	}
	if cfg.NetnsDial == nil {
		cfg.NetnsDial = func(ctx context.Context, pid int, network, addr string) (net.Conn, error) {
			return dialInNetns(pid)(ctx, network, addr)
		}
	}
	if cfg.CgroupParent == "" {
		cfg.CgroupParent = "/kontiner"
	}
	if cfg.CgroupRoot == "" {
		cfg.CgroupRoot = "/sys/fs/cgroup"
	}
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	return &Executor{cfg: cfg, inst: map[string]*inst{}, changed: make(chan struct{}, 1), cpu: cgroupstat.NewSampler(), mem: map[string]uint64{}}
}

// CPUCores implements agent.CPUSource from the instance's cgroup.
func (e *Executor) CPUCores(id string) (float64, bool) {
	if !instanceIDRE.MatchString(id) {
		return 0, false
	}
	u, err := e.cpu.Sample(id, filepath.Join(e.cfg.CgroupRoot, e.cfg.CgroupParent, id))
	e.memMu.Lock()
	if err == nil && u.HasMemoryStats {
		e.mem[id] = u.MemoryCurrent
	} else {
		delete(e.mem, id)
	}
	e.memMu.Unlock()
	return u.Cores, err == nil && u.HasCores
}

// MemoryBytes implements agent.MemorySource: the memory use read with the
// instance's latest CPU sample.
func (e *Executor) MemoryBytes(id string) (uint64, bool) {
	e.memMu.Lock()
	defer e.memMu.Unlock()
	b, ok := e.mem[id]
	return b, ok
}

// Retain implements agent.CPUSource.
func (e *Executor) Retain(live map[string]bool) {
	e.cpu.Retain(live)
	e.memMu.Lock()
	for id := range e.mem {
		if !live[id] {
			delete(e.mem, id)
		}
	}
	e.memMu.Unlock()
}

// instanceIDRE keeps an instance ID safe as a path element, runc ID, and
// cgroup name. IDs are <box>-<workload>-<8 hex>: up to 63+1+63+1+8 = 136.
var instanceIDRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,158}[a-z0-9])?$`)

func (e *Executor) dir(id string) string { return filepath.Join(e.cfg.Dir, id) }

// meta is persisted before anything is reserved, so Recover can undo an
// instance after the agent died.
type meta struct {
	InstanceID string    `json:"instanceID"`
	Volumes    []string  `json:"volumes,omitempty"`
	StartedAt  time.Time `json:"startedAt"`
}

const metaFile = "instance.json"

// Start begins running an assignment; a known instance is left alone.
func (e *Executor) Start(_ context.Context, a master.Assignment) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.inst[a.InstanceID]; ok {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	in := &inst{a: a, cancel: cancel, exited: make(chan struct{}), done: make(chan struct{}),
		st: agent.ExecStatus{InstanceID: a.InstanceID, Phase: instance.PhaseStarting}}
	e.inst[a.InstanceID] = in
	go e.run(ctx, in)
	return nil
}

// Stop starts stopping an instance and returns at once; the sync loop calls
// it every round until the instance is terminal. A failed teardown is
// retried here.
func (e *Executor) Stop(ctx context.Context, id string) error {
	e.mu.Lock()
	in, ok := e.inst[id]
	if !ok {
		e.mu.Unlock()
		return nil
	}
	retry := in.st.Phase.Terminal() && in.cleanupErr != nil
	first := !in.stopping
	if first {
		in.event("stopping: SIGTERM, then SIGKILL after %s", e.cfg.StopGrace)
	}
	in.stopping = true
	in.cancel()
	e.mu.Unlock()
	if retry {
		err := e.cleanup(ctx, in)
		e.mu.Lock()
		in.cleanupErr = err
		in.st.VolumesUnmounted = err == nil
		in.st.Reason = withNote(in.reason, err)
		e.mu.Unlock()
		return err
	}
	if first {
		go e.terminate(in)
	}
	return nil
}

// terminate sends SIGTERM, then SIGKILL after the grace period.
func (e *Executor) terminate(in *inst) {
	id := in.a.InstanceID
	e.mu.Lock()
	started := in.started
	e.mu.Unlock()
	if !started {
		return // run sees stopping before starting the process
	}
	ctx := context.Background()
	_ = e.cfg.Runtime.Kill(ctx, id, "SIGTERM")
	select {
	case <-in.exited:
		return
	case <-time.After(e.cfg.StopGrace):
	}
	fmt.Fprintf(e.cfg.Log, "executor: %s did not stop within %s; killing\n", id, e.cfg.StopGrace)
	e.mu.Lock()
	in.event("did not stop within %s: SIGKILL", e.cfg.StopGrace)
	e.mu.Unlock()
	_ = e.cfg.Runtime.Kill(ctx, id, "SIGKILL")
	select {
	case <-in.exited:
	case <-time.After(killWait):
		fmt.Fprintf(e.cfg.Log, "executor: %s still running after SIGKILL\n", id)
	}
}

// Forget drops a terminal instance and its directory (its logs stay in the
// log directory until the quota removes them).
func (e *Executor) Forget(id string) {
	e.mu.Lock()
	in, ok := e.inst[id]
	if !ok || !in.st.Phase.Terminal() || in.cleanupErr != nil {
		e.mu.Unlock()
		return
	}
	delete(e.inst, id)
	e.mu.Unlock()
	if instanceIDRE.MatchString(id) {
		_ = os.Remove(filepath.Join(e.dir(id), metaFile))
		_ = os.RemoveAll(filepath.Join(e.dir(id), "bundle"))
	}
}

// Instances returns every known instance's state.
func (e *Executor) Instances() []agent.ExecStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]agent.ExecStatus, 0, len(e.inst))
	for _, in := range e.inst {
		st := in.st
		if st.Exit != nil {
			x := *st.Exit
			st.Exit = &x
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].InstanceID < out[j].InstanceID })
	return out
}

// Changed signals that an instance became running, ready, stopped, or failed
// since the last receive (agent.ChangeSource).
func (e *Executor) Changed() <-chan struct{} { return e.changed }

func (e *Executor) signal() {
	select {
	case e.changed <- struct{}{}:
	default:
	}
}

func (e *Executor) set(in *inst, f func(*agent.ExecStatus)) {
	e.mu.Lock()
	f(&in.st)
	e.mu.Unlock()
}

const cleanupNote = "teardown incomplete, volumes may still be attached"

// run drives one instance from pull to teardown.
func (e *Executor) run(ctx context.Context, in *inst) {
	defer close(in.done)
	id := in.a.InstanceID
	cmd, logs, err := e.prepare(ctx, in)
	if in.envPipe != nil {
		defer in.envPipe.close()
	}
	if err == nil {
		e.mu.Lock()
		if in.stopping {
			err = errStopped
		} else if err = cmd.Start(); err == nil {
			in.started = true
			in.st.Phase = instance.PhaseRunning
			e.signal()
			in.st.Reason = ""
			in.logs = logs
			in.event("started: image %s, revision %d, on %s", in.a.Image, in.a.RevisionNum, in.a.Node)
		}
		e.mu.Unlock()
	}
	if err != nil {
		close(in.exited)
		if !errors.Is(err, errStopped) {
			e.startFailed(in, logs, err)
		}
		if logs != nil {
			logs.Close()
		}
		e.finish(in, nil, err)
		return
	}
	if in.envPipe != nil {
		in.envPipe.start()
	}
	go e.readiness(ctx, in)
	materialDone := make(chan struct{})
	go func() { defer close(materialDone); e.refreshMaterial(ctx, in) }()
	werr := cmd.Wait()
	close(in.exited)
	in.cancel() // stop the readiness probe
	<-materialDone
	exit := exitStatus(cmd, werr)
	e.mu.Lock()
	oom := e.oomKilled(id)
	switch {
	case in.stopping:
		in.event("stopped (%s)", describeExit(exit, werr))
	case oom:
		in.event("killed: out of memory (limit %s; %s)", in.a.Spec.Resources.Limits.Memory, describeExit(exit, werr))
	default:
		in.event("exited unexpectedly (%s)", describeExit(exit, werr))
	}
	in.logs = nil
	e.mu.Unlock()
	logs.Close()
	fmt.Fprintf(e.cfg.Log, "executor: %s exited (%s)\n", id, describeExit(exit, werr))
	e.finish(in, exit, nil)
}

var errStopped = errors.New("stopped before start")

// oomKilled reports whether the kernel killed a process of the instance for
// exceeding its memory limit (its cgroup still exists until teardown).
func (e *Executor) oomKilled(id string) bool {
	b, err := os.ReadFile(filepath.Join(e.cfg.CgroupRoot, e.cfg.CgroupParent, id, "memory.events"))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if n, ok := strings.CutPrefix(line, "oom_kill "); ok {
			return strings.TrimSpace(n) != "0"
		}
	}
	return false
}

// startFailed records why the instance never started (an image that cannot
// be pulled, a volume, a user): in its log if it was opened, else in a log
// opened for this, so the failure reaches kt logs and Loki like its output.
func (e *Executor) startFailed(in *inst, logs *logbuf.InstanceLog, err error) {
	if logs == nil {
		dir := filepath.Join(e.dir(in.a.InstanceID), "logs")
		if !instanceIDRE.MatchString(in.a.InstanceID) || os.MkdirAll(dir, 0o700) != nil {
			return
		}
		l, oerr := logbuf.OpenInstance(dir, e.cfg.LogOptions)
		if oerr != nil {
			return
		}
		defer l.Close()
		logs = l
	}
	_ = logs.Event("failed to start: " + err.Error())
}

// finish tears the instance down and records its terminal state.
func (e *Executor) finish(in *inst, exit *instance.ExitStatus, startErr error) {
	cerr := e.cleanup(context.Background(), in)
	e.mu.Lock()
	defer e.mu.Unlock()
	in.st.Ready = false
	in.st.Exit = exit
	in.cleanupErr = cerr
	in.st.VolumesUnmounted = cerr == nil
	switch {
	case in.stopping:
		in.st.Phase, in.reason = instance.PhaseStopped, ""
	case startErr != nil:
		in.st.Phase, in.reason = instance.PhaseFailed, startErr.Error()
	default:
		in.st.Phase, in.reason = instance.PhaseFailed, describeExit(exit, nil)
	}
	if cerr != nil {
		fmt.Fprintf(e.cfg.Log, "executor: %s teardown: %v\n", in.a.InstanceID, cerr)
	}
	in.st.Reason = withNote(in.reason, cerr)
	e.signal()
}

// withNote adds the teardown note to a reason while teardown is incomplete.
func withNote(reason string, cleanupErr error) string {
	switch {
	case cleanupErr == nil:
		return reason
	case reason == "":
		return cleanupNote
	default:
		return reason + "; " + cleanupNote
	}
}

// cleanup removes the container, releases volumes, and discards the rootfs.
// Volumes are released only once runc no longer knows the container, so the
// bind mounts (in the container's mount namespace) are gone.
func (e *Executor) cleanup(ctx context.Context, in *inst) error {
	id := in.a.InstanceID
	if !instanceIDRE.MatchString(id) {
		return nil // nothing was created for an invalid ID
	}
	var errs []error
	if _, err := e.cfg.Runtime.State(ctx, id); err == nil {
		if err := e.cfg.Runtime.Delete(ctx, id, true); err != nil {
			errs = append(errs, fmt.Errorf("delete container: %w", err))
		}
		if _, err := e.cfg.Runtime.State(ctx, id); err == nil {
			// Still there: keep the volumes reserved.
			return errors.Join(append(errs, errors.New("container still present"))...)
		}
	}
	m, err := readMeta(e.dir(id))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	if e.cfg.Volumes != nil {
		for _, v := range m.Volumes {
			// Release only this instance's own reservation: a volume another
			// instance holds (this one was refused it) is not ours to free.
			// An unreadable reservation keeps the volume reported attached.
			holder, err := e.cfg.Volumes.Writer(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("volume %s: %w", v, err))
				continue
			}
			if holder != id {
				continue
			}
			if err := e.cfg.Volumes.Release(v, id); err != nil {
				errs = append(errs, fmt.Errorf("release volume %s: %w", v, err))
			}
		}
	}
	if err := e.cfg.RootFS.Discard(ctx, filepath.Join(e.dir(id), "rootfs")); err != nil {
		errs = append(errs, fmt.Errorf("discard rootfs: %w", err))
	}
	if err := cleanupMaterial(filepath.Join(e.dir(id), "material")); err != nil {
		errs = append(errs, err)
	}
	if e.cfg.Net != nil {
		// The container is gone, and its address with it: free the lease.
		if err := e.cfg.Net.Detach(ctx, id); err != nil {
			errs = append(errs, fmt.Errorf("network: %w", err))
		}
	}
	return errors.Join(errs...)
}

// prepare pulls the image, reserves volumes, and writes the bundle. It
// returns the unstarted runc command with stdio wired to the instance log.
func (e *Executor) prepare(ctx context.Context, in *inst) (*exec.Cmd, *logbuf.InstanceLog, error) {
	a := in.a
	id := a.InstanceID
	if !instanceIDRE.MatchString(id) {
		return nil, nil, fmt.Errorf("invalid instance ID %q", id)
	}
	spec := a.Spec
	switch {
	case (len(spec.Secrets) > 0 || len(spec.SecretEnvFrom) > 0 || a.APIAccess) && e.cfg.Material == nil:
		return nil, nil, errors.New("secrets are not supported by this worker without a control plane connection")
	case len(spec.ImagePullSecrets) > 0 && e.cfg.Material == nil:
		return nil, nil, errors.New("imagePullSecrets need a control plane connection; on a standalone worker use kt worker registry-login")
	case spec.Init != nil:
		return nil, nil, errors.New("init profiles are not supported by this worker yet")
	case len(spec.Volumes) > 0 && e.cfg.Volumes == nil:
		return nil, nil, errors.New("this worker has no volume store")
	}
	ref, err := image.ParseReference(a.Image)
	if err != nil {
		return nil, nil, fmt.Errorf("image: %w", err)
	}
	if a.ImageDigest != "" {
		if ref.Digest, err = image.ParseDigest(a.ImageDigest); err != nil {
			return nil, nil, fmt.Errorf("image digest: %w", err)
		}
	}
	pullCtx, err := e.pullContext(ctx, in)
	if err != nil {
		return nil, nil, err
	}
	dig, err := e.cfg.Puller.Ensure(pullCtx, ref, e.cfg.Platform)
	if err != nil {
		return nil, nil, fmt.Errorf("pull: %w", err)
	}
	cfg, err := e.cfg.Puller.Cache.Config(dig)
	if err != nil {
		return nil, nil, fmt.Errorf("image config: %w", err)
	}
	args := processArgs(cfg.Entrypoint, cfg.Cmd, spec.Command, spec.Args)
	if len(args) == 0 {
		return nil, nil, errors.New("image has no entrypoint or command")
	}

	dir := e.dir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	if err := e.traversable(e.cfg.Dir, dir); err != nil {
		return nil, nil, err
	}
	var vols []string
	for _, v := range spec.Volumes {
		vols = append(vols, v.Name)
	}
	// Persist before reserving, so Recover can release what was reserved.
	if err := writeMeta(dir, meta{InstanceID: id, Volumes: vols, StartedAt: time.Now().UTC()}); err != nil {
		return nil, nil, err
	}
	rootfs := filepath.Join(dir, "rootfs")
	if err := e.cfg.RootFS.Prepare(ctx, dig, rootfs); err != nil {
		return nil, nil, fmt.Errorf("rootfs: %w", err)
	}
	user := cfg.User
	if spec.User != "" {
		user = spec.User
	}
	uid, gid, err := resolveUser(rootfs, user)
	if err != nil {
		return nil, nil, err
	}
	var mounts []runtime.Mount
	materialMounts, err := e.prepareMaterial(ctx, in, uid, gid)
	if err != nil {
		return nil, nil, err
	}
	mounts = append(mounts, materialMounts...)
	for _, v := range spec.Volumes {
		gen, moved := a.VolumeGenerations[v.Name]
		if moved {
			// The volume has an ownership record: only the current copy may
			// be mounted, and an absent one must never be created empty.
			if !e.cfg.Volumes.Exists(v.Name) {
				return nil, nil, fmt.Errorf("volume %s (generation %d) is not on this node; not creating it empty", v.Name, gen)
			}
		} else if err := e.ensureVolume(ctx, v.Name, rootfs, v.MountPath); err != nil {
			return nil, nil, err
		}
		if err := e.cfg.Volumes.Reserve(v.Name, id); err != nil {
			return nil, nil, fmt.Errorf("volume %s: %w", v.Name, err)
		}
		if moved {
			// Checked under the reservation, so no move or reconcile can
			// replace the copy between the check and the mount.
			meta, err := e.cfg.Volumes.Get(v.Name)
			if err != nil {
				return nil, nil, fmt.Errorf("volume %s: %w", v.Name, err)
			}
			if meta.Generation != gen {
				return nil, nil, fmt.Errorf("volume %s here is generation %d, the current one is %d: stale copy, not mounted", v.Name, meta.Generation, gen)
			}
		}
		vp := e.cfg.Volumes.Path(v.Name)
		if err := e.traversable(filepath.Dir(filepath.Dir(vp)), filepath.Dir(vp)); err != nil {
			return nil, nil, err
		}
		mounts = append(mounts, volume.BindMount(vp, v.MountPath, false))
	}
	// Config files (resolved by the master into the spec) after the
	// workload's own files.
	fileMounts, err := e.writeFiles(dir, slices.Concat(spec.Files, spec.ConfigFiles))
	if err != nil {
		return nil, nil, fmt.Errorf("files: %w", err)
	}
	mounts = append(mounts, fileMounts...)
	var hooks []runtime.Hook
	if e.cfg.Net != nil {
		att, err := e.cfg.Net.Attach(id, a.Box, dir)
		if err != nil {
			return nil, nil, fmt.Errorf("network: %w", err)
		}
		hooks = append(hooks, runtime.Hook{Path: att.HookArgs[0], Args: att.HookArgs})
		mounts = append(mounts, runtime.Mount{Destination: "/etc/resolv.conf", Type: "bind", Source: att.ResolvConf,
			Options: []string{"bind", "ro", "nosuid", "nodev", "noexec"}})
		e.set(in, func(st *agent.ExecStatus) { st.IP = att.IP.Addr().String() })
	}
	res, err := limits(a)
	if err != nil {
		return nil, nil, err
	}
	hostname := id
	if len(hostname) > 63 {
		hostname = hostname[:63]
	}
	// Config env first, so the workload's own env wins on a shared name.
	env := withPath(mergeEnv(cfg.Env, slices.Concat(spec.ConfigEnv, spec.Env)))
	if len(spec.SecretEnvFrom) > 0 {
		mount, err := e.prepareSecretEnv(ctx, in, env)
		if err != nil {
			return nil, nil, err
		}
		mounts = append(mounts, mount)
		args = append([]string{mount.Destination, secretenv.Command}, args...)
	}
	s, err := runtime.BuildSpec(runtime.Options{
		ID: id, RootfsPath: rootfs, Args: args, Env: env, Cwd: cfg.WorkingDir,
		Hostname: hostname, UID: uid, GID: gid,
		MemoryBytes: res.mem, MilliCPU: res.cpu, PidsLimit: res.pids,
		CgroupsPath: e.cfg.CgroupParent + "/" + id, UserNS: e.cfg.UserNS, Mounts: mounts,
		CreateRuntime: hooks,
	})
	if err != nil {
		return nil, nil, err
	}
	bundle := filepath.Join(dir, "bundle")
	if err := runtime.WriteBundle(bundle, s); err != nil {
		return nil, nil, err
	}
	logs, err := logbuf.OpenInstance(filepath.Join(dir, "logs"), e.cfg.LogOptions)
	if err != nil {
		return nil, nil, err
	}
	var cmd *exec.Cmd
	if in.envPipe != nil {
		cmd = e.cfg.Runtime.(envRuntime).RunCommandWithFD(id, bundle, in.envPipe.read)
	} else {
		cmd = e.cfg.Runtime.RunCommand(id, bundle)
	}
	cmd.Stdout, cmd.Stderr = logs.Stdout(), logs.Stderr()
	return cmd, logs, nil
}

// ensureVolume creates a volume on first use. Like Docker, a new volume
// takes the owner and mode of the image's directory at the mount path (so a
// non-root workload can write it); without one, it belongs to (mapped) root.
func (e *Executor) ensureVolume(ctx context.Context, name, rootfs, mountPath string) error {
	if e.cfg.Volumes.Exists(name) {
		v, err := e.cfg.Volumes.Get(name)
		if err != nil {
			return fmt.Errorf("volume %s: %w", name, err)
		}
		if !v.Unprepared {
			return nil
		}
		// Created ahead of time (kt volume create), before the image
		// was known: give it the image's ownership now, on first mount.
		if err := e.prepareVolume(name, rootfs, mountPath); err != nil {
			return err
		}
		if err := e.cfg.Volumes.MarkPrepared(name); err != nil {
			return fmt.Errorf("volume %s: %w", name, err)
		}
		return nil
	}
	if _, err := e.cfg.Volumes.Create(ctx, name, e.cfg.Node); err != nil {
		return fmt.Errorf("create volume %s: %w", name, err)
	}
	return e.prepareVolume(name, rootfs, mountPath)
}

// prepareVolume gives a new, empty volume the owner and mode of the image's
// mount path (or the container's root when the image lacks it), so an
// image that runs as a non-root user can write to it.
func (e *Executor) prepareVolume(name, rootfs, mountPath string) error {
	path := e.cfg.Volumes.Path(name)
	mode := os.FileMode(0o755)
	uid, gid := 0, 0
	if e.cfg.UserNS != nil {
		uid, gid = int(e.cfg.UserNS.HostUID), int(e.cfg.UserNS.HostGID)
	}
	if fi, err := lstatIn(rootfs, mountPath); err == nil && fi.IsDir() {
		mode = fi.Mode() & (os.ModePerm | os.ModeSetgid | os.ModeSticky)
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(st.Uid), int(st.Gid) // already in the host range
		}
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(path, uid, gid); err != nil {
			return fmt.Errorf("volume %s owner: %w", name, err)
		}
	}
	if err := os.Chmod(path, mode); err != nil {
		return fmt.Errorf("volume %s mode: %w", name, err)
	}
	return nil
}

// traversable gives dirs search (not read) permission for others when
// workloads run in a user namespace: runc sets up the rootfs and bind mounts
// as the namespace's root, an unprivileged host UID, which must be able to
// reach them. Listing stays limited to the agent.
// writeFiles writes the workload's configuration files under the instance
// directory and returns their read-only bind mounts.
func (e *Executor) writeFiles(dir string, files []manifest.File) ([]runtime.Mount, error) {
	if len(files) == 0 {
		return nil, nil
	}
	fdir := filepath.Join(dir, "files")
	if err := os.RemoveAll(fdir); err != nil {
		return nil, err
	}
	if err := os.Mkdir(fdir, 0o711); err != nil {
		return nil, err
	}
	if err := e.traversable(fdir); err != nil {
		return nil, err
	}
	mounts := make([]runtime.Mount, 0, len(files))
	for i, f := range files {
		src := filepath.Join(fdir, strconv.Itoa(i))
		// World-readable: the container's user maps to an unprivileged host
		// ID, and the content is configuration, not a secret.
		if err := os.WriteFile(src, []byte(f.Content), 0o444); err != nil {
			return nil, err
		}
		mounts = append(mounts, runtime.Mount{Destination: f.Path, Type: "bind", Source: src,
			Options: []string{"bind", "ro", "nosuid", "nodev", "noexec"}})
	}
	return mounts, nil
}

func (e *Executor) traversable(dirs ...string) error {
	if e.cfg.UserNS == nil {
		return nil
	}
	for _, d := range dirs {
		fi, err := os.Stat(d)
		if err != nil {
			return err
		}
		if fi.Mode().Perm()&0o001 == 0 {
			if err := os.Chmod(d, fi.Mode().Perm()|0o011); err != nil {
				return err
			}
		}
	}
	return nil
}

// lstatIn stats a path inside a rootfs without following symlinks out of it.
func lstatIn(rootfs, p string) (os.FileInfo, error) {
	root, err := os.OpenRoot(rootfs)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	rel := strings.TrimPrefix(filepath.Clean("/"+p), "/")
	if rel == "" {
		rel = "."
	}
	return root.Lstat(rel)
}

type resources struct{ mem, cpu, pids int64 }

// limits: memory is capped at the limit, else the request (the scheduler
// placed the instance by it); CPU is capped only by an explicit limit; PIDs
// default to DefaultPids.
func limits(a master.Assignment) (resources, error) {
	r := resources{mem: a.Resources.MemBytes, pids: DefaultPids}
	l := a.Spec.Resources.Limits
	if l.Memory != "" {
		m, err := quantity.ParseMemoryBytes(l.Memory)
		if err != nil {
			return r, fmt.Errorf("memory limit: %w", err)
		}
		r.mem = m
	}
	if l.CPU != "" {
		c, err := quantity.ParseCPUMillis(l.CPU)
		if err != nil {
			return r, fmt.Errorf("cpu limit: %w", err)
		}
		r.cpu = c
	}
	if l.PIDs > 0 {
		r.pids = l.PIDs
	}
	return r, nil
}

// processArgs is the process's argv: the workload's command replaces the
// image's ENTRYPOINT (and then drops its CMD), its args replace the CMD.
func processArgs(entrypoint, cmd, command, args []string) []string {
	if len(command) > 0 {
		entrypoint, cmd = command, nil
	}
	if len(args) > 0 {
		cmd = args
	}
	return append(append([]string{}, entrypoint...), cmd...)
}

// mergeEnv applies the workload's variables over the image's: a name set in
// both takes the workload's value, in the image's position.
func mergeEnv(image []string, workload []manifest.EnvVar) []string {
	if len(workload) == 0 {
		return image
	}
	set := map[string]string{}
	for _, e := range workload {
		set[e.Name] = e.Value
	}
	out := make([]string, 0, len(image)+len(workload))
	for _, kv := range image {
		name, _, _ := strings.Cut(kv, "=")
		if v, ok := set[name]; ok {
			out = append(out, name+"="+v)
			delete(set, name)
			continue
		}
		out = append(out, kv)
	}
	for _, e := range workload {
		if _, ok := set[e.Name]; ok {
			out = append(out, e.Name+"="+e.Value)
		}
	}
	return out
}

func withPath(env []string) []string {
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			return env
		}
	}
	return append([]string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}, env...)
}

// readiness marks the instance Ready: at once without a probe, else when
// the HTTP probe first passes. The probe stops when the instance exits.
func (e *Executor) readiness(ctx context.Context, in *inst) {
	id := in.a.InstanceID
	pid := 0
	for pid == 0 {
		if st, err := e.cfg.Runtime.State(ctx, id); err == nil && st.Status == "running" && st.Pid > 0 {
			pid = st.Pid
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
	if p := in.a.Spec.Readiness; p != nil {
		get := instance.HTTPGet{Port: p.Port, Path: p.Path}
		// Most processes listen within a fraction of a second: probe often at
		// first, then settle at ProbeInterval.
		for wait := min(firstProbeWait, e.cfg.ProbeInterval); e.cfg.Probe(ctx, pid, get) != nil; wait = min(wait*3/2, e.cfg.ProbeInterval) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if ctx.Err() == nil && in.st.Phase == instance.PhaseRunning {
		in.st.Phase, in.st.Ready = instance.PhaseReady, true
		in.event("ready")
		e.signal()
	}
}

// ErrNotReady is returned by Dial for an instance that is not ready.
var ErrNotReady = errors.New("instance is not ready")

// Dial connects to a TCP port of a ready instance on its own loopback, from
// inside its network namespace: how the agent reaches a container that is
// not published on the host (the bootstrap registry behind its auth front).
func (e *Executor) Dial(ctx context.Context, id string, port int) (net.Conn, error) {
	e.mu.Lock()
	in, ok := e.inst[id]
	ready := ok && in.st.Phase == instance.PhaseReady
	e.mu.Unlock()
	if !ready {
		return nil, fmt.Errorf("%s: %w", id, ErrNotReady)
	}
	st, err := e.cfg.Runtime.State(ctx, id)
	if err != nil {
		return nil, err
	}
	if st.Status != "running" || st.Pid <= 0 {
		return nil, fmt.Errorf("%s: %w (runc status %s)", id, ErrNotReady, st.Status)
	}
	return e.cfg.NetnsDial(ctx, st.Pid, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
}

func netnsHTTPProbe(ctx context.Context, pid int, get instance.HTTPGet) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	client := &http.Client{Transport: &http.Transport{DialContext: dialInNetns(pid), DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return instance.HTTPProber{Get: get, Do: client}.Probe(ctx)
}

// exitStatus reads runc's exit status, which is the container's (128+n
// when killed by signal n).
func exitStatus(cmd *exec.Cmd, err error) *instance.ExitStatus {
	if cmd.ProcessState == nil {
		return nil
	}
	code := cmd.ProcessState.ExitCode()
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		// runc itself was killed.
		return &instance.ExitStatus{Signal: unix.SignalName(ws.Signal())}
	}
	if code > 128 && code < 128+65 {
		return &instance.ExitStatus{Code: code, Signal: unix.SignalName(syscall.Signal(code - 128))}
	}
	return &instance.ExitStatus{Exited: true, Code: code}
}

func describeExit(x *instance.ExitStatus, err error) string {
	switch {
	case x == nil && err != nil:
		return err.Error()
	case x == nil:
		return "unknown exit"
	case x.Signal != "":
		return "killed by " + x.Signal
	default:
		return fmt.Sprintf("exited with code %d", x.Code)
	}
}

func writeMeta(dir string, m meta) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, metaFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, metaFile))
}

func readMeta(dir string) (meta, error) {
	var m meta
	b, err := os.ReadFile(filepath.Join(dir, metaFile))
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(b, &m)
}

// Recover cleans up after an agent that died with instances running: every
// container runc still knows and every instance directory left behind is
// deleted, its volumes released and rootfs discarded. Those instances are
// reported Failed, so the master replaces them.
func (e *Executor) Recover(ctx context.Context) error {
	ids := map[string]bool{}
	known, err := e.cfg.Runtime.List(ctx)
	if err != nil {
		return err
	}
	for _, id := range known {
		ids[id] = true
	}
	ents, err := os.ReadDir(e.cfg.Dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, d := range ents {
		if d.IsDir() {
			if _, err := os.Stat(filepath.Join(e.cfg.Dir, d.Name(), metaFile)); err == nil {
				ids[d.Name()] = true
			}
		}
	}
	var errs []error
	for id := range ids {
		if !instanceIDRE.MatchString(id) {
			continue
		}
		in := &inst{a: master.Assignment{}, exited: make(chan struct{}), done: make(chan struct{}), cancel: func() {}}
		in.a.InstanceID = id
		close(in.exited)
		close(in.done)
		cerr := e.cleanup(ctx, in)
		in.cleanupErr, in.reason = cerr, "agent restarted; instance cleaned up"
		in.st = agent.ExecStatus{InstanceID: id, Phase: instance.PhaseFailed, Reason: withNote(in.reason, cerr), VolumesUnmounted: cerr == nil}
		if cerr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", id, cerr))
		}
		fmt.Fprintf(e.cfg.Log, "executor: recovered %s after agent restart (%v)\n", id, cerr)
		e.mu.Lock()
		e.inst[id] = in
		e.mu.Unlock()
	}
	return errors.Join(errs...)
}
