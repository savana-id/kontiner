package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/savana-id/kontiner/internal/cluster"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/manifest"
)

// pollInterval is how often --wait polls the operation; tests shorten it.
var pollInterval = 2 * time.Second

func connFlags(fs *flag.FlagSet) *client.Options {
	o := &client.Options{}
	fs.StringVar(&o.Context, "context", "", "context from the config file (default: current context)")
	fs.StringVar(&o.Server, "server", "", "API URL, e.g. https://kontiner.lab.example:9433")
	fs.StringVar(&o.CAFile, "ca-file", "", "cluster CA certificate")
	fs.StringVar(&o.CertFile, "cert-file", "", "client certificate")
	fs.StringVar(&o.KeyFile, "key-file", "", "client private key")
	return o
}

func connect(o *client.Options, stderr io.Writer) (*client.Client, int) {
	r, err := o.Resolve()
	if err == nil {
		var c *client.Client
		if c, err = client.New(r); err == nil {
			return c, 0
		}
	}
	fmt.Fprintln(stderr, err)
	return nil, deploy.ExitUnreachable
}

// apiExit prints err and maps it to an exit code.
func apiExit(err error, stderr io.Writer) int {
	fmt.Fprintln(stderr, err)
	var ae *client.APIError
	switch {
	case errors.As(err, &ae) && ae.Unauthorized():
		return deploy.ExitUnreachable
	case errors.As(err, &ae) && ae.Status == http.StatusConflict:
		return deploy.ExitConflict
	case errors.As(err, &ae) && ae.Status == http.StatusBadRequest:
		return deploy.ExitInvalid
	case errors.As(err, new(*client.TransportError)):
		return deploy.ExitUnreachable
	}
	return deploy.ExitFailed
}

func newKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// applyResponse is the API's apply reply.
type applyResponse struct {
	deploy.Result
	Changed bool `json:"changed"`
}

func runApply(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt apply", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("f", "", "Box manifest (YAML), or - for stdin")
	dryRun := fs.Bool("dry-run", false, "validate locally and on the server; change nothing")
	wait := fs.Bool("wait", false, "wait until the operation finishes")
	timeout := fs.Duration("timeout", 15*time.Minute, "with --wait: stop waiting after this long (the operation keeps running)")
	output := fs.String("output", "text", "text or json")
	key := fs.String("idempotency-key", "", "reuse to make a retried apply return the same operation (default: random)")
	o := connFlags(fs)
	if err := fs.Parse(args); err != nil {
		return deploy.ExitInvalid
	}
	if *file == "" || (*output != "text" && *output != "json") || fs.NArg() > 0 {
		fmt.Fprintln(stderr, "Usage: kt apply -f FILE [--dry-run] [--wait [--timeout 15m]] [--output text|json]")
		return deploy.ExitInvalid
	}
	var raw []byte
	var err error
	if *file == "-" {
		raw, err = io.ReadAll(io.LimitReader(os.Stdin, manifest.MaxBytes+1))
	} else {
		raw, err = os.ReadFile(*file)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitInvalid
	}
	// Validate locally first: no network needed to catch mistakes.
	b, err := manifest.Parse(bytes.NewReader(raw))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitInvalid
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	ctx := context.Background()
	hdr := http.Header{"Content-Type": {"application/yaml"}}
	if *dryRun {
		if err := c.Do(ctx, "POST", "/api/v1/apply?dryRun=true", hdr, bytes.NewReader(raw), nil); err != nil {
			return apiExit(err, stderr)
		}
		fmt.Fprintf(stdout, "box %s is valid (%d members); nothing applied\n", b.Box, len(b.Members))
		return deploy.ExitSucceeded
	}
	if *key == "" {
		*key = newKey()
	}
	hdr.Set("Idempotency-Key", *key)
	res, err := submitApply(ctx, c, hdr, raw)
	if err != nil {
		return apiExit(err, stderr)
	}
	if *output == "text" {
		change := "no changes"
		if res.Changed {
			change = fmt.Sprintf("revision %d recorded", res.Revision)
		}
		fmt.Fprintf(stdout, "box %s: %s; operation %s %s\n", res.Box, change, res.OperationID, res.Phase)
	}
	if !*wait {
		if *output == "json" {
			printJSON(stdout, res.Result)
		}
		return deploy.ExitSucceeded
	}
	return waitFor(ctx, c, res.Result, *timeout, *output, stdout, stderr)
}

func submitApply(ctx context.Context, c *client.Client, hdr http.Header, raw []byte) (applyResponse, error) {
	var res applyResponse
	// Keep the request's idempotency key across retries after a network failure.
	for attempt := 1; ; attempt++ {
		err := c.Do(ctx, http.MethodPost, "/api/v1/apply", hdr, bytes.NewReader(raw), &res)
		if err == nil || !errors.As(err, new(*client.TransportError)) || attempt == 3 {
			return res, err
		}
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(time.Duration(attempt) * time.Second):
		}
	}
}

// waitFor polls an operation until it finishes or timeout elapses and returns
// the deploy exit code. The timeout never cancels the operation.
func waitFor(ctx context.Context, c *client.Client, last deploy.Result, timeout time.Duration, output string, stdout, stderr io.Writer) int {
	deadline := time.Now().Add(timeout)
	seen := last.Phase
	for {
		switch last.Phase {
		case "Succeeded", "Failed", "Aborted":
			return finish(last, output, stdout)
		}
		if !time.Now().Before(deadline) {
			if output == "json" {
				printJSON(stdout, last)
			}
			fmt.Fprintf(stderr, "timed out after %s; operation %s is still %s and keeps running.\nContinue with: kt operation wait %s\n",
				timeout, last.OperationID, last.Phase, last.OperationID)
			return deploy.ExitTimeout
		}
		time.Sleep(min(pollInterval, time.Until(deadline)))
		var next deploy.Result
		err := c.JSON(ctx, "GET", "/api/v1/operations/"+last.OperationID+"/result", nil, &next)
		var ae *client.APIError
		switch {
		case err == nil:
			last = next
		case errors.As(err, &ae) && ae.Unauthorized():
			return apiExit(err, stderr)
		default:
			// Transient: keep the last known state and try again.
			fmt.Fprintf(stderr, "poll %s: %v (retrying)\n", last.OperationID, err)
		}
		if output == "text" && last.Phase != seen {
			fmt.Fprintf(stdout, "operation %s: %s\n", last.OperationID, last.Phase)
			seen = last.Phase
		}
	}
}

func finish(r deploy.Result, output string, stdout io.Writer) int {
	if output == "json" {
		printJSON(stdout, r)
	} else {
		fmt.Fprintf(stdout, "operation %s %s", r.OperationID, r.Phase)
		if r.Reason != "" {
			fmt.Fprintf(stdout, ": %s", r.Reason)
		}
		fmt.Fprintln(stdout)
		for _, m := range r.Members {
			fmt.Fprintf(stdout, "  %s/%s %s %s\n", m.Kind, m.Name, m.Phase, m.Reason)
		}
	}
	if r.Phase == "Succeeded" {
		return deploy.ExitSucceeded
	}
	return deploy.ExitFailed
}

func printJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func runOperation(args []string, stdout, stderr io.Writer) int {
	usage := "Usage: kt operation <get|wait|abort> ID"
	if len(args) < 2 || strings.HasPrefix(args[1], "-") {
		fmt.Fprintln(stderr, usage)
		return deploy.ExitInvalid
	}
	sub, id := args[0], args[1]
	fs := flag.NewFlagSet("kt operation "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	timeout := fs.Duration("timeout", 15*time.Minute, "wait: stop waiting after this long")
	output := fs.String("output", "text", "text or json")
	reason := fs.String("reason", "", "abort: reason recorded on the operation")
	o := connFlags(fs)
	if err := fs.Parse(args[2:]); err != nil {
		return deploy.ExitInvalid
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	ctx := context.Background()
	switch sub {
	case "get":
		var op map[string]any
		if err := c.JSON(ctx, "GET", "/api/v1/operations/"+id, nil, &op); err != nil {
			return apiExit(err, stderr)
		}
		printJSON(stdout, op)
		return 0
	case "wait":
		var r deploy.Result
		if err := c.JSON(ctx, "GET", "/api/v1/operations/"+id+"/result", nil, &r); err != nil {
			return apiExit(err, stderr)
		}
		return waitFor(ctx, c, r, *timeout, *output, stdout, stderr)
	case "abort":
		var op struct{ ID, Phase, Reason string }
		if err := c.JSON(ctx, "POST", "/api/v1/operations/"+id+"/abort", map[string]string{"reason": *reason}, &op); err != nil {
			return apiExit(err, stderr)
		}
		fmt.Fprintf(stdout, "operation %s %s\n", op.ID, op.Phase)
		return 0
	}
	fmt.Fprintln(stderr, usage)
	return deploy.ExitInvalid
}

func runGetNodes(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt get nodes", flag.ContinueOnError)
	fs.SetOutput(stderr)
	output := outputFlag(fs, "text")
	o := connFlags(fs)
	name, err := parseWithName(fs, args)
	if err != nil {
		if err != flag.ErrHelp {
			fmt.Fprintln(stderr, "kt get nodes:", err)
		}
		return deploy.ExitInvalid
	}
	if !checkOutput(*output, stderr) {
		return deploy.ExitInvalid
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := c.JSON(context.Background(), "GET", "/api/v1/nodes", nil, &list); err != nil {
		return apiExit(err, stderr)
	}
	if name != "" {
		kept := list.Items[:0]
		for _, n := range list.Items {
			if n["name"] == name {
				kept = append(kept, n)
			}
		}
		if list.Items = kept; len(kept) == 0 {
			fmt.Fprintf(stderr, "node %s not found\n", name)
			return deploy.ExitFailed
		}
	}
	if structured(*output) {
		printData(stdout, *output, list.Items)
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATUS\tVERSION\tARCH\tLAST HEARTBEAT")
	now := time.Now()
	for _, n := range list.Items {
		status, hb := nodeStatus(n, now)
		fmt.Fprintf(tw, "%v\t%s\t%v\t%v\t%s\n", n["name"], status, n["agentVersion"], n["arch"], hb)
	}
	_ = tw.Flush()
	return 0
}

func runGetBoxes(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt get boxes", flag.ContinueOnError)
	fs.SetOutput(stderr)
	output := outputFlag(fs, "text")
	o := connFlags(fs)
	name, err := parseWithName(fs, args)
	if err != nil {
		if err != flag.ErrHelp {
			fmt.Fprintln(stderr, "kt get boxes:", err)
		}
		return deploy.ExitInvalid
	}
	if !checkOutput(*output, stderr) {
		return deploy.ExitInvalid
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	type boxItem struct {
		Name                  string    `json:"name"`
		Revision              int64     `json:"revision"`
		LastSucceededRevision int64     `json:"lastSucceededRevision"`
		LastOperationPhase    string    `json:"lastOperationPhase"`
		Instances             int       `json:"instances"`
		Ready                 int       `json:"ready"`
		UpdatedAt             time.Time `json:"updatedAt"`
	}
	var raw struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := c.JSON(context.Background(), "GET", "/api/v1/boxes", nil, &raw); err != nil {
		return apiExit(err, stderr)
	}
	items, rawItems := []boxItem{}, []json.RawMessage{}
	for _, r := range raw.Items {
		var b boxItem
		if err := json.Unmarshal(r, &b); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if name == "" || b.Name == name {
			items, rawItems = append(items, b), append(rawItems, r)
		}
	}
	if name != "" && len(items) == 0 {
		fmt.Fprintf(stderr, "box %s not found\n", name)
		return deploy.ExitFailed
	}
	if structured(*output) {
		printData(stdout, *output, rawItems)
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tREVISION\tLAST GOOD\tLAST OPERATION\tREADY\tUPDATED")
	now := time.Now()
	for _, b := range items {
		good, phase := "-", b.LastOperationPhase
		if b.LastSucceededRevision > 0 {
			good = strconv.FormatInt(b.LastSucceededRevision, 10)
		}
		if phase == "" {
			phase = "-"
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%d/%d\t%s ago\n", b.Name, b.Revision, good, phase, b.Ready, b.Instances,
			now.Sub(b.UpdatedAt).Truncate(time.Second))
	}
	_ = tw.Flush()
	if len(items) == 0 {
		fmt.Fprintln(stderr, "no boxes (apply one with: kt apply -f FILE)")
	}
	return 0
}

func runContext(args []string, stdout, stderr io.Writer) int {
	usage := "Usage: kt context add NAME --server URL --credentials DIR [--use] | context use NAME | context remove NAME | context list"
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	fs := flag.NewFlagSet("kt context", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", client.DefaultConfigPath(), "config file")
	server := fs.String("server", "", "API URL (https://)")
	creds := fs.String("credentials", "", "directory with ca.crt, client.crt, client.key (from `kt master user create --out`)")
	use := fs.Bool("use", false, "make it the current context")
	rest := args[1:]
	var name string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		name, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	cfg, err := client.LoadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	switch args[0] {
	case "add":
		if name == "" || *server == "" || *creds == "" {
			fmt.Fprintln(stderr, usage)
			return 2
		}
		dir, err := filepath.Abs(*creds)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		for _, f := range []string{"ca.crt", "client.crt", "client.key"} {
			if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
		}
		if _, err := client.New(client.Options{Server: *server, CAFile: filepath.Join(dir, "ca.crt"),
			CertFile: filepath.Join(dir, "client.crt"), KeyFile: filepath.Join(dir, "client.key")}); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		cfg.Contexts[name] = client.Context{Server: *server, Credentials: dir}
		if *use || cfg.Current == "" {
			cfg.Current = name
		}
	case "use":
		if _, ok := cfg.Contexts[name]; !ok {
			fmt.Fprintf(stderr, "context %q not found\n", name)
			return 1
		}
		cfg.Current = name
	case "remove", "rm":
		if _, ok := cfg.Contexts[name]; !ok {
			fmt.Fprintf(stderr, "context %q not found\n", name)
			return 1
		}
		// Only the entry goes: the credentials directory is left in place.
		delete(cfg.Contexts, name)
		if cfg.Current == name {
			cfg.Current = ""
			fmt.Fprintf(stdout, "removed the current context %q; choose another with: kt context use NAME\n", name)
		}
	case "list":
		for _, n := range cfg.Names() {
			mark := " "
			if n == cfg.Current {
				mark = "*"
			}
			fmt.Fprintf(stdout, "%s %s\t%s\n", mark, n, cfg.Contexts[n].Server)
		}
		return 0
	default:
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if err := cfg.Save(*cfgPath); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "context %q saved (current: %s)\n", name, cfg.Current)
	return 0
}

func runRollback(args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 || !isBox(args[0]) || strings.HasPrefix(args[1], "-") {
		fmt.Fprintln(stderr, "Usage: kt rollback box NAME [--to-revision N] [--wait [--timeout 15m]] [--output text|json]")
		return deploy.ExitInvalid
	}
	name := args[1]
	fs := flag.NewFlagSet("kt rollback box", flag.ContinueOnError)
	fs.SetOutput(stderr)
	to := fs.Int64("to-revision", 0, "revision to return to (default: the last successful one)")
	wait := fs.Bool("wait", false, "wait until the operation finishes")
	timeout := fs.Duration("timeout", 15*time.Minute, "with --wait: stop waiting after this long")
	output := fs.String("output", "text", "text or json")
	o := connFlags(fs)
	if err := fs.Parse(args[2:]); err != nil {
		return deploy.ExitInvalid
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	ctx := context.Background()
	raw, _ := json.Marshal(map[string]int64{"toRevision": *to})
	hdr := http.Header{"Content-Type": {"application/json"}, "Idempotency-Key": {newKey()}}
	var res applyResponse
	if err := c.Do(ctx, "POST", "/api/v1/boxes/"+name+"/rollback", hdr, bytes.NewReader(raw), &res); err != nil {
		return apiExit(err, stderr)
	}
	if *output == "text" {
		fmt.Fprintf(stdout, "box %s: rolling back as revision %d; operation %s %s\n", res.Box, res.Revision, res.OperationID, res.Phase)
	}
	if !*wait {
		if *output == "json" {
			printJSON(stdout, res.Result)
		}
		return deploy.ExitSucceeded
	}
	return waitFor(ctx, c, res.Result, *timeout, *output, stdout, stderr)
}

func runDelete(args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 || !isBox(args[0]) || strings.HasPrefix(args[1], "-") {
		fmt.Fprintln(stderr, "Usage: kt delete box NAME [--wait [--timeout 15m]] [--output text|json]")
		return deploy.ExitInvalid
	}
	name := args[1]
	fs := flag.NewFlagSet("kt delete box", flag.ContinueOnError)
	fs.SetOutput(stderr)
	wait := fs.Bool("wait", false, "wait until the instances are stopped and the delete finishes")
	timeout := fs.Duration("timeout", 15*time.Minute, "with --wait: stop waiting after this long")
	output := fs.String("output", "text", "text or json")
	o := connFlags(fs)
	if err := fs.Parse(args[2:]); err != nil {
		return deploy.ExitInvalid
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	ctx := context.Background()
	hdr := http.Header{"Idempotency-Key": {newKey()}}
	var res applyResponse
	if err := c.Do(ctx, "DELETE", "/api/v1/boxes/"+url.PathEscape(name), hdr, nil, &res); err != nil {
		return apiExit(err, stderr)
	}
	if *output == "text" {
		fmt.Fprintf(stdout, "box %s: deleting (volumes are kept); operation %s %s\n", name, res.OperationID, res.Phase)
	}
	if !*wait {
		if *output == "json" {
			printJSON(stdout, res.Result)
		}
		return deploy.ExitSucceeded
	}
	return waitFor(ctx, c, res.Result, *timeout, *output, stdout, stderr)
}

type boxDescription struct {
	Name                  string `json:"name"`
	Revision              int64  `json:"revision"`
	LastSucceededRevision int64  `json:"lastSucceededRevision"`
	LastOperation         string `json:"lastOperation"`
	LastOperationPhase    string `json:"lastOperationPhase"`
	LastOperationReason   string `json:"lastOperationReason"`
	Members               []struct {
		Kind, Name, Phase, Reason string
	} `json:"members"`
	Instances []struct {
		ID       string `json:"id"`
		Workload string `json:"workload"`
		Revision int64  `json:"revision"`
		Node     string `json:"node"`
		Phase    string `json:"phase"`
		Ready    bool   `json:"ready"`
		Stopping bool   `json:"stopping"`
		Reason   string `json:"reason"`
		IP       string `json:"ip"`
	} `json:"instances"`
	Events []struct {
		Time      time.Time `json:"time"`
		Operation string    `json:"operation"`
		Message   string    `json:"message"`
	} `json:"events"`
}

func printDescribe(w io.Writer, raw []byte, now time.Time) {
	var st boxDescription
	_ = json.Unmarshal(raw, &st)
	last := "none"
	if st.LastSucceededRevision > 0 {
		last = strconv.FormatInt(st.LastSucceededRevision, 10)
	}
	fmt.Fprintf(w, "Box:              %s\nDesired revision: %d\nLast successful:  %s\nLast operation:   %s %s\n",
		st.Name, st.Revision, last, st.LastOperation, st.LastOperationPhase)
	if st.LastOperationReason != "" {
		fmt.Fprintf(w, "Reason:           %s\n", st.LastOperationReason)
	}
	dash := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	if len(st.Members) > 0 {
		fmt.Fprintln(w, "\nMembers:")
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "  KIND\tNAME\tPHASE\tREASON")
		for _, m := range st.Members {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", m.Kind, m.Name, m.Phase, dash(m.Reason))
		}
		_ = tw.Flush()
	}
	fmt.Fprintln(w, "\nInstances:")
	if len(st.Instances) == 0 {
		fmt.Fprintln(w, "  none")
	} else {
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "  ID\tWORKLOAD\tREVISION\tNODE\tIP\tPHASE\tREADY\tREASON")
		for _, i := range st.Instances {
			phase := i.Phase
			if i.Stopping {
				phase += " (stopping)"
			}
			fmt.Fprintf(tw, "  %s\t%s\t%d\t%s\t%s\t%s\t%t\t%s\n", i.ID, i.Workload, i.Revision, i.Node, dash(i.IP), phase, i.Ready, dash(i.Reason))
		}
		_ = tw.Flush()
	}
	fmt.Fprintln(w, "\nEvents:")
	if len(st.Events) == 0 {
		fmt.Fprintln(w, "  none")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "  AGE\tOPERATION\tMESSAGE")
	for _, e := range st.Events {
		id := e.Operation
		if len(id) > 8 {
			id = id[:8]
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\n", shortDuration(now.Sub(e.Time)), id, e.Message)
	}
	_ = tw.Flush()
}

// nodeStatus is the STATUS and LAST HEARTBEAT of `get nodes`. A node is
// Ready only if it reported within cluster.DefaultHeartbeatGrace (the
// scheduler uses the same rule); flags such as fenced or cordoned follow.
func nodeStatus(n map[string]any, now time.Time) (status, heartbeat string) {
	var flags []string
	hb, _ := n["lastHeartbeat"].(string)
	t, err := time.Parse(time.RFC3339Nano, hb)
	switch {
	case err != nil || t.IsZero():
		heartbeat = "never"
		flags = append(flags, "NotReady")
	default:
		heartbeat = now.Sub(t).Round(time.Second).String() + " ago"
		if now.Sub(t) > cluster.DefaultHeartbeatGrace {
			flags = append(flags, "NotReady")
		}
	}
	for _, f := range []string{"fenced", "draining", "cordoned", "diskPressure"} {
		if v, _ := n[f].(bool); v {
			flags = append(flags, f)
		}
	}
	if len(flags) == 0 {
		return "Ready", heartbeat
	}
	return strings.Join(flags, ","), heartbeat
}
