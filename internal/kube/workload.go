package kube

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"capi-dashboard/internal/core"
	"capi-dashboard/internal/troubleshoot"
)

// Workload connects to the workload cluster through its kubeconfig secret and lists nodes and pods.
func (c *Client) Workload(ctx context.Context, ns, name string) (*core.Workload, error) {
	kc, err := c.Kubeconfig(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kc)
	if err != nil {
		return nil, err
	}
	cfg.Timeout = 8 * time.Second
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("connecting to the workload cluster (%s): %w", cfg.Host, err)
	}
	pods, err := cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	w := &core.Workload{Server: cfg.Host, Nodes: []core.WorkloadNode{}, Pods: []core.WorkloadPod{}}
	for _, n := range nodes.Items {
		w.Nodes = append(w.Nodes, nodeSummary(n))
	}
	for _, p := range pods.Items {
		var restarts int32
		ready := 0
		for _, cs := range p.Status.ContainerStatuses {
			restarts += cs.RestartCount
			if cs.Ready {
				ready++
			}
		}
		w.Pods = append(w.Pods, core.WorkloadPod{Namespace: p.Namespace, Name: p.Name, Phase: string(p.Status.Phase),
			Node: p.Spec.NodeName, Restarts: restarts, Ready: fmt.Sprintf("%d/%d", ready, len(p.Spec.Containers))})
	}
	return w, nil
}

// nodeSummary turns a Node into a displayable summary (used for workload clusters and the management cluster).
func nodeSummary(n corev1.Node) core.WorkloadNode {
	var roles []string
	for l := range n.Labels {
		if strings.HasPrefix(l, "node-role.kubernetes.io/") {
			roles = append(roles, strings.TrimPrefix(l, "node-role.kubernetes.io/"))
		}
	}
	if len(roles) == 0 {
		roles = []string{"worker"}
	}
	wn := core.WorkloadNode{
		Name: n.Name, Roles: strings.Join(roles, ","), Version: n.Status.NodeInfo.KubeletVersion,
		OS: n.Status.NodeInfo.OSImage, Runtime: n.Status.NodeInfo.ContainerRuntimeVersion,
		CPU: n.Status.Capacity.Cpu().String(), Memory: n.Status.Capacity.Memory().String(),
		Created: n.CreationTimestamp.UTC().Format(time.RFC3339),
	}
	for _, cond := range n.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			wn.Ready = cond.Status == corev1.ConditionTrue
		}
	}
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			wn.IP = a.Address
		}
	}
	return wn
}

// WorkloadEtcd queries the etcd of a workload cluster (kubeadm stacked etcd: static pods in kube-system) through
// its kubeconfig: read-only etcdctl commands in each etcd pod, as for the management clusters. Cached 10 s.
func (c *Client) WorkloadEtcd(ctx context.Context, ns, name string) (*core.Etcd, error) {
	key := ns + "/" + name
	c.etcdMu.Lock()
	if e, ok := c.workloadEtcd[key]; ok && time.Since(e.at) < 10*time.Second {
		c.etcdMu.Unlock()
		cp := *e.etcd
		return &cp, nil
	}
	c.etcdMu.Unlock()

	kc, err := c.Kubeconfig(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kc)
	if err != nil {
		return nil, err
	}
	cfg.Timeout = 15 * time.Second
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("connecting to the workload cluster (%s): %w", cfg.Host, err)
	}
	ready := map[string]bool{}
	for _, n := range nodes.Items {
		for _, cond := range n.Status.Conditions {
			if cond.Type == corev1.NodeReady {
				ready[n.Name] = cond.Status == corev1.ConditionTrue
			}
		}
	}
	pods, err := cs.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{LabelSelector: "component=etcd"})
	if err != nil {
		return nil, err
	}
	e := queryEtcd(ctx, podExec(cfg, cs), pods.Items, ready)
	problems, notes := e.Assess()
	e.Problems = append(problems, notes...)

	c.etcdMu.Lock()
	if c.workloadEtcd == nil {
		c.workloadEtcd = map[string]cachedEtcd{}
	}
	c.workloadEtcd[key] = cachedEtcd{etcd: e, at: time.Now()}
	c.etcdMu.Unlock()
	cp := *e
	return &cp, nil
}

type cachedEtcd struct {
	etcd *core.Etcd
	at   time.Time
}

// WorkloadMetrics: capacity, requests and (with the Metrics Server) usage of the nodes and pods of a workload
// cluster, through its kubeconfig.
func (c *Client) WorkloadMetrics(ctx context.Context, ns, name string) (*core.Metrics, error) {
	kc, err := c.Kubeconfig(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kc)
	if err != nil {
		return nil, err
	}
	cfg.Timeout = 10 * time.Second
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("connecting to the workload cluster (%s): %w", cfg.Host, err)
	}
	pods, err := cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var nodeUsage, podUsage map[string]core.Usage
	msg := ""
	type item struct {
		Metadata   struct{ Name, Namespace string } `json:"metadata"`
		Usage      struct{ CPU, Memory string }     `json:"usage"`
		Containers []struct {
			Usage struct{ CPU, Memory string } `json:"usage"`
		} `json:"containers"`
	}
	var nm struct{ Items []item }
	raw, err := cs.CoreV1().RESTClient().Get().AbsPath("/apis/metrics.k8s.io/v1beta1/nodes").DoRaw(ctx)
	if err == nil {
		err = json.Unmarshal(raw, &nm)
	}
	if err != nil {
		msg = "No usage: the Metrics Server does not answer in this cluster (install it from the Add-ons tab)."
		if !apierrors.IsNotFound(err) && !strings.Contains(err.Error(), "the server could not find the requested resource") {
			msg += " " + err.Error()
		}
	} else {
		nodeUsage = map[string]core.Usage{}
		for _, it := range nm.Items {
			nodeUsage[it.Metadata.Name] = core.Usage{CPU: core.ParseQuantity(it.Usage.CPU, true), Memory: core.ParseQuantity(it.Usage.Memory, false)}
		}
		var pm struct{ Items []item }
		if raw, err := cs.CoreV1().RESTClient().Get().AbsPath("/apis/metrics.k8s.io/v1beta1/pods").DoRaw(ctx); err == nil && json.Unmarshal(raw, &pm) == nil {
			podUsage = map[string]core.Usage{}
			for _, it := range pm.Items {
				var u core.Usage
				for _, ct := range it.Containers {
					u.CPU += core.ParseQuantity(ct.Usage.CPU, true)
					u.Memory += core.ParseQuantity(ct.Usage.Memory, false)
				}
				podUsage[it.Metadata.Namespace+"/"+it.Metadata.Name] = u
			}
		}
	}
	m := core.BuildMetrics(nodes.Items, pods.Items, nodeUsage, podUsage, 25)
	m.Message = msg
	return m, nil
}

// WorkloadLogs reads the logs of a pod container of a workload cluster through its kubeconfig. Which namespaces a
// user may read is decided by the server (role on the environment).
func (c *Client) WorkloadLogs(ctx context.Context, ns, name string, r core.LogRequest) (*core.Logs, error) {
	kc, err := c.Kubeconfig(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kc)
	if err != nil {
		return nil, err
	}
	cfg.Timeout = 20 * time.Second
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	return podLogs(ctx, cs, r)
}

// WorkloadSnapshot reads what the troubleshooting needs from a workload cluster, through its kubeconfig: nodes,
// pods, events, services and their endpoint slices, volume claims, network policies. A list that fails is noted
// in Errors; a cluster that cannot be reached at all is noted in Unreachable.
func (c *Client) WorkloadSnapshot(ctx context.Context, ns, name string) (*troubleshoot.Snapshot, error) {
	kc, err := c.Kubeconfig(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kc)
	if err != nil {
		return nil, err
	}
	cfg.Timeout = 15 * time.Second
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	s := &troubleshoot.Snapshot{}
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		s.Unreachable = err.Error()
		return s, nil
	}
	s.Nodes = nodes.Items
	note := func(what string, err error) {
		if err != nil {
			s.Errors = append(s.Errors, what+": "+err.Error())
		}
	}
	if l, err := cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{}); err == nil {
		s.Pods = l.Items
	} else {
		note("pods", err)
	}
	if l, err := cs.CoreV1().Events("").List(ctx, metav1.ListOptions{FieldSelector: "type=Warning"}); err == nil {
		s.Events = l.Items
	} else {
		note("events", err)
	}
	if l, err := cs.CoreV1().Services("").List(ctx, metav1.ListOptions{}); err == nil {
		s.Services = l.Items
	} else {
		note("services", err)
	}
	if l, err := cs.DiscoveryV1().EndpointSlices("").List(ctx, metav1.ListOptions{}); err == nil {
		s.EndpointSlices = l.Items
	} else {
		note("endpoint slices", err)
		s.Services = nil // without the endpoints, every service would look empty
	}
	if l, err := cs.CoreV1().PersistentVolumeClaims("").List(ctx, metav1.ListOptions{}); err == nil {
		s.PVCs = l.Items
	} else {
		note("volume claims", err)
	}
	if l, err := cs.NetworkingV1().NetworkPolicies("").List(ctx, metav1.ListOptions{}); err == nil {
		s.NetworkPolicies = l.Items
	} else {
		note("network policies", err)
	}
	return s, nil
}
