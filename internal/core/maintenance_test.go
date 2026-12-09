package core

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// memClient: objects in memory, keyed by kind and name (one namespace). Only what the maintenance code calls.
type memClient struct {
	Client
	objs    map[string]*unstructured.Unstructured // kind/name
	deleted []string
	patches []string
}

func (m *memClient) Get(_, kind, _, name string) (*unstructured.Unstructured, error) {
	if o, ok := m.objs[kind+"/"+name]; ok {
		return o, nil
	}
	return nil, ErrNotFound
}
func (m *memClient) List(_, kind string) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	for k, o := range m.objs {
		if strings.HasPrefix(k, kind+"/") {
			out = append(out, o)
		}
	}
	return out, nil
}
func (m *memClient) Delete(_ context.Context, _, kind, _, name string) error {
	m.deleted = append(m.deleted, kind+"/"+name)
	return nil
}
func (m *memClient) Patch(_ context.Context, _, kind, _, name string, _ types.PatchType, data []byte) error {
	m.patches = append(m.patches, kind+"/"+name+" "+string(data))
	return nil
}

func machine(name string, cp, ready bool, owner string) *unstructured.Unstructured {
	m := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "cluster.x-k8s.io/v1beta2", "kind": "Machine",
		"metadata": map[string]any{"name": name, "namespace": "team"}, "status": map[string]any{}}}
	labels := map[string]string{ClusterLabel: "web"}
	if cp {
		labels[CPLabel] = ""
	}
	m.SetLabels(labels)
	if owner != "" {
		yes := true
		m.SetOwnerReferences([]metav1.OwnerReference{{Kind: owner, Name: "o", Controller: &yes}})
	}
	status := "False"
	if ready {
		status = "True"
		m.Object["status"].(map[string]any)["phase"] = "Running"
	}
	m.Object["status"].(map[string]any)["conditions"] = []any{map[string]any{"type": "Available", "status": status}}
	return m
}

func client(ms ...*unstructured.Unstructured) *memClient {
	c := &memClient{objs: map[string]*unstructured.Unstructured{}}
	for _, m := range ms {
		c.objs["Machine/"+m.GetName()] = m
	}
	return c
}

func TestReplaceMachine(t *testing.T) {
	ctx := context.Background()
	// A worker: deleted, its MachineSet creates a new one.
	c := client(machine("w1", false, false, "MachineSet"))
	if r, err := (&Service{C: c}).ReplaceMachine(ctx, "team", "web", "w1"); err != nil || !strings.Contains(r.Message, "MachineSet") || c.deleted[0] != "Machine/w1" {
		t.Fatal(r, err, c.deleted)
	}
	refused := map[string]*memClient{
		// The only control-plane machine: etcd would be lost.
		"only control plane": client(machine("cp1", true, false, "KubeadmControlPlane")),
		// 3 members, another one already unhealthy: 1 healthy left of 3, no quorum.
		"quorum": client(machine("cp1", true, true, "KubeadmControlPlane"), machine("cp2", true, false, "KubeadmControlPlane"), machine("cp3", true, true, "KubeadmControlPlane")),
		// No owner: nothing would recreate it.
		"no owner": client(machine("cp1", false, false, "")),
	}
	for name, c := range refused {
		if _, err := (&Service{C: c}).ReplaceMachine(ctx, "team", "web", "cp1"); err == nil || len(c.deleted) > 0 {
			t.Errorf("%s: accepted", name)
		}
	}
	// 3 members, the broken one is replaced: 2 healthy left of 3, quorum kept.
	c = client(machine("cp1", true, true, "KubeadmControlPlane"), machine("cp2", true, false, "KubeadmControlPlane"), machine("cp3", true, true, "KubeadmControlPlane"))
	if _, err := (&Service{C: c}).ReplaceMachine(ctx, "team", "web", "cp2"); err != nil || len(c.deleted) != 1 {
		t.Fatal(err)
	}
	// Another cluster's machine.
	if _, err := (&Service{C: c}).ReplaceMachine(ctx, "team", "other", "cp1"); err == nil {
		t.Error("machine of another cluster accepted")
	}
}

func TestAutoRepair(t *testing.T) {
	cluster := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"topology": map[string]any{
		"controlPlane": map[string]any{"replicas": int64(1)},
		"workers":      map[string]any{"machineDeployments": []any{map[string]any{"name": "md-0", "class": "default-worker"}, map[string]any{"name": "md-1"}}},
	}}}}
	mhc := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "web-md-0-x"},
		"spec":   map[string]any{"selector": map[string]any{"matchLabels": map[string]any{"topology.cluster.x-k8s.io/deployment-name": "md-0"}}},
		"status": map[string]any{"currentHealthy": int64(2), "expectedMachines": int64(3), "remediationsAllowed": int64(1)}}}
	got := autoRepairOf(cluster, []*unstructured.Unstructured{mhc})
	if len(got) != 3 || got[0].Target != "controlPlane" || got[0].Enabled || !got[1].Enabled || got[1].Target != "md-0" || got[1].Healthy != 2 || got[1].Expected != 3 || got[2].Enabled || !got[2].Changeable {
		t.Fatalf("%+v", got)
	}

	// Switching md-1 off: the whole list of MachineDeployments, md-1 with healthCheck.enabled false.
	c := &memClient{objs: map[string]*unstructured.Unstructured{"Cluster/web": cluster}}
	if _, err := (&Service{C: c}).SetAutoRepair(context.Background(), "team", "web", "md-1", false); err != nil {
		t.Fatal(err)
	}
	if p := c.patches[0]; !strings.Contains(p, `"name":"md-0"`) || !strings.Contains(p, `{"healthCheck":{"enabled":false},"name":"md-1"}`) {
		t.Fatal(p)
	}
	if _, err := (&Service{C: c}).SetAutoRepair(context.Background(), "team", "web", "controlPlane", true); err != nil || !strings.Contains(c.patches[1], `"controlPlane":{"healthCheck":{"enabled":true}}`) {
		t.Fatal(err, c.patches)
	}
	if _, err := (&Service{C: c}).SetAutoRepair(context.Background(), "team", "web", "nope", true); err == nil {
		t.Error("unknown MachineDeployment accepted")
	}
}

func TestCertificatesExpiry(t *testing.T) {
	soon := machine("cp1", true, true, "KubeadmControlPlane")
	soon.Object["status"].(map[string]any)["certificatesExpiryDate"] = time.Now().Add(10*24*time.Hour + time.Hour).UTC().Format(time.RFC3339)
	later := machine("cp2", true, true, "KubeadmControlPlane")
	later.Object["status"].(map[string]any)["certificatesExpiryDate"] = time.Now().Add(300 * 24 * time.Hour).UTC().Format(time.RFC3339)
	worker := machine("w", false, true, "MachineSet")
	expiry, days := certificatesExpiry([]*unstructured.Unstructured{later, worker, soon})
	if days == nil || *days != 10 || expiry != expiryOf(soon) {
		t.Fatalf("%s %v", expiry, days)
	}
	if e, d := certificatesExpiry([]*unstructured.Unstructured{worker}); e != "" || d != nil {
		t.Fatal("worker certificates counted")
	}
}

func expiryOf(m *unstructured.Unstructured) string {
	return m.Object["status"].(map[string]any)["certificatesExpiryDate"].(string)
}
