package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"time"

	"github.com/savana-id/kontiner/internal/podnet"
)

// runNetAttach is the runc createRuntime hook that wires a new container
// into the instance network. runc passes the container state, with the
// pid of its init, on stdin; the agent wrote the flags into the bundle.
func runNetAttach(args []string, stdin io.Reader, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt worker net-attach", flag.ContinueOnError)
	fs.SetOutput(stderr)
	veth := fs.String("veth", "", "host end of the veth pair")
	ip := fs.String("ip", "", "instance address with prefix length, e.g. 10.88.1.2/24")
	gw := fs.String("gateway", "", "bridge address")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	prefix, perr := netip.ParsePrefix(*ip)
	gateway, gerr := netip.ParseAddr(*gw)
	if *veth == "" || len(*veth) > 15 || perr != nil || gerr != nil || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "Usage: kt worker net-attach --veth NAME --ip ADDR/LEN --gateway ADDR  (container state on stdin; run by runc)")
		return 2
	}
	var state struct {
		Pid int `json:"pid"`
	}
	if err := json.NewDecoder(stdin).Decode(&state); err != nil || state.Pid <= 0 {
		fmt.Fprintf(stderr, "net-attach: no container pid in the state on stdin: %v\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := podnet.Attach(ctx, podnet.ExecRunner{}, state.Pid, *veth, prefix, gateway); err != nil {
		fmt.Fprintf(stderr, "net-attach: %v\n", err)
		return 1
	}
	return 0
}

// newPodNetwork opens the worker's instance network; runc runs this very
// binary as the hook.
func newPodNetwork(ctx context.Context, dataDir, nodePortMode string, log io.Writer) (*podnet.Network, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("network hook: %w", err)
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return nil, fmt.Errorf("network hook: %w", err)
	}
	return podnet.New(ctx, podnet.Options{Dir: filepath.Join(dataDir, "net"), HookBinary: self,
		Upstreams: podnet.HostResolvers("/etc/resolv.conf"), Log: log, NodePortMode: nodePortMode})
}
