package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/logrelay"
)

// kt exec: the master hands the command to the worker that runs the
// instance, through the same relay as kt logs (workers only connect out),
// and returns how it ended. No terminal and no stdin: a command runs to
// completion, bounded in time and output.
const (
	execDefaultTimeout = 30 * time.Second
	execMaxTimeout     = 10 * time.Minute
	// execAnswerSlack is how much longer than the command's timeout the
	// master waits for the worker: its next poll, the stop, and the reply.
	execAnswerSlack = 30 * time.Second
	execMaxArgs     = 256
	execMaxArgBytes = 64 << 10
)

// ExecRequest is the body of POST /api/v1/exec.
type ExecRequest struct {
	Instance string   `json:"instance"`
	Command  []string `json:"command"`
	// TimeoutSeconds bounds the command (default 30, at most 600).
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// ExecResponse is how the command ended on the worker.
type ExecResponse struct {
	Instance string `json:"instance"`
	Node     string `json:"node"`
	logrelay.ExecResult
}

func (s *Server) execRoutes(mux *http.ServeMux) {
	// Operators only: a deployer may change its Box's spec, not run
	// arbitrary commands inside instances.
	mux.HandleFunc("POST /api/v1/exec", s.requireID(s.exec, ca.RoleOperator))
}

func (s *Server) exec(w http.ResponseWriter, r *http.Request, id Identity) {
	var req ExecRequest
	if !decode(w, r, &req) {
		return
	}
	timeout := execDefaultTimeout
	if req.TimeoutSeconds != 0 {
		timeout = time.Duration(req.TimeoutSeconds) * time.Second
		if req.TimeoutSeconds < 1 || timeout > execMaxTimeout {
			writeErr(w, http.StatusBadRequest, CodeInvalid, fmt.Sprintf("timeoutSeconds must be 1–%d", int(execMaxTimeout/time.Second)))
			return
		}
	}
	node, ok := s.execTarget(w, req)
	if !ok {
		return
	}

	s.audit(id, fmt.Sprintf("exec in %s on %s: %s", req.Instance, node, auditCommand(req.Command)))
	// The server's write timeout is sized for quick calls; this one may wait
	// for the whole command.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout + execAnswerSlack + 10*time.Second))
	ctx, cancel := context.WithTimeout(r.Context(), timeout+execAnswerSlack)
	defer cancel()
	rep, err := s.logs.Ask(ctx, node, logrelay.Request{Instances: []string{req.Instance},
		Exec: &logrelay.ExecRequest{Instance: req.Instance, Command: req.Command, TimeoutSeconds: int(timeout / time.Second)}})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			writeErr(w, http.StatusGatewayTimeout, CodeInternal, fmt.Sprintf("worker %s did not answer within %s", node, timeout+execAnswerSlack))
			return
		}
		writeErr(w, http.StatusServiceUnavailable, CodeInternal, err.Error())
		return
	}
	if rep.Exec == nil {
		writeErr(w, http.StatusNotImplemented, CodeIncompatible, fmt.Sprintf("worker %s does not support exec (its agent is older than the master)", node))
		return
	}
	if rep.Exec.Error != "" {
		writeErr(w, http.StatusConflict, CodeConflict, rep.Exec.Error)
		return
	}
	writeJSON(w, http.StatusOK, ExecResponse{Instance: req.Instance, Node: node, ExecResult: *rep.Exec})
}

// execTarget checks a command for an instance and finds the worker that
// runs it, answering the caller itself when it cannot (ok false).
func (s *Server) execTarget(w http.ResponseWriter, req ExecRequest) (node string, ok bool) {
	if req.Instance == "" {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "instance is required")
		return "", false
	}
	if len(req.Command) == 0 || req.Command[0] == "" {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "command is required")
		return "", false
	}
	size := 0
	for _, a := range req.Command {
		size += len(a)
		if strings.ContainsRune(a, 0) {
			writeErr(w, http.StatusBadRequest, CodeInvalid, "command arguments must not contain NUL bytes")
			return "", false
		}
	}
	if len(req.Command) > execMaxArgs || size > execMaxArgBytes {
		writeErr(w, http.StatusBadRequest, CodeInvalid, fmt.Sprintf("command is limited to %d arguments and %d bytes", execMaxArgs, execMaxArgBytes))
		return "", false
	}
	all, err := s.M.ListInstances()
	if err != nil {
		fromError(w, err)
		return "", false
	}
	for _, in := range all {
		if in.ID == req.Instance {
			node = in.Node
			break
		}
	}
	if node == "" {
		writeErr(w, http.StatusNotFound, CodeNotFound, fmt.Sprintf("instance %s not found (kt get instances lists IDs)", req.Instance))
		return "", false
	}
	nodes, err := s.M.Nodes.List()
	if err != nil {
		fromError(w, err)
		return "", false
	}
	fresh := false
	for _, n := range nodes {
		if n.Name == node && s.now().Sub(n.LastHeartbeat) <= logStale {
			fresh = true
		}
	}
	if !fresh {
		writeErr(w, http.StatusServiceUnavailable, CodeInternal, fmt.Sprintf("worker %s is not reporting to the master; cannot exec in %s now", node, req.Instance))
		return "", false
	}
	return node, true
}

// auditCommand quotes a command for the audit log, cut to a readable size.
func auditCommand(cmd []string) string {
	var b strings.Builder
	for i, a := range cmd {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%q", a)
		if b.Len() > 300 {
			return b.String()[:300] + "…"
		}
	}
	return b.String()
}
