package sdk_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/sdk"
)

const nightly = `---
apiVersion: kontiner.io/v1alpha1
kind: CronJob
metadata: {name: nightly}
spec:
  schedule: "0 3 * * *"
  job:
    image: registry.lab.example/job:1
    command: [/bin/true]
    resources: {requests: {cpu: 100m, memory: 32Mi}}
`

// TestActions drives the actions a deploy pipeline needs beyond apply:
// list instances and CronJobs, restart, delete an instance, roll back,
// abort, and delete the Box.
func TestActions(t *testing.T) {
	cl := startCluster(t)
	op := cl.client(t, "alice", ca.RoleOperator)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	wait := func(r *sdk.Result, err error) *sdk.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		done, err := op.WaitOperation(ctx, r.OperationID, sdk.WaitOptions{PollInterval: 20 * time.Millisecond})
		if err != nil || done.Phase != sdk.PhaseSucceeded {
			t.Fatalf("wait %+v %v", done, err)
		}
		return done
	}
	// live lists the shop web instances that are not stopping, once the
	// rollout settled.
	live := func() []sdk.Instance {
		t.Helper()
		for {
			all, err := op.ListInstances(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var out []sdk.Instance
			stopping := false
			for _, in := range all {
				if in.Box == "shop" && in.Workload == "web" {
					if in.Stopping {
						stopping = true
					} else {
						out = append(out, in)
					}
				}
			}
			if !stopping || ctx.Err() != nil {
				return out
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	ids := func(ins []sdk.Instance) []string {
		var out []string
		for _, in := range ins {
			out = append(out, in.ID)
		}
		slices.Sort(out)
		return out
	}

	withCron := strings.Replace(shop, "{kind: Workload, name: web}", "{kind: Workload, name: web}, {kind: CronJob, name: nightly}", 1) + nightly
	wait(op.Apply(ctx, []byte(strings.Replace(withCron, "TAG", "1.0", 1)), sdk.ApplyOptions{}))
	wait(op.Apply(ctx, []byte(strings.Replace(withCron, "TAG", "2.0", 1)), sdk.ApplyOptions{}))

	first := live()
	if len(first) != 2 || first[0].Box != "shop" || first[0].Node != "w1" || first[0].Revision != 2 || first[0].CreatedAt.IsZero() {
		t.Fatalf("instances = %+v", first)
	}
	cjs, err := op.ListCronJobs(ctx)
	if err != nil || len(cjs) != 1 || cjs[0].Box != "shop" || cjs[0].Name != "nightly" || cjs[0].Schedule != "0 3 * * *" || cjs[0].NextSchedule.IsZero() || cjs[0].Runs == nil {
		t.Fatalf("cronjobs = %+v %v", cjs, err)
	}

	// Restart replaces every instance; deleting one replaces that one.
	restarted := wait(op.RestartWorkload(ctx, "shop", "web", sdk.ActionOptions{}))
	second := live()
	if restarted.Revision != 3 || len(second) != 2 || slices.Contains(ids(second), first[0].ID) || slices.Contains(ids(second), first[1].ID) {
		t.Fatalf("restart: revision %d, %v -> %v", restarted.Revision, ids(first), ids(second))
	}
	victim := second[0].ID
	del, err := op.DeleteInstance(ctx, victim, sdk.ActionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if del.OperationID != "" {
		wait(del, nil)
	}
	third := live()
	if len(third) != 2 || slices.Contains(ids(third), victim) || !slices.Contains(ids(third), second[1].ID) {
		t.Fatalf("delete instance %s: %v -> %v", victim, ids(second), ids(third))
	}
	if _, err := op.DeleteInstance(ctx, "shop-web-none", sdk.ActionOptions{}); !errors.Is(err, sdk.ErrNotFound) {
		t.Errorf("unknown instance: %v", err)
	}

	// Roll back to revision 1; the same key is the same operation.
	rb, err := op.Rollback(ctx, "shop", 1, sdk.ActionOptions{IdempotencyKey: "rollback-1"})
	if err != nil {
		t.Fatal(err)
	}
	if again, err := op.Rollback(ctx, "shop", 1, sdk.ActionOptions{IdempotencyKey: "rollback-1"}); err != nil || again.OperationID != rb.OperationID {
		t.Errorf("rollback retried with its key: %+v %v", again, err)
	}
	wait(rb, nil)
	if wl, err := op.GetWorkload(ctx, "shop", "web"); err != nil || wl.Image != "registry.lab.example/web:1.0" {
		t.Errorf("after rollback: %+v %v", wl, err)
	}

	// An operation that has ended cannot be aborted.
	if _, err := op.AbortOperation(ctx, rb.OperationID, "too late"); !errors.Is(err, sdk.ErrConflict) {
		t.Errorf("abort a finished operation: %v", err)
	}

	// Only an operator deletes a Box.
	deployer := cl.client(t, "ci", ca.RoleDeployer)
	if _, err := deployer.DeleteBox(ctx, "shop", sdk.ActionOptions{}); !errors.Is(err, sdk.ErrForbidden) {
		t.Errorf("deployer deletes a box: %v", err)
	}
	wait(op.DeleteBox(ctx, "shop", sdk.ActionOptions{}))
	if _, err := op.GetBox(ctx, "shop"); !errors.Is(err, sdk.ErrNotFound) {
		t.Errorf("deleted box: %v", err)
	}
}
