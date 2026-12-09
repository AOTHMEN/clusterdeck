package core

import (
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Metrics and capacity of a workload cluster: what its nodes can give (allocatable), what the pods reserve
// (requests) and, when the Metrics Server is installed, what they use now.

// SaturationPercent: usage (or requests) of a node above which it is reported.
const SaturationPercent = 90

type Metrics struct {
	// Usage: the Metrics Server answers (metrics.k8s.io). Without it, only allocatable and requests are known.
	Usage     bool           `json:"usage"`
	Message   string         `json:"message,omitempty"`
	CheckedAt string         `json:"checkedAt"`
	Nodes     []NodeMetrics  `json:"nodes"`
	Total     NodeMetrics    `json:"total"`
	TopPods   []PodMetrics   `json:"topPods"`
	Problems  []string       `json:"problems"`
	ByNs      []NsMetrics    `json:"namespaces"`
	Saturated map[string]int `json:"-"` // node → highest percent (CPU or memory usage, else requests) ≥ SaturationPercent
}

// NodeMetrics: CPU in millicores, memory in bytes. Usage -1: unknown.
type NodeMetrics struct {
	Name        string   `json:"name"`
	Roles       string   `json:"roles,omitempty"`
	Ready       bool     `json:"ready"`
	CPU         int64    `json:"cpu"` // allocatable
	Memory      int64    `json:"memory"`
	CPUUsage    int64    `json:"cpuUsage"`
	MemoryUsage int64    `json:"memoryUsage"`
	CPURequests int64    `json:"cpuRequests"`
	MemRequests int64    `json:"memoryRequests"`
	CPULimits   int64    `json:"cpuLimits"`
	MemLimits   int64    `json:"memoryLimits"`
	Pods        int      `json:"pods"`
	PodCapacity int64    `json:"podCapacity"`
	Pressure    []string `json:"pressure,omitempty"` // MemoryPressure, DiskPressure, PIDPressure
}

type PodMetrics struct {
	Namespace   string `json:"namespace"`
	Name        string `json:"name"`
	Node        string `json:"node"`
	CPUUsage    int64  `json:"cpuUsage"`
	MemoryUsage int64  `json:"memoryUsage"`
	CPURequests int64  `json:"cpuRequests"`
	MemRequests int64  `json:"memoryRequests"`
}

type NsMetrics struct {
	Namespace   string `json:"namespace"`
	Pods        int    `json:"pods"`
	CPUUsage    int64  `json:"cpuUsage"`
	MemoryUsage int64  `json:"memoryUsage"`
	CPURequests int64  `json:"cpuRequests"`
	MemRequests int64  `json:"memoryRequests"`
}

// Usage of a node or pod from the Metrics Server: CPU millicores, memory bytes.
type Usage struct{ CPU, Memory int64 }

func pct(a, b int64) int64 {
	if b <= 0 || a < 0 {
		return -1
	}
	return a * 100 / b
}

// BuildMetrics computes the metrics of a cluster. nodeUsage / podUsage are nil without the Metrics Server
// (podUsage key: namespace/name).
func BuildMetrics(nodes []corev1.Node, pods []corev1.Pod, nodeUsage map[string]Usage, podUsage map[string]Usage, topN int) *Metrics {
	m := &Metrics{Usage: nodeUsage != nil, CheckedAt: time.Now().UTC().Format(time.RFC3339), Nodes: []NodeMetrics{}, TopPods: []PodMetrics{},
		Problems: []string{}, ByNs: []NsMetrics{}, Saturated: map[string]int{}}
	idx := map[string]int{}
	for _, n := range nodes {
		nm := NodeMetrics{Name: n.Name, Roles: nodeRoles(n), CPU: n.Status.Allocatable.Cpu().MilliValue(), Memory: n.Status.Allocatable.Memory().Value(),
			PodCapacity: n.Status.Allocatable.Pods().Value(), CPUUsage: -1, MemoryUsage: -1}
		for _, c := range n.Status.Conditions {
			switch {
			case c.Type == corev1.NodeReady:
				nm.Ready = c.Status == corev1.ConditionTrue
			case c.Status == corev1.ConditionTrue && (c.Type == corev1.NodeMemoryPressure || c.Type == corev1.NodeDiskPressure || c.Type == corev1.NodePIDPressure):
				nm.Pressure = append(nm.Pressure, string(c.Type))
			}
		}
		if u, ok := nodeUsage[n.Name]; ok {
			nm.CPUUsage, nm.MemoryUsage = u.CPU, u.Memory
		}
		idx[n.Name] = len(m.Nodes)
		m.Nodes = append(m.Nodes, nm)
	}
	ns := map[string]*NsMetrics{}
	for _, p := range pods {
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		req, lim := podResources(p)
		pm := PodMetrics{Namespace: p.Namespace, Name: p.Name, Node: p.Spec.NodeName, CPUUsage: -1, MemoryUsage: -1,
			CPURequests: req.Cpu().MilliValue(), MemRequests: req.Memory().Value()}
		if u, ok := podUsage[p.Namespace+"/"+p.Name]; ok {
			pm.CPUUsage, pm.MemoryUsage = u.CPU, u.Memory
		}
		if i, ok := idx[p.Spec.NodeName]; ok {
			n := &m.Nodes[i]
			n.Pods++
			n.CPURequests += pm.CPURequests
			n.MemRequests += pm.MemRequests
			n.CPULimits += lim.Cpu().MilliValue()
			n.MemLimits += lim.Memory().Value()
		}
		e := ns[p.Namespace]
		if e == nil {
			e = &NsMetrics{Namespace: p.Namespace}
			ns[p.Namespace] = e
		}
		e.Pods++
		e.CPURequests += pm.CPURequests
		e.MemRequests += pm.MemRequests
		if pm.CPUUsage >= 0 {
			e.CPUUsage += pm.CPUUsage
			e.MemoryUsage += pm.MemoryUsage
		}
		m.TopPods = append(m.TopPods, pm)
	}
	for _, e := range ns {
		m.ByNs = append(m.ByNs, *e)
	}
	sort.Slice(m.ByNs, func(i, j int) bool {
		if m.ByNs[i].CPUUsage != m.ByNs[j].CPUUsage {
			return m.ByNs[i].CPUUsage > m.ByNs[j].CPUUsage
		}
		return m.ByNs[i].CPURequests > m.ByNs[j].CPURequests
	})
	sort.Slice(m.TopPods, func(i, j int) bool {
		if m.TopPods[i].CPUUsage != m.TopPods[j].CPUUsage {
			return m.TopPods[i].CPUUsage > m.TopPods[j].CPUUsage
		}
		return m.TopPods[i].CPURequests > m.TopPods[j].CPURequests
	})
	if topN > 0 && len(m.TopPods) > topN {
		m.TopPods = m.TopPods[:topN]
	}

	t := &m.Total
	t.Name, t.Ready = "total", true
	if m.Usage {
		t.CPUUsage, t.MemoryUsage = 0, 0
	} else {
		t.CPUUsage, t.MemoryUsage = -1, -1
	}
	for _, n := range m.Nodes {
		t.CPU += n.CPU
		t.Memory += n.Memory
		t.CPURequests += n.CPURequests
		t.MemRequests += n.MemRequests
		t.CPULimits += n.CPULimits
		t.MemLimits += n.MemLimits
		t.Pods += n.Pods
		t.PodCapacity += n.PodCapacity
		if m.Usage && n.CPUUsage >= 0 {
			t.CPUUsage += n.CPUUsage
			t.MemoryUsage += n.MemoryUsage
		}
		for _, p := range n.Pressure {
			m.Problems = append(m.Problems, fmt.Sprintf("Node %s: %s", n.Name, p))
			m.Saturated[n.Name] = 100
		}
		check := func(what string, used, total int64, kind string) {
			if p := pct(used, total); p >= SaturationPercent {
				m.Problems = append(m.Problems, fmt.Sprintf("Node %s: %s %s at %d%% of allocatable", n.Name, what, kind, p))
				if int(p) > m.Saturated[n.Name] {
					m.Saturated[n.Name] = int(p)
				}
			}
		}
		check("CPU", n.CPUUsage, n.CPU, "usage")
		check("memory", n.MemoryUsage, n.Memory, "usage")
		check("CPU", n.CPURequests, n.CPU, "requests")
		check("memory", n.MemRequests, n.Memory, "requests")
		if p := pct(int64(n.Pods), n.PodCapacity); p >= SaturationPercent {
			m.Problems = append(m.Problems, fmt.Sprintf("Node %s: %d pods of %d", n.Name, n.Pods, n.PodCapacity))
		}
	}
	if p := pct(t.CPURequests, t.CPU); p >= SaturationPercent {
		m.Problems = append(m.Problems, fmt.Sprintf("CPU requests at %d%% of the cluster: new pods may stay Pending, add workers", p))
	}
	if p := pct(t.MemRequests, t.Memory); p >= SaturationPercent {
		m.Problems = append(m.Problems, fmt.Sprintf("Memory requests at %d%% of the cluster: new pods may stay Pending, add workers", p))
	}
	return m
}

// podResources: requests and limits of a pod as the scheduler counts them: the sum of its containers, or its
// largest init container when larger, plus its overhead.
func podResources(p corev1.Pod) (req, lim corev1.ResourceList) {
	req, lim = corev1.ResourceList{}, corev1.ResourceList{}
	add := func(to, from corev1.ResourceList) {
		for k, v := range from {
			q := to[k]
			q.Add(v)
			to[k] = q
		}
	}
	for _, c := range p.Spec.Containers {
		add(req, c.Resources.Requests)
		add(lim, c.Resources.Limits)
	}
	for _, c := range p.Spec.InitContainers {
		for k, v := range c.Resources.Requests {
			if q := req[k]; v.Cmp(q) > 0 {
				req[k] = v.DeepCopy()
			}
		}
	}
	add(req, p.Spec.Overhead)
	return req, lim
}

func nodeRoles(n corev1.Node) string {
	var roles []string
	for l := range n.Labels {
		if strings.HasPrefix(l, "node-role.kubernetes.io/") {
			roles = append(roles, strings.TrimPrefix(l, "node-role.kubernetes.io/"))
		}
	}
	sort.Strings(roles)
	if len(roles) == 0 {
		return "worker"
	}
	return strings.Join(roles, ",")
}

// ParseQuantity: "250m", "1", "123456Ki"… for the Metrics Server's answers (0 when invalid).
func ParseQuantity(s string, milli bool) int64 {
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return 0
	}
	if milli {
		return q.MilliValue()
	}
	return q.Value()
}
