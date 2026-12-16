// Package k8smigrate converts Kubernetes manifests (Deployments,
// StatefulSets, Services, Ingresses, CronJobs, HPAs, and the ConfigMaps,
// Secrets, and PersistentVolumeClaims they use) into Kontiner Boxes: one
// Box per namespace.
//
// The conversion is best effort. What Kontiner has no equivalent for is
// dropped and reported in the Box's notes, never silently; every Box is
// run through the real manifest parser and its problems are returned, so
// what still needs a hand edit is known before anything is applied.
package k8smigrate

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/podnet"
	"github.com/savana-id/kontiner/internal/quantity"
)

// Input is one source of Kubernetes YAML.
type Input struct {
	Name   string // for messages: a file name, or "stdin"
	Reader io.Reader
}

// Options steer the conversion.
type Options struct {
	// Box names the Box when the input has a single namespace (default:
	// the namespace's name).
	Box string
	// Namespace converts only this namespace.
	Namespace string
	// DefaultCPU and DefaultMemory are the requests of a container that
	// sets neither requests nor limits (Kontiner requires requests).
	DefaultCPU, DefaultMemory string
}

// Box is one converted namespace.
type Box struct {
	Name      string
	Namespace string
	Manifest  []byte // the Box manifest, ready for kt apply
	// Secrets are the Kubernetes Secrets the Box uses that were in the
	// input, under their Kontiner names, to create with kt secret set.
	Secrets []Secret
	// MissingSecrets are used but were not in the input.
	MissingSecrets []string
	// Volumes are the Box's volumes and where their data comes from.
	Volumes []Volume
	// Notes is what changed or was dropped, for a person to review.
	Notes []string
	// Problems are what the Kontiner manifest parser rejects: the Box
	// cannot be applied until they are fixed.
	Problems []string
}

// Secret is a Box Secret with its data.
type Secret struct {
	Name string
	Data map[string][]byte
}

// Volume is a Kontiner volume and the claim whose data belongs in it.
type Volume struct {
	Name   string
	Claim  string // Kubernetes PVC (or claim template) name
	Size   string // its storage request, if known
	Writer string // the workload that mounts it
}

// Convert reads every input and returns one Box per namespace.
func Convert(inputs []Input, opt Options) ([]Box, error) {
	if opt.DefaultCPU == "" {
		opt.DefaultCPU = "100m"
	}
	if opt.DefaultMemory == "" {
		opt.DefaultMemory = "128Mi"
	}
	var all []object
	for _, in := range inputs {
		objs, err := decodeAll(in.Reader, in.Name)
		if err != nil {
			return nil, err
		}
		all = append(all, objs...)
	}
	byNS := map[string][]object{}
	for _, o := range all {
		ns := o.Metadata.Namespace
		if ns == "" {
			ns = "default"
		}
		if o.Kind == "Namespace" || (opt.Namespace != "" && ns != opt.Namespace) {
			continue
		}
		byNS[ns] = append(byNS[ns], o)
	}
	if len(byNS) == 0 {
		return nil, fmt.Errorf("no Kubernetes objects found%s", map[bool]string{true: " in namespace " + opt.Namespace}[opt.Namespace != ""])
	}
	if opt.Box != "" && len(byNS) > 1 {
		return nil, fmt.Errorf("the input has %d namespaces; --box names a single Box (pick one with --namespace)", len(byNS))
	}
	namespaces := make([]string, 0, len(byNS))
	for ns := range byNS {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	var out []Box
	for _, ns := range namespaces {
		name := opt.Box
		if name == "" {
			name = dnsLabel(ns)
		}
		if !manifest.ValidName(name) {
			return nil, fmt.Errorf("box name %q is not a lowercase DNS label", name)
		}
		c := newConv(name, ns, byNS[ns], opt)
		out = append(out, c.run())
	}
	return out, nil
}

// podWorkload is a Deployment, StatefulSet, or DaemonSet: one Kontiner
// workload per container.
type podWorkload struct {
	kind, name string
	labels     map[string]string
	pod        podSpec
	spec       workloadSpec
	replicas   int
	containers []string // Kontiner workload name of each container, by index
	main       int      // index of the main container
}

// target is where a Kubernetes Service sends traffic.
type target struct {
	workload string
	ports    map[int]int    // service port -> target port
	portWL   map[int]string // service port -> workload (a sidecar may serve one)
}

type conv struct {
	opt  Options
	box  string
	ns   string
	objs []object

	configMaps map[string]object
	secrets    map[string]object
	pvcs       map[string]object

	pods     []*podWorkload
	podByKey map[string]*podWorkload // "Deployment/web"
	names    map[string]bool         // workload and CronJob names in use
	svcNames map[string]bool
	targets  map[string]target   // k8s Service -> its target
	httpSvc  map[string]bool     // "svc/port" reached by an Ingress
	svcPorts map[string]string   // "svc/port" and "svc/portName" -> Kontiner Service
	secretKs map[string][]string // Kontiner Secret name -> k8s Secret name
	volumes  map[string]Volume

	workloads []manifest.Named[manifest.WorkloadSpec]
	cronJobs  []manifest.Named[manifest.CronJobSpec]
	services  []manifest.Named[manifest.ServiceSpec]
	ingresses []manifest.Named[manifest.IngressSpec]
	notes     []string
	noteSeen  map[string]bool
}

func newConv(box, ns string, objs []object, opt Options) *conv {
	c := &conv{opt: opt, box: box, ns: ns, objs: objs,
		configMaps: map[string]object{}, secrets: map[string]object{}, pvcs: map[string]object{},
		podByKey: map[string]*podWorkload{}, names: map[string]bool{}, svcNames: map[string]bool{},
		targets: map[string]target{}, httpSvc: map[string]bool{}, svcPorts: map[string]string{},
		secretKs: map[string][]string{}, volumes: map[string]Volume{}, noteSeen: map[string]bool{}}
	for _, o := range objs {
		switch o.Kind {
		case "ConfigMap":
			c.configMaps[o.Metadata.Name] = o
		case "Secret":
			c.secrets[o.Metadata.Name] = o
		case "PersistentVolumeClaim":
			c.pvcs[o.Metadata.Name] = o
		}
	}
	return c
}

func (c *conv) note(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	if !c.noteSeen[s] {
		c.noteSeen[s] = true
		c.notes = append(c.notes, s)
	}
}

func (c *conv) run() Box {
	c.collectPods()
	c.collectIngressBackends()
	c.resolveServices()
	for _, p := range c.pods {
		c.convertPod(p)
	}
	for _, o := range c.objs {
		switch o.Kind {
		case "Deployment", "StatefulSet", "DaemonSet", "ConfigMap", "Secret", "PersistentVolumeClaim":
		case "Service":
			c.convertService(o)
		case "Ingress":
			c.convertIngress(o)
		case "CronJob":
			c.convertCronJob(o)
		case "HorizontalPodAutoscaler":
			c.convertHPA(o)
		case "Job":
			c.note("Job/%s: skipped; a one-off Job has no Kontiner equivalent (use a CronJob, or run it once by hand)", o.Metadata.Name)
		case "NetworkPolicy":
			c.note("NetworkPolicy/%s: skipped; Kontiner isolates every Box: only its own instances (and the ingress controller, to Ingress backends) can connect to them", o.Metadata.Name)
		case "ReplicaSet", "Pod", "ReplicationController":
			c.note("%s/%s: skipped; convert the Deployment (or StatefulSet) that owns it", o.Kind, o.Metadata.Name)
		default:
			c.note("%s/%s: skipped; no Kontiner equivalent", o.Kind, o.Metadata.Name)
		}
	}
	return c.assemble()
}

// collectPods names a Kontiner workload for every container of every
// Deployment, StatefulSet, and DaemonSet. The main container takes the
// name of the Service that selects it, so DNS names keep working.
func (c *conv) collectPods() {
	var services []object
	for _, o := range c.objs {
		if o.Kind == "Service" {
			services = append(services, o)
		}
	}
	sort.Slice(services, func(i, j int) bool { return services[i].Metadata.Name < services[j].Metadata.Name })
	for _, o := range c.objs {
		if o.Kind != "Deployment" && o.Kind != "StatefulSet" && o.Kind != "DaemonSet" {
			continue
		}
		var s workloadSpec
		if err := o.spec(&s); err != nil {
			c.note("%s/%s: skipped, unreadable spec: %v", o.Kind, o.Metadata.Name, err)
			continue
		}
		if len(s.Template.Spec.Containers) == 0 {
			c.note("%s/%s: skipped, no containers", o.Kind, o.Metadata.Name)
			continue
		}
		p := &podWorkload{kind: o.Kind, name: o.Metadata.Name, labels: s.Template.Metadata.Labels, pod: s.Template.Spec, spec: s, replicas: 1}
		if s.Replicas != nil {
			p.replicas = *s.Replicas
		}
		if def := s.Template.Metadata.Annotations["kubectl.kubernetes.io/default-container"]; def != "" {
			for i, ct := range p.pod.Containers {
				if ct.Name == def {
					p.main = i
				}
			}
		}
		base := ""
		for _, svc := range services {
			var ss serviceSpec
			if svc.spec(&ss) == nil && ss.Type != "ExternalName" && len(ss.Selector) > 0 && selects(ss.Selector, p.labels) && !c.names[dnsLabel(svc.Metadata.Name)] {
				base = dnsLabel(svc.Metadata.Name)
				break
			}
		}
		if base == "" {
			base = c.unique(dnsLabel(o.Metadata.Name))
		}
		c.names[base] = true
		p.containers = make([]string, len(p.pod.Containers))
		for i, ct := range p.pod.Containers {
			if i == p.main {
				p.containers[i] = base
			} else {
				p.containers[i] = c.unique(dnsLabel(base + "-" + ct.Name))
				c.names[p.containers[i]] = true
			}
		}
		c.pods = append(c.pods, p)
		c.podByKey[o.Kind+"/"+o.Metadata.Name] = p
	}
}

func (c *conv) unique(name string) string {
	if !c.names[name] {
		return name
	}
	for i := 2; ; i++ {
		n := trimLabel(fmt.Sprintf("%s-%d", strings.TrimSuffix(name, "-"), i), len(strconv.Itoa(i))+1)
		if !c.names[n] {
			return n
		}
	}
}

// collectIngressBackends marks the Service ports an Ingress reaches: they
// become http Services.
func (c *conv) collectIngressBackends() {
	for _, o := range c.objs {
		if o.Kind != "Ingress" {
			continue
		}
		var s ingressSpec
		if o.spec(&s) != nil {
			continue
		}
		for _, r := range s.Rules {
			if r.HTTP == nil {
				continue
			}
			for _, p := range r.HTTP.Paths {
				svc, port := backendRef(p.Backend)
				c.httpSvc[svc+"/"+port] = true
			}
		}
	}
}

func backendRef(b ingressBackend) (svc, port string) {
	if b.Service != nil {
		if b.Service.Port.Name != "" {
			return b.Service.Name, b.Service.Port.Name
		}
		return b.Service.Name, strconv.Itoa(b.Service.Port.Number)
	}
	if b.ServicePort.Str != "" {
		return b.ServiceName, b.ServicePort.Str
	}
	return b.ServiceName, strconv.Itoa(b.ServicePort.Int)
}

// resolveServices finds each Service's workload and target ports, for the
// Service documents and for rewriting addresses in env and files.
func (c *conv) resolveServices() {
	for _, o := range c.objs {
		if o.Kind != "Service" {
			continue
		}
		var s serviceSpec
		if o.spec(&s) != nil || s.Type == "ExternalName" || len(s.Selector) == 0 {
			continue
		}
		for _, p := range c.pods {
			if !selects(s.Selector, p.labels) {
				continue
			}
			t := target{workload: p.containers[p.main], ports: map[int]int{}, portWL: map[int]string{}}
			for _, sp := range s.Ports {
				idx, tp := p.resolvePort(sp.TargetPort, sp.Port)
				if tp == 0 {
					continue
				}
				t.ports[sp.Port], t.portWL[sp.Port] = tp, p.containers[idx]
			}
			c.targets[o.Metadata.Name] = t
			break
		}
	}
}

// resolvePort finds the container (index) and port number a Service's
// targetPort means.
func (p *podWorkload) resolvePort(tp intOrString, port int) (int, int) {
	if !tp.Set {
		tp = intOrString{Int: port, Set: true}
	}
	for i, ct := range p.pod.Containers {
		for _, cp := range ct.Ports {
			if (tp.Str != "" && cp.Name == tp.Str) || (tp.Str == "" && cp.ContainerPort == tp.Int) {
				return i, cp.ContainerPort
			}
		}
	}
	if tp.Str != "" {
		return p.main, 0
	}
	return p.main, tp.Int
}

func selects(selector, labels map[string]string) bool {
	if len(selector) == 0 {
		return false
	}
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// convertPod turns each container of p into a workload.
func (c *conv) convertPod(p *podWorkload) {
	at := p.kind + "/" + p.name
	replicas := p.replicas
	if p.kind == "DaemonSet" {
		replicas = 1
		c.note("%s: a DaemonSet runs one instance per node; it becomes a workload with 1 replica (raise replicas to run more)", at)
	}
	c.podNotes(at, p.pod)
	claims := c.claimTemplates(p)
	for i, ct := range p.pod.Containers {
		name := p.containers[i]
		w := c.container(at, name, p.pod, ct, claims, i == p.main, false)
		w.Replicas = replicas
		if len(w.Volumes) > 0 && replicas > 1 {
			c.note("Workload %s: had %d replicas but mounts a volume; a volume has a single writer, so it runs 1 replica", name, replicas)
			w.Replicas = 1
		}
		if p.kind == "StatefulSet" && replicas > 1 && len(w.Volumes) == 0 {
			c.note("Workload %s: StatefulSet with %d replicas: instances have no stable identity (name-0, name-1) in Kontiner", name, replicas)
		}
		if len(w.Volumes) == 0 {
			w.Rollout = c.rollout(at, p.spec, w.Replicas)
		}
		if i != p.main {
			c.note("Workload %s: was container %q of %s; it no longer shares localhost or pod volumes with %s, reach it by DNS name %s instead", name, ct.Name, at, p.containers[p.main], name)
		}
		c.workloads = append(c.workloads, manifest.Named[manifest.WorkloadSpec]{Name: name, Spec: w})
	}
}

func (c *conv) podNotes(at string, pod podSpec) {
	for _, ic := range pod.InitContainers {
		c.note("%s: init container %q dropped; run its step in the image's entrypoint or as the workload's init.command", at, ic.Name)
	}
	if pod.HostNetwork {
		c.note("%s: hostNetwork dropped; instances always get their own address", at)
	}
	if len(pod.NodeSelector) > 0 || pod.Affinity.Kind != 0 || len(pod.Tolerations) > 0 {
		c.note("%s: nodeSelector, affinity, and tolerations dropped; Kontiner places instances itself (a workload with a volume runs on the volume's node)", at)
	}
	for _, s := range pod.ImagePullSecrets {
		c.note("%s: imagePullSecret %q dropped; give the workers access to that registry (Kontiner registry auth) before applying", at, s.Name)
	}
	if pod.ServiceAccount != "" && pod.ServiceAccount != "default" {
		c.note("%s: serviceAccount %q dropped; instances have no Kubernetes API", at, pod.ServiceAccount)
	}
}

// claimTemplates maps a StatefulSet's claim templates to volumes.
func (c *conv) claimTemplates(p *podWorkload) map[string]string {
	out := map[string]string{}
	for _, t := range p.spec.VolumeClaimTemplates {
		vol := c.volumeName(t.Metadata.Name + "-" + p.name)
		out[t.Metadata.Name] = vol
		c.addVolume(Volume{Name: vol, Claim: t.Metadata.Name + "-" + p.name + "-0", Size: t.Spec.Resources.Requests["storage"]})
	}
	return out
}

func (c *conv) volumeName(claim string) string {
	n := dnsLabel(claim)
	if !strings.HasPrefix(n, c.box+"-") {
		n = dnsLabel(c.box + "-" + n)
	}
	return n
}

func (c *conv) addVolume(v Volume) {
	if old, ok := c.volumes[v.Name]; ok {
		if v.Writer == "" {
			v.Writer = old.Writer
		}
		if v.Size == "" {
			v.Size = old.Size
		}
	}
	c.volumes[v.Name] = v
}

// container converts one container. claims maps the pod's claim templates
// (StatefulSet) to volumes; main is false for sidecars, which do not get
// the pod's PVCs; job drops what a CronJob's job may not have.
func (c *conv) container(at, name string, pod podSpec, ct container, claims map[string]string, main, job bool) manifest.WorkloadSpec {
	where := "Workload " + name
	if job {
		where = "CronJob " + name
	}
	w := manifest.WorkloadSpec{Image: normalizeImage(ct.Image)}
	if w.Image != ct.Image {
		c.note("%s: image %q written as %q (Kontiner names the registry)", where, ct.Image, w.Image)
	}
	w.User = runAs(pod.SecurityContext, ct.SecurityContext)
	if sc := ct.SecurityContext; sc != nil && sc.Privileged != nil && *sc.Privileged {
		c.note("%s: privileged dropped; workloads run without capabilities", where)
	}
	if ct.WorkingDir != "" {
		c.note("%s: workingDir %s dropped; Kontiner uses the image's WORKDIR", where, ct.WorkingDir)
	}
	w.Resources = c.resources(where, ct.Resources)

	// Environment, in order, so $(VAR) expands as Kubernetes does.
	vars := map[string]string{}
	secretMounts := map[string]bool{}
	mountSecret := func(k8sName string) string {
		ref := c.useSecret(k8sName)
		mp := "/run/secrets/" + ref
		if !secretMounts[ref] {
			secretMounts[ref] = true
			w.Secrets = append(w.Secrets, manifest.SecretMount{Ref: ref, MountPath: mp})
		}
		return mp
	}
	setEnv := func(k, v string) {
		for i := range w.Env {
			if w.Env[i].Name == k {
				w.Env[i].Value = v
				vars[k] = v
				return
			}
		}
		w.Env = append(w.Env, manifest.EnvVar{Name: k, Value: v})
		vars[k] = v
	}
	for _, ef := range ct.EnvFrom {
		switch {
		case ef.ConfigMapRef != nil:
			cm, ok := c.configMaps[ef.ConfigMapRef.Name]
			if !ok {
				c.note("%s: envFrom ConfigMap %q is not in the input; add its keys to env by hand", where, ef.ConfigMapRef.Name)
				continue
			}
			for _, k := range sortedKeys(cm.Data) {
				if !envName.MatchString(ef.Prefix + k) {
					// Kubernetes skips these too.
					c.note("%s: envFrom ConfigMap %s: key %q is not an environment variable name; skipped", where, ef.ConfigMapRef.Name, k)
					continue
				}
				setEnv(ef.Prefix+k, c.rewrite(where, cm.Data[k]))
			}
		case ef.SecretRef != nil:
			mp := mountSecret(ef.SecretRef.Name)
			c.note("%s: envFrom Secret %q: Kontiner keeps Secrets out of the environment; its keys are files in %s (the app must read them there)", where, ef.SecretRef.Name, mp)
		}
	}
	for _, e := range ct.Env {
		switch {
		case e.ValueFrom == nil:
			setEnv(e.Name, c.rewrite(where, expand(e.Value, vars)))
		case e.ValueFrom.ConfigMapKeyRef != nil:
			r := e.ValueFrom.ConfigMapKeyRef
			if v, ok := c.configMaps[r.Name].Data[r.Key]; ok {
				setEnv(e.Name, c.rewrite(where, v))
			} else if !r.Optional {
				c.note("%s: env %s: ConfigMap %s key %s is not in the input; set it by hand", where, e.Name, r.Name, r.Key)
			}
		case e.ValueFrom.SecretKeyRef != nil:
			r := e.ValueFrom.SecretKeyRef
			file := mountSecret(r.Name) + "/" + r.Key
			setEnv(e.Name+"_FILE", file)
			c.note("%s: env %s came from Secret %s key %s; Kontiner keeps Secrets out of the environment, so it is the file %s, and %s_FILE points to it (many images, e.g. postgres and mysql, read *_FILE; otherwise the app must read the file)", where, e.Name, r.Name, r.Key, file, e.Name)
		case e.ValueFrom.FieldRef != nil && e.ValueFrom.FieldRef.FieldPath == "metadata.namespace":
			setEnv(e.Name, c.ns)
		default:
			c.note("%s: env %s (from the pod's fields or resources) dropped; no Kontiner equivalent", where, e.Name)
		}
	}
	w.Command = expandAll(ct.Command, vars)
	w.Args = expandAll(ct.Args, vars)

	// Volumes.
	vols := map[string]podVolume{}
	for _, v := range pod.Volumes {
		vols[v.Name] = v
	}
	for _, m := range ct.VolumeMounts {
		v, ok := vols[m.Name]
		claim := ""
		if vol, isTemplate := claims[m.Name]; isTemplate && !ok {
			claim = vol
		}
		switch {
		case claim != "" || (ok && v.PersistentVolumeClaim != nil):
			if job {
				c.note("%s: volume %s dropped; a CronJob's job cannot mount volumes (a volume has a single writer, its Workload)", where, m.Name)
				continue
			}
			if !main {
				c.note("%s: volume %s dropped; the pod's main container %s writes it (a volume has a single writer)", where, m.Name, at)
				continue
			}
			vol := claim
			if vol == "" {
				vol = c.volumeName(v.PersistentVolumeClaim.ClaimName)
				size := ""
				var ps pvcSpec
				if pvc, found := c.pvcs[v.PersistentVolumeClaim.ClaimName]; found && pvc.spec(&ps) == nil {
					size = ps.Resources.Requests["storage"]
				}
				c.addVolume(Volume{Name: vol, Claim: v.PersistentVolumeClaim.ClaimName, Size: size})
			}
			if prev := c.volumes[vol].Writer; prev != "" && prev != name {
				c.note("%s: volume %s is also mounted by %s; a volume has a single writer: give one of them its own volume", where, vol, prev)
			}
			vv := c.volumes[vol]
			vv.Writer = name
			c.volumes[vol] = vv
			if m.SubPath != "" {
				c.note("%s: volume %s: subPath %q dropped; the whole volume is mounted at %s, so copy the contents of %s/ in the PVC to the volume's top level", where, vol, m.SubPath, m.MountPath, m.SubPath)
			}
			w.Volumes = append(w.Volumes, manifest.VolumeMount{Name: vol, MountPath: m.MountPath})
		case ok && v.ConfigMap != nil:
			c.configFiles(where, &w, v, m)
		case ok && v.Secret != nil:
			if m.SubPath != "" {
				mp := mountSecret(v.Secret.SecretName)
				c.note("%s: Secret %s mounted with subPath at %s: Kontiner mounts the whole Secret, so the file is %s/%s instead", where, v.Secret.SecretName, m.MountPath, mp, m.SubPath)
				continue
			}
			ref := c.useSecret(v.Secret.SecretName)
			w.Secrets = append(w.Secrets, manifest.SecretMount{Ref: ref, MountPath: m.MountPath})
			if len(v.Secret.Items) > 0 {
				c.note("%s: Secret %s: items dropped; every key is a file named after the key in %s", where, v.Secret.SecretName, m.MountPath)
			}
		case ok && v.EmptyDir != nil:
			c.note("%s: emptyDir %s at %s dropped; scratch space is the instance's own filesystem (use a Volume if it must persist)", where, m.Name, m.MountPath)
		case ok && v.HostPath != nil:
			c.note("%s: hostPath %s at %s dropped; instances cannot mount host paths", where, m.Name, m.MountPath)
		default:
			c.note("%s: volume %s at %s dropped; its type has no Kontiner equivalent", where, m.Name, m.MountPath)
		}
	}

	// Probes.
	if !job {
		if pr := ct.ReadinessProbe; pr != nil {
			if pr.HTTPGet != nil {
				port := pr.HTTPGet.Port.Int
				if pr.HTTPGet.Port.Str != "" {
					for _, cp := range ct.Ports {
						if cp.Name == pr.HTTPGet.Port.Str {
							port = cp.ContainerPort
						}
					}
				}
				p := pr.HTTPGet.Path
				if p == "" {
					p = "/"
				}
				if port > 0 {
					w.Readiness = &manifest.Probe{Path: p, Port: port}
				} else {
					c.note("%s: readiness probe port %q not found; set readiness by hand", where, pr.HTTPGet.Port.Str)
				}
			} else {
				c.note("%s: readiness probe dropped; Kontiner readiness checks HTTP only", where)
			}
		}
		if ct.LivenessProbe != nil || ct.StartupProbe != nil {
			c.note("%s: liveness and startup probes dropped; Kontiner restarts an instance when its process exits", where)
		}
	}
	for _, cp := range ct.Ports {
		if cp.ContainerPort > 0 && cp.ContainerPort < 1024 {
			c.note("%s: listens on port %d; workloads have no capabilities and cannot bind below 1024: use an unprivileged image or configuration (e.g. 8080) and let the Service map the port", where, cp.ContainerPort)
		}
	}
	return w
}

// configFiles turns a ConfigMap volume into files.
func (c *conv) configFiles(where string, w *manifest.WorkloadSpec, v podVolume, m volumeMount) {
	cm, ok := c.configMaps[v.ConfigMap.Name]
	if !ok {
		c.note("%s: ConfigMap %s (mounted at %s) is not in the input; add its files by hand", where, v.ConfigMap.Name, m.MountPath)
		return
	}
	if len(cm.BinaryData) > 0 {
		c.note("%s: ConfigMap %s: binaryData dropped; files must be text", where, v.ConfigMap.Name)
	}
	type kp struct{ key, path string }
	var items []kp
	if len(v.ConfigMap.Items) > 0 {
		for _, it := range v.ConfigMap.Items {
			items = append(items, kp{it.Key, it.Path})
		}
	} else {
		for _, k := range sortedKeys(cm.Data) {
			items = append(items, kp{k, k})
		}
	}
	for _, it := range items {
		content, ok := cm.Data[it.key]
		if !ok {
			continue
		}
		file := path.Join(m.MountPath, it.path)
		if m.SubPath != "" {
			if m.SubPath != it.path {
				continue
			}
			file = m.MountPath
		}
		w.Files = append(w.Files, manifest.File{Path: file, Content: c.rewrite(where, content)})
	}
	if m.SubPath == "" {
		c.note("%s: ConfigMap %s: its files are mounted one by one in %s; other files of the image's %s stay visible (Kubernetes hides them)", where, v.ConfigMap.Name, m.MountPath, m.MountPath)
	}
}

// useSecret records that the Box uses a Kubernetes Secret and returns its
// Kontiner name.
func (c *conv) useSecret(k8sName string) string {
	ref := dnsLabel(k8sName)
	for _, n := range c.secretKs[ref] {
		if n == k8sName {
			return ref
		}
	}
	c.secretKs[ref] = append(c.secretKs[ref], k8sName)
	return ref
}

func (c *conv) resources(where string, r resources) manifest.Resources {
	var out manifest.Resources
	cpu, mem := r.Requests["cpu"], r.Requests["memory"]
	if cpu == "" {
		cpu = r.Limits["cpu"]
	}
	if mem == "" {
		mem = r.Limits["memory"]
	}
	if cpu == "" || mem == "" {
		c.note("%s: no CPU or memory request; using %s CPU and %s memory (Kontiner requires requests): adjust to what it needs", where, or(cpu, c.opt.DefaultCPU), or(mem, c.opt.DefaultMemory))
	}
	out.Requests.CPU = c.cpu(where, or(cpu, c.opt.DefaultCPU))
	out.Requests.Memory = c.memory(where, or(mem, c.opt.DefaultMemory))
	if l := r.Limits["cpu"]; l != "" {
		out.Limits.CPU = c.cpu(where, l)
	}
	if l := r.Limits["memory"]; l != "" {
		out.Limits.Memory = c.memory(where, l)
	}
	return out
}

func (c *conv) cpu(where, s string) string {
	if _, err := quantity.ParseCPUMillis(s); err != nil {
		c.note("%s: CPU quantity %q not understood; using %s", where, s, c.opt.DefaultCPU)
		return c.opt.DefaultCPU
	}
	return s
}

func (c *conv) memory(where, s string) string {
	b, ok := k8sBytes(s)
	if !ok {
		c.note("%s: memory quantity %q not understood; using %s", where, s, c.opt.DefaultMemory)
		return c.opt.DefaultMemory
	}
	switch {
	case b%(1<<30) == 0:
		return fmt.Sprintf("%dGi", b>>30)
	case b%(1<<20) == 0:
		return fmt.Sprintf("%dMi", b>>20)
	case b%(1<<10) == 0:
		return fmt.Sprintf("%dKi", b>>10)
	}
	return strconv.FormatInt(b, 10)
}

// rollout maps a Deployment's strategy; nil fields keep Kontiner's
// defaults.
func (c *conv) rollout(at string, s workloadSpec, replicas int) manifest.Rollout {
	var r manifest.Rollout
	switch s.Strategy.Type {
	case "Recreate":
		if replicas > 0 {
			zero, all := 0, replicas
			r.MaxSurge, r.MaxUnavailable = &zero, &all
		}
	case "", "RollingUpdate":
		ru := s.Strategy.RollingUpdate
		if ru == nil {
			return r
		}
		if ru.MaxSurge.Set {
			v := scaled(ru.MaxSurge, replicas, true)
			r.MaxSurge = &v
		}
		if ru.MaxUnavailable.Set {
			v := scaled(ru.MaxUnavailable, replicas, false)
			if v > replicas {
				v = replicas
			}
			r.MaxUnavailable = &v
		}
		if r.Surge() == 0 && r.Unavailable() == 0 && replicas > 0 {
			one := 1
			r.MaxSurge = &one
			c.note("%s: maxSurge and maxUnavailable both round to 0; maxSurge set to 1 so updates can progress", at)
		}
	}
	return r
}

// scaled resolves an absolute or percentage rollout value, rounding surge
// up and unavailability down as Kubernetes does.
func scaled(v intOrString, replicas int, up bool) int {
	if v.Str == "" {
		return v.Int
	}
	pct, err := strconv.Atoi(strings.TrimSuffix(v.Str, "%"))
	if err != nil {
		return 0
	}
	f := float64(pct) * float64(replicas) / 100
	if up {
		return int(math.Ceil(f))
	}
	return int(math.Floor(f))
}

func (c *conv) convertService(o object) {
	at := "Service/" + o.Metadata.Name
	var s serviceSpec
	if err := o.spec(&s); err != nil {
		c.note("%s: skipped, unreadable spec: %v", at, err)
		return
	}
	if s.Type == "ExternalName" {
		c.note("%s: ExternalName skipped; point the app at %s directly", at, s.ExternalName)
		return
	}
	t, ok := c.targets[o.Metadata.Name]
	if !ok {
		c.note("%s: skipped; it selects no converted workload", at)
		return
	}
	if s.ClusterIP == "None" {
		c.note("%s: headless; no Service needed, the DNS name %s resolves to the instances", at, t.workload)
		return
	}
	if s.Type == "LoadBalancer" {
		c.note("%s: LoadBalancer becomes NodePort; put your load balancer in front of the workers' NodePort, or use an Ingress", at)
	}
	for _, sp := range s.Ports {
		if sp.Protocol != "" && sp.Protocol != "TCP" {
			c.note("%s: port %d/%s skipped; Kontiner Services are TCP", at, sp.Port, sp.Protocol)
			continue
		}
		tp := t.ports[sp.Port]
		if tp == 0 {
			c.note("%s: port %d: target port %q not found in the pod; skipped", at, sp.Port, sp.TargetPort.Str)
			continue
		}
		name := dnsLabel(o.Metadata.Name)
		if len(s.Ports) > 1 {
			name = dnsLabel(o.Metadata.Name + "-" + or(sp.Name, strconv.Itoa(sp.Port)))
		}
		for c.svcNames[name] {
			name = trimLabel(name+"-x", 2)
		}
		c.svcNames[name] = true
		proto := "tcp"
		ap := strings.ToLower(sp.AppProtocol)
		if ap == "http" || ap == "kubernetes.io/h2c" || sp.Name == "http" || strings.HasPrefix(sp.Name, "http-") ||
			c.httpSvc[o.Metadata.Name+"/"+strconv.Itoa(sp.Port)] || (sp.Name != "" && c.httpSvc[o.Metadata.Name+"/"+sp.Name]) {
			proto = "http"
		}
		spec := manifest.ServiceSpec{Workload: t.portWL[sp.Port], Protocol: proto, Port: sp.Port, TargetPort: tp}
		if s.Type == "NodePort" || s.Type == "LoadBalancer" {
			spec.Type = manifest.ServiceTypeNodePort
			if sp.NodePort >= podnet.NodePortMin && sp.NodePort <= podnet.NodePortMax {
				spec.NodePort = sp.NodePort
			}
		}
		if sp.Port != tp {
			c.note("%s: port %d: in Kontiner, DNS name %s resolves to the instances themselves, so clients in the Box connect to port %d (addresses %s:%d in env and files were rewritten)", at, sp.Port, t.workload, tp, o.Metadata.Name, sp.Port)
		}
		c.svcPorts[o.Metadata.Name+"/"+strconv.Itoa(sp.Port)] = name
		if sp.Name != "" {
			c.svcPorts[o.Metadata.Name+"/"+sp.Name] = name
		}
		c.services = append(c.services, manifest.Named[manifest.ServiceSpec]{Name: name, Spec: spec})
	}
}

func (c *conv) convertIngress(o object) {
	at := "Ingress/" + o.Metadata.Name
	var s ingressSpec
	if err := o.spec(&s); err != nil {
		c.note("%s: skipped, unreadable spec: %v", at, err)
		return
	}
	for k := range o.Metadata.Annotations {
		if strings.Contains(k, "ingress.kubernetes.io/") || strings.HasPrefix(k, "traefik.") || strings.HasPrefix(k, "cert-manager.io/") {
			c.note("%s: annotation %s dropped", at, k)
		}
	}
	if s.DefaultBackend != nil || s.Backend != nil {
		c.note("%s: default backend dropped; every Kontiner Ingress names a host", at)
	}
	tls := map[string]string{}
	for _, t := range s.TLS {
		for _, h := range t.Hosts {
			if t.SecretName != "" {
				tls[h] = t.SecretName
			}
		}
	}
	n := 0
	for _, r := range s.Rules {
		if r.Host == "" || strings.HasPrefix(r.Host, "*") {
			c.note("%s: rule without a fixed host (%q) skipped; Kontiner Ingresses route one host", at, r.Host)
			continue
		}
		if r.HTTP == nil {
			continue
		}
		for _, p := range r.HTTP.Paths {
			svc, port := backendRef(p.Backend)
			kname, ok := c.svcPorts[svc+"/"+port]
			if !ok {
				c.note("%s: %s%s: Service %s port %s was not converted; skipped", at, r.Host, p.Path, svc, port)
				continue
			}
			pth := or(p.Path, "/")
			if p.PathType == "Exact" {
				c.note("%s: %s%s: pathType Exact becomes a prefix match", at, r.Host, pth)
			}
			ref := ""
			if secret, ok := tls[r.Host]; ok {
				ref = c.useSecret(secret)
			} else {
				ref = dnsLabel(o.Metadata.Name + "-tls")
				c.note("%s: %s has no TLS in Kubernetes; Kontiner needs a tlsRef, so it names Secret %s: create it with tls.crt and tls.key, or the host is served with Traefik's default certificate", at, r.Host, ref)
			}
			n++
			name := dnsLabel(o.Metadata.Name)
			if n > 1 {
				name = trimLabel(fmt.Sprintf("%s-%d", name, n), len(strconv.Itoa(n))+1)
			}
			c.ingresses = append(c.ingresses, manifest.Named[manifest.IngressSpec]{Name: name,
				Spec: manifest.IngressSpec{Host: r.Host, Path: pth, Service: kname, TLSRef: ref}})
		}
	}
	if n > 1 {
		c.note("%s: became %d Kontiner Ingresses (one per host and path)", at, n)
	}
}

var cronMacros = map[string]string{
	"@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *", "@monthly": "0 0 1 * *",
	"@weekly": "0 0 * * 0", "@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@hourly": "0 * * * *",
}

func (c *conv) convertCronJob(o object) {
	at := "CronJob/" + o.Metadata.Name
	var s cronJobSpec
	if err := o.spec(&s); err != nil {
		c.note("%s: skipped, unreadable spec: %v", at, err)
		return
	}
	pod := s.JobTemplate.Spec.Template.Spec
	if len(pod.Containers) == 0 {
		c.note("%s: skipped, no containers", at)
		return
	}
	name := c.unique(dnsLabel(o.Metadata.Name))
	c.names[name] = true
	cj := manifest.CronJobSpec{Schedule: strings.TrimSpace(s.Schedule), TimeZone: s.TimeZone,
		ConcurrencyPolicy: s.ConcurrencyPolicy, Suspend: s.Suspend}
	for _, prefix := range []string{"CRON_TZ=", "TZ="} {
		if strings.HasPrefix(cj.Schedule, prefix) {
			if tz, rest, ok := strings.Cut(strings.TrimPrefix(cj.Schedule, prefix), " "); ok {
				cj.TimeZone, cj.Schedule = tz, strings.TrimSpace(rest)
			}
		}
	}
	if m, ok := cronMacros[cj.Schedule]; ok {
		cj.Schedule = m
	}
	if cj.TimeZone == "" {
		c.note("CronJob %s: no timeZone; Kubernetes used the controller's zone (usually UTC): set timeZone if the schedule assumed one", name)
	}
	if d := s.StartingDeadlineSeconds; d != nil {
		cj.StartingDeadline = seconds(*d)
		if *d < 60 {
			cj.StartingDeadline = "1m"
			c.note("CronJob %s: startingDeadlineSeconds %d raised to Kontiner's minimum, 1m", name, *d)
		}
	}
	if d := s.JobTemplate.Spec.ActiveDeadlineSeconds; d != nil {
		cj.ActiveDeadline = seconds(*d)
		if *d < 60 {
			cj.ActiveDeadline = "1m"
			c.note("CronJob %s: activeDeadlineSeconds %d raised to Kontiner's minimum, 1m", name, *d)
		}
	}
	if h := s.SuccessfulJobsHistoryLimit; h != nil {
		v := min(max(*h, 0), manifest.MaxCronHistory)
		cj.History = &v
	}
	c.podNotes(at, pod)
	main := 0
	if len(pod.Containers) > 1 {
		c.note("%s: only container %q kept; a job runs one container", at, pod.Containers[0].Name)
	}
	cj.Job = c.container(at, name, pod, pod.Containers[main], nil, true, true)
	c.cronJobs = append(c.cronJobs, manifest.Named[manifest.CronJobSpec]{Name: name, Spec: cj})
}

func (c *conv) convertHPA(o object) {
	at := "HorizontalPodAutoscaler/" + o.Metadata.Name
	var s hpaSpec
	if err := o.spec(&s); err != nil {
		c.note("%s: skipped, unreadable spec: %v", at, err)
		return
	}
	p := c.podByKey[s.ScaleTargetRef.Kind+"/"+s.ScaleTargetRef.Name]
	if p == nil {
		c.note("%s: skipped; its target %s/%s was not converted", at, s.ScaleTargetRef.Kind, s.ScaleTargetRef.Name)
		return
	}
	name := p.containers[p.main]
	target := 80
	if s.TargetCPUUtilizationPercentage != nil {
		target = *s.TargetCPUUtilizationPercentage
	}
	for _, m := range s.Metrics {
		if m.Type == "Resource" && m.Resource != nil && m.Resource.Name == "cpu" && m.Resource.Target.AverageUtilization != nil {
			target = *m.Resource.Target.AverageUtilization
		} else {
			c.note("%s: metric %s %s dropped; Kontiner scales on CPU utilization only", at, m.Type, func() string {
				if m.Resource != nil {
					return m.Resource.Name
				}
				return ""
			}())
		}
	}
	minR := 1
	if s.MinReplicas != nil {
		minR = *s.MinReplicas
	}
	for i := range c.workloads {
		if c.workloads[i].Name != name {
			continue
		}
		if len(c.workloads[i].Spec.Volumes) > 0 {
			c.note("%s: skipped; workload %s mounts a volume and cannot scale horizontally", at, name)
			return
		}
		c.workloads[i].Spec.Scaling = manifest.Scaling{Mode: "horizontal", MinReplicas: minR, MaxReplicas: s.MaxReplicas,
			TargetCPUUtilization: float64(target) / 100}
	}
}

// assemble writes the Box manifest and checks it with the real parser.
func (c *conv) assemble() Box {
	b := Box{Name: c.box, Namespace: c.ns}
	var members []manifest.Member
	vols := make([]string, 0, len(c.volumes))
	for v := range c.volumes {
		vols = append(vols, v)
	}
	sort.Strings(vols)
	for _, v := range vols {
		vol := c.volumes[v]
		if vol.Writer == "" {
			continue // a claim template no container mounts
		}
		members = append(members, manifest.Member{Kind: "Volume", Name: v})
		b.Volumes = append(b.Volumes, vol)
	}
	for _, w := range c.workloads {
		members = append(members, manifest.Member{Kind: "Workload", Name: w.Name})
	}
	for _, j := range c.cronJobs {
		members = append(members, manifest.Member{Kind: "CronJob", Name: j.Name})
	}
	for _, s := range c.services {
		members = append(members, manifest.Member{Kind: "Service", Name: s.Name})
	}
	for _, in := range c.ingresses {
		members = append(members, manifest.Member{Kind: "Ingress", Name: in.Name})
	}

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "# Box %s, converted from Kubernetes namespace %s by kt migrate k8s.\n", c.box, c.ns)
	fmt.Fprintf(&buf, "# Review it, and the notes printed with it, before applying.\n")
	emit := func(kind, name string, spec any) {
		var n yaml.Node
		if err := n.Encode(spec); err != nil {
			panic(err) // our own types always encode
		}
		prune(&n)
		doc := struct {
			APIVersion string        `yaml:"apiVersion"`
			Kind       string        `yaml:"kind"`
			Metadata   manifest.Meta `yaml:"metadata"`
			Spec       *yaml.Node    `yaml:"spec"`
		}{manifest.APIVersion, kind, manifest.Meta{Name: name}, &n}
		buf.WriteString("---\n")
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		_ = enc.Encode(doc)
		_ = enc.Close()
	}
	emit("Box", c.box, manifest.BoxSpec{Members: members})
	for _, w := range c.workloads {
		emit("Workload", w.Name, w.Spec)
	}
	for _, j := range c.cronJobs {
		emit("CronJob", j.Name, j.Spec)
	}
	for _, s := range c.services {
		emit("Service", s.Name, s.Spec)
	}
	for _, in := range c.ingresses {
		emit("Ingress", in.Name, in.Spec)
	}
	b.Manifest = buf.Bytes()

	for _, ref := range sortedKeys(c.secretKs) {
		k8s := c.secretKs[ref]
		if len(k8s) > 1 {
			c.note("Secrets %s all become Kontiner Secret %s; rename one of them", strings.Join(k8s, ", "), ref)
		}
		o, ok := c.secrets[k8s[0]]
		if !ok {
			b.MissingSecrets = append(b.MissingSecrets, ref)
			continue
		}
		data, err := o.secretData()
		if err != nil {
			c.note("%v", err)
			b.MissingSecrets = append(b.MissingSecrets, ref)
			continue
		}
		b.Secrets = append(b.Secrets, Secret{Name: ref, Data: data})
	}
	for _, v := range b.Volumes {
		c.note("Volume %s: holds the data of PVC %s%s; apply creates it empty on the node it picks (or create it first with kt volume create %s --node NODE), then copy the data in before the workload %s needs it",
			v.Name, v.Claim, map[bool]string{true: " (" + v.Size + ")"}[v.Size != ""], v.Name, v.Writer)
	}
	if len(members) == 0 {
		c.note("nothing in namespace %s converts to a Box member", c.ns)
	}
	b.Notes = c.notes
	if _, err := manifest.Parse(bytes.NewReader(b.Manifest)); err != nil {
		if me, ok := err.(*manifest.Error); ok {
			b.Problems = me.Problems
		} else {
			b.Problems = []string{err.Error()}
		}
	}
	return b
}

// prune drops zero values, which decode to the same thing, so the
// manifest only shows what was set. Rollout values are pointers: an
// explicit 0 differs from unset, so they stay.
func prune(n *yaml.Node) {
	keep := map[string]bool{"maxSurge": true, "maxUnavailable": true, "history": true}
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, ch := range n.Content {
			prune(ch)
		}
	case yaml.MappingNode:
		var out []*yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			prune(v)
			if !keep[k.Value] && zero(v) {
				continue
			}
			out = append(out, k, v)
		}
		n.Content = out
	}
}

func zero(v *yaml.Node) bool {
	switch v.Kind {
	case yaml.MappingNode, yaml.SequenceNode:
		return len(v.Content) == 0
	case yaml.ScalarNode:
		return (v.Tag == "!!str" && v.Value == "") || (v.Tag == "!!int" && v.Value == "0") ||
			(v.Tag == "!!float" && v.Value == "0") || (v.Tag == "!!bool" && v.Value == "false") || v.Tag == "!!null"
	}
	return false
}

// rewrite points Kubernetes Service addresses in a value at the Kontiner
// workload that serves them: NAME.NS.svc.cluster.local (and shorter
// forms) become the workload's DNS name, and a Service port becomes the
// port the instances listen on, since Kontiner DNS resolves to them.
func (c *conv) rewrite(where, s string) string {
	out := s
	for _, svc := range sortedKeys(c.targets) {
		t := c.targets[svc]
		hostRE := regexp.MustCompile(`(^|[^A-Za-z0-9.-])` + regexp.QuoteMeta(svc) +
			`(\.` + regexp.QuoteMeta(c.ns) + `(\.svc(\.cluster\.local)?)?)?(:([0-9]+))?([^A-Za-z0-9.-]|$)`)
		out = replaceAllOverlapping(hostRE, out, func(m []string) string {
			fq, port := m[2] != "", m[6]
			if !fq && port == "" {
				return m[0] // a bare word: maybe not the Service at all
			}
			host := t.workload
			if !fq && svc == t.workload {
				host = svc
			}
			p := ""
			if port != "" {
				p = ":" + port
				if n, err := strconv.Atoi(port); err == nil {
					if tp, ok := t.ports[n]; ok {
						p = ":" + strconv.Itoa(tp)
					}
				}
			}
			return m[1] + host + p + m[7]
		})
	}
	if out != s {
		c.note("%s: Kubernetes Service addresses in its env or files rewritten to Kontiner names and ports", where)
	}
	return out
}

// replaceAllOverlapping is ReplaceAllStringFunc with submatches, letting
// adjacent matches share the separator between them.
func replaceAllOverlapping(re *regexp.Regexp, s string, f func([]string) string) string {
	var b strings.Builder
	for {
		loc := re.FindStringSubmatchIndex(s)
		if loc == nil {
			b.WriteString(s)
			return b.String()
		}
		m := make([]string, len(loc)/2)
		for i := range m {
			if loc[2*i] >= 0 {
				m[i] = s[loc[2*i]:loc[2*i+1]]
			}
		}
		rep := f(m)
		// The trailing separator stays in s: the next match may start with it.
		tail := len(m[len(m)-1])
		b.WriteString(s[:loc[0]])
		b.WriteString(rep[:len(rep)-tail])
		s = s[loc[1]-tail:] // advances: a match holds at least the name
	}
}

// expand resolves $(VAR) from earlier env entries as Kubernetes does;
// $$(VAR) stays a literal $(VAR) and unknown names are left alone.
func expand(s string, vars map[string]string) string {
	if !strings.Contains(s, "$(") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '$' && i+1 < len(s) {
			if s[i+1] == '$' {
				b.WriteByte('$')
				i++
				continue
			}
			if s[i+1] == '(' {
				if end := strings.IndexByte(s[i+2:], ')'); end >= 0 {
					name := s[i+2 : i+2+end]
					if v, ok := vars[name]; ok {
						b.WriteString(v)
						i += 2 + end
						continue
					}
				}
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func expandAll(list []string, vars map[string]string) []string {
	if list == nil {
		return nil
	}
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = expand(s, vars)
	}
	return out
}

func runAs(pod, ct *securityContext) string {
	var uid, gid *int64
	for _, sc := range []*securityContext{pod, ct} {
		if sc == nil {
			continue
		}
		if sc.RunAsUser != nil {
			uid = sc.RunAsUser
		}
		if sc.RunAsGroup != nil {
			gid = sc.RunAsGroup
		}
	}
	switch {
	case uid == nil:
		return ""
	case gid == nil:
		return strconv.FormatInt(*uid, 10)
	}
	return fmt.Sprintf("%d:%d", *uid, *gid)
}

// normalizeImage names the registry, as Kontiner requires: nginx:1.27
// is docker.io/library/nginx:1.27.
func normalizeImage(img string) string {
	first, _, hasSlash := strings.Cut(img, "/")
	if hasSlash && (strings.ContainsAny(first, ".:") || first == "localhost") {
		return img
	}
	if !hasSlash {
		return "docker.io/library/" + img
	}
	return "docker.io/" + img
}

// k8sBytes parses a Kubernetes memory quantity (1.5Gi, 512M, 1e9, 128974848).
func k8sBytes(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	mult := map[string]float64{"Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "Ti": 1 << 40, "Pi": 1 << 50,
		"k": 1e3, "K": 1e3, "M": 1e6, "G": 1e9, "T": 1e12, "P": 1e15}
	for _, suf := range []string{"Ki", "Mi", "Gi", "Ti", "Pi", "k", "K", "M", "G", "T", "P"} {
		if strings.HasSuffix(s, suf) {
			f, err := strconv.ParseFloat(strings.TrimSuffix(s, suf), 64)
			if err != nil || f <= 0 {
				return 0, false
			}
			return int64(math.Ceil(f * mult[suf])), true
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f <= 0 {
		return 0, false
	}
	return int64(math.Ceil(f)), true
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

var notLabel = regexp.MustCompile(`[^a-z0-9-]+`)

// dnsLabel makes a Kubernetes name (up to 253 characters, dots allowed) a
// Kontiner name: a lowercase DNS label.
func dnsLabel(s string) string {
	s = notLabel.ReplaceAllString(strings.ToLower(s), "-")
	s = strings.Trim(s, "-")
	if s == "" {
		s = "x"
	}
	return trimLabel(s, 0)
}

// trimLabel cuts s to 63 characters, keeping its last keep characters.
func trimLabel(s string, keep int) string {
	if len(s) <= 63 {
		return s
	}
	return strings.TrimRight(s[:63-keep], "-") + s[len(s)-keep:]
}

// seconds writes a count of seconds as a Go duration: 3600 is 1h.
func seconds(n int) string {
	switch {
	case n%3600 == 0:
		return fmt.Sprintf("%dh", n/3600)
	case n%60 == 0:
		return fmt.Sprintf("%dm", n/60)
	}
	return fmt.Sprintf("%ds", n)
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
