#!/usr/bin/env python3
"""Runs inside a benchmark VM as root, after setup.sh. Prints JSON.

  bench.py kt|swarm|k3s IMAGE@DIGEST speed|heal [CYCLES]

speed: deploy, scale, rolling update, delete, HTTP, footprint (run VMs one at a time)
heal:  kill the only replica, right after a deploy and after 125 s of quiet

Every orchestrator is timed by the same code. "Running" and "replaced"
come from /proc, "serving" from HTTP on the NodePort, and "ready" from the
orchestrator's own API, so no tool's --wait semantics leak into the numbers.
"""
import json, os, re, signal, socket, statistics, subprocess, sys, time, urllib.request

ORCH, IMAGE = sys.argv[1], sys.argv[2]
MODE = sys.argv[3]
CYCLES = int(sys.argv[4]) if len(sys.argv) > 4 else 3
N, PORT = 10, 30080
# The node's address, as clients use it: some orchestrators forward loopback
# connections differently.
_s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
_s.connect(("1.1.1.1", 53))  # UDP: picks the route, sends nothing
URL = f"http://{_s.getsockname()[0]}:{PORT}/"


def sh(cmd, stdin=None, check=True):
    p = subprocess.run(cmd, shell=True, input=stdin, text=True, capture_output=True)
    if check and p.returncode:
        raise RuntimeError(f"{cmd}\n{p.stdout}{p.stderr}")
    return p.stdout


class Kt:
    def apply(self, n, ver):
        doc = f"""apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {{name: bench}}
spec:
  members: [{{kind: Workload, name: web}}, {{kind: Service, name: web}}]
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {{name: web}}
spec:
  image: {IMAGE}
  replicas: {n}
  env: [{{name: BENCH_VER, value: "{ver}"}}]
  resources:
    requests: {{cpu: 50m, memory: 32Mi}}
    limits: {{cpu: "2", memory: 128Mi, pids: 64}}
  scaling: {{mode: manual}}
  readiness: {{path: /, port: 8080}}
  rollout: {{maxSurge: 1, maxUnavailable: 0}}
---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata: {{name: web}}
spec: {{workload: web, protocol: tcp, port: 80, targetPort: 8080, type: NodePort, nodePort: {PORT}}}
"""
        open("/root/box.yaml", "w").write(doc)
        sh("kt apply -f /root/box.yaml")

    def ready(self):
        out = sh("kt get boxes -o json", check=False)
        try:
            d = json.loads(out)
        except ValueError:
            return 0
        for b in d.get("items", d) if isinstance(d, dict) else d:
            if b.get("name") == "bench":
                return b["ready"]
        return 0

    def idle(self):  # no operation in progress, so the next apply is accepted
        out = sh("kt get operations", check=False)
        return not re.search(r"\b(Pending|Running|InProgress|Progressing)\b", out)

    def delete(self):
        sh("kt delete box bench")


class Swarm:
    def apply(self, n, ver):
        if not sh("docker service ls -q"):
            sh("docker service create -d --no-resolve-image --name web "
               f"--replicas {n} --env BENCH_VER={ver} -p {PORT}:8080 "
               "--reserve-cpu 0.05 --reserve-memory 32M --limit-cpu 2 --limit-memory 128M --limit-pids 64 "
               "--update-order start-first --update-parallelism 1 --update-delay 0s --update-monitor 1s "
               "--health-cmd 'wget -qO /dev/null http://127.0.0.1:8080/' --health-interval 1s "
               f"--health-timeout 1s --restart-delay 0s {IMAGE}")
        else:
            sh(f"docker service update -d --no-resolve-image --replicas {n} --env-add BENCH_VER={ver} web")

    def ready(self):
        out = sh("docker service ls --format '{{.Replicas}}'", check=False)
        return int(out.split("/")[0]) if out.strip() else 0

    def idle(self):
        return sh("docker service inspect web -f '{{if .UpdateStatus}}{{.UpdateStatus.State}}{{end}}'",
                  check=False).strip() != "updating"

    def delete(self):
        sh("docker service rm web")


class K3s:
    def apply(self, n, ver):
        sh("k3s kubectl apply -f -", f"""apiVersion: apps/v1
kind: Deployment
metadata: {{name: web}}
spec:
  replicas: {n}
  selector: {{matchLabels: {{app: web}}}}
  strategy: {{rollingUpdate: {{maxSurge: 1, maxUnavailable: 0}}}}
  template:
    metadata: {{labels: {{app: web}}}}
    spec:
      containers:
      - name: web
        image: {IMAGE}
        env: [{{name: BENCH_VER, value: "{ver}"}}]
        resources:
          requests: {{cpu: 50m, memory: 32Mi}}
          limits: {{cpu: "2", memory: 128Mi}}
        readinessProbe: {{httpGet: {{path: /, port: 8080}}, periodSeconds: 1}}
---
apiVersion: v1
kind: Service
metadata: {{name: web}}
spec:
  type: NodePort
  selector: {{app: web}}
  ports: [{{port: 80, targetPort: 8080, nodePort: {PORT}}}]
""")

    def ready(self):
        out = sh("k3s kubectl get deploy web -o jsonpath='{.status.readyReplicas}'", check=False)
        return int(out or 0)

    def idle(self):
        return True

    def delete(self):
        sh("k3s kubectl delete deploy/web svc/web --wait=false")


orch = {"kt": Kt, "swarm": Swarm, "k3s": K3s}[ORCH]()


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
