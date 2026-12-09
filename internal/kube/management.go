package kube

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"capi-dashboard/internal/core"
	"capi-dashboard/internal/health"
	"capi-dashboard/internal/u"
)

// Container waiting/terminated reasons that indicate a broken controller.
var badReasons = map[string]bool{"CrashLoopBackOff": true, "ImagePullBackOff": true, "ErrImagePull": true, "CreateContainerConfigError": true, "OOMKilled": true, "Error": true}

// Management returns the state of the management cluster: API, nodes, CAPI providers and their controllers.
func (c *Client) Management(ctx context.Context) (*core.Management, error) {
	m := &core.Management{Context: c.name, CheckedAt: time.Now().UTC().Format(time.RFC3339)}
	if cfg, err := c.restConfig(); err == nil {
		m.Server = cfg.Host
	}
	s, err := c.ensure()
	if err != nil {
		// The cluster is unreachable or CAPI is missing: still return a usable state.
		m.Health = health.Degraded
		m.Problems = []string{err.Error()}
		core.FinalizeManagement(m)
		return m, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	start := time.Now()
	v, err := s.kube.Discovery().ServerVersion()
	m.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		m.Health = health.Degraded
		m.Problems = []string{"API server unreachable: " + err.Error()}
		core.FinalizeManagement(m)
		return m, nil
	}
	m.KubernetesVersion = v.GitVersion
	m.CAPIAPIVersion = core.CAPIGroup + "/" + s.preferred[core.CAPIGroup]

	if nodes, err := s.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{}); err == nil {
		for _, n := range nodes.Items {
			m.Nodes = append(m.Nodes, nodeSummary(n))
		}
	} else {
		m.Problems = append(m.Problems, "cannot read nodes: "+err.Error())
	}

	// Counters from the cache.
	clusters, _ := c.List(core.CAPIGroup, "Cluster")
	machines, _ := c.List(core.CAPIGroup, "Machine")
	ccs, _ := c.List(core.CAPIGroup, "ClusterClass")
	m.Counts = core.Counts{Clusters: len(clusters), Machines: len(machines), ClusterClasses: len(ccs)}
	for _, mc := range machines {
		phase := u.Str(mc.Object, "status", "phase")
		node := u.Str(mc.Object, "status", "nodeRef", "name")
		if phase == "Running" && node != "" {
			m.Counts.MachinesReady++
		}
	}

	// One component per clusterctl provider, plus cert-manager (a CAPI prerequisite).
	providers, _ := c.List("clusterctl.cluster.x-k8s.io", "Provider")
	for _, p := range providers {
		typ := u.Str(p.Object, "type")
		name := u.Str(p.Object, "providerName")
		ver := u.Str(p.Object, "version")
		m.Components = append(m.Components, core.Component{Name: p.GetName(), Namespace: p.GetNamespace(), Type: typ, Provider: name, Version: ver})
	}
	order := map[string]int{"CoreProvider": 0, "BootstrapProvider": 1, "ControlPlaneProvider": 2, "InfrastructureProvider": 3, "IPAMProvider": 4, "AddonProvider": 5, "RuntimeExtensionProvider": 6}
	sort.Slice(m.Components, func(i, j int) bool {
		a, b := m.Components[i], m.Components[j]
		if order[a.Type] != order[b.Type] {
			return order[a.Type] < order[b.Type]
		}
		return a.Name < b.Name
	})
	if _, err := s.kube.CoreV1().Namespaces().Get(ctx, "cert-manager", metav1.GetOptions{}); err == nil {
		m.Components = append([]core.Component{{Name: "cert-manager", Namespace: "cert-manager", Type: "Prerequisite", Provider: "cert-manager"}}, m.Components...)
	}
	if len(providers) == 0 {
		m.Problems = append(m.Problems, "No clusterctl provider found (installed without clusterctl, or insufficient permissions)")
	}

	for i := range m.Components {
		comp := &m.Components[i]
		ctls, err := controllers(ctx, s, comp.Namespace)
		if err != nil {
			comp.Message = "cannot read: " + err.Error()
			continue
		}
		comp.Controllers = ctls
		if comp.Provider == "cert-manager" && len(ctls) > 0 {
			comp.Version = imageTag(ctls[0].Image)
		}
	}
	c.diagnose(ctx, s, m)
	core.FinalizeManagement(m)
	return m, nil
}

func controllers(ctx context.Context, s *session, ns string) ([]core.Controller, error) {
	deps, err := s.kube.AppsV1().Deployments(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	pods, err := s.kube.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := []core.Controller{}
	for _, d := range deps.Items {
		desired := int32(1)
		if d.Spec.Replicas != nil {
			desired = *d.Spec.Replicas
		}
		ctl := core.Controller{Name: d.Name, Desired: desired, Ready: d.Status.ReadyReplicas, Updated: d.Status.UpdatedReplicas, Pods: []core.ControllerPod{}}
		if len(d.Spec.Template.Spec.Containers) > 0 {
			ctl.Image = d.Spec.Template.Spec.Containers[0].Image
		}
		available := false
		for _, cond := range d.Status.Conditions {
			if cond.Type == "Available" && cond.Status == corev1.ConditionTrue {
				available = true
			}
		}
		crashing := false
		if sel, err := metav1LabelSelector(d.Spec.Selector); err == nil {
			for _, p := range pods.Items {
				if !sel.Matches(labels.Set(p.Labels)) {
					continue
				}
				cp := podSummary(p)
				crashing = crashing || badReasons[cp.Reason]
				ctl.Pods = append(ctl.Pods, cp)
			}
		}
		ctl.Health = core.ControllerHealth(desired, ctl.Ready, ctl.Updated, available, crashing)
		out = append(out, ctl)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func podSummary(p corev1.Pod) core.ControllerPod {
	var restarts int32
	ready, reason := 0, ""
	for _, cs := range p.Status.ContainerStatuses {
		restarts += cs.RestartCount
		if cs.Ready {
			ready++
		}
		if w := cs.State.Waiting; w != nil && w.Reason != "" && w.Reason != "ContainerCreating" && w.Reason != "PodInitializing" {
			reason = w.Reason
		} else if t := cs.State.Terminated; t != nil && reason == "" {
			reason = t.Reason
		}
		if reason == "" && cs.RestartCount > 0 && cs.LastTerminationState.Terminated != nil && !cs.Ready {
			reason = cs.LastTerminationState.Terminated.Reason
		}
	}
	return core.ControllerPod{Name: p.Name, Phase: string(p.Status.Phase), Ready: fmt.Sprintf("%d/%d", ready, len(p.Spec.Containers)),
		Restarts: restarts, Reason: reason, Node: p.Spec.NodeName, Created: p.CreationTimestamp.UTC().Format(time.RFC3339)}
}

func metav1LabelSelector(sel *metav1.LabelSelector) (labels.Selector, error) {
	if sel == nil {
		return labels.Nothing(), nil
	}
	return metav1.LabelSelectorAsSelector(sel)
}

func imageTag(img string) string {
	if i := strings.LastIndex(img, ":"); i > 0 && !strings.Contains(img[i:], "/") {
		return img[i+1:]
	}
	return ""
}
