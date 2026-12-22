package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"filippo.io/age"

	"github.com/savana-id/kontiner/internal/volume"
)

// Node backs up and restores one node.
type Node struct {
	Name    string
	Bucket  Bucket
	Volumes volume.Store
	Snap    volume.Snapshotter
	// Work is a private directory on the volumes' filesystem.
	Work string
	Now  func() time.Time
	Log  io.Writer
}

// lock keeps two runs on one node apart: they would share snapshots.
func (n *Node) lock() (func(), error) {
	if err := os.MkdirAll(n.Work, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(n.Work, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("another backup is running on this node")
	}
	return func() { f.Close() }, nil
}

// BackupVolumes backs up every volume of the node except skip, while its
// workload keeps running: the snapshot is what a power cut would leave. One
// that fails does not stop the others.
func (n *Node) BackupVolumes(ctx context.Context, to []age.Recipient, skip []string) error {
	unlock, err := n.lock()
	if err != nil {
		return err
	}
	defer unlock()
	vols, err := n.Volumes.List()
	if err != nil {
		return err
	}
	var errs []error
	for _, v := range vols {
		if slices.Contains(skip, v.Name) {
			fmt.Fprintf(n.Log, "volume %s: skipped\n", v.Name)
			continue
		}
		if v.PendingMove != "" {
			continue // a move's copy, not the volume yet
		}
		if err := n.backupVolume(ctx, v, to); err != nil {
			errs = append(errs, fmt.Errorf("volume %s: %w", v.Name, err))
			fmt.Fprintln(n.Log, errs[len(errs)-1])
		}
	}
	return errors.Join(errs...)
}

func (n *Node) backupVolume(ctx context.Context, v volume.Volume, to []age.Recipient) (err error) {
	dir := filepath.Join(n.Work, v.Name)
	snap := filepath.Join(dir, "data")
	clean := func() error {
		if _, err := os.Lstat(snap); err == nil {
			// Even when ctx was cancelled: a snapshot holds disk space.
			if err := n.Snap.DeleteSnapshot(context.WithoutCancel(ctx), snap); err != nil {
				return err
			}
		}
		return os.RemoveAll(dir)
	}
	if err := clean(); err != nil { // left by a run that was killed
		return err
	}
	defer func() { err = errors.Join(err, clean()) }()
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	at := n.Now()
	if err := n.Snap.Snapshot(ctx, n.Volumes.Path(v.Name), snap); err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	meta, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "volume.json"), meta, 0o600); err != nil {
		return err
	}
	return n.Upload(ctx, Backup{Node: n.Name, Kind: KindVolume, Name: v.Name, Time: at}, dir, to)
}

// Upload stores dir as backup b, then deletes the copies of the same item
// that are no longer kept.
func (n *Node) Upload(ctx context.Context, b Backup, dir string, to []age.Recipient) error {
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := pack(ctx, dir, to, pw)
		pw.CloseWithError(err) // a failed pack fails the upload: no partial object
		done <- err
	}()
	size, err := n.Bucket.Put(ctx, b.Key(), pr)
	pr.CloseWithError(errors.New("upload ended"))
	if perr := <-done; perr != nil && err == nil {
		err = perr
	}
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	fmt.Fprintf(n.Log, "%s %s: backed up, %s\n", b.Kind, b.Name, Size(size))

	all, err := n.Bucket.List(ctx)
	if err != nil {
		return fmt.Errorf("backed up, but old copies were not cleaned up: %w", err)
	}
	same := slices.DeleteFunc(all, func(o Backup) bool { return o.Node != b.Node || o.Kind != b.Kind || o.Name != b.Name })
	for _, o := range expired(same) {
		if err := n.Bucket.Delete(ctx, o.Key()); err != nil {
			return fmt.Errorf("backed up, but the old copy %s was not deleted: %w", o.Key(), err)
		}
	}
	return nil
}

// Find returns the newest backup of an item, or the one made at at.
func Find(ctx context.Context, bk Bucket, node, kind, name string, at time.Time) (Backup, error) {
	all, err := bk.List(ctx)
	if err != nil {
		return Backup{}, err
	}
	for _, b := range all {
		if b.Node == node && b.Kind == kind && b.Name == name && (at.IsZero() || b.Time.Equal(at)) {
			return b, nil
		}
	}
	return Backup{}, fmt.Errorf("no such backup of %s %s from node %s: see kt backup list", kind, name, node)
}

// RestoreVolume makes the new volume name from b. An existing volume is never
// touched.
func (n *Node) RestoreVolume(ctx context.Context, b Backup, name string, ids []age.Identity) error {
	// The master may remember which node owns a volume of this name, and
	// has other nodes delete their copies.
	if name == b.Name && b.Node != n.Name {
		return fmt.Errorf("volume %s belonged to node %s: restore it here under a new name with --as", name, b.Node)
	}
	return n.Volumes.Restore(ctx, name, n.Name, func(dir string) (volume.Volume, error) {
		if err := n.Download(ctx, b, dir, ids); err != nil {
			return volume.Volume{}, err
		}
		var v volume.Volume
		raw, err := os.ReadFile(filepath.Join(dir, "volume.json"))
		if err == nil {
			err = json.Unmarshal(raw, &v)
		}
		return v, err
	})
}

// Download unpacks b into the existing dir.
func (n *Node) Download(ctx context.Context, b Backup, dir string, ids []age.Identity) error {
	r, err := n.Bucket.Get(ctx, b.Key())
	if err != nil {
		return err
	}
	defer r.Close()
	return unpack(ctx, r, ids, dir)
}

// Size prints a byte count for people.
func Size(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	f, i := float64(n)/unit, 0
	for ; f >= unit && i < 3; i++ {
		f /= unit
	}
	return fmt.Sprintf("%.1f %ciB", f, "KMGT"[i])
}
