package podnet

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type firewallHost struct {
	files  map[string]string
	chains string // elements of `nft -j list chains`
	rules  string // elements of `nft -j list chain`
	err    error
}

func (h firewallHost) Run(_ context.Context, _, _ string, args ...string) ([]byte, error) {
	if args[2] == "chains" {
		return []byte(`{"nftables": [{"metainfo": {}}` + h.chains + `]}`), h.err
	}
	return []byte(`{"nftables": [{"metainfo": {}}, {"chain": {}}` + h.rules + `]}`), h.err
}

func (h firewallHost) read(path string) ([]byte, error) {
	if s, ok := h.files[path]; ok {
		return []byte(s), nil
	}
	return nil, fs.ErrNotExist
}

func TestFirewallInTheWay(t *testing.T) {
	input := func(policy, rules string) firewallHost {
		return firewallHost{chains: `, {"chain": {"family": "ip", "table": "filter", "name": "INPUT", "type": "filter", "hook": "input", "prio": 0, "policy": "` + policy + `"}}`, rules: rules}
	}
	forwardDrop := `, {"chain": {"family": "ip", "table": "filter", "name": "FORWARD", "type": "filter", "hook": "forward", "prio": 0, "policy": "drop"}}`
	for name, c := range map[string]struct {
		host firewallHost
		want string // part of the reason; "" = kernel
	}{
		"no firewall":      {firewallHost{}, ""},
		"ufw disabled":     {firewallHost{files: map[string]string{"/etc/ufw/ufw.conf": "ENABLED=no\n"}}, ""},
		"ufw enabled":      {firewallHost{files: map[string]string{"/etc/ufw/ufw.conf": "# x\nENABLED=yes\n"}}, "ufw is enabled"},
		"legacy iptables":  {firewallHost{files: map[string]string{"/proc/net/ip_tables_names": "nat\nfilter\n"}}, "legacy"},
		"empty chain":      {input("accept", ""), ""},
		"accepting rules":  {input("accept", `, {"rule": {"expr": [{"match": {}}, {"counter": {}}, {"accept": null}]}}`), ""},
		"drop by default":  {input("drop", ""), "by default"},
		"a reject rule":    {input("accept", `, {"rule": {"expr": [{"reject": {"type": "icmp"}}]}}`), "filters"},
		"a jump":           {input("accept", `, {"rule": {"expr": [{"jump": {"target": "f2b"}}]}}`), "filters"},
		"forward drop":     {firewallHost{chains: forwardDrop}, "by default"},
		"Docker's forward": {firewallHost{chains: forwardDrop + `, {"chain": {"family": "ip", "table": "filter", "name": "DOCKER-USER"}}`}, ""},
		"our own chain":    {firewallHost{chains: `, {"chain": {"family": "inet", "table": "kontiner", "name": "input", "type": "filter", "hook": "input", "policy": "drop"}}`}, ""},
		"nft fails":        {firewallHost{err: errors.New("boom")}, "cannot read"},
	} {
		got := firewallInTheWay(context.Background(), c.host, c.host.read)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// Auto mode follows the firewall while the worker runs.
func TestAutoModeFollowsFirewall(t *testing.T) {
	ctx := context.Background()
	n, r := kernelNetwork(t, NodePortAuto)
	conf := "ENABLED=no"
	n.readFile = func(path string) ([]byte, error) {
		if path == "/etc/ufw/ufw.conf" {
			return []byte(conf), nil
		}
		return nil, fs.ErrNotExist
	}
	n.runner = chainsRunner{r}
	p := plan()
	p.NodePorts = []NodePort{{Port: freeNodePort(t), Box: "web", Service: "web", Endpoints: []string{"10.88.2.9:80"}}}
	kernel := func(want bool) {
		t.Helper()
		n.checked = time.Time{}
		if err := n.Apply(ctx, p); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(r.lastForward(), "10.88.2.9"); got != want {
			t.Errorf("forwarded by the kernel: %v, want %v (%s)", got, want, n.proxyReason)
		}
	}
	kernel(true)
	conf = "ENABLED=yes" // ufw turned on: closed ports must close again
	kernel(false)
	conf = "ENABLED=no"
	kernel(true)
	n.ipForward = func() bool { return false }
	kernel(false)
	n.ipForward = func() bool { return true }
	kernel(true)
	// A kernel that refuses a ruleset leaves no stale one behind.
	n.runner = refuseForward{r}
	p.NodePorts[0].Endpoints = []string{"10.88.2.10:80"}
	kernel(false)
	if len(n.NodePorts()) != 1 {
		t.Error("the proxy does not serve the port")
	}
}

type chainsRunner struct{ *fakeRunner }

func (f chainsRunner) Run(ctx context.Context, stdin, name string, args ...string) ([]byte, error) {
	if name == "nft" && args[0] == "-j" {
		return []byte(`{"nftables": []}`), nil
	}
	return f.fakeRunner.Run(ctx, stdin, name, args...)
}

type refuseForward struct{ *fakeRunner }

func (f refuseForward) Run(ctx context.Context, stdin, name string, args ...string) ([]byte, error) {
	if strings.Contains(stdin, "numgen") {
		return nil, errors.New("not supported")
	}
	return chainsRunner{f.fakeRunner}.Run(ctx, stdin, name, args...)
}

// Turning the firewall on takes effect without a plan from the master.
func TestFirewallWatchedWithoutMaster(t *testing.T) {
	n, r := kernelNetwork(t, NodePortAuto)
	var on atomic.Bool
	n.mu.Lock()
	n.runner = chainsRunner{r}
	n.readFile = func(path string) ([]byte, error) {
		if path == "/etc/ufw/ufw.conf" && on.Load() {
			return []byte("ENABLED=yes"), nil
		}
		return nil, fs.ErrNotExist
	}
	n.mu.Unlock()
	p := plan()
	p.NodePorts = []NodePort{{Port: freeNodePort(t), Box: "web", Service: "web", Endpoints: []string{"10.88.2.9:80"}}}
	if err := n.Apply(context.Background(), p); err != nil || !strings.Contains(r.lastForward(), "10.88.2.9") {
		t.Fatalf("not forwarded at first: %v", err)
	}
	go n.watchFirewall(5 * time.Millisecond)
	on.Store(true)
	for range 400 {
		if !strings.Contains(r.lastForward(), "10.88.2.9") {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Error("still forwarded by the kernel after the firewall came on")
}
