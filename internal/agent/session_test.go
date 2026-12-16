package agent

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/execstream"
)

// syncBuffer collects output written from several goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func needPTY(t *testing.T) {
	t.Helper()
	ptm, pts, err := openPTY()
	if err != nil {
		t.Skip("no pseudo-terminals here:", err)
	}
	ptm.Close()
	pts.Close()
}

// On a terminal the command sees its size, reads input, follows a resize,
// and its exit code comes back; all output arrives on Stdout.
func TestRunSessionTerminal(t *testing.T) {
	needPTY(t)
	inR, inW := io.Pipe()
	resize := make(chan execstream.Size, 1)
	var out, errOut syncBuffer
	script := `stty size; read line; echo "got:$line"; stty size; echo oops >&2; exit 7`
	done := make(chan execstream.Result, 1)
	go func() {
		ctx := context.Background()
		done <- RunSession(ctx, exec.CommandContext(ctx, "sh", "-c", script),
			execstream.Session{TTY: true, Size: execstream.Size{Cols: 100, Rows: 40}},
			SessionIO{Stdin: inR, Stdout: &out, Stderr: &errOut, Resize: resize})
	}()
	waitFor(t, &out, "40 100")
	resize <- execstream.Size{Cols: 120, Rows: 50}
	time.Sleep(100 * time.Millisecond) // the ioctl happens in its own goroutine
	io.WriteString(inW, "hello\n")
	res := <-done
	close(resize)
	if res.ExitCode != 7 || res.Error != "" {
		t.Errorf("result %+v", res)
	}
	got := out.String()
	for _, want := range []string{"40 100", "got:hello", "50 120", "oops"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	if errOut.String() != "" {
		t.Errorf("a terminal has no separate stderr: %q", errOut.String())
	}
}

// Without a terminal: stdin is a pipe that ends, stdout and stderr stay
// apart.
func TestRunSessionPipes(t *testing.T) {
	var out, errOut syncBuffer
	resize := make(chan execstream.Size)
	close(resize)
	ctx := context.Background()
	res := RunSession(ctx, exec.CommandContext(ctx, "sh", "-c", "tr a-z A-Z; echo warn >&2; exit 3"),
		execstream.Session{Stdin: true}, SessionIO{Stdin: strings.NewReader("hello\n"), Stdout: &out, Stderr: &errOut, Resize: resize})
	if res.ExitCode != 3 || out.String() != "HELLO\n" || errOut.String() != "warn\n" {
		t.Errorf("%+v %q %q", res, out.String(), errOut.String())
	}
}

// Ending the session stops the command: SIGHUP on a terminal, SIGTERM
// without one.
func TestRunSessionCancel(t *testing.T) {
	for _, tty := range []bool{false, true} {
		if tty {
			needPTY(t)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var out syncBuffer
		resize := make(chan execstream.Size)
		done := make(chan execstream.Result, 1)
		go func() {
			done <- RunSession(ctx, exec.CommandContext(ctx, "sh", "-c", "echo ready; exec sleep 30"),
				execstream.Session{TTY: tty}, SessionIO{Stdout: &out, Stderr: io.Discard, Resize: resize})
		}()
		waitFor(t, &out, "ready")
		start := time.Now()
		cancel()
		select {
		case res := <-done:
			if res.ExitCode == 0 || time.Since(start) > 4*time.Second {
				t.Errorf("tty=%t: %+v after %s", tty, res, time.Since(start))
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("tty=%t: the command was not stopped", tty)
		}
		close(resize)
	}
}

func TestRuncSessionRefuses(t *testing.T) {
	e := RuncExec{Roots: []string{t.TempDir()}}
	if res := e.Session(context.Background(), execstream.Session{Instance: "../x", Command: []string{"sh"}}, SessionIO{}); !strings.Contains(res.Error, "invalid instance") {
		t.Errorf("bad ID: %+v", res)
	}
	if res := e.Session(context.Background(), execstream.Session{Instance: "shop-web-1", Command: []string{"sh"}}, SessionIO{}); !strings.Contains(res.Error, "no running container") {
		t.Errorf("missing: %+v", res)
	}
	// The runc command line, with a fake runc that prints its arguments.
	root := t.TempDir()
	os.MkdirAll(root+"/shop-web-1", 0o755)
	os.WriteFile(root+"/shop-web-1/state.json", []byte("{}"), 0o600)
	fake := t.TempDir() + "/runc"
	os.WriteFile(fake, []byte("#!/bin/sh\necho \"$@\"\n"), 0o755)
	var out syncBuffer
	resize := make(chan execstream.Size)
	close(resize)
	res := RuncExec{Binary: fake, Roots: []string{root}}.Session(context.Background(),
		execstream.Session{Instance: "shop-web-1", Command: []string{"sh", "-l"}, Term: "xterm-256color"},
		SessionIO{Stdout: &out, Stderr: io.Discard, Resize: resize})
	if res.ExitCode != 0 || strings.TrimSpace(out.String()) != "--root "+root+" exec shop-web-1 sh -l" {
		t.Errorf("no tty: %+v %q", res, out.String())
	}
	needPTY(t)
	out = syncBuffer{}
	resize = make(chan execstream.Size)
	close(resize)
	RuncExec{Binary: fake, Roots: []string{root}}.Session(context.Background(),
		execstream.Session{Instance: "shop-web-1", Command: []string{"sh"}, TTY: true, Term: "bad term!"},
		SessionIO{Stdout: &out, Stderr: io.Discard, Resize: resize})
	if !strings.Contains(out.String(), "exec --tty --env TERM=xterm shop-web-1 sh") {
		t.Errorf("tty: %q", out.String())
	}
}

func waitFor(t *testing.T, b *syncBuffer, s string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if strings.Contains(b.String(), s) {
			return
		}
	}
	t.Fatalf("no %q in %q", s, b.String())
}
