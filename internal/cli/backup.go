package cli

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	agekey "filippo.io/age"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/backup"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/internal/volume"
	"github.com/savana-id/kontiner/internal/worker"
)

const backupUsage = `Usage: kt backup COMMAND

  keygen --out FILE       Make a key pair: FILE is the private key, needed to restore
  run                     Back up this host now
  enable                  Check the settings, then back up every day (systemd timer)
  disable                 Stop the daily backup
  list [NAME]             Show the backups of all nodes, or every copy of one volume
  restore NAME --as NEW --identity FILE [--node NODE] [--at TIME]
                          Make the new volume NEW from a backup of volume NAME
  restore --master --out DIR --identity FILE [--node NODE] [--at TIME]
                          Unpack a backup of the master into the new directory DIR

Settings are read from /etc/kontiner/backup.env. All but keygen need sudo.`

// Host paths; tests replace them.
var (
	backupConfDir = "/etc/kontiner"
	backupUnitDir = "/etc/systemd/system"
	openBucket    = backup.OpenBucket
	systemctl     = func(stderr io.Writer, args ...string) error {
		c := exec.Command("systemctl", args...)
		c.Stdout, c.Stderr = stderr, stderr
		return c.Run()
	}
	backupNeedsBtrfs = true
)

// backupMaxAge is when a daily backup counts as missed.
const backupMaxAge = 26 * time.Hour

const backupService = `[Unit]
Description=Kontiner backup of this host
Wants=network-online.target
After=network-online.target

[Service]
Type=oneshot
ExecStart=/usr/local/bin/kt backup run
Nice=10
IOSchedulingClass=idle
`

const backupTimer = `[Unit]
Description=Daily Kontiner backup of this host

[Timer]
OnCalendar=*-*-* 02:30
RandomizedDelaySec=20min
Persistent=true

[Install]
WantedBy=timers.target
`

func runBackup(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, backupUsage)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	run := map[string]func(context.Context, []string, io.Writer, io.Writer) error{
		"keygen": backupKeygen, "run": backupRun, "enable": backupEnable, "disable": backupDisable, "list": backupList, "restore": backupRestore,
	}[args[0]]
	if run == nil {
		fmt.Fprintln(stderr, backupUsage)
		if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
			return 0
		}
		return 2
	}
	err := run(ctx, args[1:], stdout, stderr)
	var usage usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &usage):
		fmt.Fprintf(stderr, "kt backup %s: %v\n\n%s\n", args[0], err, backupUsage)
		return 2
	}
	fmt.Fprintf(stderr, "kt backup %s: %v\n", args[0], err)
	return 1
}

type usageError string

func (e usageError) Error() string { return string(e) }

// parseBackup parses flags placed before or after at most one name.
func parseBackup(fs *flag.FlagSet, args []string) (string, error) {
	fs.SetOutput(io.Discard)
	name := ""
	for {
		if err := fs.Parse(args); err != nil {
			return "", usageError(err.Error())
		}
		if fs.NArg() == 0 {
			return name, nil
		}
		if name != "" {
			return "", usageError("unexpected argument " + fs.Arg(0))
		}
		name, args = fs.Arg(0), fs.Args()[1:]
	}
}

func noArgs(cmd string, args []string) error {
	name, err := parseBackup(flag.NewFlagSet(cmd, flag.ContinueOnError), args)
	if err == nil && name != "" {
		err = usageError("unexpected argument " + name)
	}
	return err
}

func backupKeygen(_ context.Context, args []string, stdout, _ io.Writer) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	out := fs.String("out", "", "")
	if name, err := parseBackup(fs, args); err != nil {
		return err
	} else if *out == "" || name != "" {
		return usageError("--out FILE is required")
	}
	id, err := agekey.GenerateX25519Identity()
	if err != nil {
		return err
	}
	// Never replace a key: the backups made with it would be lost.
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "# Kontiner backup key. Without it no backup can be restored.\n# public key: %s\n%s\n", id.Recipient(), id)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Private key written to %s. Keep a copy away from the cluster: without it no backup can be restored.\n"+
		"On every node, set in /etc/kontiner/backup.env:\nKONTINER_BACKUP_PUBLIC_KEY=%s\n", *out, id.Recipient())
	return nil
}

// backupHost is what this host has to back up.
type backupHost struct {
	cfg       backup.Config
	node      *backup.Node // Volumes is unset on a host without a worker
	hasVols   bool
	masterDir string // "" when this is not the master
	extEtcd   bool
}

func openBackupHost(log io.Writer) (*backupHost, error) {
	cfg, err := backup.LoadConfig(filepath.Join(backupConfDir, "backup.env"))
	if errors.Is(err, os.ErrPermission) {
		return nil, errors.New("run it with sudo")
	}
	if err != nil {
		return nil, err
	}
	bk, err := openBucket(cfg)
	if err != nil {
		return nil, err
	}
	setting := func(file, key, def string) string {
		env, _ := backup.ReadEnv(filepath.Join(backupConfDir, file))
		return cmp.Or(env[key], def)
	}
	h := &backupHost{cfg: cfg, node: &backup.Node{Bucket: bk, Now: time.Now, Log: log}}
	workerDir := setting("worker.env", "KONTINER_WORKER_DATA_DIR", "/var/lib/kontiner")
	if dir := setting("master.env", "KONTINER_MASTER_DATA_DIR", "/var/lib/kontiner-master"); exists(filepath.Join(dir, "master", "pki")) {
		h.masterDir = dir
		h.extEtcd = strings.Contains(setting("master.env", "KONTINER_MASTER_EXTRA_ARGS", ""), "-etcd-endpoints")
		workerDir = setting("master-worker.env", "KONTINER_SYSTEM_WORKER_DATA_DIR", "/var/lib/kontiner-system-worker")
	}
	info, err := agent.LoadCluster(workerDir)
	switch {
	case err == nil:
		h.hasVols, h.node.Name = true, info.NodeName
		l := worker.NewLayout(workerDir)
		btrfs := volume.BtrfsSubvolumer{Run: quietBtrfs}
		var sv volume.Subvolumer = btrfs
		h.node.Snap = volume.BtrfsSnapshotter{BtrfsSubvolumer: btrfs}
		if !onBtrfs(l.Volumes) {
			if backupNeedsBtrfs {
				return nil, fmt.Errorf("%s is not on btrfs: its volumes cannot be snapshotted", l.Volumes)
			}
			sv, h.node.Snap = volume.DirSubvolumer{}, volume.DirSnapshotter{}
		}
		h.node.Volumes, h.node.Work = volume.NewStore(l.Volumes, sv), filepath.Join(workerDir, "backup")
	case h.masterDir == "":
		return nil, fmt.Errorf("this host is neither a Kontiner master nor a joined worker: %w", err)
	default:
		if h.node.Name, err = os.Hostname(); err != nil {
			return nil, err
		}
	}
	return h, nil
}

// quietBtrfs runs btrfs and shows its output only when it fails.
func quietBtrfs(ctx context.Context, name string, args []string) error {
	if out, err := exec.CommandContext(ctx, name, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func backupRun(ctx context.Context, args []string, stdout, _ io.Writer) error {
	if err := noArgs("run", args); err != nil {
		return err
	}
	h, err := openBackupHost(stdout)
	if err != nil {
		return err
	}
	var errs []error
	if h.masterDir != "" {
		if err := h.backupMaster(ctx); err != nil {
			errs = append(errs, fmt.Errorf("master: %w", err))
			fmt.Fprintln(stdout, errs[0])
		}
	}
	if h.hasVols {
		errs = append(errs, h.node.BackupVolumes(ctx, h.cfg.Recipients, h.cfg.Skip))
	}
	if errors.Join(errs...) != nil {
		return errors.New("not everything was backed up (see above)")
	}
	return nil
}

// backupMaster stores what a new master host needs: the state, the CA, the
// enrollment tokens, and the key of the Secrets.
func (h *backupHost) backupMaster(ctx context.Context) error {
	dir, err := os.MkdirTemp("", "kt-backup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	from := filepath.Join(h.masterDir, "master")
	if h.extEtcd {
		fmt.Fprintln(h.node.Log, "master: the state is in an external etcd: back that up with etcd's own tools; only the CA and keys are stored here")
	} else {
		// Opening a stopped master's etcd as root would leave files its
		// own user cannot write.
		if !store.EmbeddedRunning(filepath.Join(from, "etcd")) {
			return errors.New("the master is not running")
		}
		f, err := os.OpenFile(filepath.Join(dir, "state.json"), os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		if err := errors.Join(master.BackupWith(h.masterDir, master.StoreOptions{}, f), f.Close()); err != nil {
			return err
		}
	}
	for _, name := range []string{"pki", "tokens.json", "secrets.key"} {
		src := filepath.Join(from, name)
		if !exists(src) {
			continue
		}
		if out, err := exec.CommandContext(ctx, "cp", "-a", src, dir).CombinedOutput(); err != nil {
			return fmt.Errorf("copy %s: %w: %s", name, err, out)
		}
	}
	return h.node.Upload(ctx, backup.Backup{Node: h.node.Name, Kind: backup.KindMaster, Name: "state", Time: h.node.Now()}, dir, h.cfg.Recipients)
}

func backupEnable(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if err := noArgs("enable", args); err != nil {
		return err
	}
	h, err := openBackupHost(stdout)
	if err != nil {
		return err
	}
	if _, err := h.node.Bucket.List(ctx); err != nil {
		return err
	}
	for name, text := range map[string]string{"kontiner-backup.service": backupService, "kontiner-backup.timer": backupTimer} {
		if err := os.WriteFile(filepath.Join(backupUnitDir, name), []byte(text), 0o644); err != nil {
			return err
		}
	}
	if err := systemctl(stderr, "daemon-reload"); err != nil {
		return err
	}
	if err := systemctl(stderr, "enable", "--now", "kontiner-backup.timer"); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "This host is backed up every night around 02:30. Make the first backup now with: sudo kt backup run")
	return nil
}

func backupDisable(_ context.Context, args []string, stdout, stderr io.Writer) error {
	if err := noArgs("disable", args); err != nil {
		return err
	}
	if err := systemctl(stderr, "disable", "--now", "kontiner-backup.timer"); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "The daily backup is off. Existing backups are kept.")
	return nil
}

func backupList(ctx context.Context, args []string, stdout, _ io.Writer) error {
	name, err := parseBackup(flag.NewFlagSet("list", flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	h, err := openBackupHost(io.Discard)
	if err != nil {
		return err
	}
	all, err := h.node.Bucket.List(ctx)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	defer w.Flush()
	if name != "" {
		fmt.Fprintln(w, "NODE\tKIND\tNAME\tTIME\tSIZE")
		for _, b := range all {
			if b.Name == name {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", b.Node, b.Kind, b.Name, b.Time.Format(time.RFC3339), backup.Size(b.Size))
			}
		}
		return nil
	}
	type item struct{ node, kind, name string }
	newest, copies := map[item]backup.Backup{}, map[item]int{}
	for _, b := range all { // newest first
		k := item{b.Node, b.Kind, b.Name}
		if copies[k]++; copies[k] == 1 {
			newest[k] = b
		}
	}
	// This host's own data shows even when it was never backed up.
	if k := (item{h.node.Name, backup.KindMaster, "state"}); h.masterDir != "" && copies[k] == 0 {
		newest[k] = backup.Backup{}
	}
	if h.hasVols {
		vols, err := h.node.Volumes.List()
		if err != nil {
			return err
		}
		for _, v := range vols {
			k := item{h.node.Name, backup.KindVolume, v.Name}
			if _, ok := newest[k]; !ok && !slices.Contains(h.cfg.Skip, v.Name) {
				newest[k] = backup.Backup{}
			}
		}
	}
	fmt.Fprintln(w, "NODE\tKIND\tNAME\tCOPIES\tNEWEST\tSIZE\tSTATUS")
	for _, k := range slices.SortedFunc(maps.Keys(newest), func(a, b item) int {
		return cmp.Or(cmp.Compare(a.node, b.node), cmp.Compare(a.kind, b.kind), cmp.Compare(a.name, b.name))
	}) {
		b := newest[k]
		if b.Time.IsZero() {
			fmt.Fprintf(w, "%s\t%s\t%s\t0\t-\t-\tNever backed up\n", k.node, k.kind, k.name)
			continue
		}
		age, status := h.node.Now().Sub(b.Time), "OK"
		if age > backupMaxAge {
			status = "Old"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s ago\t%s\t%s\n", k.node, k.kind, k.name, copies[k], age.Round(time.Minute), backup.Size(b.Size), status)
	}
	return nil
}

func backupRestore(ctx context.Context, args []string, stdout, _ io.Writer) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	as, node := fs.String("as", "", ""), fs.String("node", "", "")
	identity, atText := fs.String("identity", "", ""), fs.String("at", "", "")
	isMaster, out := fs.Bool("master", false, ""), fs.String("out", "", "")
	name, err := parseBackup(fs, args)
	if err != nil {
		return err
	}
	switch {
	case *identity == "":
		return usageError("--identity FILE is required (- reads the private key from standard input)")
	case *isMaster && (name != "" || *as != "" || *out == ""):
		return usageError("--master needs --out DIR and no volume")
	case !*isMaster && (name == "" || *as == "" || *out != ""):
		return usageError("give the volume to restore and --as with the new volume's name")
	}
	var at time.Time
	if *atText != "" {
		if at, err = time.Parse(time.RFC3339, *atText); err != nil {
			return usageError("--at takes a time as kt backup list NAME shows it")
		}
	}
	ids, err := readIdentity(*identity)
	if err != nil {
		return err
	}
	h, err := openBackupHost(stdout)
	if err != nil {
		return err
	}
	if *isMaster {
		b, err := backup.Find(ctx, h.node.Bucket, cmp.Or(*node, h.node.Name), backup.KindMaster, "state", at)
		if err != nil {
			return err
		}
		if err := os.Mkdir(*out, 0o700); err != nil {
			return err
		}
		if err := h.node.Download(ctx, b, *out, ids); err != nil {
			return errors.Join(err, os.RemoveAll(*out))
		}
		fmt.Fprintf(stdout, "The master's backup of %s is in %s. It has the cluster's private keys: delete it when done.\n", b.Time.Format(time.RFC3339), *out)
		return nil
	}
	if !h.hasVols {
		return errors.New("this host has no worker to hold a volume")
	}
	b, err := backup.Find(ctx, h.node.Bucket, cmp.Or(*node, h.node.Name), backup.KindVolume, name, at)
	if err != nil {
		return err
	}
	if err := h.node.RestoreVolume(ctx, b, *as, ids); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Volume %s on %s now holds the backup of %s made %s.\n", *as, h.node.Name, name, b.Time.Format(time.RFC3339))
	return nil
}

func readIdentity(file string) ([]agekey.Identity, error) {
	in := io.Reader(os.Stdin)
	if file != "-" {
		f, err := os.Open(file)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		in = f
	}
	ids, err := agekey.ParseIdentities(in)
	if err != nil { // age's error can quote the file
		return nil, errors.New("the --identity file is not a private key made by kt backup keygen")
	}
	return ids, nil
}
