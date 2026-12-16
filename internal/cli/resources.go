package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/sdk"
)

// kind is one resource type of `kt get`.
type kind struct {
	name    string   // canonical (plural) name
	aliases []string // also accepted: singular, short
	title   string   // the kind's name in describe output
	path    string   // list endpoint
	bundle  string   // the Box bundle's list of this kind's specs (Box members only)
	columns []column
}

// key is the field that names one item: an ID for instances and operations.
func (k kind) key() string {
	if k.name == "instances" || k.name == "operations" {
		return "id"
	}
	if k.name == "kinds" {
		return "kind"
	}
	return "name"
}

// boxScoped reports whether items of k belong to a Box (--box applies).
func (k kind) boxScoped() bool {
	return k.name != "nodes" && k.name != "boxes" && k.name != "operations" && k.name != "kinds" && k.name != "objects"
}

type column struct {
	header string
	cell   func(item map[string]any) string
}

// kinds lists every resource `get` knows, in help order. nodes and boxes
// have their own renderers.
var kinds = []kind{
	{name: "nodes", aliases: []string{"node", "no"}, title: "Node"},
	{name: "boxes", aliases: []string{"box", "bx"}, title: "Box"},
	{name: "external-secrets", aliases: []string{"external-secret", "externalsecret", "externalsecrets", "es"}, title: "ExternalSecret", bundle: "externalSecrets", path: "/api/v1/external-secrets", columns: []column{
		{"BOX", field("box")}, {"NAME", field("name")}, {"VAULT PATH", field("vaultPath")},
	}},
	{name: "secrets", aliases: []string{"secret"}, title: "Secret", path: "/api/v1/secrets", columns: []column{
		{"BOX", field("box")}, {"NAME", field("name")}, {"KEYS", field("keys")}, {"SOURCE VERSION", field("sourceVersion")}, {"AGE", age("updatedAt")},
	}},
	{name: "workloads", aliases: []string{"workload", "wl"}, title: "Workload", bundle: "workloads", path: "/api/v1/workloads", columns: []column{
		{"BOX", field("box")}, {"NAME", field("name")}, {"IMAGE", field("image")},
		{"READY", func(m map[string]any) string { return fmt.Sprintf("%s/%s", field("ready")(m), field("replicas")(m)) }},
		{"INSTANCES", field("instances")}, {"REVISION", field("revision")},
	}},
	{name: "services", aliases: []string{"service", "svc"}, title: "Service", bundle: "services", path: "/api/v1/services", columns: []column{
		{"BOX", field("box")}, {"NAME", field("name")}, {"WORKLOAD", field("workload")}, {"PROTOCOL", field("protocol")},
		{"PORT", func(m map[string]any) string { return field("port")(m) + "->" + field("targetPort")(m) }},
		{"TYPE", field("type")}, {"NODEPORT", field("nodePort")},
		{"ENDPOINTS", field("endpoints")},
	}},
	{name: "ingresses", aliases: []string{"ingress", "ing"}, title: "Ingress", bundle: "ingresses", path: "/api/v1/ingresses", columns: []column{
		{"BOX", field("box")}, {"NAME", field("name")}, {"HOST", field("host")}, {"PATH", field("path")},
		{"SERVICE", field("service")}, {"TLS", field("tlsRef")}, {"BACKENDS", field("backends")},
	}},
	{name: "volumes", aliases: []string{"volume", "vol"}, title: "Volume", path: "/api/v1/volumes", columns: []column{
		{"NAME", field("name")}, {"STATUS", func(m map[string]any) string {
			if m["status"] == "Creating" {
				return "Creating on " + field("requestedOn")(m)
			}
			return field("status")(m)
		}}, {"BOX", field("box")}, {"NODES", field("nodes")}, {"OWNER", field("owner")},
		{"GENERATION", field("generation")}, {"USED BY", field("usedBy")},
	}},
	{name: "cronjobs", aliases: []string{"cronjob", "cj", "cron"}, title: "CronJob", bundle: "cronJobs", path: "/api/v1/cronjobs", columns: []column{
		{"BOX", field("box")}, {"NAME", field("name")}, {"SCHEDULE", func(m map[string]any) string {
			if z := field("timeZone")(m); z != "" {
				return field("schedule")(m) + " (" + z + ")"
			}
			return field("schedule")(m)
		}}, {"SUSPEND", field("suspend")}, {"ACTIVE", field("active")}, {"LAST", lastRun},
		{"NEXT", func(m map[string]any) string {
			if w := field("waiting")(m); w != "" {
				return "waiting: " + truncate(w, 50)
			}
			return until(field("nextSchedule")(m))
		}},
	}},
	{name: "instances", aliases: []string{"instance", "inst", "ins"}, title: "Instance", path: "/api/v1/instances", columns: []column{
		{"ID", field("id")}, {"BOX", field("box")}, {"WORKLOAD", field("workload")}, {"REVISION", field("revision")},
		{"NODE", field("node")}, {"IP", field("ip")}, {"PHASE", func(m map[string]any) string {
			p := field("phase")(m)
			if m["stopping"] == true {
				p += " (stopping)"
			}
			return p
		}}, {"READY", field("ready")}, {"AGE", age("createdAt")},
	}},
	{name: "kinds", aliases: []string{"kind", "crd", "crds"}, title: "Kind", path: "/api/v1/kinds", columns: []column{
		{"KIND", field("kind")}, {"APIVERSION", func(m map[string]any) string { return fmt.Sprint(m["group"], "/", m["version"]) }},
		{"OWNER", field("owner")}, {"UPDATED", age("updatedAt")}}},
	{name: "objects", aliases: []string{"object", "obj"}, title: "Object"},
	{name: "operations", aliases: []string{"operation", "op", "ops"}, title: "Operation", path: "/api/v1/operations", columns: []column{
		{"ID", field("id")}, {"TYPE", field("type")}, {"TARGET", field("target")}, {"PHASE", field("phase")},
		{"AGE", age("createdAt")}, {"REASON", func(m map[string]any) string { return truncate(field("reason")(m), 60) }},
	}},
}

// resolveKind maps any accepted spelling (case-insensitive) to its kind.
func resolveKind(s string) (kind, bool) {
	s = strings.ToLower(s)
	for _, k := range kinds {
		if s == k.name {
			return k, true
		}
		for _, a := range k.aliases {
			if s == a {
				return k, true
			}
		}
	}
	return kind{}, false
}

// isBox reports whether s names the Box kind (box, boxes, bx).
func isBox(s string) bool {
	k, ok := resolveKind(s)
	return ok && k.name == "boxes"
}

func kindHelp() string {
	var parts []string
	for _, k := range kinds {
		parts = append(parts, fmt.Sprintf("  %-11s %s", k.name, strings.Join(k.aliases, ", ")))
	}
	return "Usage: kt get KIND [NAME] [--box NAME] [--workload NAME] [-o text|json|yaml]\n" +
		"  NAME: only that item (an ID for instances and operations); kt describe KIND NAME shows more\n" +
		"       kt get objects PLUGIN-KIND [--box NAME]   (or kt get PLUGIN-KIND: objects of a kind a plugin registered)\n" +
		"  --box/-b: workloads, instances, services, ingresses, volumes, cronjobs, external-secrets, secrets of one Box\n" +
		"  --workload/-w: instances and services of one Workload\nKinds (and accepted short names):\n" + strings.Join(parts, "\n")
}

func runGet(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, kindHelp())
		return deploy.ExitInvalid
	}
	k, ok := resolveKind(args[0])
	if !ok {
		// Perhaps a plugin kind: the master knows.
		return runGetObjects(args[0], args[1:], true, stdout, stderr)
	}
	switch k.name {
	case "objects":
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			fmt.Fprintln(stderr, "Usage: kt get objects KIND [--box NAME] [-o text|json|yaml]  (kt get kinds lists the kinds)")
			return deploy.ExitInvalid
		}
		return runGetObjects(args[1], args[2:], false, stdout, stderr)
	case "nodes":
		return runGetNodes(args[1:], stdout, stderr)
	case "boxes":
		return runGetBoxes(args[1:], stdout, stderr)
	}
	fs := flag.NewFlagSet("kt get "+k.name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	output := outputFlag(fs, "")
	var box, workload string
	if k.boxScoped() {
		fs.StringVar(&box, "box", "", "only those of this Box")
		fs.StringVar(&box, "b", "", "short for --box")
	}
	if k.name == "instances" || k.name == "services" {
		fs.StringVar(&workload, "workload", "", "only those of this Workload")
		fs.StringVar(&workload, "w", "", "short for --workload")
	}
	o := connFlags(fs)
	name, err := parseWithName(fs, args[1:])
	if err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		fmt.Fprintf(stderr, "kt get %s: %v\n", k.name, err)
		return deploy.ExitInvalid
	}
	path := k.path
	scopedSecrets := k.name == "secrets" && box != ""
	if scopedSecrets {
		if !manifest.ValidName(box) {
			fmt.Fprintln(stderr, "invalid Box name")
			return deploy.ExitInvalid
		}
		path = "/api/v1/boxes/" + url.PathEscape(box) + "/secrets"
	}
	if !checkOutput(*output, stderr) {
		return deploy.ExitInvalid
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	if scopedSecrets && *output != "text" {
		var list struct {
			Items []sdk.SecretMetadata `json:"items"`
		}
		if err := c.JSON(context.Background(), "GET", path, nil, &list); err != nil {
			return apiExit(err, stderr)
		}
		items := list.Items[:0]
		for _, it := range list.Items {
			if name == "" || it.Name == name {
				items = append(items, it)
			}
		}
		if name != "" && len(items) == 0 {
			fmt.Fprintf(stderr, "secret %s not found in box %s\n", name, box)
			return deploy.ExitFailed
		}
		format := *output
		if format == "" {
			format = "json"
		}
		printData(stdout, format, items)
		return 0
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := c.JSON(context.Background(), "GET", path, nil, &list); err != nil {
		return apiExit(err, stderr)
	}
	if (!scopedSecrets && (box != "" || workload != "")) || name != "" {
		kept := list.Items[:0]
		for _, it := range list.Items {
			if (scopedSecrets || box == "" || it["box"] == box) && (workload == "" || it["workload"] == workload) &&
				(name == "" || it[k.key()] == name) {
				kept = append(kept, it)
			}
		}
		list.Items = kept
	}
	if name != "" && len(list.Items) == 0 {
		fmt.Fprintf(stderr, "%s %s not found%s\n", strings.ToLower(k.title), name, inBox(box))
		if k.name == "instances" {
			fmt.Fprintln(stderr, "NAME is an instance ID; to list the instances of a Box or Workload, use --box NAME or --workload NAME")
		}
		return deploy.ExitFailed
	}
	if structured(*output) {
		printData(stdout, *output, list.Items)
		return 0
	}
	if len(list.Items) == 0 {
		switch {
		case workload != "" && box != "":
			fmt.Fprintf(stderr, "no %s of workload %s in box %s\n", k.name, workload, box)
		case workload != "":
			fmt.Fprintf(stderr, "no %s of workload %s\n", k.name, workload)
		case box != "":
			fmt.Fprintf(stderr, "no %s in box %s\n", k.name, box)
		default:
			fmt.Fprintf(stderr, "no %s\n", k.name)
		}
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	var hdr []string
	for _, col := range k.columns {
		hdr = append(hdr, col.header)
	}
	fmt.Fprintln(tw, strings.Join(hdr, "\t"))
	for _, it := range list.Items {
		if scopedSecrets {
			it["box"] = box
		}
		var row []string
		for _, col := range k.columns {
			v := col.cell(it)
			if v == "" {
				v = "-"
			}
			row = append(row, v)
		}
		fmt.Fprintln(tw, strings.Join(row, "\t"))
	}
	_ = tw.Flush()
	return 0
}

func inBox(box string) string {
	if box == "" {
		return ""
	}
	return " in box " + box
}

// field renders a JSON value: numbers without decimals, lists joined.
func field(key string) func(map[string]any) string {
	return func(m map[string]any) string {
		switch v := m[key].(type) {
		case nil:
			return ""
		case float64:
			if v == 0 && key == "generation" {
				return ""
			}
			return fmt.Sprintf("%.0f", v)
		case bool:
			if v {
				return "true"
			}
			return "false"
		case []any:
			var s []string
			for _, x := range v {
				s = append(s, fmt.Sprint(x))
			}
			sort.Strings(s)
			return strings.Join(s, ",")
		default:
			return fmt.Sprint(v)
		}
	}
}

func age(key string) func(map[string]any) string {
	return func(m map[string]any) string {
		s, _ := m[key].(string)
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil || t.IsZero() {
			return ""
		}
		return shortDuration(time.Since(t))
	}
}

// lastRun is the latest run's phase and how long ago it was scheduled.
func lastRun(m map[string]any) string {
	runs, _ := m["runs"].([]any)
	if len(runs) == 0 {
		return ""
	}
	r, _ := runs[len(runs)-1].(map[string]any)
	return field("phase")(r) + " " + age("scheduled")(r) + " ago"
}

// until renders a future RFC 3339 time as "in 4m".
func until(s string) string {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.IsZero() {
		return ""
	}
	return "in " + shortDuration(time.Until(t))
}

func shortDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

func runVolume(args []string, stdout, stderr io.Writer) int {
	usage := "Usage: kt volume create NAME --node NODE [--wait [--timeout 2m]]"
	if len(args) < 2 || args[0] != "create" || strings.HasPrefix(args[1], "-") {
		fmt.Fprintln(stderr, usage)
		return deploy.ExitInvalid
	}
	name := args[1]
	fs := flag.NewFlagSet("kt volume create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	node := fs.String("node", "", "worker that holds the volume (required)")
	wait := fs.Bool("wait", false, "wait until the worker created the volume")
	timeout := fs.Duration("timeout", 2*time.Minute, "with --wait: stop waiting after this long")
	o := connFlags(fs)
	if err := fs.Parse(args[2:]); err != nil {
		return deploy.ExitInvalid
	}
	if *node == "" {
		fmt.Fprintln(stderr, "--node is required\n"+usage)
		return deploy.ExitInvalid
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	ctx := context.Background()
	if err := c.JSON(ctx, "POST", "/api/v1/volumes", map[string]string{"name": name, "node": *node}, nil); err != nil {
		return apiExit(err, stderr)
	}
	fmt.Fprintf(stdout, "volume %s requested on node %s\n", name, *node)
	if !*wait {
		return 0
	}
	deadline := time.Now().Add(*timeout)
	for {
		var list struct {
			Items []struct{ Name, Status string } `json:"items"`
		}
		if err := c.JSON(ctx, "GET", "/api/v1/volumes", nil, &list); err != nil {
			return apiExit(err, stderr)
		}
		for _, v := range list.Items {
			if v.Name == name && v.Status == "Ready" {
				fmt.Fprintf(stdout, "volume %s ready on node %s\n", name, *node)
				return 0
			}
		}
		if time.Now().After(deadline) {
			fmt.Fprintf(stderr, "volume %s not created yet after %s: is the worker on %s running? (kt get nodes)\n", name, *timeout, *node)
			return deploy.ExitTimeout
		}
		time.Sleep(volumePoll)
	}
}

var volumePoll = time.Second

// runGetObjects lists the objects of a plugin kind, given as its name,
// plural, or any case (backup, Backups). guessed: the name was not a known
// kind of kt get, so an unknown one gets the general help.
func runGetObjects(name string, args []string, guessed bool, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt get objects", flag.ContinueOnError)
	fs.SetOutput(stderr)
	output := outputFlag(fs, "text")
	var box string
	fs.StringVar(&box, "box", "", "only those of this Box")
	fs.StringVar(&box, "b", "", "short for --box")
	o := connFlags(fs)
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return deploy.ExitInvalid
	}
	if fs.NArg() != 0 || !checkOutput(*output, stderr) || box != "" && !manifest.ValidName(box) {
		fmt.Fprintln(stderr, "Usage: kt get objects KIND [--box NAME] [-o text|json|yaml]")
		return deploy.ExitInvalid
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	ctx := context.Background()
	var kinds struct {
		Items []sdk.Kind `json:"items"`
	}
	if err := c.JSON(ctx, "GET", "/api/v1/kinds", nil, &kinds); err != nil {
		return apiExit(err, stderr)
	}
	var kind string
	for _, k := range kinds.Items {
		if l := strings.ToLower(name); l == strings.ToLower(k.Kind) || l == strings.ToLower(k.Kind)+"s" || l == strings.ToLower(k.Kind)+"es" {
			kind = k.Kind
		}
	}
	if kind == "" {
		if guessed {
			fmt.Fprintf(stderr, "unknown kind %q\n%s\n", name, kindHelp())
		} else {
			fmt.Fprintf(stderr, "no plugin kind %q (kt get kinds lists them)\n", name)
		}
		return deploy.ExitInvalid
	}
	path := "/api/v1/kinds/" + url.PathEscape(kind) + "/objects"
	if box != "" {
		path += "?box=" + url.QueryEscape(box)
	}
	var list sdk.ObjectList
	if err := c.JSON(ctx, "GET", path, nil, &list); err != nil {
		return apiExit(err, stderr)
	}
	if structured(*output) {
		printData(stdout, *output, list.Items)
		return 0
	}
	if len(list.Items) == 0 {
		fmt.Fprintf(stderr, "no %s objects\n", kind)
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "BOX\tNAME\tREVISION\tSTATUS\tREPORTED")
	for _, it := range list.Items {
		status, reported := "-", "-"
		if st := it.Status; st != nil {
			status = string(st.Status)
			if st.ObservedRevision != it.Revision {
				status += fmt.Sprintf(" (of revision %d)", st.ObservedRevision)
			}
			if len(status) > 80 {
				status = status[:77] + "..."
			}
			reported = shortDuration(time.Since(st.UpdatedAt))
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n", it.Box, it.Name, it.Revision, status, reported)
	}
	_ = tw.Flush()
	return 0
}
