#!/usr/bin/env python3
"""Runs on the host. Times one orchestrator on two VMs and prints JSON.

  multi.py kt|swarm|k3s IMAGE@DIGEST VM_A VM_B [CYCLES [LOSS_CYCLES]]

VM_A is the control plane and also runs containers. Commands and process
counts go through one open `incus exec` per VM, so they cost about a
millisecond. HTTP goes to VM_A's address: half of the replicas behind it are
on the other node.
"""
import json, os, re, statistics, subprocess, sys, threading, time, urllib.request

import orch as orchs

ORCH, IMAGE, VMS = sys.argv[1], sys.argv[2], sys.argv[3:5]
CYCLES = int(sys.argv[5]) if len(sys.argv) > 5 else 3
LOSS_CYCLES = int(sys.argv[6]) if len(sys.argv) > 6 else 2
N = 12
HERE = os.path.dirname(os.path.abspath(__file__))
KT_LOSS_WAIT = int(os.environ.get("KT_LOSS_WAIT", 120))

AGENT = r'''
import json, os, re, subprocess, sys
CP = re.compile(r"^(dockerd|containerd|docker-proxy|k3s|kt$|kt |coredns|pause|runc)")
def masters():
    out = []
    for pid in filter(str.isdigit, os.listdir("/proc")):
        try:
            if open(f"/proc/{pid}/cmdline").read().startswith("nginx: master"):
                out.append(int(pid))
        except OSError:
            pass
    return out
def cp():
    pss = ticks = 0
    for pid in filter(str.isdigit, os.listdir("/proc")):
        try:
            if not CP.match(open(f"/proc/{pid}/comm").read()):
                continue
            pss += int(re.search(r"^Pss:\s+(\d+)", open(f"/proc/{pid}/smaps_rollup").read(), re.M).group(1))
            f = open(f"/proc/{pid}/stat").read().rsplit(")", 1)[1].split()
            ticks += int(f[11]) + int(f[12])
        except (OSError, AttributeError):
            pass
    return [pss / 1024, ticks / os.sysconf("SC_CLK_TCK")]
for line in sys.stdin:
    q = json.loads(line)
    if q["op"] == "sh":
        p = subprocess.run(q["cmd"], shell=True, input=q["stdin"] or "", text=True, capture_output=True)
        r = [p.returncode, p.stdout, p.stderr]
    else:
        r = {"masters": masters, "cp": cp}[q["op"]]()
    print(json.dumps(r), flush=True)
'''


class Node:
    def __init__(self, vm):
        self.vm = vm
        self.up()

    def up(self):
        self.p = subprocess.Popen(["incus", "exec", self.vm, "--", "python3", "-uc", AGENT],
                                  stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        self.lock = threading.Lock()

    def ask(self, **q):
        with self.lock:
            self.p.stdin.write(json.dumps(q) + "\n")
            self.p.stdin.flush()
            line = self.p.stdout.readline()
        if not line:
            raise RuntimeError(f"{self.vm}: agent gone")
        return json.loads(line)

    def sh(self, cmd, stdin=None, check=True):
        code, out, err = self.ask(op="sh", cmd=cmd, stdin=stdin)
        if check and code:
            raise RuntimeError(f"{self.vm}: {cmd}\n{out}{err}")
        return out

    def masters(self):
        return {(self.vm, p) for p in self.ask(op="masters")}


def log(*a):
    print(time.strftime("%H:%M:%S"), ORCH, *a, file=sys.stderr, flush=True)


nodes = [Node(vm) for vm in VMS]
A, B = nodes
orchs.sh = A.sh
orch = orchs.ORCHS[ORCH](IMAGE)


def start(node, args):
    out = node.sh("bash /root/multi-setup.sh " + " ".join([ORCH, *args]))
    return out.split()


def ready_nodes():
    cmd = {"kt": "kt get nodes", "swarm": "docker node ls --format '{{.Hostname}} {{.Status}}'",
           "k3s": "k3s kubectl get nodes --no-headers"}[ORCH]
    return len(re.findall(r"\sReady\b", A.sh(cmd, check=False)))


def masters(on=None):
    return set().union(*(n.masters() for n in on or nodes))


def until(cond, limit=240, step=0.03):
    end = time.monotonic() + limit
    while time.monotonic() < end:
        if cond():
            return time.monotonic()
        time.sleep(step)
    return None


def must(what, cond, limit=240, step=0.03):
    if until(cond, limit, step) is None:
        raise RuntimeError(f"timeout: {what}")


def timed(action, cond, limit=300):
    t0 = time.monotonic()
    action()
    t1 = until(cond, limit)
    return None if t1 is None else round(t1 - t0, 3)


def settle():
    must("idle", orch.idle, 180, 0.2)
    time.sleep(2)


ADDR = A.sh("ip -4 route get 1.1.1.1 | sed -nE 's/.* src ([0-9.]+).*/\\1/p'").strip()
URL = f"http://{ADDR}:{orchs.PORT}/"


def fetch(timeout):
    try:
        return urllib.request.urlopen(URL, timeout=timeout).status == 200
    except Exception:
        return False


def serving():
    return fetch(0.5)


class Probe:
    """Four clients, each a new connection every 50 ms, giving up after 1 s."""

    def __enter__(self):
        self.t0, self.stop, self.hits = time.monotonic(), False, []
        self.threads = [threading.Thread(target=self.run) for _ in range(4)]
        for t in self.threads:
            t.start()
        return self

    def run(self):
        while not self.stop:
            t = time.monotonic()
            self.hits.append((t, fetch(1)))
            time.sleep(max(0, 0.05 - (time.monotonic() - t)))

    def __exit__(self, *_):
        self.stop = True
        for t in self.threads:
            t.join()

    def result(self):
        bad = [t for t, ok in self.hits if not ok]
        return {"requests": len(self.hits), "failed": len(bad),
                "last_failure_s": round(max(bad) - self.t0, 1) if bad else 0,
                "failed_by_10s": [sum(10 * i <= t - self.t0 < 10 * (i + 1) for t in bad)
                                  for i in range(int((self.hits[-1][0] - self.t0) // 10) + 1)]}


def spread():
    return [len(n.masters()) for n in nodes]


def all_up():
    return len(masters()) == N and orch.ready() == N


def clear():
    orch.delete()
    must("all containers gone", lambda: not masters())
    settle()
    time.sleep(2)


def deploy(ver):
    orch.apply(N, ver)
    must("all replicas ready", lambda: all_up() and serving())
    settle()


def footprint(secs=10):
    time.sleep(5)
    a = [n.ask(op="cp")[1] for n in nodes]
    time.sleep(secs)
    b = [n.ask(op="cp") for n in nodes]
    return [{"mem_mib": round(m, 1), "cpu_pct_of_core": round((t - t0) / secs * 100, 2)} for (m, t), t0 in zip(b, a)]


def wrk():
    """Runs on VM_A: from the host, finished connections use up its ports."""
    out = A.sh(f"wrk -t2 -c64 -d8s -H 'Connection: close' {URL} 2>&1", check=False)
    m, err = re.search(r"Requests/sec:\s+([\d.]+)", out), re.search(r"Non-2xx.*|Socket errors.*|unable.*", out)
    return {"rps": float(m.group(1)) if m else None, "errors": err.group(0) if err else ""}


DRAIN = {"kt": ("kt node drain {}", "kt node uncordon {}"),
         "swarm": ("docker node update --availability drain {}", "docker node update --availability active {}"),
         "k3s": ("k3s kubectl drain {} --ignore-daemonsets --delete-emptydir-data --force", "k3s kubectl uncordon {}")}[ORCH]


def drain():
    deploy("drain")
    before = spread()
    with Probe() as p:
        time.sleep(1)
        t = timed(lambda: A.sh(DRAIN[0].format(B.vm)), lambda: not B.masters() and all_up())
        time.sleep(3)
    A.sh(DRAIN[1].format(B.vm))
    settle()
    clear()
    return {"seconds": t, "spread_before": before, **p.result()}


def lose():
    """Power VM_B off. Kontiner replaces its instances only when told to fence
    the node, so after KT_LOSS_WAIT seconds without a replacement it is told."""
    deploy("loss")
    before, rest = spread(), [A]
    r = {"spread_before": before}
    with Probe() as p:
        t0 = time.monotonic()
        subprocess.run(["incus", "stop", "--force", B.vm], check=True)
        r["poweroff_took_s"] = round(time.monotonic() - t0, 2)
        B.p.kill()

        def replaced():
            # Swarm keeps counting the dead node's replicas: 18 of 12.
            return len(masters(rest)) == N and orch.ready() >= N
        t1 = until(replaced, KT_LOSS_WAIT if ORCH == "kt" else 480, 0.1)
        r["replaced_s"] = round(t1 - t0, 1) if t1 else None
        if t1 is None and ORCH == "kt":
            r["replaced_after_fence_s"] = timed(lambda: A.sh(f"kt node fence {B.vm}"), replaced, 180)
        time.sleep(3)
    r.update(p.result())
    log("loss", r)
    return r


def rejoin():
    subprocess.run(["incus", "start", B.vm], check=True)
    for _ in range(90):
        if subprocess.run(["incus", "exec", B.vm, "--", "ip", "-4", "route", "get", "1.1.1.1"], capture_output=True).returncode == 0:
            break
        time.sleep(1)
    B.up()
    start(B, ["agent", *join])
    if ORCH == "kt":
        A.sh(f"kt node unfence {B.vm} --method power --all && kt node uncordon {B.vm}")
    must("lost node back", lambda: ready_nodes() == 2, 180, 0.5)
    time.sleep(5)


res = {"orch": ORCH, "nodes": 2, "replicas": N, "cycles": [], "drain": [], "loss": []}


def run():
    global join
    out = start(A, ["server"])
    join = out
    start(B, ["agent", *join])
    must("both nodes ready", lambda: ready_nodes() == 2, 180, 0.5)
    if ORCH == "k3s":
        A.sh("until k3s kubectl -n kube-system get deploy coredns >/dev/null 2>&1; do sleep 0.3; done; "
             "k3s kubectl -n kube-system rollout status deploy/coredns --timeout=180s")
    log("cluster up")

    # Every node caches the image first: pulls are the registry's speed.
    orch.apply(N, "warm")
    must("warm-up", lambda: all_up() and serving(), 400, 0.2)
    if 0 in spread():
        raise RuntimeError(f"warm-up left a node empty: {spread()}")
    settle()
    clear()
    res["idle_empty"] = footprint()

    for i in range(CYCLES):
        c = {}
        c["deploy_1"] = timed(lambda: orch.apply(1, f"a{i}"), serving)
        must("one ready", lambda: orch.ready() >= 1)
        settle()
        c["scale_1_to_12"] = timed(lambda: orch.apply(N, f"a{i}"), all_up)
        settle()
        c["spread"] = spread()
        if i == 0:
            res["idle_12"] = footprint()
        old = masters()
        with Probe() as p:
            c["rolling_12"] = timed(lambda: orch.apply(N, f"b{i}"), lambda: len(masters() - old) == N and all_up())
        c["rolling_failed"] = p.result()
        settle()
        c["delete_12"] = timed(orch.delete, lambda: not masters())
        settle()
        time.sleep(2)
        res["cycles"].append(c)
        log(i, c)

    for i in range(CYCLES):
        res["drain"].append(drain())
        log("drain", res["drain"][-1])

    deploy("http")
    wrk()  # warm-up
    res["http_new_conn"] = [wrk() for _ in range(3)]
    if ORCH == "kt":
        res["nodeports"] = A.sh("journalctl -u kt-worker --no-pager | grep -o 'network: NodePorts.*' | tail -1").strip()
    log("http", res["http_new_conn"])
    clear()

    for i in range(LOSS_CYCLES):
        res["loss"].append(lose())
        if i < LOSS_CYCLES - 1:
            rejoin()
            clear()


try:
    run()
finally:  # a late failure keeps what was measured
    keys = ("deploy_1", "scale_1_to_12", "rolling_12", "delete_12")
    res["median"] = {k: statistics.median([c[k] for c in res["cycles"]]) if res["cycles"] and all(c[k] for c in res["cycles"]) else None for k in keys}
    print(json.dumps(res))
    for n in nodes:
        n.p.kill()
