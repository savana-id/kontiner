// Package volume manages named, persistent volumes on a worker. Each volume is
// a Btrfs subvolume under the worker's volumes directory with its own owner and
// generation metadata. Volumes outlive instances: a new instance bind-mounts
// the same volume, so data survives restarts and instance replacement.
package volume

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"
)

// Subvolumer creates and deletes the backing storage for a volume. On workers
// this is backed by Btrfs subvolumes; a directory-backed implementation is
// used on non-Btrfs hosts and in tests.
type Subvolumer interface {
	Create(ctx context.Context, path string) error
	Delete(ctx context.Context, path string) error
}

// Volume is the metadata of a named volume.
type Volume struct {
	Name       string    `json:"name"`
	ID         string    `json:"id"`
	OwnerNode  string    `json:"ownerNode"`
	Generation uint64    `json:"generation"`
	CreatedAt  time.Time `json:"createdAt"`
	// PendingMove names the move that received this copy while its
	// ownership commit is not yet confirmed. Such a copy was never the
	// volume: if the commit did not apply it is removed.
	PendingMove string `json:"pendingMove,omitempty"`
	// Unprepared marks a volume created ahead of its first workload
	// (kt volume create): the image's ownership and mode for the
	// mount path are not applied yet. The executor applies them on first
	// mount and clears the mark.
	Unprepared bool `json:"unprepared,omitempty"`
}

// nameRE allows DNS-label-like names so a volume name is safe as a path element.
var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidateName reports whether name is a legal volume name.
func ValidateName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("invalid volume name %q: use lowercase letters, digits, and dashes (1-63 chars)", name)
	}
	return nil
}

// Store manages volumes under a root directory (the worker's volumes dir).
type Store struct {
	root string
	sv   Subvolumer
}

// NewStore returns a store rooted at dir using the given subvolumer.
func NewStore(dir string, sv Subvolumer) Store {
	return Store{root: dir, sv: sv}
}

// Path returns the data directory of a volume (where it is bind-mounted from).
func (s Store) Path(name string) string {
	return filepath.Join(s.root, name, "data")
}

func (s Store) metaPath(name string) string {
	return filepath.Join(s.root, name, "volume.json")
}

// Exists reports whether a volume with this name exists.
func (s Store) Exists(name string) bool {
	_, err := os.Stat(s.metaPath(name))
	return err == nil
}

// Create makes a new named volume owned by ownerNode. It is an error if a
// volume with the same name already exists.
func (s Store) Create(ctx context.Context, name, ownerNode string) (Volume, error) {
	return s.create(ctx, name, ownerNode, false)
}

// CreateUnprepared is Create for a volume made before any workload uses it:
// it is marked Unprepared, so its first mount takes the image's ownership.
func (s Store) CreateUnprepared(ctx context.Context, name, ownerNode string) (Volume, error) {
	return s.create(ctx, name, ownerNode, true)
}

// MarkPrepared clears a volume's Unprepared mark.
func (s Store) MarkPrepared(name string) error {
	v, err := s.Get(name)
	if err != nil {
		return err
	}
	if !v.Unprepared {
		return nil
	}
	v.Unprepared = false
	return s.writeMeta(v)
}

func (s Store) create(ctx context.Context, name, ownerNode string, unprepared bool) (Volume, error) {
	if err := ValidateName(name); err != nil {
		return Volume{}, err
	}
	if s.Exists(name) {
		return Volume{}, fmt.Errorf("volume %q already exists", name)
	}
	if err := os.MkdirAll(filepath.Join(s.root, name), 0o700); err != nil {
		return Volume{}, err
	}
	if err := s.sv.Create(ctx, s.Path(name)); err != nil {
		_ = os.RemoveAll(filepath.Join(s.root, name))
		return Volume{}, fmt.Errorf("create subvolume: %w", err)
	}
	id, err := newID()
	if err != nil {
		return Volume{}, err
	}
	v := Volume{
		Name:       name,
		ID:         id,
		OwnerNode:  ownerNode,
		Generation: 1,
		CreatedAt:  time.Now().UTC(),
		Unprepared: unprepared,
	}
	if err := s.writeMeta(v); err != nil {
		_ = s.sv.Delete(ctx, s.Path(name))
		_ = os.RemoveAll(filepath.Join(s.root, name))
		return Volume{}, err
	}
	return v, nil
}

// Get returns a volume's metadata.
func (s Store) Get(name string) (Volume, error) {
	b, err := os.ReadFile(s.metaPath(name))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Volume{}, fmt.Errorf("volume %q not found", name)
		}
		return Volume{}, err
	}
	var v Volume
	if err := json.Unmarshal(b, &v); err != nil {
		return Volume{}, err
	}
	return v, nil
}

// List returns all volumes sorted by name.
func (s Store) List() ([]Volume, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Volume
	for _, e := range entries {
		if !e.IsDir() || !nameRE.MatchString(e.Name()) {
			continue
		}
		v, err := s.Get(e.Name())
		if err != nil {
			continue // not a volume directory
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Delete removes a volume and its data.
func (s Store) Delete(ctx context.Context, name string) error {
	if !s.Exists(name) {
		return fmt.Errorf("volume %q not found", name)
	}
	if holder, err := s.Writer(name); err != nil {
		return err
	} else if holder != "" {
		return fmt.Errorf("volume %q is in use by %s", name, holder)
	}
	if err := s.sv.Delete(ctx, s.Path(name)); err != nil {
		return fmt.Errorf("delete subvolume: %w", err)
	}
	return os.RemoveAll(filepath.Join(s.root, name))
}

func (s Store) writeMeta(v Volume) error { return writeMetaFile(s.metaPath(v.Name), v) }

func writeMetaFile(file string, v Volume) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(file, append(b, '\n'), 0o600)
}

// ValidName reports whether name is a valid volume name.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// Names lists the volume directories in the store, including incomplete
// ones (a destination mid-move), sorted.
func (s Store) Names() ([]string, error) {
	entries, err := os.ReadDir(s.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && nameRE.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}
