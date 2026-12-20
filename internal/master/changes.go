package master

import (
	"context"
	"sync"
	"time"
)

// changeFeed counts the changes workers act on, so a worker can wait for the
// next one instead of polling. It lives in memory: a missed or spurious
// wake-up only costs a sync, and workers still sync on an interval.
type changeFeed struct {
	mu      sync.Mutex
	version uint64
	wake    notifier
}

// current returns the version and a channel closed at the next change.
func (f *changeFeed) current() (uint64, <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.version == 0 { // differs from the versions before a master restart
		f.version = uint64(time.Now().UnixNano())
	}
	return f.version, f.wake.wait()
}

func (f *changeFeed) bump() {
	f.current()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.version++
	f.wake.broadcast()
}

// WatchChanges returns the current version once it differs from since, or
// when ctx ends. An instance starting, stopping, or becoming ready anywhere
// changes every node's network plan, so there is one version for all nodes.
func (m *Master) WatchChanges(ctx context.Context, since uint64) uint64 {
	for {
		v, changed := m.changes.current()
		if v != since {
			return v
		}
		select {
		case <-ctx.Done():
			return v
		case <-changed:
		}
	}
}
