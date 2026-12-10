package core

import (
	"context"
	"errors"
	"fmt"
	"io"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"capi-dashboard/internal/health"
	"capi-dashboard/internal/troubleshoot"
)

const (
	CAPIGroup    = "cluster.x-k8s.io"
	FieldManager = "capi-dashboard"
	ClusterLabel = "cluster.x-k8s.io/cluster-name"
	CPLabel      = "cluster.x-k8s.io/control-plane"
)

// Client is the access to the management cluster. Implemented by the real cluster (package kube)
// and by the demo mode (package mock).
type Client interface {
	// Reads (served from the informer cache)
	PreferredVersion(group string) (string, error)
	// Serves tells whether the API server serves a kind (e.g. a CRD installed after the hub connected).
	Serves(group, kind string) bool
	List(group, kind string) ([]*unstructured.Unstructured, error)
	Get(group, kind, namespace, name string) (*unstructured.Unstructured, error) // ErrNotFound if absent

	// Writes
	Patch(ctx context.Context, group, kind, namespace, name string, pt types.PatchType, data []byte) error
	Delete(ctx context.Context, group, kind, namespace, name string) error
	Apply(ctx context.Context, obj *unstructured.Unstructured, dryRun bool) error
	// Create creates an object (verb "create" only; ErrAlreadyExists-like errors are returned as is).
	Create(ctx context.Context, obj *unstructured.Unstructured) error

	// Misc
	Events(ctx context.Context, namespace, kind, name string) ([]Event, error)
	Kubeconfig(ctx context.Context, namespace, name string) ([]byte, error)
	// ManagementKubeconfig: a kubeconfig with the hub's own credentials for the management cluster (kubectl shell).
	ManagementKubeconfig(ctx context.Context) ([]byte, error)
	Workload(ctx context.Context, namespace, name string) (*Workload, error)
	// WorkloadEtcd: members, leader and health of the etcd of a workload cluster (kubeadm, stacked etcd).
	WorkloadEtcd(ctx context.Context, namespace, name string) (*Etcd, error)
	// WorkloadMetrics: capacity, requests and usage (Metrics Server) of the nodes and pods of a workload cluster.
	WorkloadMetrics(ctx context.Context, namespace, name string) (*Metrics, error)
	// WorkloadLogs: the last lines of a pod container of a workload cluster, through its kubeconfig.
	WorkloadLogs(ctx context.Context, namespace, name string, req LogRequest) (*Logs, error)
	// WorkloadSnapshot: what the troubleshooting reads from a workload cluster (nodes, pods, events, services…).
	WorkloadSnapshot(ctx context.Context, namespace, name string) (*troubleshoot.Snapshot, error)
	// NodeDebug runs a script on a node of a workload cluster (a short-lived privileged pod, deleted afterwards).
	NodeDebug(ctx context.Context, namespace, name string, req NodeDebugRequest) (*NodeDebugResult, error)
	// EtcdSnapshot streams a snapshot of the etcd of a workload cluster (kubeadm, stacked etcd) to w.
	EtcdSnapshot(ctx context.Context, namespace, name string, w io.Writer) (*SnapshotInfo, error)
	Management(ctx context.Context) (*Management, error)
	// ControllerArgs: the arguments of the first container of a Deployment (feature gates of a provider).
	ControllerArgs(ctx context.Context, namespace, name string) ([]string, error)
	Logs(ctx context.Context, req LogRequest) (*Logs, error)
}

var ErrNotFound = errors.New("not found")

// HTTPError carries an HTTP status code up to the server.
type HTTPError struct {
	Code int
	Msg  string
}

func (e *HTTPError) Error() string { return e.Msg }

func BadRequest(format string, a ...any) error {
	return &HTTPError{Code: 400, Msg: fmt.Sprintf(format, a...)}
}

type Replicas struct {
	Desired int64 `json:"desired"`
	Ready   int64 `json:"ready"`
}

type ClusterSummary struct {
	Management       string             `json:"management"` // management cluster (spoke) that owns this cluster
	Name             string             `json:"name"`
	Namespace        string             `json:"namespace"`
	UID              string             `json:"uid"`
	Phase            string             `json:"phase"`
	Health           string             `json:"health"`
	Message          string             `json:"message"`
	Paused           bool               `json:"paused"`
	ClusterClass     string             `json:"clusterClass"`
	Version          string             `json:"version"`
	Versions         []string           `json:"versions"`
	InfraKind        string             `json:"infraKind"`
	ControlPlaneKind string             `json:"controlPlaneKind"`
	Endpoint         string             `json:"endpoint"`
	ControlPlane     Replicas           `json:"controlPlane"`
	Workers          Replicas           `json:"workers"`
	Labels           map[string]string  `json:"labels"`
	Annotations      map[string]string  `json:"-"` // read by the hub (backup policy), not sent to the UI
	Created          string             `json:"created"`
	Deleting         bool               `json:"deleting"`
	Conditions       []health.Condition `json:"conditions"`
	// NoCNI: nodes are NotReady because no network plugin is installed (pods such as CoreDNS stay Pending).
	NoCNI bool `json:"noCni,omitempty"`
	// CNIInstalling: the same symptom on a cluster whose CNI is on its way (Helm CNI labels, "Calico v3.33.1"):
	// the nodes become Ready once the Add-on Provider for Helm has installed it.
	CNIInstalling string `json:"cniInstalling,omitempty"`
	// CNI: the network plugin the console installed with Helm (nil otherwise).
	CNI *ClusterCNI `json:"cni,omitempty"`
	// CertificatesExpiry: earliest expiry of the control plane's certificates (RFC 3339), and the days left.
	CertificatesExpiry   string `json:"certificatesExpiry,omitempty"`
	CertificatesDaysLeft *int   `json:"certificatesDaysLeft,omitempty"`
}

type TreeNode struct {
	ID         string   `json:"id"`
	Parents    []string `json:"parents"`
	Kind       string   `json:"kind"`
	APIVersion string   `json:"apiVersion"`
	Name       string   `json:"name"`
	Namespace  string   `json:"namespace"`
	Health     string   `json:"health"`
	Message    string   `json:"message"`
	Info       string   `json:"info"`
	Scalable   bool     `json:"scalable"`
	Version    string   `json:"version,omitempty"`
	Created    string   `json:"created,omitempty"`
}

type Tree struct {
	Cluster ClusterSummary `json:"cluster"`
	Nodes   []TreeNode     `json:"nodes"`
	// AutoRepair: the MachineHealthChecks of the control plane and of each MachineDeployment.
	AutoRepair []AutoRepair `json:"autoRepair"`
	// Certificates of the control plane (expiry, automatic renewal).
	Certificates Certificates `json:"certificates"`
}

type Event struct {
	Namespace string `json:"namespace,omitempty"`
	Object    string `json:"object,omitempty"`
	Type      string `json:"type"`
	Reason    string `json:"reason"`
	Message   string `json:"message"`
	Count     int32  `json:"count"`
	Last      string `json:"last"`
	Source    string `json:"source"`
}

// NodeDebugRequest: the script to run on a node, in a pod of Namespace with Image (its chroot command is used).
type NodeDebugRequest struct {
	Node, Check, Script, Image, Namespace, User string
}

// NodeDebugResult: the output of a node debug run, and what happened to its pod.
type NodeDebugResult struct {
	Node       string `json:"node"`
	Pod        string `json:"pod"`
	Namespace  string `json:"namespace"`
	Image      string `json:"image"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr,omitempty"`
	ExitCode   int    `json:"exitCode"`
	DurationMs int64  `json:"durationMs"`
	Removed    bool   `json:"removed"`
}

type Workload struct {
	Server string         `json:"server"`
	Nodes  []WorkloadNode `json:"nodes"`
	Pods   []WorkloadPod  `json:"pods"`
}

type WorkloadNode struct {
	Name    string `json:"name"`
	Roles   string `json:"roles"`
	Ready   bool   `json:"ready"`
	Version string `json:"version"`
	OS      string `json:"os"`
	Runtime string `json:"runtime"`
	IP      string `json:"ip"`
	CPU     string `json:"cpu"`
	Memory  string `json:"memory"`
	Created string `json:"created"`
}

type WorkloadPod struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Phase     string `json:"phase"`
	Node      string `json:"node"`
	Restarts  int32  `json:"restarts"`
	Ready     string `json:"ready"`
}

type ClusterClass struct {
	Name          string     `json:"name"`
	Namespace     string     `json:"namespace"`
	WorkerClasses []string   `json:"workerClasses"`
	PoolClasses   []string   `json:"poolClasses"`
	Variables     []Variable `json:"variables"`
	InfraKind     string     `json:"infraKind"` // kind of the infrastructure cluster template, e.g. DockerClusterTemplate
	// ClusterLabels: labels the console puts on the clusters it creates from this class (annotation
	// capi-dashboard.io/cluster-labels, "key=value,key2=value2"), e.g. to select them for add-ons (HelmChartProxy).
	ClusterLabels map[string]string `json:"clusterLabels,omitempty"`
	// Description: annotation capi-dashboard.io/description, shown in the create form.
	Description string `json:"description,omitempty"`
}

type Variable struct {
	Name     string         `json:"name"`
	Required bool           `json:"required"`
	Schema   map[string]any `json:"schema,omitempty"`
}

type ClusterClasses struct {
	ClusterAPIVersion string         `json:"clusterApiVersion"`
	Classes           []ClusterClass `json:"classes"`
	// CNIs offered on the management cluster (see CNIOption), to choose from when creating a cluster.
	CNIs []CNIOption `json:"cnis"`
	// HelmAddons: the Cluster API Add-on Provider for Helm is installed (CNIs of the catalog, any version).
	HelmAddons bool `json:"helmAddons"`
	// Topology: whether Cluster API creates clusters from a ClusterClass (feature gate ClusterTopology).
	Topology *TopologyCheck `json:"topology,omitempty"`
}

// CNIOption is a network plugin the platform team offers, as a ClusterResourceSet labelled
// capi-dashboard.io/addon=cni: a Cluster with the labels of its clusterSelector gets it installed by Cluster API.
// A ClusterResourceSet only applies to the clusters of its own namespace.
type CNIOption struct {
	Name        string            `json:"name"`        // the ClusterResourceSet
	Namespace   string            `json:"namespace"`   // and its namespace (= the namespace of the clusters)
	DisplayName string            `json:"displayName"` // annotation capi-dashboard.io/display-name
	Description string            `json:"description,omitempty"`
	Labels      map[string]string `json:"labels"`            // labels to put on the Cluster
	PodCIDR     string            `json:"podCidr,omitempty"` // annotation capi-dashboard.io/pod-cidr: pod CIDR it expects
	Default     bool              `json:"default,omitempty"` // annotation capi-dashboard.io/default: "true"
}

type Provider struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Type      string `json:"type"`
	Provider  string `json:"provider"`
	Version   string `json:"version"`
}

type Target struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

type Result struct {
	Message string `json:"message"`
}

// Management describes the state of the management cluster itself.
type Management struct {
	Context           string         `json:"context"`
	Server            string         `json:"server"`
	KubernetesVersion string         `json:"kubernetesVersion"`
	CAPIAPIVersion    string         `json:"capiApiVersion"`
	LatencyMs         int64          `json:"latencyMs"`
	Health            string         `json:"health"`
	Problems          []string       `json:"problems"`
	Nodes             []WorkloadNode `json:"nodes"`
	Components        []Component    `json:"components"`
	Counts            Counts         `json:"counts"`
	CheckedAt         string         `json:"checkedAt"`

	// Deep diagnostics (nil / empty when not available).
	APIServer    *APIServerStatus  `json:"apiServer,omitempty"`
	ControlPlane []ControlPlanePod `json:"controlPlane"`
	Etcd         *Etcd             `json:"etcd,omitempty"`
	Leaders      []Leader          `json:"leaders"`
	Webhooks     []Webhook         `json:"webhooks"`
	Warnings     []Event           `json:"warnings"`
}

// APIServerStatus comes from /readyz?verbose, the serving certificate and the apiserver identity leases.
type APIServerStatus struct {
	Ready         bool       `json:"ready"`
	Checks        []APICheck `json:"checks"`
	Error         string     `json:"error,omitempty"`
	CertSubject   string     `json:"certSubject,omitempty"`
	CertIssuer    string     `json:"certIssuer,omitempty"`
	CertNotAfter  string     `json:"certNotAfter,omitempty"`
	CertDaysLeft  int        `json:"certDaysLeft"`
	LiveInstances int        `json:"liveInstances"` // API servers with a fresh identity lease
	Instances     int        `json:"instances"`     // kube-apiserver pods (0 if not visible)
}

type APICheck struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
}

// ControlPlanePod is a static control plane pod (kubeadm: etcd, kube-apiserver, kube-controller-manager, kube-scheduler).
type ControlPlanePod struct {
	Component string `json:"component"`
	Node      string `json:"node"`
	Pod       string `json:"pod"`
	Namespace string `json:"namespace"`
	Ready     bool   `json:"ready"`
	Restarts  int32  `json:"restarts"`
	Reason    string `json:"reason,omitempty"`
	Stale     bool   `json:"stale"` // the node is not ready: this status is the last one reported
	Leader    bool   `json:"leader"`
	Version   string `json:"version"`
	Created   string `json:"created"`
}

type Etcd struct {
	Visible        bool         `json:"visible"` // false: external / managed etcd
	Message        string       `json:"message,omitempty"`
	Health         string       `json:"health"`
	ClusterID      string       `json:"clusterId,omitempty"`
	Version        string       `json:"version,omitempty"`
	Leader         string       `json:"leader,omitempty"`
	Members        []EtcdMember `json:"members"`
	Healthy        int          `json:"healthy"`
	Quorum         int          `json:"quorum"`
	FaultTolerance int          `json:"faultTolerance"`
	CheckedAt      string       `json:"checkedAt,omitempty"`
	// Problems: set for a workload cluster (a management cluster reports them with its other problems).
	Problems []string `json:"problems,omitempty"`
}

type EtcdMember struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Pod              string   `json:"pod,omitempty"`
	Node             string   `json:"node,omitempty"`
	PodIP            string   `json:"podIp,omitempty"`
	ClientURL        string   `json:"clientUrl"`
	PeerURL          string   `json:"peerUrl"`
	Reachable        bool     `json:"reachable"`
	Healthy          bool     `json:"healthy"`
	IsLeader         bool     `json:"isLeader"`
	Learner          bool     `json:"learner"`
	Version          string   `json:"version,omitempty"`
	DBSize           int64    `json:"dbSize"`
	DBSizeInUse      int64    `json:"dbSizeInUse"`
	DBQuota          int64    `json:"dbQuota"`
	RaftTerm         uint64   `json:"raftTerm"`
	RaftIndex        uint64   `json:"raftIndex"`
	RaftAppliedIndex uint64   `json:"raftAppliedIndex"`
	LeaderSeen       string   `json:"leaderSeen,omitempty"` // leader according to this member
	Took             string   `json:"took,omitempty"`
	Alarms           []string `json:"alarms"`
	Error            string   `json:"error,omitempty"`
	Warnings         []string `json:"warnings"`
}

// Leader is a leader-election Lease.
type Leader struct {
	Namespace   string `json:"namespace"`
	Lease       string `json:"lease"`
	Component   string `json:"component"`
	Holder      string `json:"holder"`
	Pod         string `json:"pod,omitempty"`
	Renewed     string `json:"renewed,omitempty"`
	Acquired    string `json:"acquired,omitempty"`
	DurationSec int32  `json:"durationSec"`
	Transitions int32  `json:"transitions"`
	Stale       bool   `json:"stale"`
}

// Webhook is an admission webhook configuration served by a CAPI provider or cert-manager.
type Webhook struct {
	Kind          string   `json:"kind"` // Validating | Mutating
	Name          string   `json:"name"`
	Count         int      `json:"count"`
	Services      []string `json:"services"`
	Endpoints     int      `json:"endpoints"` // ready endpoints behind the services
	CABundle      bool     `json:"caBundle"`
	FailurePolicy string   `json:"failurePolicy"`
	Health        string   `json:"health"`
	Message       string   `json:"message,omitempty"`
}

// Logs of one pod container.
type Logs struct {
	Namespace  string   `json:"namespace"`
	Pod        string   `json:"pod"`
	Container  string   `json:"container"`
	Containers []string `json:"containers"`
	Previous   bool     `json:"previous"`
	Text       string   `json:"text"`
	Truncated  bool     `json:"truncated"`
}

type LogRequest struct {
	Namespace, Pod, Container string
	Tail                      int64
	Previous                  bool
}

type Counts struct {
	Clusters       int `json:"clusters"`
	Machines       int `json:"machines"`
	MachinesReady  int `json:"machinesReady"`
	ClusterClasses int `json:"clusterClasses"`
}

// Component is a CAPI provider (or cert-manager) and its controllers.
type Component struct {
	Name        string       `json:"name"`
	Namespace   string       `json:"namespace"`
	Type        string       `json:"type"`
	Provider    string       `json:"provider"`
	Version     string       `json:"version"`
	Health      string       `json:"health"`
	Message     string       `json:"message"`
	Controllers []Controller `json:"controllers"`
}

type Controller struct {
	Name    string          `json:"name"`
	Health  string          `json:"health"`
	Image   string          `json:"image"`
	Desired int32           `json:"desired"`
	Ready   int32           `json:"ready"`
	Updated int32           `json:"updated"`
	Pods    []ControllerPod `json:"pods"`
}

type ControllerPod struct {
	Name     string `json:"name"`
	Phase    string `json:"phase"`
	Ready    string `json:"ready"`
	Restarts int32  `json:"restarts"`
	Reason   string `json:"reason,omitempty"`
	Node     string `json:"node"`
	Created  string `json:"created"`
	Leader   bool   `json:"leader"`
}

// SnapshotInfo describes an etcd snapshot taken from a workload cluster.
type SnapshotInfo struct {
	Member   string `json:"member"` // node of the etcd member it was read from
	Version  string `json:"version,omitempty"`
	Revision int64  `json:"revision,omitempty"`
	Size     int64  `json:"size"`
}
