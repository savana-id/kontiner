package executor

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
)

// A process that listens shortly after its start is Ready soon after, however
// long the probe interval is.
func TestReadinessProbesOftenAtFirst(t *testing.T) {
	h := newHarness(t)
	e := h.executor(&scriptImage{user: "app", script: "while :; do sleep 0.05; done\n"})
	e.cfg.ProbeInterval = time.Hour
	var probes atomic.Int32
	e.cfg.Probe = func(context.Context, int, instance.HTTPGet) error {
		if probes.Add(1) < 4 {
			return errors.New("connection refused")
		}
		return nil
	}
	a := assignment("web-a1", func(a *master.Assignment) {
		a.Spec.Readiness = &manifest.Probe{Path: "/", Port: 8080}
	})
	if err := e.Start(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ready", func() bool { return status(e, "web-a1").Ready })
	if n := probes.Load(); n != 4 {
		t.Errorf("%d probes", n)
	}
}
