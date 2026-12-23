package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/execstream"
	"github.com/savana-id/kontiner/internal/logrelay"
)

// Interactive kt exec (-i/-t). The CLI opens POST /api/v1/exec/session and
// keeps both directions of that one request open: its body carries the
// client's frames (start, stdin, resize), the response the command's
// output. The master announces the session to the worker through the log
// relay; the worker attaches with POST /api/v1/nodes/{name}/exec-sessions/{id},
// whose body carries the output and whose response carries the input. The
// master passes frames between the two, checking their direction, and
// never runs anything itself.
const (
	// sessionAttachWait is how long the CLI waits for the worker to attach:
	// its next poll for requests.
	sessionAttachWait = 30 * time.Second
	// sessionIdle ends a session with no input or output for this long.
	sessionIdle = 30 * time.Minute
	// sessionMax bounds the sessions open at once on this master.
	sessionMax = 64
	// sessionStartRead bounds reading the client's start frame.
	sessionStartRead = 10 * time.Second
)

// SessionContentType is the media type of both session streams.
const SessionContentType = "application/x-kontiner-exec"

type sessions struct {
	mu sync.Mutex
	m  map[string]*session
}

type session struct {
	node     string
	instance string
	attached bool
	attach   chan *attachment // the worker's side, once it attaches
}

// attachment is the worker's side of a session: what it sends, a writer
// to it, and a channel that ends its request when the session is over.
type attachment struct {
	in   io.Reader
	out  *execstream.Writer
	done chan struct{}
	// reading counts the one user of in; the worker's handler waits for
	// it before returning (net/http forbids reading a request body after
	// its handler returned).
	reading sync.WaitGroup
}

func (ss *sessions) add(node, instance string) (string, *session, bool) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.m == nil {
		ss.m = map[string]*session{}
	}
	if len(ss.m) >= sessionMax {
		return "", nil, false
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	s := &session{node: node, instance: instance, attach: make(chan *attachment, 1)}
	ss.m[id] = s
	return id, s, true
}

// remove ends the session's registration. An attachment that arrived
// after the client stopped waiting is released.
func (ss *sessions) remove(id string) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	s, ok := ss.m[id]
	if !ok {
		return
	}
	delete(ss.m, id)
	select {
	case a := <-s.attach:
		a.out.Detach()
		a.reading.Done()
		close(a.done)
	default:
	}
}

// claim hands node's side to the session, once. It holds the lock while
// doing so, so remove either sees the attachment or claim sees no session.
func (ss *sessions) claim(id, node string, a *attachment) bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	s, ok := ss.m[id]
	if !ok || s.node != node || s.attached {
		return false
	}
	s.attached = true
	s.attach <- a // buffered for exactly this one
	return true
}

func (s *Server) sessionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/port-forward", s.requireID(func(w http.ResponseWriter, r *http.Request, _ Identity) {
		q := r.URL.Query()
		port, _ := strconv.Atoi(q.Get("port"))
		targets, err := s.M.ForwardTargets(q.Get("kind"), q.Get("name"), q.Get("box"), port)
		if err != nil {
			writeErr(w, http.StatusBadRequest, CodeInvalid, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, targets)
	}, ca.RoleOperator))
	mux.HandleFunc("POST /api/v1/exec/session", s.requireID(s.execSession, ca.RoleOperator))
	mux.HandleFunc("POST /api/v1/nodes/{name}/exec-sessions/{id}", s.requireID(s.attachSession, ca.RoleWorker))
}

// streaming lets a handler read its request and write its response at the
// same time, for as long as the session lasts (the server's read and write
// timeouts are sized for quick calls).
func streaming(w http.ResponseWriter) *http.ResponseController {
	rc := http.NewResponseController(w)
	_ = rc.EnableFullDuplex()
	// The handler can return before the request body has ended. On a reused
	// connection the server would read the rest as the next request.
	w.Header().Set("Connection", "close")
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	return rc
}

func (s *Server) execSession(w http.ResponseWriter, r *http.Request, id Identity) {
	rc := streaming(w)
	_ = rc.SetReadDeadline(time.Now().Add(sessionStartRead))
	typ, p, err := execstream.Read(r.Body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "exec session: no start frame: "+err.Error())
		return
	}
	_ = rc.SetReadDeadline(time.Time{})
	start, err := execstream.DecodeStart(typ, p)
	if err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalid, err.Error())
		return
	}
	var node string
	var ok bool
	if start.ForwardPort != 0 {
		if start.ForwardPort < 1 || start.ForwardPort > 65535 || len(start.Command) != 0 || start.TTY || !start.Stdin {
			writeErr(w, http.StatusBadRequest, CodeInvalid, "invalid port-forward session")
			return
		}
		node, ok = s.sessionNode(w, start.Instance)
	} else {
		node, ok = s.execTarget(w, ExecRequest{Instance: start.Instance, Command: start.Command})
	}
	if !ok {
		return
	}
	sid, sess, ok := s.sessions.add(node, start.Instance)
	if !ok {
		writeErr(w, http.StatusServiceUnavailable, CodeInternal, fmt.Sprintf("too many exec sessions open (%d); try again later", sessionMax))
		return
	}
	defer s.sessions.remove(sid)
	mode := "stdin"
	switch {
	case start.ForwardPort != 0:
		mode = fmt.Sprintf("port-forward TCP %d", start.ForwardPort)
	case start.TTY:
		mode = "tty"
	case !start.Stdin:
		mode = "no stdin"
	}
	s.audit(id, fmt.Sprintf("exec session %.8s in %s on %s (%s): %s", sid, start.Instance, node, mode, auditCommand(start.Command)))
	began := s.now()

	// Announce the session. A worker that knows sessions takes the request
	// and attaches; an older one answers it with logs.
	askCtx, stopAsk := context.WithCancel(r.Context())
	defer stopAsk()
	answered := make(chan error, 1)
	go func() {
		_, err := s.logs.Ask(askCtx, node, logrelay.Request{Instances: []string{start.Instance},
			Session: &logrelay.SessionRequest{ID: sid}})
		answered <- err
	}()
	var att *attachment
	select {
	case att = <-sess.attach:
	case err := <-answered:
		if err == nil {
			writeErr(w, http.StatusNotImplemented, CodeIncompatible, fmt.Sprintf("worker %s does not support interactive exec (its agent is older than the master)", node))
			return
		}
		return // the client left
	case <-time.After(sessionAttachWait):
		writeErr(w, http.StatusGatewayTimeout, CodeInternal, fmt.Sprintf("worker %s did not join the session within %s", node, sessionAttachWait))
		return
	case <-r.Context().Done():
		return
	}
	stopAsk()
	readerStarted := false
	defer func() {
		if !readerStarted {
			att.reading.Done()
		}
		att.out.Detach() // nothing more goes to the worker's response
		close(att.done)
	}()

	if err := att.out.JSON(execstream.Start, start); err != nil {
		writeErr(w, http.StatusBadGateway, CodeInternal, "exec session: worker: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", SessionContentType)
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	toClient := execstream.NewWriter(w, rc.Flush)

	activity := make(chan struct{}, 1)
	touch := func() {
		select {
		case activity <- struct{}{}:
		default:
		}
	}
	// Client to worker.
	clientGone, finished := make(chan struct{}), make(chan struct{})
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		defer close(clientGone)
		for {
			typ, p, err := execstream.Read(r.Body)
			if errors.Is(err, io.EOF) {
				_ = att.out.Frame(execstream.Close, nil)
				<-finished
				return
			}
			if err != nil || !execstream.ClientFrame(typ) {
				return
			}
			touch()
			if att.out.Frame(typ, p) != nil {
				return
			}
		}
	}()
	// Worker to client, in this goroutine: it owns the client's response.
	// Before returning, stop reading the client's body (net/http forbids
	// reading it after the handler returns).
	defer func() {
		close(finished)
		_ = rc.SetReadDeadline(time.Now())
		<-clientDone
	}()
	frames := make(chan workerFrame)
	readerStarted = true
	go func() {
		defer att.reading.Done()
		defer close(frames)
		for {
			typ, p, err := execstream.Read(att.in)
			if err != nil {
				return
			}
			select {
			case frames <- workerFrame{typ, p}:
			case <-r.Context().Done():
				return
			}
			if typ == execstream.Exit {
				return
			}
		}
	}()
	idle := time.NewTimer(sessionIdle)
	defer idle.Stop()
	result := "the worker left"
	for done := false; !done; {
		select {
		case f, ok := <-frames:
			switch {
			case !ok:
				_ = toClient.JSON(execstream.Exit, execstream.Result{ExitCode: 255, Error: "exec session: the worker ended the session without an exit status"})
				done = true
			case !execstream.WorkerFrame(f.typ):
				result = fmt.Sprintf("the worker sent frame type %d", f.typ)
				_ = toClient.JSON(execstream.Exit, execstream.Result{ExitCode: 255, Error: "exec session: " + result})
				done = true
			default:
				touch()
				if toClient.Frame(f.typ, f.p) != nil {
					result, done = "the client left", true
				} else if f.typ == execstream.Exit {
					result, done = "exit "+exitOf(f.p), true
				}
			}
		case <-activity:
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(sessionIdle)
		case <-idle.C:
			result = "idle for " + sessionIdle.String()
			_ = toClient.JSON(execstream.Exit, execstream.Result{ExitCode: 255, Error: "exec session: ended after " + result})
			done = true
		case <-clientGone:
			result, done = "the client left", true
		case <-r.Context().Done():
			result, done = "the client left", true
		}
	}
	s.audit(id, fmt.Sprintf("exec session %.8s in %s ended after %s: %s", sid, start.Instance, s.now().Sub(began).Round(time.Second), result))
}

type workerFrame struct {
	typ byte
	p   []byte
}

func exitOf(p []byte) string {
	var res execstream.Result
	if json.Unmarshal(p, &res) != nil {
		return "unknown"
	}
	if res.Error != "" {
		return fmt.Sprintf("%d (%s)", res.ExitCode, res.Error)
	}
	return fmt.Sprint(res.ExitCode)
}

// attachSession is the worker's side of a session: it streams the
// command's output in and the client's input out until the session ends.
func (s *Server) attachSession(w http.ResponseWriter, r *http.Request, id Identity) {
	if r.PathValue("name") != id.Name {
		writeErr(w, http.StatusForbidden, CodeForbidden, "a worker may only act on its own node")
		return
	}
	rc := streaming(w)
	att := &attachment{in: r.Body, out: execstream.NewWriter(w, rc.Flush), done: make(chan struct{})}
	att.reading.Add(1)
	// Nothing is written before the claim: a refused worker gets an error.
	att.out.Hold()
	if !s.sessions.claim(r.PathValue("id"), id.Name, att) {
		att.out.Release()
		writeErr(w, http.StatusNotFound, CodeNotFound, "no such exec session is waiting for this node (it ended)")
		return
	}
	w.Header().Set("Content-Type", SessionContentType)
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	att.out.Release()
	select {
	case <-att.done:
	case <-r.Context().Done():
		// The worker left; the client's side sees its output end.
	}
	att.out.Detach()
	// Unblock and wait for the session's reader of this body.
	_ = rc.SetReadDeadline(time.Now())
	att.reading.Wait()
}
