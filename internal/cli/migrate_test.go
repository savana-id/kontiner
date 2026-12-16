package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMigrateK8sWritesBox(t *testing.T) {
	out := t.TempDir()
	var stdout, stderr bytes.Buffer
	if code := runMigrate([]string{"k8s", "-f", "../k8smigrate/testdata", "--out", out}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s%s", code, stdout.String(), stderr.String())
	}
	dir := filepath.Join(out, "shop")
	for _, f := range []string{"box.yaml", "NOTES.md", "apply.sh"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Error(err)
		}
	}
	// Secret values only in private files, never in the script.
	for path, want := range map[string]os.FileMode{"secrets": 0o700, "secrets/db-credentials": 0o700, "secrets/db-credentials/password": 0o600} {
		st, err := os.Stat(filepath.Join(dir, path))
		if err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", path, err, st.Mode().Perm(), want)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "secrets/db-credentials/password")); string(b) != "supersecret" {
		t.Errorf("secret file %q", b)
	}
	sh, _ := os.ReadFile(filepath.Join(dir, "apply.sh"))
	for _, want := range []string{"kt secret set shop db-credentials --from-file 'password=secrets/db-credentials/password'", "kt apply -f box.yaml --wait"} {
		if !strings.Contains(string(sh), want) {
			t.Errorf("apply.sh lacks %q:\n%s", want, sh)
		}
	}
	if strings.Contains(string(sh), "supersecret") || strings.Contains(stdout.String(), "supersecret") {
		t.Error("a Secret value leaked into apply.sh or the output")
	}

	// A Box that still fails validation is written, and exits 1.
	bad := filepath.Join(t.TempDir(), "nginx.yaml")
	os.WriteFile(bad, []byte(`apiVersion: apps/v1
kind: Deployment
metadata: {name: nginx}
spec:
  template:
    metadata: {labels: {app: nginx}}
    spec: {containers: [{name: nginx, image: nginx, ports: [{containerPort: 80}]}]}
---
apiVersion: v1
kind: Service
metadata: {name: nginx}
spec: {selector: {app: nginx}, ports: [{port: 80}]}
`), 0o644)
	stdout.Reset()
	if code := runMigrate([]string{"k8s", "-f", bad, "--out", out}, &stdout, &stderr); code != 1 || !strings.Contains(stdout.String(), "NOT READY") {
		t.Errorf("exit %d:\n%s", code, stdout.String())
	}
	if code := runMigrate([]string{"k8s"}, &stdout, &stderr); code != 2 {
		t.Errorf("no -f: exit %d", code)
	}
}
