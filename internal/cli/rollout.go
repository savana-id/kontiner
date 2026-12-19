package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/deploy"
)

func isInstance(s string) bool {
	k, ok := resolveKind(s)
	return ok && k.name == "instances"
}

const rolloutUsage = "Usage: kt rollout restart BOX WORKLOAD [--wait [--timeout 15m]] [--output text|json]"

// runRollout handles kt rollout restart: a rolling update of every instance
// of one workload, without changing anything else.
func runRollout(args []string, stdout, stderr io.Writer) int {
	if len(args) < 3 || args[0] != "restart" || strings.HasPrefix(args[1], "-") || strings.HasPrefix(args[2], "-") {
		fmt.Fprintln(stderr, rolloutUsage)
		return deploy.ExitInvalid
	}
	box, workload := args[1], args[2]
	fs := flag.NewFlagSet("kt rollout restart", flag.ContinueOnError)
	fs.SetOutput(stderr)
	wait := fs.Bool("wait", false, "wait until the rollout finishes")
	timeout := fs.Duration("timeout", 15*time.Minute, "with --wait: stop waiting after this long")
	output := fs.String("output", "text", "text or json")
	o := connFlags(fs)
	if err := fs.Parse(args[3:]); err != nil {
		return deploy.ExitInvalid
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	ctx := context.Background()
	hdr := http.Header{"Idempotency-Key": {newKey()}}
	var res applyResponse
	path := "/api/v1/boxes/" + url.PathEscape(box) + "/workloads/" + url.PathEscape(workload) + "/restart"
	if err := c.Do(ctx, "POST", path, hdr, nil, &res); err != nil {
		return apiExit(err, stderr)
	}
	if *output == "text" {
		fmt.Fprintf(stdout, "box %s: restarting workload %s as revision %d; operation %s %s\n", res.Box, workload, res.Revision, res.OperationID, res.Phase)
	}
	if !*wait {
		if *output == "json" {
			printJSON(stdout, res.Result)
		}
		return deploy.ExitSucceeded
	}
	return waitFor(ctx, c, res.Result, *timeout, *output, stdout, stderr)
}

// runDeleteInstance handles kt delete instance ID: the instance is replaced
// like in a rolling update.
func runDeleteInstance(args []string, stdout, stderr io.Writer) int {
	if len(args) < 1 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, "Usage: kt delete instance ID [--wait [--timeout 15m]] [--output text|json]")
		return deploy.ExitInvalid
	}
	id := args[0]
	fs := flag.NewFlagSet("kt delete instance", flag.ContinueOnError)
	fs.SetOutput(stderr)
	wait := fs.Bool("wait", false, "wait until the replacement is ready and the instance stopped")
	timeout := fs.Duration("timeout", 15*time.Minute, "with --wait: stop waiting after this long")
	output := fs.String("output", "text", "text or json")
	o := connFlags(fs)
	if err := fs.Parse(args[1:]); err != nil {
		return deploy.ExitInvalid
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	ctx := context.Background()
	hdr := http.Header{"Idempotency-Key": {newKey()}}
	var res applyResponse
	if err := c.Do(ctx, "DELETE", "/api/v1/instances/"+url.PathEscape(id), hdr, nil, &res); err != nil {
		return apiExit(err, stderr)
	}
	if res.OperationID == "" {
		// A CronJob run (stopped, or removed if finished), or another operation of the Box does
		// the replacement.
		if *output == "json" {
			printJSON(stdout, res.Result)
		} else {
			fmt.Fprintf(stdout, "instance %s: stopping (a finished CronJob run is removed); any replacement is placed by the operation in progress\n", id)
		}
		return deploy.ExitSucceeded
	}
	if *output == "text" {
		fmt.Fprintf(stdout, "instance %s: replacing (box %s, revision %d); operation %s %s\n", id, res.Box, res.Revision, res.OperationID, res.Phase)
	}
	if !*wait {
		if *output == "json" {
			printJSON(stdout, res.Result)
		}
		return deploy.ExitSucceeded
	}
	return waitFor(ctx, c, res.Result, *timeout, *output, stdout, stderr)
}
