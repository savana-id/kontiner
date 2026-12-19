package master

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

// RestartWorkload replaces every instance of one workload with a rolling
// update (its rollout settings apply) although nothing else changed: it
// sets the workload's restartedAt to now, as a new revision.
func (m *Master) RestartWorkload(box, workload string, now time.Time, idempotencyKey, caller string) (ApplyResult, error) {
	patch, _ := json.Marshal(map[string]string{"restartedAt": now.UTC().Format(time.RFC3339Nano)})
	return m.PatchWorkload(box, workload, patch, 0, idempotencyKey, caller)
}

// keepRestarts carries a workload's restartedAt over to an apply that does
// not set it (a manifest from CI does not know of kt rollout restart), so
// applying the same manifest again does not restart the workload a second
// time. It returns nil when nothing changes.
func keepRestarts(prev BoxRecord, b *manifest.Bundle) *manifest.Bundle {
	was := map[string]string{}
	for _, w := range prev.Bundle.Workloads {
		if w.Spec.RestartedAt != "" {
			was[w.Name] = w.Spec.RestartedAt
		}
	}
	var out *manifest.Bundle
	for i, w := range b.Workloads {
		at, ok := was[w.Name]
		if !ok || w.Spec.RestartedAt != "" {
			continue
		}
		if out == nil {
			c := *b
			c.Workloads = append([]manifest.Named[manifest.WorkloadSpec](nil), b.Workloads...)
			out = &c
		}
		out.Workloads[i].Spec.RestartedAt = at
	}
	return out
}

// ErrNotReplaceable means the instance is already stopping.
var ErrNotReplaceable = errors.New("master: instance is already stopping")

// ReplaceInstance deletes one instance of a Workload and has it replaced
// like in a rolling update: the instance is marked for replacement and the
// Box's desired revision is applied again, which places and readies a new
// instance before it stops this one (an instance with volumes is stopped
// first: single writer). A CronJob run is just stopped, and a finished one
// is removed from the CronJob's history. If another operation is in progress for the Box, it does the replacement.
func (m *Master) ReplaceInstance(id, idempotencyKey, caller string) (ApplyResult, error) {
	for attempt := 0; ; attempt++ {
		all, revs, err := m.assignments()
		if err != nil {
			return ApplyResult{}, err
		}
		a, ok := all[id]
		if !ok {
			return ApplyResult{}, fmt.Errorf("instance %s: %w", id, store.ErrNotFound)
		}
		if a.Job != "" && a.Stop && a.Keep {
			return ApplyResult{}, m.forgetRun(a)
		}
		if a.Stop {
			return ApplyResult{}, fmt.Errorf("%w: %s", ErrNotReplaceable, id)
		}
		if a.Job != "" {
			return ApplyResult{}, m.stop(a, revs[id])
		}
		if !a.Replace {
			a.Replace = true
			if err := m.putAssignment(a, revs[id]); errors.Is(err, store.ErrConflict) && attempt < 3 {
				continue // a status report moved first
			} else if err != nil {
				return ApplyResult{}, err
			}
		}
		rec, err := m.GetBox(a.Box)
		if err != nil {
			return ApplyResult{}, err
		}
		b := rec.Bundle
		res, err := m.applyBox(&b, idempotencyKey, caller, false)
		if errors.Is(err, operation.ErrTargetBusy) {
			// The operation in progress converges the Box, this instance
			// included.
			m.notify(a.Box)
			return ApplyResult{Box: rec}, nil
		}
		return res, err
	}
}
