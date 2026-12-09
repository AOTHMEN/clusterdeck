package core

import (
	"testing"

	"capi-dashboard/internal/health"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestSummarizeCNIInstalling(t *testing.T) {
	machine := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"conditions": []any{
		map[string]any{"type": "NodeReady", "status": "False", "message": "container runtime network not ready: NetworkReady=false reason:NetworkPluginNotReady message:Network plugin returns error: cni plugin not initialized"},
	}}}}
	cluster := func(labels map[string]string) *unstructured.Unstructured {
		c := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "cluster.x-k8s.io/v1beta2", "kind": "Cluster"}}
		c.SetName("test")
		c.SetNamespace("ali")
		c.SetLabels(labels)
		return c
	}
	if s := Summarize(cluster(nil), []*unstructured.Unstructured{machine}); !s.NoCNI || s.CNIInstalling != "" {
		t.Fatalf("no CNI chosen: %v %q", s.NoCNI, s.CNIInstalling)
	}
	s := Summarize(cluster(map[string]string{CNILabel: "calico", CNIVersionLabel: "v3.33.1"}), []*unstructured.Unstructured{machine})
	if s.NoCNI || s.CNIInstalling != "calico v3.33.1" {
		t.Fatalf("Helm CNI requested: %v %q", s.NoCNI, s.CNIInstalling)
	}
}

// A scale-up on an old cluster: the new machine boots, the MachineDeployment is one replica short. Its ancestors
// are Progressing, not Degraded.
func TestSettleProvisioning(t *testing.T) {
	nodes := []TreeNode{
		{ID: "cluster", Health: health.Degraded},
		{ID: "md", Parents: []string{"cluster"}, Health: health.Degraded},
		{ID: "ms", Parents: []string{"md"}, Health: health.Degraded},
		{ID: "m-new", Parents: []string{"ms"}, Health: health.Progressing},
		{ID: "other", Parents: []string{"cluster"}, Health: health.Degraded},
	}
	settleProvisioning(nodes, map[string]bool{"m-new": true})
	for _, n := range nodes[:4] {
		if n.Health != health.Progressing {
			t.Errorf("%s: %s", n.ID, n.Health)
		}
	}
	if nodes[4].Health != health.Degraded {
		t.Error("an unrelated branch must stay Degraded")
	}
}
