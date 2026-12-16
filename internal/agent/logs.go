package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/execstream"
	"github.com/savana-id/kontiner/internal/logbuf"
	"github.com/savana-id/kontiner/internal/logrelay"
)

// LogAPI is the part of the master API the log server uses.
type LogAPI interface {
	// LogRequests long-polls for log requests addressed to this node.
	LogRequests(ctx context.Context) ([]logrelay.Request, error)
	LogReply(ctx context.Context, r logrelay.Reply) error
}

// maxReplyBytes keeps a reply well inside the master's request size limit;
// older lines are dropped first.
const maxReplyBytes = 768 << 10

// LogServer answers the master's log requests (kt logs) from the retained
// instance logs under Dir (<data-dir>/instances/<id>/logs). It only reads.
type LogServer struct {
	API LogAPI
	Dir string
	Log io.Writer
	Now func() time.Time
	// Exec runs kt exec requests, which come through the same relay. Nil:
	// exec requests are answered with an error.
	Exec func(context.Context, logrelay.ExecRequest) logrelay.ExecResult
	// Session runs interactive kt exec sessions (-i/-t); it needs an API
	// that is also a SessionAPI. Nil: sessions end with an error.
	Session func(context.Context, execstream.Session, SessionIO) execstream.Result
}

// Run serves requests until ctx ends. A master without the log routes
// (older than this agent) is retried slowly.
func (l *LogServer) Run(ctx context.Context) {
	delay := time.Second
	reported := ""
	for ctx.Err() == nil {
		reqs, err := l.API.LogRequests(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if msg := err.Error(); msg != reported && l.Log != nil {
				fmt.Fprintln(l.Log, "worker: log requests:", msg)
				reported = msg
			}
			var ae *APIError
			if errors.As(err, &ae) && ae.Status == 404 {
				delay = time.Minute
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			delay = min(2*delay, time.Minute)
			continue
		}
		delay, reported = time.Second, ""
		for _, req := range reqs {
			if req.Session != nil {
				go l.runSession(ctx, req)
				continue
			}
			if req.Exec != nil {
				// A command may run for minutes: answer it on its own so
				// log requests are not held up behind it.
				go l.answerExec(ctx, req)
				continue
			}
			if err := l.API.LogReply(ctx, l.Answer(req)); err != nil && l.Log != nil && ctx.Err() == nil {
				fmt.Fprintln(l.Log, "worker: log reply:", err)
			}
		}
	}
}

func (l *LogServer) answerExec(ctx context.Context, req logrelay.Request) {
	res := logrelay.ExecResult{Error: "this worker does not run commands (kt exec)"}
	if l.Exec != nil {
		if l.Log != nil {
			fmt.Fprintf(l.Log, "worker: exec in %s: %q\n", req.Exec.Instance, req.Exec.Command)
		}
		res = l.Exec(ctx, *req.Exec)
	}
	if err := l.API.LogReply(ctx, logrelay.Reply{ID: req.ID, Exec: &res}); err != nil && l.Log != nil && ctx.Err() == nil {
		fmt.Fprintln(l.Log, "worker: exec reply:", err)
	}
}

// Answer reads the requested instances' newest lines.
func (l *LogServer) Answer(req logrelay.Request) logrelay.Reply {
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	var cutoff time.Time
	if req.SinceSeconds > 0 {
		cutoff = now().Add(-time.Duration(req.SinceSeconds) * time.Second)
	}
	rep := logrelay.Reply{ID: req.ID}
	budget := maxReplyBytes
	if len(req.Instances) > 0 {
		budget /= len(req.Instances)
	}
	for _, id := range req.Instances {
		il := logrelay.InstanceLogs{Instance: id, Lines: []string{}}
		if !validInstanceID(id) {
			il.Error = "invalid instance ID"
			rep.Instances = append(rep.Instances, il)
			continue
		}
		lines, err := logbuf.ReadInstanceTail(filepath.Join(l.Dir, id, "logs"), max(req.Limit, 1))
		switch {
		case errors.Is(err, os.ErrNotExist):
			il.Error = "no logs on the worker yet (the instance has not started)"
		case err != nil && strings.HasPrefix(err.Error(), "no retained console logs"):
			// Started, but has written nothing yet.
		case err != nil:
			il.Error = err.Error()
		}
		if !cutoff.IsZero() {
			kept := lines[:0]
			for _, line := range lines {
				stamp, _, _ := strings.Cut(line, " ")
				if ts, err := time.Parse(time.RFC3339Nano, stamp); err != nil || !ts.Before(cutoff) {
					kept = append(kept, line)
				}
			}
			lines = kept
		}
		size, first := 0, len(lines)
		for first > 0 && size+len(lines[first-1])+1 <= budget {
			first--
			size += len(lines[first]) + 1
		}
		il.Truncated = first > 0
		if lines != nil {
			il.Lines = lines[first:]
		}
		rep.Instances = append(rep.Instances, il)
	}
	return rep
}

// validInstanceID accepts a single path element of the characters instance
// IDs use, so a request can never reach outside the instances directory.
func validInstanceID(id string) bool {
	if id == "" || len(id) > 253 || id[0] == '.' || id[0] == '-' {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}
