"""How each orchestrator is told to deploy, update, and delete the same service.

Used by bench.py (one node) and multi.py (two nodes).
"""
import json, re, subprocess

PORT = 30080


def sh(cmd, stdin=None, check=True):
    p = subprocess.run(cmd, shell=True, input=stdin, text=True, capture_output=True)
    if check and p.returncode:
        raise RuntimeError(f"{cmd}\n{p.stdout}{p.stderr}")
    return p.stdout


class Orch:
    def __init__(self, image):
        self.image = image


class Kt(Orch):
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
  image: {self.image}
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
        sh("cat > /root/box.yaml && kt apply -f /root/box.yaml", doc)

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


class Swarm(Orch):
    def apply(self, n, ver):
        if not sh("docker service ls -q"):
            sh("docker service create -d --no-resolve-image --name web "
               f"--replicas {n} --env BENCH_VER={ver} -p {PORT}:8080 "
               "--reserve-cpu 0.05 --reserve-memory 32M --limit-cpu 2 --limit-memory 128M --limit-pids 64 "
               "--update-order start-first --update-parallelism 1 --update-delay 0s --update-monitor 1s "
               "--health-cmd 'wget -qO /dev/null http://127.0.0.1:8080/' --health-interval 1s "
               f"--health-timeout 1s --restart-delay 0s {self.image}")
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


class K3s(Orch):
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
        image: {self.image}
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


ORCHS = {"kt": Kt, "swarm": Swarm, "k3s": K3s}
