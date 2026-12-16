package cli

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/savana-id/kontiner/internal/k8smigrate"
)

const migrateUsage = `Usage: kt migrate k8s -f FILE|DIR|- [-f ...] [--out DIR] [--box NAME] [--namespace NS]

Converts Kubernetes manifests (for example the output of
  kubectl get deploy,sts,ds,svc,ing,cronjob,hpa,cm,secret,pvc -n NS -o yaml)
into one Kontiner Box per namespace. For each Box it writes, in DIR/BOX:
  box.yaml   the Box manifest
  NOTES.md   what changed or was dropped, and what to fix by hand
  secrets/   the Secrets the Box uses (mode 0600: delete after applying)
  apply.sh   creates those Secrets and applies the Box
Nothing is sent to a cluster. It exits 1 when a Box still fails validation.`

func runMigrate(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "k8s" {
		fmt.Fprintln(stderr, migrateUsage)
		return 2
	}
	fs := flag.NewFlagSet("kt migrate k8s", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, migrateUsage); fs.PrintDefaults() }
	var files stringList
	fs.Var(&files, "f", "Kubernetes YAML file, directory (*.yaml, *.yml, *.json), or - for stdin (repeatable)")
	out := fs.String("out", "kontiner-migration", "directory to write the Boxes to")
	box := fs.String("box", "", "Box name (default: the namespace; only with a single namespace)")
	ns := fs.String("namespace", "", "convert only this namespace")
	cpu := fs.String("default-cpu", "100m", "CPU request for containers that set none")
	mem := fs.String("default-memory", "128Mi", "memory request for containers that set none")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if len(files) == 0 || fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	var inputs []k8smigrate.Input
	for _, f := range files {
		in, err := migrateInputs(f)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		inputs = append(inputs, in...)
	}
	defer func() {
		for _, in := range inputs {
			if c, ok := in.Reader.(io.Closer); ok && in.Reader != os.Stdin {
				c.Close()
			}
		}
	}()
	boxes, err := k8smigrate.Convert(inputs, k8smigrate.Options{Box: *box, Namespace: *ns, DefaultCPU: *cpu, DefaultMemory: *mem})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	code := 0
	for _, b := range boxes {
		dir := filepath.Join(*out, b.Name)
		if err := writeMigratedBox(dir, b); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintf(stdout, "Box %s (namespace %s) -> %s\n", b.Name, b.Namespace, dir)
		fmt.Fprintf(stdout, "  %d note(s) in %s\n", len(b.Notes), filepath.Join(dir, "NOTES.md"))
		if len(b.MissingSecrets) > 0 {
			fmt.Fprintf(stdout, "  Secrets not in the input (create them yourself): %s\n", strings.Join(b.MissingSecrets, ", "))
		}
		if len(b.Problems) > 0 {
			code = 1
			fmt.Fprintf(stdout, "  NOT READY: fix box.yaml before applying:\n")
			for _, p := range b.Problems {
				fmt.Fprintf(stdout, "    - %s\n", p)
			}
		} else {
			fmt.Fprintf(stdout, "  valid; review NOTES.md, then run %s\n", filepath.Join(dir, "apply.sh"))
		}
	}
	return code
}

// migrateInputs opens a file, the YAML files of a directory, or stdin.
func migrateInputs(name string) ([]k8smigrate.Input, error) {
	if name == "-" {
		return []k8smigrate.Input{{Name: "stdin", Reader: os.Stdin}}, nil
	}
	st, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	paths := []string{name}
	if st.IsDir() {
		paths = nil
		err := filepath.WalkDir(name, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			switch strings.ToLower(filepath.Ext(p)) {
			case ".yaml", ".yml", ".json":
				if !d.IsDir() {
					paths = append(paths, p)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		sort.Strings(paths)
		if len(paths) == 0 {
			return nil, fmt.Errorf("%s: no .yaml, .yml, or .json files", name)
		}
	}
	var out []k8smigrate.Input
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		out = append(out, k8smigrate.Input{Name: p, Reader: f})
	}
	return out, nil
}

func writeMigratedBox(dir string, b k8smigrate.Box) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "box.yaml"), b.Manifest, 0o644); err != nil {
		return err
	}

	var notes strings.Builder
	fmt.Fprintf(&notes, "# Migrating namespace %s to Box %s\n\n", b.Namespace, b.Name)
	if len(b.Problems) > 0 {
		notes.WriteString("## Must fix before applying\n\n`kt apply` rejects box.yaml until these are fixed:\n\n")
		for _, p := range b.Problems {
			fmt.Fprintf(&notes, "- %s\n", p)
		}
		notes.WriteString("\n")
	}
	notes.WriteString("## Review\n\n")
	for _, n := range b.Notes {
		fmt.Fprintf(&notes, "- %s\n", n)
	}
	notes.WriteString(`
## Moving over

1. Create the Secrets and apply the Box: ` + "`./apply.sh`" + `.
2. Copy each volume's data from its PVC (see the Volume notes above) while
   the Kubernetes workload is stopped, so nothing writes during the copy.
3. Check the Box: ` + "`kt describe box " + b.Name + "`" + ` and ` + "`kt logs " + b.Name + "`" + `.
4. Move traffic: point DNS for each Ingress host at the worker running
   Traefik (or your load balancer at the workers' NodePorts).
5. Scale the Kubernetes workloads to 0 once the Box serves traffic, and
   delete ` + "`secrets/`" + ` here.
`)
	if err := os.WriteFile(filepath.Join(dir, "NOTES.md"), []byte(notes.String()), 0o644); err != nil {
		return err
	}

	var sh strings.Builder
	sh.WriteString("#!/bin/sh\n# Generated by kt migrate k8s. Review box.yaml and NOTES.md first.\nset -eu\ncd \"$(dirname \"$0\")\"\n\n")
	if len(b.Secrets) > 0 {
		sdir := filepath.Join(dir, "secrets")
		if err := os.MkdirAll(sdir, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(sdir, 0o700); err != nil {
			return err
		}
	}
	for _, s := range b.Secrets {
		sd := filepath.Join(dir, "secrets", s.Name)
		if err := os.MkdirAll(sd, 0o700); err != nil {
			return err
		}
		args := []string{"kt", "secret", "set", b.Name, s.Name}
		keys := make([]string, 0, len(s.Data))
		for k := range s.Data {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.ContainsAny(k, "/\\") || k == "." || k == ".." {
				return fmt.Errorf("Secret %s: key %q is not a file name", s.Name, k)
			}
			f := filepath.Join(sd, k)
			if err := os.WriteFile(f, s.Data[k], 0o600); err != nil {
				return err
			}
			if err := os.Chmod(f, 0o600); err != nil {
				return err
			}
			args = append(args, "--from-file", shellQuote(k+"=secrets/"+s.Name+"/"+k))
		}
		if len(keys) > 0 {
			sh.WriteString(strings.Join(args, " ") + "\n")
		}
	}
	for _, s := range b.MissingSecrets {
		fmt.Fprintf(&sh, "# TODO: Secret %s was not in the input:\n#   kt secret set %s %s --from-file KEY=PATH\n", s, b.Name, s)
	}
	sh.WriteString("kt apply -f box.yaml --wait\n")
	return os.WriteFile(filepath.Join(dir, "apply.sh"), []byte(sh.String()), 0o755)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
