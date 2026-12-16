package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/deploy"
)

// description is what `kt describe` shows for every kind but Box: the
// object's identity, its desired spec (Box members, from the Box's desired
// revision), what the control plane reports about it, and its instances.
type description struct {
	Kind      string           `json:"kind"`
	Box       string           `json:"box,omitempty"`
	Name      string           `json:"name"` // the ID of an instance or operation
	Spec      json.RawMessage  `json:"spec,omitempty"`
	Status    map[string]any   `json:"status"`
	Instances []map[string]any `json:"instances,omitempty"`
}

func describeUsage() string {
	var names []string
	for _, k := range kinds {
		names = append(names, k.name)
	}
	return "Usage: kt describe KIND NAME [--box BOX] [-o text|json|yaml]\n" +
		"  KIND: " + strings.Join(names, ", ") + " (or a short name, as for kt get)\n" +
		"  NAME: an ID for instances and operations; --box picks one when several Boxes use the name"
}

func runDescribe(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, describeUsage())
		return deploy.ExitInvalid
	}
	k, ok := resolveKind(args[0])
	if !ok {
		fmt.Fprintf(stderr, "unknown kind %q\n%s\n", args[0], describeUsage())
		return deploy.ExitInvalid
	}
	if k.name == "objects" {
		fmt.Fprintln(stderr, "a plugin kind's objects, with their spec and status: kt get objects KIND --box BOX -o yaml")
		return deploy.ExitInvalid
	}
	fs := flag.NewFlagSet("kt describe "+k.name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	output := outputFlag(fs, "text")
	var box string
	if k.boxScoped() {
		fs.StringVar(&box, "box", "", "the Box the object belongs to (when several have one with this name)")
		fs.StringVar(&box, "b", "", "short for --box")
	}
	o := connFlags(fs)
	name, err := parseWithName(fs, args[1:])
	if err != nil {
		if err != flag.ErrHelp {
			fmt.Fprintf(stderr, "kt describe %s: %v\n", k.name, err)
		}
		return deploy.ExitInvalid
	}
	if name == "" {
		fmt.Fprintln(stderr, describeUsage())
		return deploy.ExitInvalid
	}
	if !checkOutput(*output, stderr) {
		return deploy.ExitInvalid
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	ctx := context.Background()
	if k.name == "boxes" {
		var raw json.RawMessage
		if err := c.JSON(ctx, "GET", "/api/v1/boxes/"+url.PathEscape(name), nil, &raw); err != nil {
			return apiExit(err, stderr)
		}
		if structured(*output) {
			printData(stdout, *output, raw)
			return 0
		}
		printDescribe(stdout, raw, time.Now())
		return 0
	}
	d, code := describeObject(ctx, c, k, name, box, stderr)
	if d == nil {
		return code
	}
	if structured(*output) {
		printData(stdout, *output, d)
		return 0
	}
	printDescription(stdout, d)
	return 0
}

// describeObject finds one object of kind k and gathers its description.
func describeObject(ctx context.Context, c *client.Client, k kind, name, box string, stderr io.Writer) (*description, int) {
	d := &description{Kind: k.title, Name: name}
	if k.name == "operations" {
		var op map[string]any
		if err := c.JSON(ctx, "GET", "/api/v1/operations/"+url.PathEscape(name), nil, &op); err != nil {
			return nil, apiExit(err, stderr)
		}
		delete(op, "id")
		pruneMap(op)
		d.Status = op
		return d, 0
	}
	path := k.path
	if k.name == "nodes" {
		path = "/api/v1/nodes"
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := c.JSON(ctx, "GET", path, nil, &list); err != nil {
		return nil, apiExit(err, stderr)
	}
	var found []map[string]any
	for _, it := range list.Items {
		if it[k.key()] == name && (box == "" || it["box"] == box) {
			found = append(found, it)
		}
	}
	switch {
	case len(found) == 0:
		fmt.Fprintf(stderr, "%s %s not found%s\n", strings.ToLower(k.title), name, inBox(box))
		return nil, deploy.ExitFailed
	case len(found) > 1:
		var boxes []string
		for _, it := range found {
			boxes = append(boxes, fmt.Sprint(it["box"]))
		}
		sort.Strings(boxes)
		fmt.Fprintf(stderr, "%s %s exists in several Boxes (%s); choose one with --box\n",
			strings.ToLower(k.title), name, strings.Join(boxes, ", "))
		return nil, deploy.ExitInvalid
	}
	item := found[0]
	d.Box, _ = item["box"].(string)
	delete(item, k.key())
	delete(item, "box")
	d.Status = item

	switch {
	case k.name == "nodes":
		// Operators list instances; anyone else sees the node alone.
		var inst struct {
			Items []map[string]any `json:"items"`
		}
		if c.JSON(ctx, "GET", "/api/v1/instances", nil, &inst) == nil {
			for _, i := range inst.Items {
				if i["node"] == name {
					d.Instances = append(d.Instances, i)
				}
			}
		}
	case k.bundle != "" || k.name == "instances":
		if d.Box == "" {
			break
		}
		var st struct {
			Bundle    map[string]json.RawMessage `json:"bundle"`
			Instances []map[string]any           `json:"instances"`
		}
		if err := c.JSON(ctx, "GET", "/api/v1/boxes/"+url.PathEscape(d.Box), nil, &st); err != nil {
			return nil, apiExit(err, stderr)
		}
		if k.name == "instances" {
			// The Box view adds the reason the worker last reported.
			for _, i := range st.Instances {
				if i["id"] == name && i["reason"] != nil {
					d.Status["reason"] = i["reason"]
				}
			}
			break
		}
		var specs []struct {
			Name string          `json:"name"`
			Spec json.RawMessage `json:"spec"`
		}
		_ = json.Unmarshal(st.Bundle[k.bundle], &specs)
		for _, s := range specs {
			if s.Name == name {
				d.Spec = pruneJSON(s.Spec)
			}
		}
		// Status repeats some of the spec (image, ports): show those once.
		var spec map[string]any
		_ = json.Unmarshal(d.Spec, &spec)
		for key, v := range d.Status {
			if sv, ok := spec[key]; ok && fmt.Sprint(sv) == fmt.Sprint(v) {
				delete(d.Status, key)
			}
		}
		if k.name == "workloads" {
			for _, i := range st.Instances {
				if i["workload"] == name {
					delete(i, "workload")
					d.Instances = append(d.Instances, i)
				}
			}
		}
	}
	pruneMap(d.Status)
	return d, 0
}

// printDescription renders a description for people: identity first, then
// the spec and status as YAML, then the instances as a table.
func printDescription(w io.Writer, d *description) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "Kind:\t%s\n", d.Kind)
	if d.Box != "" {
		fmt.Fprintf(tw, "Box:\t%s\n", d.Box)
	}
	label := "Name:"
	if d.Kind == "Instance" || d.Kind == "Operation" {
		label = "ID:"
	}
	fmt.Fprintf(tw, "%s\t%s\n", label, d.Name)
	_ = tw.Flush()
	if len(d.Spec) > 0 && string(d.Spec) != "null" {
		fmt.Fprintln(w, "\nSpec:")
		writeIndentedYAML(w, d.Spec)
	}
	if len(d.Status) > 0 {
		fmt.Fprintln(w, "\nStatus:")
		raw, _ := json.Marshal(d.Status)
		writeIndentedYAML(w, raw)
	}
	if d.Kind != "Workload" && d.Kind != "Node" {
		return
	}
	fmt.Fprintln(w, "\nInstances:")
	if len(d.Instances) == 0 {
		fmt.Fprintln(w, "  none")
		return
	}
	cols := []string{"ID", "WORKLOAD", "BOX", "REVISION", "NODE", "IP", "PHASE", "READY", "REASON"}
	keys := []string{"id", "workload", "box", "revision", "node", "ip", "phase", "ready", "reason"}
	if d.Kind == "Workload" {
		cols = append(cols[:1], cols[3:]...)
		keys = append(keys[:1], keys[3:]...)
	} else {
		cols = append(cols[:4], cols[5:]...)
		keys = append(keys[:4], keys[5:]...)
	}
	tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "  "+strings.Join(cols, "\t"))
	for _, i := range d.Instances {
		row := make([]string, len(keys))
		for n, key := range keys {
			v := field(key)(i)
			if key == "phase" && i["stopping"] == true {
				v += " (stopping)"
			}
			if v == "" {
				v = "-"
			}
			row[n] = v
		}
		fmt.Fprintln(tw, "  "+strings.Join(row, "\t"))
	}
	_ = tw.Flush()
}

func writeIndentedYAML(w io.Writer, raw []byte) {
	out, err := jsonToYAML(raw)
	if err != nil {
		fmt.Fprintf(w, "  %s\n", raw)
		return
	}
	for _, line := range bytes.Split(bytes.TrimRight(out, "\n"), []byte("\n")) {
		fmt.Fprintf(w, "  %s\n", line)
	}
}
