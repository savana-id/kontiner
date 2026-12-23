package cli

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/execstream"
	"github.com/savana-id/kontiner/internal/logrelay"
)

// sessionEnv starts the API, joins worker w1, and runs one instance on it.
func sessionEnv(t *testing.T) (*cliEnv, *agent.Master, string, string) {
	t.Helper()
	e := startAPI(t)
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	w, data := joinWorker(t, e, "w1")
	if code, _, stderr := run("apply", "-f", filepath.Join(e.dir, "web.yaml")); code != 0 {
		t.Fatal(stderr)
	}
	e.m.Reconcile(time.Now())
	ins, _ := e.m.ListInstances()
	if len(ins) != 1 {
		t.Fatalf("instances: %+v", ins)
	}
	return e, w, data, ins[0].ID
}

func withStdin(t *testing.T, r io.Reader) {
	t.Helper()
	old := execStdin
	execStdin = r
	t.Cleanup(func() { execStdin = old })
}

// logBuffer collects the standard logger's output.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestExecSession(t *testing.T) {
	// A session's connection must not be used again: the server would take
	// the rest of its body for a request and answer 400, which net/http logs.
	logs := &logBuffer{}
	log.SetOutput(logs)
	defer log.SetOutput(os.Stderr)
	_, w, data, id := sessionEnv(t)
	got := make(chan execstream.Session, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go (&agent.LogServer{API: w, Dir: filepath.Join(data, "instances"),
		Session: func(ctx context.Context, s execstream.Session, sio agent.SessionIO) execstream.Result {
			got <- s
			go func() {
				for range sio.Resize {
				}
			}()
			if sio.Stdin != nil {
				in, _ := io.ReadAll(sio.Stdin)
				io.WriteString(sio.Stdout, strings.ToUpper(string(in)))
			}
			io.WriteString(sio.Stderr, "warn\n")
			return execstream.Result{ExitCode: 7}
		}}).Run(ctx)

	// -i: stdin streams to the command, both outputs and the exit code back.
	withStdin(t, strings.NewReader("hello\nworld\n"))
	code, out, stderr := run("exec", "-i", id, "--", "cat")
	if code != 7 || out != "HELLO\nWORLD\n" || stderr != "warn\n" {
		t.Errorf("exec -i = %d %q %q", code, out, stderr)
	}
	next := func() execstream.Session {
		t.Helper()
		select {
		case s := <-got:
			return s
		case <-time.After(5 * time.Second):
			t.Fatalf("no session started: kt exec = %d %q", code, stderr)
			return execstream.Session{}
		}
	}
	s := next()
	if s.Instance != id || !s.Stdin || s.TTY || strings.Join(s.Command, " ") != "cat" {
		t.Errorf("start %+v", s)
	}

	// -it without a terminal: warns and runs without one.
	withStdin(t, strings.NewReader(""))
	code, _, stderr = run("exec", "-it", id, "--", "sh")
	if code != 7 || !strings.Contains(stderr, "not a terminal") {
		t.Errorf("exec -it = %d %q", code, stderr)
	}
	if s := next(); s.TTY || !s.Stdin {
		t.Errorf("start without a terminal: %+v", s)
	}

	// -t alone also streams; stdin is not sent.
	code, _, stderr = run("exec", "--tty", id, "--", "true")
	if s := next(); code != 7 || s.Stdin {
		t.Errorf("exec -t = %d, start %+v", code, s)
	}

	// Errors before the session starts.
	if code, _, stderr := run("exec", "-i", "nope-1", "--", "sh"); code == 0 || !strings.Contains(stderr, "instance nope-1 not found") {
		t.Errorf("unknown instance: %d %q", code, stderr)
	}
	time.Sleep(100 * time.Millisecond) // a wrong 400 comes just after a session
	if strings.Contains(logs.String(), "Unsolicited response") {
		t.Errorf("a session's connection was used again:\n%s", logs)
	}
}

// When the client goes away the worker's command is stopped.
func TestExecSessionClientLeaves(t *testing.T) {
	e, w, data, id := sessionEnv(t)
	started, stopped := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go (&agent.LogServer{API: w, Dir: filepath.Join(data, "instances"),
		Session: func(ctx context.Context, s execstream.Session, sio agent.SessionIO) execstream.Result {
			io.WriteString(sio.Stdout, "ready")
			close(started)
			<-ctx.Done()
			close(stopped)
			return execstream.Result{ExitCode: 129}
		}}).Run(ctx)

	o, _ := (&client.Options{Server: e.url, CAFile: filepath.Join(e.creds, "ca.crt"),
		CertFile: filepath.Join(e.creds, "client.crt"), KeyFile: filepath.Join(e.creds, "client.key")}).Resolve()
	c, err := client.New(o)
	if err != nil {
		t.Fatal(err)
	}
	pr, pw := io.Pipe()
	fw := execstream.NewWriter(pw, nil)
	go fw.JSON(execstream.Start, execstream.Session{Instance: id, Command: []string{"sh"}, Stdin: true})
	sctx, leave := context.WithCancel(context.Background())
	body, err := c.Stream(sctx, "/api/v1/exec/session", api.SessionContentType, pr, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if typ, p, err := execstream.Read(body); err != nil || typ != execstream.Stdout || string(p) != "ready" {
		t.Fatalf("first frame: %d %q %v", typ, p, err)
	}
	<-started
	leave()
	pw.Close()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the worker kept running the command after the client left")
	}
}

// A worker without a session runner, and one older than sessions.
func TestExecSessionUnsupported(t *testing.T) {
	_, w, data, id := sessionEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	go (&agent.LogServer{API: w, Dir: filepath.Join(data, "instances")}).Run(ctx)
	withStdin(t, strings.NewReader(""))
	if code, _, stderr := run("exec", "-i", id, "--", "sh"); code != 255 || !strings.Contains(stderr, "does not run interactive commands") {
		t.Errorf("no runner: %d %q", code, stderr)
	}
	cancel()
	time.Sleep(50 * time.Millisecond)

	// An older agent knows no sessions: it answers the request with logs.
	octx, ocancel := context.WithCancel(context.Background())
	defer ocancel()
	go func() {
		for octx.Err() == nil {
			reqs, err := w.LogRequests(octx)
			if err != nil {
				continue
			}
			for _, r := range reqs {
				w.LogReply(octx, logrelay.Reply{ID: r.ID, Instances: []logrelay.InstanceLogs{{Instance: id, Lines: []string{}}}})
			}
		}
	}()
	if code, _, stderr := run("exec", "-i", id, "--", "sh"); code == 0 || !strings.Contains(stderr, "older than the master") {
		t.Errorf("old worker: %d %q", code, stderr)
	}
}

// -it on a real terminal: the CLI puts it in raw mode and back, sends its
// size, and a shell on a terminal on the worker answers.
func TestExecSessionTerminal(t *testing.T) {
	ptm, pts, err := openTestPTY()
	if err != nil {
		t.Skip("no pseudo-terminals here:", err)
	}
	defer ptm.Close()
	defer pts.Close()
	if err := unix.IoctlSetWinsize(int(pts.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 33, Col: 111}); err != nil {
		t.Fatal(err)
	}
	before, _ := unix.IoctlGetTermios(int(pts.Fd()), unix.TCGETS)

	_, w, data, id := sessionEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go (&agent.LogServer{API: w, Dir: filepath.Join(data, "instances"),
		Session: func(ctx context.Context, s execstream.Session, sio agent.SessionIO) execstream.Result {
			return agent.RunSession(ctx, exec.CommandContext(ctx, "sh", "-c", `stty size; echo "TERM=$TERM"; read x; echo "got:$x"; exit 4`), s, sio)
		}}).Run(ctx)

	withStdin(t, pts)
	t.Setenv("TERM", "xterm-256color")
	go func() {
		time.Sleep(500 * time.Millisecond)
		io.WriteString(ptm, "hi\r") // raw mode: Enter is a carriage return
	}()
	go io.Copy(io.Discard, ptm)
	code, out, stderr := run("exec", "-it", id, "--", "sh")
	if code != 4 || !strings.Contains(out, "33 111") || !strings.Contains(out, "got:hi") || stderr != "" {
		t.Errorf("exec -it = %d %q %q", code, out, stderr)
	}
	after, _ := unix.IoctlGetTermios(int(pts.Fd()), unix.TCGETS)
	if before.Lflag != after.Lflag || after.Lflag&unix.ECHO == 0 {
		t.Errorf("terminal mode not restored: %#x -> %#x", before.Lflag, after.Lflag)
	}
}

func openTestPTY() (*os.File, *os.File, error) {
	ptm, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	if err := unix.IoctlSetPointerInt(int(ptm.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		ptm.Close()
		return nil, nil, err
	}
	n, err := unix.IoctlGetInt(int(ptm.Fd()), unix.TIOCGPTN)
	if err != nil {
		ptm.Close()
		return nil, nil, err
	}
	pts, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		ptm.Close()
		return nil, nil, err
	}
	return ptm, pts, nil
}
