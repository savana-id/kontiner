package k8smigrate

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"

	"go.yaml.in/yaml/v3"
)

// The subset of the Kubernetes API the converter reads. Decoding is
// lenient: fields Kontiner has no use for are ignored (and, where they
// change behavior, reported by the converter).

type meta struct {
	Name        string            `yaml:"name"`
	Namespace   string            `yaml:"namespace"`
	Labels      map[string]string `yaml:"labels"`
	Annotations map[string]string `yaml:"annotations"`
}

type object struct {
	APIVersion string            `yaml:"apiVersion"`
	Kind       string            `yaml:"kind"`
	Metadata   meta              `yaml:"metadata"`
	Spec       yaml.Node         `yaml:"spec"`
	Data       map[string]string `yaml:"data"`
	StringData map[string]string `yaml:"stringData"`
	BinaryData map[string]string `yaml:"binaryData"`
	Type       string            `yaml:"type"`
	Items      []yaml.Node       `yaml:"items"` // kind: List
}

// intOrString is a Kubernetes IntOrString (ports, rollout percentages).
type intOrString struct {
	Int int
	Str string
	Set bool
}

func (v *intOrString) UnmarshalYAML(n *yaml.Node) error {
	v.Set = true
	if i, err := strconv.Atoi(n.Value); err == nil && n.Tag != "!!str" {
		v.Int = i
		return nil
	}
	v.Str = n.Value
	return nil
}

type podTemplate struct {
	Metadata meta    `yaml:"metadata"`
	Spec     podSpec `yaml:"spec"`
}

type podSpec struct {
	Containers       []container             `yaml:"containers"`
	InitContainers   []container             `yaml:"initContainers"`
	Volumes          []podVolume             `yaml:"volumes"`
	SecurityContext  *securityContext        `yaml:"securityContext"`
	HostNetwork      bool                    `yaml:"hostNetwork"`
	ImagePullSecrets []struct{ Name string } `yaml:"imagePullSecrets"`
	NodeSelector     map[string]string       `yaml:"nodeSelector"`
	Affinity         yaml.Node               `yaml:"affinity"`
	Tolerations      []yaml.Node             `yaml:"tolerations"`
	ServiceAccount   string                  `yaml:"serviceAccountName"`
}

type securityContext struct {
	RunAsUser  *int64 `yaml:"runAsUser"`
	RunAsGroup *int64 `yaml:"runAsGroup"`
	Privileged *bool  `yaml:"privileged"`
}

type container struct {
	Name            string           `yaml:"name"`
	Image           string           `yaml:"image"`
	Command         []string         `yaml:"command"`
	Args            []string         `yaml:"args"`
	WorkingDir      string           `yaml:"workingDir"`
	Env             []envVar         `yaml:"env"`
	EnvFrom         []envFrom        `yaml:"envFrom"`
	Ports           []containerPort  `yaml:"ports"`
	Resources       resources        `yaml:"resources"`
	ReadinessProbe  *probe           `yaml:"readinessProbe"`
	LivenessProbe   *probe           `yaml:"livenessProbe"`
	StartupProbe    *probe           `yaml:"startupProbe"`
	VolumeMounts    []volumeMount    `yaml:"volumeMounts"`
	SecurityContext *securityContext `yaml:"securityContext"`
}

type containerPort struct {
	Name          string `yaml:"name"`
	ContainerPort int    `yaml:"containerPort"`
	Protocol      string `yaml:"protocol"`
}

type resources struct {
	Requests map[string]string `yaml:"requests"`
	Limits   map[string]string `yaml:"limits"`
}

type probe struct {
	HTTPGet *struct {
		Path string      `yaml:"path"`
		Port intOrString `yaml:"port"`
	} `yaml:"httpGet"`
	TCPSocket *yaml.Node `yaml:"tcpSocket"`
	Exec      *yaml.Node `yaml:"exec"`
	GRPC      *yaml.Node `yaml:"grpc"`
}

type keyRef struct {
	Name     string `yaml:"name"`
	Key      string `yaml:"key"`
	Optional bool   `yaml:"optional"`
}

type envVar struct {
	Name      string `yaml:"name"`
	Value     string `yaml:"value"`
	ValueFrom *struct {
		ConfigMapKeyRef *keyRef `yaml:"configMapKeyRef"`
		SecretKeyRef    *keyRef `yaml:"secretKeyRef"`
		FieldRef        *struct {
			FieldPath string `yaml:"fieldPath"`
		} `yaml:"fieldRef"`
		ResourceFieldRef *yaml.Node `yaml:"resourceFieldRef"`
	} `yaml:"valueFrom"`
}

type envFrom struct {
	Prefix       string  `yaml:"prefix"`
	ConfigMapRef *keyRef `yaml:"configMapRef"`
	SecretRef    *keyRef `yaml:"secretRef"`
}

type volumeMount struct {
	Name      string `yaml:"name"`
	MountPath string `yaml:"mountPath"`
	SubPath   string `yaml:"subPath"`
	ReadOnly  bool   `yaml:"readOnly"`
}

type keyToPath struct {
	Key  string `yaml:"key"`
	Path string `yaml:"path"`
}

type podVolume struct {
	Name                  string `yaml:"name"`
	PersistentVolumeClaim *struct {
		ClaimName string `yaml:"claimName"`
	} `yaml:"persistentVolumeClaim"`
	ConfigMap *struct {
		Name  string      `yaml:"name"`
		Items []keyToPath `yaml:"items"`
	} `yaml:"configMap"`
	Secret *struct {
		SecretName string      `yaml:"secretName"`
		Items      []keyToPath `yaml:"items"`
	} `yaml:"secret"`
	EmptyDir *yaml.Node `yaml:"emptyDir"`
	HostPath *yaml.Node `yaml:"hostPath"`
}

type rollingUpdate struct {
	MaxSurge       intOrString `yaml:"maxSurge"`
	MaxUnavailable intOrString `yaml:"maxUnavailable"`
}

type workloadSpec struct {
	Replicas *int        `yaml:"replicas"`
	Template podTemplate `yaml:"template"`
	Strategy struct {    // Deployment
		Type          string         `yaml:"type"`
		RollingUpdate *rollingUpdate `yaml:"rollingUpdate"`
	} `yaml:"strategy"`
	VolumeClaimTemplates []struct { // StatefulSet
		Metadata meta `yaml:"metadata"`
		Spec     struct {
			Resources resources `yaml:"resources"`
		} `yaml:"spec"`
	} `yaml:"volumeClaimTemplates"`
}

type serviceSpec struct {
	Type         string            `yaml:"type"`
	ClusterIP    string            `yaml:"clusterIP"`
	Selector     map[string]string `yaml:"selector"`
	ExternalName string            `yaml:"externalName"`
	Ports        []struct {
		Name        string      `yaml:"name"`
		Protocol    string      `yaml:"protocol"`
		AppProtocol string      `yaml:"appProtocol"`
		Port        int         `yaml:"port"`
		TargetPort  intOrString `yaml:"targetPort"`
		NodePort    int         `yaml:"nodePort"`
	} `yaml:"ports"`
}

type ingressBackend struct {
	Service *struct {
		Name string `yaml:"name"`
		Port struct {
			Number int    `yaml:"number"`
			Name   string `yaml:"name"`
		} `yaml:"port"`
	} `yaml:"service"`
	ServiceName string      `yaml:"serviceName"` // extensions/v1beta1
	ServicePort intOrString `yaml:"servicePort"`
}

type ingressSpec struct {
	DefaultBackend *ingressBackend `yaml:"defaultBackend"`
	Backend        *ingressBackend `yaml:"backend"`
	TLS            []struct {
		Hosts      []string `yaml:"hosts"`
		SecretName string   `yaml:"secretName"`
	} `yaml:"tls"`
	Rules []struct {
		Host string `yaml:"host"`
		HTTP *struct {
			Paths []struct {
				Path     string         `yaml:"path"`
				PathType string         `yaml:"pathType"`
				Backend  ingressBackend `yaml:"backend"`
			} `yaml:"paths"`
		} `yaml:"http"`
	} `yaml:"rules"`
}

type cronJobSpec struct {
	Schedule                   string `yaml:"schedule"`
	TimeZone                   string `yaml:"timeZone"`
	ConcurrencyPolicy          string `yaml:"concurrencyPolicy"`
	StartingDeadlineSeconds    *int   `yaml:"startingDeadlineSeconds"`
	Suspend                    bool   `yaml:"suspend"`
	SuccessfulJobsHistoryLimit *int   `yaml:"successfulJobsHistoryLimit"`
	JobTemplate                struct {
		Spec struct {
			ActiveDeadlineSeconds *int        `yaml:"activeDeadlineSeconds"`
			Template              podTemplate `yaml:"template"`
		} `yaml:"spec"`
	} `yaml:"jobTemplate"`
}

type hpaSpec struct {
	ScaleTargetRef struct {
		Kind string `yaml:"kind"`
		Name string `yaml:"name"`
	} `yaml:"scaleTargetRef"`
	MinReplicas                    *int `yaml:"minReplicas"`
	MaxReplicas                    int  `yaml:"maxReplicas"`
	TargetCPUUtilizationPercentage *int `yaml:"targetCPUUtilizationPercentage"` // v1
	Metrics                        []struct {
		Type     string `yaml:"type"`
		Resource *struct {
			Name   string `yaml:"name"`
			Target struct {
				AverageUtilization *int `yaml:"averageUtilization"`
			} `yaml:"target"`
		} `yaml:"resource"`
	} `yaml:"metrics"`
}

type pvcSpec struct {
	Resources resources `yaml:"resources"`
}

// decodeAll reads every object of a multi-document YAML stream, flattening
// `kind: List` (what `kubectl get -o yaml` prints).
func decodeAll(r io.Reader, source string) ([]object, error) {
	dec := yaml.NewDecoder(r)
	var out []object
	for i := 1; ; i++ {
		var n yaml.Node
		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s: document %d: %w", source, i, err)
		}
		objs, err := decodeNode(&n)
		if err != nil {
			return nil, fmt.Errorf("%s: document %d: %w", source, i, err)
		}
		out = append(out, objs...)
	}
}

func decodeNode(n *yaml.Node) ([]object, error) {
	var o object
	if err := n.Decode(&o); err != nil {
		return nil, err
	}
	if o.Kind == "" {
		return nil, nil // empty document
	}
	if o.Kind != "List" && !(len(o.Kind) > 4 && o.Kind[len(o.Kind)-4:] == "List" && len(o.Items) > 0) {
		return []object{o}, nil
	}
	var out []object
	for i := range o.Items {
		objs, err := decodeNode(&o.Items[i])
		if err != nil {
			return nil, err
		}
		out = append(out, objs...)
	}
	return out, nil
}

func (o object) spec(v any) error {
	if o.Spec.Kind == 0 {
		return nil
	}
	return o.Spec.Decode(v)
}

// secretData returns a Secret's keys and values, decoded.
func (o object) secretData() (map[string][]byte, error) {
	out := map[string][]byte{}
	for k, v := range o.Data {
		b, err := base64.StdEncoding.DecodeString(string(bytes.TrimSpace([]byte(v))))
		if err != nil {
			return nil, fmt.Errorf("Secret %s: key %s is not base64", o.Metadata.Name, k)
		}
		out[k] = b
	}
	for k, v := range o.StringData {
		out[k] = []byte(v)
	}
	return out, nil
}
