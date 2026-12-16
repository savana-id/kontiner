package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

const shopManifest = `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: shop}
spec:
  members:
    - {kind: Volume, name: shop-data}
    - {kind: Workload, name: web}
    - {kind: Service, name: web}
    - {kind: Ingress, name: web}
    - {kind: CronJob, name: cleanup}
    - {kind: ExternalSecret, name: app-config}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/shop:1
  replicas: 1
  resources: {requests: {cpu: 100m, memory: 64Mi}}
  env: [{name: GREETING, value: "true"}]
---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata: {name: web}
spec: {workload: web, protocol: http, port: 80, targetPort: 8080, type: NodePort, nodePort: 30080}
---
apiVersion: kontiner.io/v1alpha1
kind: Ingress
metadata: {name: web}
spec: {host: shop.lab.example, path: /, service: web, tlsRef: shop-tls}
---
apiVersion: kontiner.io/v1alpha1
kind: CronJob
metadata: {name: cleanup}
spec:
  schedule: "0 2 * * *"
  job: {image: registry.lab.example/shop:1, command: [/app, cleanup], resources: {requests: {cpu: 50m, memory: 32Mi}}}
---
apiVersion: kontiner.io/v1alpha1
kind: ExternalSecret
metadata: {name: app-config}
spec: {vaultPath: shop/config}
`

func TestDescribeEveryKind(t *testing.T) {
	e := startAPI(t)
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	joinWorker(t, e, "w1")
	path := filepath.Join(e.dir, "shop.yaml")
	os.WriteFile(path, []byte(shopManifest), 0o600)
	if code, _, stderr := run("apply", "-f", path); code != 0 {
		t.Fatal(stderr)
	}
	if code, _, stderr := run("secret", "set", "shop", "db", "--from-literal", "password=hunter2"); code != 0 {
		t.Fatal(stderr)
	}
	for i := 0; i < 3; i++ {
		e.m.Reconcile(time.Now())
	}
	ins, _ := e.m.ListInstances()
	ops, _ := e.m.ListOperations()
	if len(ins) == 0 || len(ops) == 0 {
		t.Fatalf("instances %v, operations %v", ins, ops)
	}

	for _, c := range []struct {
		args []string
		want []string // in the text output
	}{
		{[]string{"node", "w1"}, []string{"Kind:  Node", "Name:  w1", "Status:", "Instances:", ins[0].ID}},
		{[]string{"box", "shop"}, []string{"Box:", "shop", "Members:"}},
		{[]string{"wl", "web"}, []string{"Kind:  Workload", "Box:   shop", "Spec:", "image: registry.lab.example/shop:1", "value: \"true\"", "Instances:", ins[0].ID}},
		{[]string{"svc", "web", "-b", "shop"}, []string{"Kind:  Service", "nodePort: 30080", "type: NodePort"}},
		{[]string{"ingress", "web"}, []string{"Kind:  Ingress", "host: shop.lab.example"}},
		{[]string{"cronjob", "cleanup"}, []string{"Kind:  CronJob", "schedule: 0 2 * * *"}},
		{[]string{"es", "app-config"}, []string{"Kind:  ExternalSecret", "vaultPath: shop/config"}},
		{[]string{"secret", "db"}, []string{"Kind:  Secret", "password"}},
		{[]string{"vol", "shop-data"}, []string{"Kind:  Volume", "Status:"}},
		{[]string{"inst", ins[0].ID}, []string{"Kind:  Instance", "ID:    " + ins[0].ID, "workload: web"}},
		{[]string{"op", ops[0].ID}, []string{"Kind:  Operation", "ID:    " + ops[0].ID, "type: "}},
	} {
		code, out, stderr := run(append([]string{"describe"}, c.args...)...)
		if code != 0 {
			t.Errorf("describe %v: %d %s", c.args, code, stderr)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Errorf("describe %v: missing %q in\n%s", c.args, w, out)
			}
		}
		if strings.Contains(out, "hunter2") {
			t.Errorf("describe %v shows a Secret value", c.args)
		}
		// The same object as JSON and as YAML.
		code, js, _ := run(append(append([]string{"describe"}, c.args...), "-o", "json")...)
		var fromJSON map[string]any
		if code != 0 || json.Unmarshal([]byte(js), &fromJSON) != nil {
			t.Errorf("describe %v -o json: %d %q", c.args, code, js)
			continue
		}
		code, ym, _ := run(append(append([]string{"describe"}, c.args...), "--output", "yaml")...)
		var fromYAML map[string]any
		if code != 0 || yaml.Unmarshal([]byte(ym), &fromYAML) != nil {
			t.Errorf("describe %v -o yaml: %d %q", c.args, code, ym)
			continue
		}
		a, _ := json.Marshal(fromJSON)
		b, _ := json.Marshal(fromYAML)
		if string(a) != string(b) {
			t.Errorf("describe %v: yaml and json differ:\n%s\n%s", c.args, a, b)
		}
	}

	// Errors: unknown name, missing name, unknown kind, bad format.
	if code, _, stderr := run("describe", "wl", "nope"); code != 1 || !strings.Contains(stderr, "workload nope not found") {
		t.Errorf("not found: %d %q", code, stderr)
	}
	if code, _, stderr := run("describe", "wl", "web", "--box", "other"); code != 1 || !strings.Contains(stderr, "in box other") {
		t.Errorf("other box: %d %q", code, stderr)
	}
	if code, _, stderr := run("describe", "wl"); code != 2 || !strings.Contains(stderr, "Usage: kt describe KIND NAME") {
		t.Errorf("no name: %d %q", code, stderr)
	}
	if code, _, stderr := run("describe", "pods", "x"); code != 2 || !strings.Contains(stderr, `unknown kind "pods"`) {
		t.Errorf("unknown kind: %d %q", code, stderr)
	}
	if code, _, stderr := run("describe", "wl", "web", "-o", "xml"); code != 2 || !strings.Contains(stderr, "text, json, or yaml") {
		t.Errorf("bad output: %d %q", code, stderr)
	}
}

func TestGetOneAndYAML(t *testing.T) {
	e := startAPI(t)
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	joinWorker(t, e, "w1")
	path := filepath.Join(e.dir, "shop.yaml")
	os.WriteFile(path, []byte(shopManifest), 0o600)
	if code, _, stderr := run("apply", "-f", path); code != 0 {
		t.Fatal(stderr)
	}
	e.m.Reconcile(time.Now())

	// Every kind prints YAML that parses to the same list as its JSON.
	for _, k := range kinds {
		if k.name == "objects" { // kt get objects KIND: a plugin kind's objects
			continue
		}
		_, js, _ := run("get", k.name, "-o", "json")
		code, ym, stderr := run("get", k.name, "-o", "yaml")
		var a, b []any
		if code != 0 || json.Unmarshal([]byte(js), &a) != nil || yaml.Unmarshal([]byte(ym), &b) != nil {
			t.Errorf("get %s -o yaml: %d %q %q", k.name, code, ym, stderr)
			continue
		}
		ja, _ := json.Marshal(a)
		jb, _ := json.Marshal(b)
		if string(ja) != string(jb) && !(len(a) == 0 && len(b) == 0) {
			t.Errorf("get %s: yaml and json differ:\n%s\n%s", k.name, ja, jb)
		}
	}

	// A NAME narrows the list, before or after the flags.
	for _, args := range [][]string{{"get", "svc", "web", "-o", "yaml"}, {"get", "svc", "-o", "yaml", "web"}, {"get", "svc", "-b", "shop", "web", "-o", "yaml"}} {
		code, out, stderr := run(args...)
		if code != 0 || !strings.HasPrefix(out, "- box: shop\n") || strings.Count(out, "\n- ") != 0 || !strings.Contains(out, "\n  name: web\n") || !strings.Contains(out, "nodePort: 30080") {
			t.Errorf("%v: %d %q %q", args, code, out, stderr)
		}
	}
	if code, out, _ := run("get", "node", "w1"); code != 0 || !strings.Contains(out, "w1") {
		t.Errorf("get node w1: %d %q", code, out)
	}
	if code, out, _ := run("get", "bx", "shop", "-o", "json"); code != 0 || !strings.Contains(out, `"name": "shop"`) {
		t.Errorf("get bx shop: %d %q", code, out)
	}
	for _, args := range [][]string{{"get", "bx", "nope"}, {"get", "node", "nope"}, {"get", "wl", "nope"}} {
		if code, _, stderr := run(args...); code != 1 || !strings.Contains(stderr, "nope not found") {
			t.Errorf("%v: %d %q", args, code, stderr)
		}
	}
	if code, _, stderr := run("get", "wl", "a", "b"); code != 2 || !strings.Contains(stderr, `unexpected argument "b"`) {
		t.Errorf("two names: %d %q", code, stderr)
	}
}

func TestJSONToYAML(t *testing.T) {
	out, err := jsonToYAML([]byte(`{"z":1,"a":"true","n":1.5,"empty":[],"obj":{},"multi":"a\nb","nil":null,"list":[{"b":2,"a":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := `z: 1
a: "true"
n: 1.5
empty: []
obj: {}
multi: |-
  a
  b
nil: null
list:
  - b: 2
    a: x
`
	if string(out) != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
}

func TestPruneJSON(t *testing.T) {
	got := string(pruneJSON([]byte(`{"image":"x","limits":{},"scaling":{"mode":""},"env":[{"name":"A","value":""}],"at":"0001-01-01T00:00:00Z","replicas":0,"tags":[],"n":null,"ok":false}`)))
	want := `{"image":"x","env":[{"name":"A"}],"replicas":0,"ok":false}`
	if got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
