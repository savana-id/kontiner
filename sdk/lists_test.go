package sdk_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/sdk"
)

const shopNet = `---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata: {name: front}
spec: {workload: web, protocol: tcp, port: 80, targetPort: 8080, type: NodePort, nodePort: 30080}
---
apiVersion: kontiner.io/v1alpha1
kind: Ingress
metadata: {name: site}
spec: {host: shop.example.com, path: /, service: front, tlsRef: cert}
`

// TestListsAndLogs reads two Boxes that both have a workload "web".
func TestListsAndLogs(t *testing.T) {
	cl := startCluster(t)
	op := cl.client(t, "alice", ca.RoleOperator)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	for name, doc := range map[string]string{
		"shop": strings.Replace(shop, "{kind: Workload, name: web}", "{kind: Workload, name: web}, {kind: Service, name: front}, {kind: Ingress, name: site}", 1) + shopNet,
		"blog": strings.Replace(shop, "{name: shop}", "{name: blog}", 1),
	} {
		if _, err := op.Apply(ctx, []byte(doc), sdk.ApplyOptions{}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, _, err := cl.m.CreateVolume("data", "w1", "test", time.Now()); err != nil {
		t.Fatal(err)
	}
	for {
		wls, err := op.ListWorkloads(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(wls) == 2 && wls[0].Ready == 2 && wls[1].Ready == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	boxes, err := op.ListBoxes(ctx)
	if err != nil || len(boxes) != 2 || boxes[0].Name != "blog" || boxes[1].Name != "shop" || boxes[1].Ready != 2 || boxes[1].Revision != 1 || boxes[1].UpdatedAt.IsZero() {
		t.Errorf("boxes = %+v %v", boxes, err)
	}
	svcs, err := op.ListServices(ctx)
	if err != nil || len(svcs) != 1 || svcs[0].Box != "shop" || svcs[0].Name != "front" || svcs[0].Workload != "web" || svcs[0].NodePort != 30080 || svcs[0].Endpoints != 2 {
		t.Errorf("services = %+v %v", svcs, err)
	}
	ings, err := op.ListIngresses(ctx)
	if err != nil || len(ings) != 1 || ings[0].Host != "shop.example.com" || ings[0].Service != "front" || ings[0].TLSRef != "cert" {
		t.Errorf("ingresses = %+v %v", ings, err)
	}
	vols, err := op.ListVolumes(ctx)
	if err != nil || len(vols) != 1 || vols[0].Name != "data" || vols[0].Status != sdk.VolumeCreating || vols[0].RequestedOn != "w1" {
		t.Errorf("volumes = %+v %v", vols, err)
	}

	// Each instance logs its own Box; one of shop's has no log yet.
	ins, err := op.ListInstances(ctx)
	if err != nil || len(ins) != 4 {
		t.Fatalf("instances = %+v %v", ins, err)
	}
	dir, silent := filepath.Join(cl.workerDir, "instances"), ""
	for _, in := range ins {
		if in.Box == "shop" && silent == "" {
			silent = in.ID
			continue
		}
		logs := filepath.Join(dir, in.ID, "logs")
		os.MkdirAll(logs, 0o700)
		os.WriteFile(filepath.Join(logs, "console.log"), []byte("2026-01-01T00:00:00.000Z stdout: old\n"+
			time.Now().UTC().Format("2006-01-02T15:04:05.000Z")+" stderr: warn: "+in.Box+"\n"), 0o600)
	}
	lctx, stop := context.WithCancel(ctx)
	defer stop()
	go (&agent.LogServer{API: cl.worker, Dir: dir}).Run(lctx)

	l, err := op.Logs(ctx, sdk.LogOptions{Box: "shop", Workload: "web"})
	if err != nil || len(l.Instances) != 2 || len(l.Lines) != 2 || len(l.Errors) != 1 || l.Errors[0].Instance != silent {
		t.Fatalf("logs = %+v %v", l, err)
	}
	if x := l.Lines[1]; x.Text != "warn: shop" || x.Stream != "stderr" || x.Workload != "web" || x.Node != "w1" || time.Since(x.Time) > time.Minute || !strings.HasSuffix(x.Line, " stderr: warn: shop") {
		t.Errorf("line = %+v", x)
	}
	if l, err := op.Logs(ctx, sdk.LogOptions{Box: "blog", Since: 90 * time.Second, Limit: 5}); err != nil || len(l.Lines) != 2 || l.Lines[0].Text != "warn: blog" {
		t.Errorf("since: %+v %v", l, err)
	}
	if l, err := op.Logs(ctx, sdk.LogOptions{Instance: l.Lines[0].Instance, Limit: 1}); err != nil || len(l.Lines) != 1 || l.Lines[0].Text != "warn: shop" {
		t.Errorf("instance: %+v %v", l, err)
	}
	for _, o := range []sdk.LogOptions{{Box: "nope"}, {Box: "shop", Workload: "nope"}, {Instance: "nope"}} {
		if _, err := op.Logs(ctx, o); !errors.Is(err, sdk.ErrNotFound) {
			t.Errorf("%+v: %v", o, err)
		}
	}
	for _, o := range []sdk.LogOptions{{}, {Workload: "web"}, {Box: "shop", Instance: "x"}, {Box: "shop", Limit: 1001}} {
		if _, err := op.Logs(ctx, o); !errors.Is(err, sdk.ErrInvalid) {
			t.Errorf("%+v: %v", o, err)
		}
	}
}

// The SDK's types have every field the API sends.
func TestListTypesMatchAPI(t *testing.T) {
	tags := func(v any) string {
		var out []string
		for i, rt := 0, reflect.TypeOf(v); i < rt.NumField(); i++ {
			f := rt.Field(i)
			if tag := f.Tag.Get("json"); tag != "-" {
				out = append(out, tag)
			}
		}
		return strings.Join(out, " ")
	}
	for _, p := range [][2]any{
		{sdk.BoxSummary{}, master.BoxSummary{}}, {sdk.WorkloadSummary{}, master.WorkloadSummary{}}, {sdk.Service{}, master.ServiceSummary{}},
		{sdk.Ingress{}, master.IngressSummary{}}, {sdk.Volume{}, master.VolumeSummary{}},
		{sdk.Logs{}, api.LogsResponse{}}, {sdk.LogLine{}, api.LogLine{}}, {sdk.LogError{}, api.LogError{}},
	} {
		if a, b := tags(p[0]), tags(p[1]); a != b {
			t.Errorf("%T: %s\n%T: %s", p[0], a, p[1], b)
		}
	}
}
