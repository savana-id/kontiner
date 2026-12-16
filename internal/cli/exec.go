package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/execstream"
)

const execUsage = `Usage: kt exec [-i] [-t] [--timeout 30s] INSTANCE [--] COMMAND [ARG...]

Run COMMAND inside a running instance (kt get instances lists IDs), on
whichever worker runs it. kt exits with the command's exit code. Needs an
operator identity; the master logs each exec. Options go before INSTANCE.

Without -i or -t the command runs to completion with no input, at most
--timeout (up to 10m), and up to 320 KiB of stdout and of stderr is
returned when it ends.

With -i (send standard input) and/or -t (run on a terminal) the session is
interactive: input and output stream both ways until the command exits,
your terminal is in raw mode (Ctrl-C and Ctrl-D go to the command), and
window size changes follow. -it opens a shell. A session with no input or
output for 30 minutes is ended; --timeout does not apply.

Examples:
  kt exec -it shop-web-7c1567af -- sh
  kt exec -it pg-primary-0a1b2c3d -- psql -U postgres
  kt exec -i shop-web-7c1567af -- sh -c 'cat > /tmp/seed.sql' < seed.sql
  kt exec box1-foo-7c1567af -- wget -qO- http://bar:8080/
`

// execStdin is what -i sends; tests replace it.
var execStdin io.Reader = os.Stdin

func runExec(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt exec", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, execUsage)
		fmt.Fprintln(stderr)
		fs.PrintDefaults()
	}
	timeout := fs.Duration("timeout", 30*time.Second, "without -i/-t: stop the command after this long (1s–10m)")
	var stdinOn, tty, both bool
	fs.BoolVar(&stdinOn, "stdin", false, "send standard input to the command (interactive session)")
	fs.BoolVar(&stdinOn, "i", false, "short for --stdin")
	fs.BoolVar(&tty, "tty", false, "run the command on a terminal (interactive session)")
	fs.BoolVar(&tty, "t", false, "short for --tty")
	fs.BoolVar(&both, "it", false, "short for -i -t")
	fs.BoolVar(&both, "ti", false, "short for -i -t")
	o := connFlags(fs)
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return deploy.ExitInvalid
	}
	rest := fs.Args()
	if len(rest) > 1 && rest[1] == "--" {
		rest = append(rest[:1:1], rest[2:]...)
	}
	if len(rest) < 2 || rest[0] == "" || rest[1] == "" {
		fs.Usage()
		return deploy.ExitInvalid
	}
	if *timeout < time.Second || *timeout > 10*time.Minute {
		fmt.Fprintln(stderr, "kt exec: --timeout must be between 1s and 10m")
		return deploy.ExitInvalid
	}
	instance, command := rest[0], rest[1:]
	if both {
		stdinOn, tty = true, true
	}

	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	if stdinOn || tty {
		return runExecSession(c, instance, command, stdinOn, tty, stdout, stderr)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The master answers when the command ends: wait for the command, the
	// worker's next poll, and the stop of a command that overran.
	c = c.WithResponseTimeout(*timeout + time.Minute)
	var res api.ExecResponse
	req := api.ExecRequest{Instance: instance, Command: command, TimeoutSeconds: int(timeout.Round(time.Second) / time.Second)}
	if err := c.JSON(ctx, http.MethodPost, "/api/v1/exec", req, &res); err != nil {
		return apiExit(err, stderr)
	}
	_, _ = stdout.Write(res.Stdout)
	_, _ = stderr.Write(res.Stderr)
	if res.Truncated {
		fmt.Fprintln(stderr, "kt exec: output was cut at 320 KiB per stream")
	}
	if res.TimedOut {
		fmt.Fprintf(stderr, "kt exec: stopped after %s (--timeout)\n", *timeout)
	}
	if res.ExitCode < 0 || res.ExitCode > 255 {
		return 255
	}
	return res.ExitCode
}

// sessionHeaderWait bounds the wait for the master to answer a session:
// the worker joins it on its next poll.
const sessionHeaderWait = time.Minute

// runExecSession runs an interactive session (kt exec -i/-t): input and
// output stream through the master until the command exits.
func runExecSession(c *client.Client, instance string, command []string, stdinOn, tty bool, stdout, stderr io.Writer) int {
	inFile, _ := execStdin.(*os.File)
	if tty && (inFile == nil || !isTerminal(inFile)) {
		fmt.Fprintln(stderr, "kt exec: standard input is not a terminal: running without one (-t ignored)")
		tty = false
	}
	start := execstream.Session{Instance: instance, Command: command, Stdin: stdinOn, TTY: tty}
	if tty {
		start.Size = terminalSize(inFile)
		if t := os.Getenv("TERM"); execstream.ValidTerm(t) {
			start.Term = t
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !tty {
		// On a terminal in raw mode Ctrl-C is a key for the command; here
		// it ends the session (the worker stops the command).
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
	}

	pr, pw := io.Pipe()
	defer pw.Close()
	out := execstream.NewWriter(pw, nil)
	go func() {
		if out.JSON(execstream.Start, start) != nil {
			return
		}
		if stdinOn {
			_, _ = io.Copy(out.Stream(execstream.Stdin), execStdin)
		}
		_ = out.Frame(execstream.Close, nil)
	}()

	restore := func() {}
	if tty {
		r, err := makeRaw(inFile)
		if err != nil {
			fmt.Fprintln(stderr, "kt exec: raw terminal mode:", err)
			return deploy.ExitFailed
		}
		var once sync.Once
		restore = func() { once.Do(r) }
		defer restore()
		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
		go func() {
			for range winch {
				_ = out.JSON(execstream.Resize, terminalSize(inFile))
			}
		}()
	}

	body, err := c.Stream(ctx, "/api/v1/exec/session", api.SessionContentType, pr, sessionHeaderWait)
	if err != nil {
		restore()
		return apiExit(err, stderr)
	}
	defer body.Close()
	for {
		typ, p, err := execstream.Read(body)
		if err != nil {
			restore()
			if ctx.Err() != nil {
				fmt.Fprintln(stderr, "kt exec: interrupted; the command is being stopped")
				return 130
			}
			fmt.Fprintln(stderr, "kt exec: the session ended without an exit status:", err)
			return 255
		}
		switch typ {
		case execstream.Stdout:
			_, _ = stdout.Write(p)
		case execstream.Stderr:
			_, _ = stderr.Write(p)
		case execstream.Exit:
			restore()
			var res execstream.Result
			if json.Unmarshal(p, &res) != nil {
				fmt.Fprintln(stderr, "kt exec: unreadable exit status")
				return 255
			}
			if res.Error != "" {
				fmt.Fprintln(stderr, "kt exec:", res.Error)
				if res.ExitCode == 0 {
					return 255
				}
			}
			if res.ExitCode < 0 || res.ExitCode > 255 {
				return 255
			}
			return res.ExitCode
		}
	}
}
