package master

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

// RepairBackoff caps the wait before a repair, and is the whole wait after an
// operation that did not succeed: its deployer or operator goes first.
//
// The first failure after a successful operation is repaired at once. Each
// further repair in a row waits twice as long, from RepairDelay up to
// RepairBackoff, so a Box whose replacements keep failing is not re-applied
// in a tight loop. RepairReset without a repair ends the row.
var (
	RepairDelay   = 10 * time.Second
	RepairBackoff = 2 * time.Minute
	RepairReset   = 10 * time.Minute
)

// RepairCaller is who the repair operations are recorded as.
const RepairCaller = "kontiner:controller/repair"

// repairBoxes re-applies a Box when an instance of its last successful
// revision failed outside any operation: typically its agent restarted (an
// upgrade, a reboot) and cleaned it up. Nothing else would place a
// replacement, so the Box would stay down until someone applied it again.
//
// The repair is an ordinary apply of the desired revision, which converges
// a proven revision by replacing its failed instances (see converge). A Box
// whose desired revision never succeeded is left to its deployer. Each set
// of failed instances is repaired at most once (the idempotency key names
// it), and not before repairWait has passed since the Box's latest operation.
func (m *Master) repairBoxes(now time.Time) error {
	all, _, err := m.assignments()
	if err != nil {
		return err
	}
	nodes, _, err := m.nodeMap()
	if err != nil {
		return err
	}
	failed := map[string][]Assignment{}
	for _, a := range all {
		if a.Stop || a.Job != "" {
			continue
		}
		if s := trusted(a, nodes); s != nil && s.Phase == instance.PhaseFailed {
			failed[a.Box] = append(failed[a.Box], a)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	ops, err := m.Operations.List()
	if err != nil {
		return err
	}
	history := map[string][]operation.Operation{}
	for _, op := range ops {
		history[op.Target] = append(history[op.Target], op)
	}
	boxes := make([]string, 0, len(failed))
	for b := range failed {
		boxes = append(boxes, b)
	}
	sort.Strings(boxes)
	var errs []error
	for _, box := range boxes {
		if h := history[boxTarget(box)]; len(h) > 0 {
			sort.Slice(h, func(i, j int) bool { return h[i].CreatedAt.After(h[j].CreatedAt) })
			if !h[0].Phase.Terminal() || now.Sub(h[0].UpdatedAt) < repairWait(h) {
				continue
			}
		}
		if err := m.repairBox(box, failed[box]); err != nil {
			errs = append(errs, fmt.Errorf("repair box %s: %w", box, err))
		}
	}
	return errors.Join(errs...)
}

// repairWait is how long after the latest of a Box's operations (newest
// first, not empty) ended its next repair may start.
func repairWait(ops []operation.Operation) time.Duration {
	if ops[0].Phase != operation.Succeeded {
		return RepairBackoff
	}
	wait, next := time.Duration(0), time.Time{} // next: when the repair after op started
	for _, op := range ops {
		if op.Caller == AutoscalerCaller {
			continue // scaling says nothing about whether the repairs helped
		}
		if op.Caller != RepairCaller || !next.IsZero() && next.Sub(op.UpdatedAt) >= RepairReset {
			break
		}
		if wait = max(2*wait, RepairDelay); wait >= RepairBackoff {
			return RepairBackoff
		}
		next = op.CreatedAt
	}
	return wait
}

func (m *Master) repairBox(box string, failed []Assignment) error {
	rec, err := m.GetBox(box)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	st, err := m.BoxState(box)
	if err != nil {
		return err
	}
	if rec.Revision == 0 || st.LastSucceededRevision != rec.Revision {
		return nil
	}
	var ids []string
	for _, a := range failed {
		if rec.current(a) {
			ids = append(ids, a.InstanceID)
		}
	}
	if len(ids) == 0 {
		return nil // instances of an older revision: the next apply removes them
	}
	sort.Strings(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, ",")))
	key := fmt.Sprintf("repair/%s@%d/%s", box, rec.Revision, hex.EncodeToString(sum[:8]))
	b := rec.Bundle
	// keepScaled false: the stored bundle already holds the replica counts
	// in effect, so the repair records no new revision.
	_, err = m.applyBox(&b, key, RepairCaller, false)
	if errors.Is(err, operation.ErrTargetBusy) {
		return nil // an operation started meanwhile; it converges the Box
	}
	return err
}
