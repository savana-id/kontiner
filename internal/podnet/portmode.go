package podnet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"time"
)

// firewallCheckEvery is how long an answer about the host firewall is kept.
const firewallCheckEvery = 10 * time.Second

// kernelPortsLocked reports whether the kernel forwards NodePorts now. In
// auto mode it does unless the host has a firewall: rules for incoming
// connections do not see forwarded ones, so a NodePort the firewall keeps
// closed would open, and rules for forwarded ones could break an open one.
func (n *Network) kernelPortsLocked(ctx context.Context) bool {
	if n.portMode != NodePortAuto {
		return n.portMode == NodePortKernel
	}
	if len(n.plan.NodePorts) == 0 {
		return false
	}
	if now := time.Now(); n.checked.IsZero() || now.Sub(n.checked) >= firewallCheckEvery {
		n.checked = now
		why := ""
		if !n.ipForward() {
			why = "net.ipv4.ip_forward is off"
		} else {
			why = firewallInTheWay(ctx, n.runner, n.readFile)
		}
		n.setProxyReasonLocked(why)
	}
	return n.proxyReason == ""
}

// setProxyReasonLocked records why auto mode uses the proxy ("" = it does
// not) and logs a change.
func (n *Network) setProxyReasonLocked(why string) {
	if n.modeLogged && why == n.proxyReason {
		return
	}
	n.proxyReason, n.modeLogged = why, true
	if why == "" {
		fmt.Fprintln(n.log, "network: NodePorts are forwarded by the kernel")
	} else {
		fmt.Fprintf(n.log, "network: NodePorts go through the worker's proxy: %s\n", why)
	}
}

var ufwEnabled = regexp.MustCompile(`(?mi)^\s*ENABLED\s*=\s*["']?yes`)

// firewallInTheWay says why the host's firewall may treat NodePorts
// differently once the kernel forwards them, or "". When it cannot tell, it
// says so: the proxy is always safe.
func firewallInTheWay(ctx context.Context, r Runner, readFile func(string) ([]byte, error)) string {
	conf, err := readFile("/etc/ufw/ufw.conf")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Sprintf("cannot read the ufw configuration: %v", err)
	}
	if ufwEnabled.Match(conf) {
		// Even with every NodePort allowed, ufw drops what the kernel would
		// forward to instances on other workers.
		return "ufw is enabled"
	}
	// Legacy iptables rules are invisible to nft.
	if tables, err := readFile("/proc/net/ip_tables_names"); err == nil && strings.Contains(string(tables), "filter") {
		return "the host uses legacy iptables rules"
	}
	out, err := r.Run(ctx, "", "nft", "-j", "list", "chains")
	if err != nil {
		return fmt.Sprintf("cannot read the host's firewall: %v", err)
	}
	var chains struct {
		Items []struct {
			Chain *struct{ Family, Table, Name, Type, Hook, Policy string } `json:"chain"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(out, &chains); err != nil {
		return fmt.Sprintf("cannot read the host's firewall: %v", err)
	}
	// Docker drops forwarded packets by default but leaves a chain in which
	// allowThroughDocker accepts the instances' ones.
	docker := map[string]bool{}
	for _, it := range chains.Items {
		if c := it.Chain; c != nil && c.Name == "DOCKER-USER" {
			docker[c.Family+" "+c.Table] = true
		}
	}
	for _, it := range chains.Items {
		c := it.Chain
		if c == nil || c.Type != "filter" || (c.Family != "ip" && c.Family != "inet") || strings.HasPrefix(c.Table, "kontiner") ||
			(c.Hook != "input" && c.Hook != "forward") || (c.Hook == "forward" && docker[c.Family+" "+c.Table]) {
			continue
		}
		where := fmt.Sprintf("%s %s %s", c.Family, c.Table, c.Name)
		if c.Policy == "drop" {
			return "the host's firewall refuses connections by default (" + where + ")"
		}
		rules, err := r.Run(ctx, "", "nft", "-j", "list", "chain", c.Family, c.Table, c.Name)
		if err != nil {
			return fmt.Sprintf("cannot read the host's firewall: %v", err)
		}
		plain, err := onlyAccepts(rules)
		if err != nil {
			return fmt.Sprintf("cannot read the host's firewall: %v", err)
		}
		if !plain {
			return "the host's firewall filters connections (" + where + ")"
		}
	}
	return ""
}

// onlyAccepts reports whether a chain, as nft -j lists it, refuses nothing:
// every rule only matches, counts, or accepts.
func onlyAccepts(list []byte) (bool, error) {
	var out struct {
		Items []struct {
			Rule *struct {
				Expr []map[string]json.RawMessage `json:"expr"`
			} `json:"rule"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(list, &out); err != nil {
		return false, err
	}
	for _, it := range out.Items {
		if it.Rule == nil {
			continue
		}
		for _, e := range it.Rule.Expr {
			for k := range e {
				if k != "match" && k != "counter" && k != "accept" {
					return false, nil
				}
			}
		}
	}
	return true, nil
}

// watchFirewall keeps auto mode in step with the host's firewall, also while
// the master cannot be reached and no plan arrives.
func (n *Network) watchFirewall(every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-t.C:
		}
		n.mu.Lock()
		n.checked = time.Time{}
		err := n.syncForwardLocked(n.ctx)
		n.mu.Unlock()
		if err != nil && n.ctx.Err() == nil {
			fmt.Fprintf(n.log, "network: %v\n", err)
		}
	}
}

func readHostFile(path string) ([]byte, error) { return os.ReadFile(path) }
