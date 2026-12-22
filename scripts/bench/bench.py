#!/usr/bin/env python3
"""Runs inside a benchmark VM as root, after setup.sh. Prints JSON.

  bench.py kt|swarm|k3s IMAGE@DIGEST speed|heal [CYCLES]

speed: deploy, scale, rolling update, delete, HTTP, footprint (run VMs one at a time)
heal:  kill the only replica, right after a deploy and after 125 s of quiet

Every orchestrator is timed by the same code. "Running" and "replaced"
come from /proc, "serving" from HTTP on the NodePort, and "ready" from the
orchestrator's own API, so no tool's --wait semantics leak into the numbers.
"""
import json, os, re, signal, socket, statistics, sys, time, urllib.request

from orch import ORCHS, PORT, sh

ORCH, IMAGE = sys.argv[1], sys.argv[2]
MODE = sys.argv[3]
CYCLES = int(sys.argv[4]) if len(sys.argv) > 4 else 3
N = 10
# The node's address, as clients use it: some orchestrators forward loopback
# connections differently.
_s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
_s.connect(("1.1.1.1", 53))  # UDP: picks the route, sends nothing
URL = f"http://{_s.getsockname()[0]}:{PORT}/"


orch = ORCHS[ORCH](IMAGE)


def masters():
    """PIDs of every running nginx master process, one per replica."""
    out = set()
    for pid in filter(str.isdigit, os.listdir("/proc")):
        try:
            if open(f"/proc/{pid}/cmdline").read().startswith("nginx: master"):
                out.add(int(pid))
        except OSError:
            pass
    return out


def serving():
    try:
        return urllib.request.urlopen(URL, timeout=0.5).status == 200
    except Exception:
        return False


def until(cond, limit=240, step=0.05):
    end = time.monotonic() + limit
    while time.monotonic() < end:
        if cond():
            return time.monotonic()
        time.sleep(step)
    return None


def timed(action, cond, limit=240):
    t0 = time.monotonic()
    action()
    t1 = until(cond, limit)
    return None if t1 is None else round(t1 - t0, 3)


def settle():
    if until(orch.idle, 120, 0.2) is None:
        raise RuntimeError("never became idle")
    time.sleep(2)


CP = re.compile(r"^(dockerd|containerd|docker-proxy|k3s|kt$|kt |coredns|pause|runc)")


def control_plane():
    """PSS in MiB and CPU ticks of everything the orchestrator itself runs."""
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
    return pss / 1024, ticks


def footprint(secs=10):
    time.sleep(3)
    _, a = control_plane()
    time.sleep(secs)
    mem, b = control_plane()
    return {"mem_mib": round(mem, 1), "cpu_pct_of_core": round((b - a) / os.sysconf("SC_CLK_TCK") / secs * 100, 2)}


def wrk(args):
    out = sh(f"wrk -t2 -c64 -d6s --latency {args} {URL}")
    ms = {"us": 1e-3, "ms": 1, "s": 1e3}
    p = {k: round(float(v) * ms[u], 3) for k, v, u in re.findall(r"(50|99)%\s+([\d.]+)(us|ms|s)", out)}
    err = re.search(r"Non-2xx.*|Socket errors.*", out)
    return {"rps": float(re.search(r"Requests/sec:\s+([\d.]+)", out).group(1)),
            "p50_ms": p["50"], "p99_ms": p["99"], "errors": err.group(0) if err else ""}


def kill():
    os.kill(next(iter(masters())), signal.SIGKILL)
    until(lambda: not serving(), 2, 0.005)


res = {"orch": ORCH, "mode": MODE, "cycles": []}
settle()
try:  # left over from an interrupted run
    orch.delete()
except RuntimeError:
    pass
until(lambda: not masters())
settle()
# Warm the image cache: pulls are the registry's speed, not the orchestrator's.
orch.apply(1, "warm")
if until(serving, 180) is None:
    sys.exit("warm-up never served")
settle()
orch.delete()
until(lambda: not masters())
settle()

if MODE == "heal":
    for i in range(CYCLES):
        c = {}
        for name, quiet in (("heal_fresh", 0), ("heal_settled", 125)):
            orch.apply(1, f"{name[5]}{i}")
            until(lambda: serving() and orch.ready() >= 1)
            settle()
            time.sleep(quiet)
            c[name] = timed(kill, serving)
            until(lambda: orch.ready() >= 1)
            settle()
            orch.delete()
            until(lambda: not masters())
            settle()
            time.sleep(2)
        res["cycles"].append(c)
        print(ORCH, i, c, file=sys.stderr, flush=True)
    print(json.dumps(res))
    sys.exit()

res["idle_empty"] = footprint()

for i in range(CYCLES):
    c = {}
    c["deploy_1"] = timed(lambda: orch.apply(1, f"a{i}"), serving)
    until(lambda: orch.ready() >= 1)
    settle()

    c["scale_1_to_10"] = timed(lambda: orch.apply(N, f"a{i}"), lambda: len(masters()) == N and orch.ready() == N)
    settle()
    if i == 0:
        res["idle_10"] = footprint()
    old = masters()
    c["rolling_10"] = timed(lambda: orch.apply(N, f"b{i}"),
                            lambda: len(masters() - old) == N == len(masters()) and orch.ready() == N)
    settle()
    c["delete_10"] = timed(orch.delete, lambda: not masters())
    settle()
    time.sleep(2)
    res["cycles"].append(c)
    print(ORCH, i, c, file=sys.stderr, flush=True)

# Last: the new-connection test can fill the conntrack table, which stalls
# API calls on the host for up to two minutes.
orch.apply(N, "http")
until(lambda: orch.ready() == N and serving())
settle()
res["http_keepalive"] = [wrk("") for _ in range(3)]
res["http_new_conn"] = [wrk("-H 'Connection: close'") for _ in range(3)]
orch.delete()

res["median"] = {k: statistics.median([c[k] for c in res["cycles"]]) if all(c[k] for c in res["cycles"]) else None
                 for k in res["cycles"][0]}
print(json.dumps(res))
