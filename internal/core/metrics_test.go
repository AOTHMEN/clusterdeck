package core

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestBuildMetrics(t *testing.T) {
	node := func(name string, cpu, mem string, pressure bool) corev1.Node {
		conds := []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
		if pressure {
			conds = append(conds, corev1.NodeCondition{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionTrue})
		}
		return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"node-role.kubernetes.io/control-plane": ""}},
			Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem), corev1.ResourcePods: resource.MustParse("110")}, Conditions: conds}}
	}
	pod := func(ns, name, nodeName, cpu, mem string, phase corev1.PodPhase) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec: corev1.PodSpec{NodeName: nodeName,
				Containers:     []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem)}}}},
				InitContainers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}}}}},
			Status: corev1.PodStatus{Phase: phase}}
	}
	nodes := []corev1.Node{node("a", "2", "4Gi", false), node("b", "2", "4Gi", true)}
	pods := []corev1.Pod{
		pod("web", "p1", "a", "1900m", "1Gi", corev1.PodRunning),
		pod("web", "p2", "b", "100m", "256Mi", corev1.PodRunning),
		pod("jobs", "done", "a", "1", "1Gi", corev1.PodSucceeded), // not counted
	}

	// Without the Metrics Server: requests only.
	m := BuildMetrics(nodes, pods, nil, nil, 10)
	if m.Usage || m.Total.CPUUsage != -1 || m.Nodes[0].CPURequests != 1900 || m.Nodes[0].Pods != 1 || m.Total.CPU != 4000 || m.Total.CPURequests != 2000 {
		t.Fatalf("requests: %+v", m)
	}
	joined := strings.Join(m.Problems, "\n")
	if !strings.Contains(joined, "Node a: CPU requests at 95%") || !strings.Contains(joined, "Node b: MemoryPressure") {
		t.Fatalf("problems: %v", m.Problems)
	}
	if m.Saturated["a"] != 95 || m.Saturated["b"] != 100 {
		t.Fatalf("saturated: %v", m.Saturated)
	}

	// With usage.
	m = BuildMetrics(nodes, pods, map[string]Usage{"a": {CPU: 500, Memory: 3900 << 20}, "b": {CPU: 100, Memory: 1 << 30}},
		map[string]Usage{"web/p1": {CPU: 450, Memory: 900 << 20}, "web/p2": {CPU: 30, Memory: 100 << 20}}, 1)
	if !m.Usage || m.Total.CPUUsage != 600 || len(m.TopPods) != 1 || m.TopPods[0].Name != "p1" || m.ByNs[0].Namespace != "web" || m.ByNs[0].CPUUsage != 480 {
		t.Fatalf("usage: %+v", m)
	}
	if !strings.Contains(strings.Join(m.Problems, "\n"), "Node a: memory usage at 95%") {
		t.Fatalf("problems: %v", m.Problems)
	}
	if ParseQuantity("250m", true) != 250 || ParseQuantity("1Ki", false) != 1024 || ParseQuantity("x", false) != 0 {
		t.Fatal("ParseQuantity")
	}
}
