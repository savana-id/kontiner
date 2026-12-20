package master

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

// A worker waiting for changes is woken by new work and by a phase change,
// but not by a heartbeat that changes nothing.
func TestWatchChanges(t *testing.T) {
	l := newLab(t, node("a", 2000))
	v := l.m.WatchChanges(t.Context(), 0)
	if v == 0 {
		t.Fatal("no version")
	}
	wait := func() uint64 {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		return l.m.WatchChanges(ctx, v)
	}
	if got := wait(); got != v {
		t.Fatalf("woken without a change: %d -> %d", v, got)
	}
	woken := make(chan uint64, 1)
	go func() { woken <- l.m.WatchChanges(t.Context(), v) }()
	l.until(l.apply("1", 2).ID, nil)
	select {
	case got := <-woken:
		if got == v {
			t.Error("woken with the same version")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("not woken by an apply")
	}
	l.workers()
	v = l.m.WatchChanges(t.Context(), 0)
	l.workers()
	if got := wait(); got != v {
		t.Error("an unchanged report woke the workers")
	}
}

// A rolling update needs no cluster-wide pass between replicas: reconciling
// the Box itself frees the room of a stopped instance.
func TestReconcileBoxCollects(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.until(l.apply("1", 3).ID, nil)
	op := l.apply("2", 3)
	for i := 0; i < 40; i++ {
		if _, err := l.m.ReconcileBox("shop", l.now); err != nil {
			t.Fatal(err)
		}
		l.workers()
	}
	if got, _ := l.m.Operations.Get(op.ID); got.Phase != operation.Succeeded {
		t.Errorf("rollout without a cluster pass: %s", got.Phase)
	}
}

// A crash is repaired when it is reported, without waiting for that pass.
func TestReconcileBoxRepairs(t *testing.T) {
	l := newLab(t, node("a", 2000))
	l.until(l.apply("1", 1).ID, nil)
	for _, id := range l.ids() {
		l.lost[id] = true
	}
	l.workers()
	if _, err := l.m.ReconcileBox("shop", l.now); err != nil {
		t.Fatal(err)
	}
	ops, _ := l.m.Operations.List()
	for _, op := range ops {
		if op.Caller == RepairCaller {
			return
		}
	}
	t.Error("no repair operation")
}

// conflictKV refuses the first writes to assignments, as if a status report
// had moved each one first.
type conflictKV struct {
	store.KV
	left int
}

func (c *conflictKV) Put(key string, value []byte, rev int64) (int64, error) {
	if strings.HasPrefix(key, "assign/") && c.left > 0 {
		c.left--
		return 0, store.ErrConflict
	}
	return c.KV.Put(key, value, rev)
}

// A write that loses to a status report is retried in the same pass, not
// after the controller's interval.
func TestReconcileBoxRetriesConflicts(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.apply("1", 1)
	kv := &conflictKV{KV: l.m.KV, left: 2}
	l.m.KV = kv
	if _, err := l.m.ReconcileBox("shop", l.now); err != nil {
		t.Fatal(err)
	}
	if kv.left != 0 || len(l.ids()) != 1 {
		t.Errorf("after one pass: %d conflicts left, instances %v", kv.left, l.ids())
	}
}
