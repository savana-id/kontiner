package volume

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Restore makes the new volume name on ownerNode from what fill puts into a
// directory: the volume's files in its "data" and, returned, the metadata of
// the volume they came from. The volume appears complete or not at all: until
// then it is under a name that is not a volume's.
func (s Store) Restore(ctx context.Context, name, ownerNode string, fill func(dir string) (Volume, error)) (err error) {
	if err := ValidateName(name); err != nil {
		return err
	}
	final := filepath.Join(s.root, name)
	exists := fmt.Errorf("volume %q already exists", name)
	if _, err := os.Lstat(final); err == nil {
		return exists
	}
	tmp := filepath.Join(s.root, ".restore-"+name)
	data := filepath.Join(tmp, "data")
	clean := func() error {
		if _, err := os.Lstat(data); err == nil {
			if err := s.sv.Delete(context.WithoutCancel(ctx), data); err != nil {
				return err
			}
		}
		return os.RemoveAll(tmp)
	}
	if err := clean(); err != nil { // left by a restore that was killed
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, clean())
		}
	}()
	if err := os.Mkdir(tmp, 0o700); err != nil {
		return err
	}
	if err := s.sv.Create(ctx, data); err != nil {
		return fmt.Errorf("create subvolume: %w", err)
	}
	from, err := fill(tmp)
	if err != nil {
		return err
	}
	id, err := newID()
	if err != nil {
		return err
	}
	v := Volume{Name: name, ID: id, OwnerNode: ownerNode, Generation: 1, CreatedAt: time.Now().UTC(), Unprepared: from.Unprepared}
	if from.Name == name && from.Generation > 0 {
		// The master's ownership record of a moved volume has its
		// generation: with another one the copy would count as stale.
		v.Generation = from.Generation
	}
	if err := writeMetaFile(filepath.Join(tmp, "volume.json"), v); err != nil {
		return err
	}
	if err := os.Rename(tmp, final); err != nil {
		if _, serr := os.Lstat(final); serr == nil {
			return exists
		}
		return err
	}
	return nil
}
