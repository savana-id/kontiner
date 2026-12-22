// Package version holds the Kontiner build version and the master/worker
// compatibility rule used for rolling upgrades.
//
// Rule: master and worker share the major version, and a worker may be at most
// one minor version behind the master, never ahead. Upgrades therefore go
// master first, then workers one node at a time; a worker is never upgraded
// past its master. Patch versions do not matter.
package version

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Version is the build version, set at link time:
//
//	go build -ldflags "-X github.com/savana-id/kontiner/internal/version.Version=1.2.3"
var Version = "0.1.0-dev"

// V is a parsed semantic version. Pre-release and build suffixes are kept for
// display but ignored for compatibility.
type V struct {
	Major, Minor, Patch int
	Suffix              string
}

func (v V) String() string {
	return fmt.Sprintf("%d.%d.%d%s", v.Major, v.Minor, v.Patch, v.Suffix)
}

// Parse accepts "1.2.3", "v1.2.3", and "1.2.3-rc.1".
func Parse(s string) (V, error) {
	core := strings.TrimPrefix(strings.TrimSpace(s), "v")
	var suffix string
	if i := strings.IndexAny(core, "-+"); i >= 0 {
		core, suffix = core[:i], core[i:]
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return V{}, fmt.Errorf("version: %q is not MAJOR.MINOR.PATCH", s)
	}
	var n [3]int
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || strconv.Itoa(v) != p {
			return V{}, fmt.Errorf("version: %q is not MAJOR.MINOR.PATCH", s)
		}
		n[i] = v
	}
	return V{Major: n[0], Minor: n[1], Patch: n[2], Suffix: suffix}, nil
}

// Compare orders by major, minor, and patch: -1, 0, or 1.
func (v V) Compare(o V) int {
	return cmp.Or(cmp.Compare(v.Major, o.Major), cmp.Compare(v.Minor, o.Minor), cmp.Compare(v.Patch, o.Patch))
}

// ErrIncompatible means the worker must not run against this master.
var ErrIncompatible = errors.New("version: incompatible master/worker versions")

// CheckSkew reports whether a worker at workerVersion may join or keep
// running against a master at masterVersion.
func CheckSkew(masterVersion, workerVersion string) error {
	m, err := Parse(masterVersion)
	if err != nil {
		return fmt.Errorf("%w: master: %v", ErrIncompatible, err)
	}
	w, err := Parse(workerVersion)
	if err != nil {
		return fmt.Errorf("%w: worker: %v", ErrIncompatible, err)
	}
	switch {
	case w.Major != m.Major:
		return fmt.Errorf("%w: worker %s and master %s differ in major version", ErrIncompatible, w, m)
	case w.Minor > m.Minor:
		return fmt.Errorf("%w: worker %s is newer than master %s; upgrade the master first", ErrIncompatible, w, m)
	case w.Minor < m.Minor-1:
		return fmt.Errorf("%w: worker %s is more than one minor version behind master %s; upgrade it", ErrIncompatible, w, m)
	}
	return nil
}
