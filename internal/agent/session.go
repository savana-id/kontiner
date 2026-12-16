package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/savana-id/kontiner/internal/execstream"
	"github.com/savana-id/kontiner/internal/logrelay"
)

// SessionAPI is the part of the master API an interactive kt exec session
// uses: the worker attaches to the session the master announced, sending
// the command's output as the request body and reading the client's input
// from the response.
type SessionAPI interface {
	AttachSession(ctx context.Context, id string, out io.Reader) (io.ReadCloser, error)
}

// SessionIO connects a running command to the client of a session.
type SessionIO struct {
	Stdin  io.Reader // nil: the client sends no input (no -i)
	Stdout io.Writer
	Stderr io.Writer
	Resize <-chan execstream.Size
}

// defaultSize is the terminal size when the client did not send one.
var defaultSize = execstream.Size{Cols: 80, Rows: 24}

// Session runs an interactive kt exec session in a container with
// `runc exec`, on a terminal when the client asked for one.
func (e RuncExec) Session(ctx context.Context, s execstream.Session, sio SessionIO) execstream.Result {
	if !instanceIDRE.MatchString(s.Instance) {
		return execstream.Result{ExitCode: 255, Error: fmt.Sprintf("invalid instance ID %q", s.Instance)}
	}
	if len(s.Command) == 0 {
		return execstream.Result{ExitCode: 255, Error: "no command"}
	}
	root := ""
	for _, r := range e.Roots {
		if _, err := os.Stat(filepath.Join(r, s.Instance, "state.json")); err == nil {
			root = r
			break
		}
	}
	if root == "" {
		return execstream.Result{ExitCode: 255, Error: fmt.Sprintf("instance %s has no running container on this worker", s.Instance)}
	}
	bin := e.Binary
	if bin == "" {
		bin = "runc"
	}
	args := []string{"--root", root, "exec"}
	if s.TTY {
		term := s.Term
		if !execstream.ValidTerm(term) {
			term = "xterm"
		}
		args = append(args, "--tty", "--env", "TERM="+term)
	}
	args = append(append(args, s.Instance), s.Command...)
	return RunSession(ctx, exec.CommandContext(ctx, bin, args...), s, sio)
}

// RunSession runs cmd, made with exec.CommandContext(ctx, ...), for a
// session and reports how it ended. With s.TTY
// the command gets a new pseudo-terminal as its controlling terminal (all
// output then comes on Stdout); otherwise stdin, stdout, and stderr are
// pipes. When ctx ends the command gets SIGHUP (terminal) or SIGTERM, then
// SIGKILL.
func RunSession(ctx context.Context, cmd *exec.Cmd, s execstream.Session, sio SessionIO) execstream.Result {
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = execStopGrace
	var err error
	if s.TTY {
		err = runOnTerminal(ctx, cmd, s.Size, sio)
	} else {
		err = runWithPipes(cmd, sio)
	}
	var ee *exec.ExitError
	switch {
	case err == nil:
		return execstream.Result{}
	case errors.As(err, &ee):
		code := ee.ExitCode()
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = 128 + int(ws.Signal())
		}
		if code < 0 {
			code = 255
		}
		return execstream.Result{ExitCode: code}
	case ctx.Err() != nil:
		return execstream.Result{ExitCode: 255, Error: "session ended: " + ctx.Err().Error()}
	default:
		return execstream.Result{ExitCode: 255, Error: err.Error()}
	}
}

func runWithPipes(cmd *exec.Cmd, sio SessionIO) error {
	cmd.Stdout, cmd.Stderr = sio.Stdout, sio.Stderr
	var in io.WriteCloser
	if sio.Stdin != nil {
		var err error
		if in, err = cmd.StdinPipe(); err != nil {
			return err
		}
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if in != nil {
		// Wait closes the pipe once the command exits, which ends this copy.
		go func() {
			_, _ = io.Copy(in, sio.Stdin)
			_ = in.Close()
		}()
	}
	go func() {
		for range sio.Resize { // no terminal to resize
		}
	}()
	return cmd.Wait()
}

func runOnTerminal(ctx context.Context, cmd *exec.Cmd, size execstream.Size, sio SessionIO) error {
	ptm, pts, err := openPTY()
	if err != nil {
		return fmt.Errorf("open a terminal: %w", err)
	}
	defer ptm.Close()
	if size.Cols == 0 || size.Rows == 0 {
		size = defaultSize
	}
	_ = setSize(ptm, size)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = pts, pts, pts
	// A new session with the terminal as controlling terminal: runc (and
	// the shell after it) see a real terminal, and SIGWINCH on resize.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	// Hanging up the terminal is how a terminal session is told to end.
	cmd.Cancel = func() error {
		_ = ptm.Close()
		return cmd.Process.Signal(syscall.SIGHUP)
	}
	err = cmd.Start()
	_ = pts.Close()
	if err != nil {
		return err
	}
	if sio.Stdin != nil {
		go func() { _, _ = io.Copy(ptm, sio.Stdin) }()
	}
	go func() {
		for sz := range sio.Resize {
			if sz.Cols > 0 && sz.Rows > 0 {
				_ = setSize(ptm, sz)
			}
		}
	}()
	copied := make(chan struct{})
	go func() {
		// Reading the terminal fails with EIO once every process holding
		// the other end has exited: that is the end of the output.
		_, _ = io.Copy(sio.Stdout, ptm)
		close(copied)
	}()
	err = cmd.Wait()
	// A process the command left behind may keep the terminal open: give
	// the output a moment to drain, then stop reading.
	_ = ptm.SetReadDeadline(time.Now().Add(time.Second))
	select {
	case <-copied:
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
	}
	return err
}

// openPTY opens a new pseudo-terminal pair: the master side (kept by the
// worker) and the side the command runs on.
func openPTY() (*os.File, *os.File, error) {
	ptm, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	fd := int(ptm.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		ptm.Close()
		return nil, nil, err
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		ptm.Close()
		return nil, nil, err
	}
	pts, err := os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		ptm.Close()
		return nil, nil, err
	}
	return ptm, pts, nil
}

func setSize(f *os.File, s execstream.Size) error {
	ws := &unix.Winsize{Row: s.Rows, Col: s.Cols}
	var err error
	rc, rerr := f.SyscallConn()
	if rerr != nil {
		return rerr
	}
	_ = rc.Control(func(fd uintptr) { err = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, ws) })
	return err
}

// runSession serves one session the master announced: attach to it, run
// the command with the client's input, and send its output and how it
// ended.
func (l *LogServer) runSession(ctx context.Context, req logrelay.Request) {
	sa, ok := l.API.(SessionAPI)
	if !ok {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	defer pw.Close()
	out := execstream.NewWriter(pw, nil)
	body, err := sa.AttachSession(ctx, req.Session.ID, pr)
	if err != nil {
		if l.Log != nil && ctx.Err() == nil {
			fmt.Fprintln(l.Log, "worker: exec session:", err)
		}
		return
	}
	defer body.Close()
	typ, p, err := execstream.Read(body)
	if err != nil {
		return
	}
	start, err := execstream.DecodeStart(typ, p)
	if err != nil {
		_ = out.JSON(execstream.Exit, execstream.Result{ExitCode: 255, Error: err.Error()})
		return
	}
	if l.Log != nil {
		fmt.Fprintf(l.Log, "worker: exec session in %s: %q (tty=%t)\n", start.Instance, start.Command, start.TTY)
	}

	var stdin io.Reader
	inR, inW := io.Pipe()
	if start.Stdin {
		stdin = inR
	}
	resize := make(chan execstream.Size, 4)
	var once sync.Once
	closeInput := func() { once.Do(func() { _ = inW.Close(); close(resize) }) }
	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		defer closeInput()
		for {
			typ, p, err := execstream.Read(body)
			if err != nil {
				// The master ended the session (the client left): stop
				// the command.
				cancel()
				return
			}
			switch typ {
			case execstream.Stdin:
				if start.Stdin {
					if _, err := inW.Write(p); err != nil {
						// The command no longer reads input; keep serving
						// resize and the end of the session.
						continue
					}
				}
			case execstream.Close:
				_ = inW.Close()
			case execstream.Resize:
				var sz execstream.Size
				if json.Unmarshal(p, &sz) == nil {
					select {
					case resize <- sz:
					default: // the newest size matters; drop a backlog
					}
				}
			}
		}
	}()

	res := execstream.Result{ExitCode: 255, Error: "this worker does not run interactive commands (kt exec -i/-t)"}
	if l.Session != nil {
		res = l.Session(ctx, start, SessionIO{Stdin: stdin, Stdout: out.Stream(execstream.Stdout),
			Stderr: out.Stream(execstream.Stderr), Resize: resize})
	} else {
		go func() {
			for range resize {
			}
		}()
	}
	_ = out.JSON(execstream.Exit, res)
	_ = pw.Close()
	_ = inR.Close()
	// The master ends the session once it has passed the exit on; ending
	// the request before then could lose it.
	select {
	case <-inputDone:
	case <-time.After(10 * time.Second):
	}
}
