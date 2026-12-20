package agent

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/api"
)

// wakeAPI is a master whose change version the test moves.
type wakeAPI struct {
	versions chan uint64
	syncs    chan struct{}
}

func (w *wakeAPI) ReportStatus(context.Context, api.StatusReport) error { return nil }
func (w *wakeAPI) Assignments(context.Context) (api.AssignmentList, error) {
	w.syncs <- struct{}{}
	return api.AssignmentList{}, nil
}
func (w *wakeAPI) ReportInstances(context.Context, api.InstanceReport) (api.InstanceReportResult, error) {
	return api.InstanceReportResult{}, nil
}
func (w *wakeAPI) Changes(ctx context.Context, since uint64) (uint64, error) {
	select {
	case v := <-w.versions:
		return v, nil
	case <-ctx.Done():
		return since, ctx.Err()
	}
}

type signalExec struct {
	*fakeExec
	changed chan struct{}
}

func (s signalExec) Changed() <-chan struct{} { return s.changed }

// With an interval that never comes, a change on the master or in a local
// instance still triggers a sync.
func TestRunSyncsOnChange(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &wakeAPI{versions: make(chan uint64), syncs: make(chan struct{}, 10)}
	ex := signalExec{newFakeExec(), make(chan struct{}, 1)}
	s := &Syncer{API: w, Exec: ex, Log: io.Discard, Interval: time.Hour}
	go func() { _ = s.Run(ctx) }()
	synced := func(after string) {
		t.Helper()
		select {
		case <-w.syncs:
		case <-time.After(5 * time.Second):
			t.Fatalf("no sync after %s", after)
		}
	}
	synced("the start")
	w.versions <- 7
	synced("a change on the master")
	ex.changed <- struct{}{}
	synced("a local change")
	w.versions <- 7 // a poll that timed out
	select {
	case <-w.syncs:
		t.Error("synced without a change")
	case <-time.After(3 * minSyncGap):
	}
}
