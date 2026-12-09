package health

import (
	"testing"
	"time"
)

func ms(conds ...map[string]any) map[string]any {
	list := []any{}
	for _, c := range conds {
		list = append(list, c)
	}
	return map[string]any{"kind": "MachineSet", "spec": map[string]any{"replicas": int64(1)},
		"status": map[string]any{"replicas": int64(1), "readyReplicas": int64(1), "conditions": list}}
}

func c(t, s string) map[string]any { return map[string]any{"type": t, "status": s} }

// v1beta2 MachineSet: no Ready / Available condition, negative-polarity conditions False when all is fine.
func TestMachineSetV1beta2(t *testing.T) {
	ok := []map[string]any{c("Remediating", "False"), c("ScalingDown", "False"), c("ScalingUp", "False"),
		c("MachinesReady", "True"), c("MachinesUpToDate", "True"), c("Paused", "False"), c("Deleting", "False")}
	if h := Of(ms(ok...)); h != Healthy {
		t.Fatalf("healthy MachineSet: %s", h)
	}
	if h := Of(ms(c("ScalingUp", "True"), c("MachinesReady", "True"))); h != Progressing {
		t.Fatalf("scaling up: %s", h)
	}
	if h := Of(ms(c("MachinesUpToDate", "False"), c("MachinesReady", "True"))); h != Progressing {
		t.Fatalf("rollout: %s", h)
	}
	if h := Of(ms(c("MachinesReady", "False"), c("ScalingUp", "False"))); h != Degraded {
		t.Fatalf("machines not ready: %s", h)
	}
}

// A cluster being created: phase Provisioned, Available False, nothing "in progress". Progressing during the grace
// period, Degraded after it; an explicit failure is Degraded at once.
func TestProvisionGrace(t *testing.T) {
	defer func(f func() time.Time) { now = f }(now)
	created := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	cluster := func(extra ...map[string]any) map[string]any {
		conds := []any{c("Available", "False"), c("WorkersAvailable", "False"), c("ScalingUp", "False"), c("ControlPlaneAvailable", "True")}
		for _, e := range extra {
			conds = append(conds, e)
		}
		return map[string]any{"kind": "Cluster", "metadata": map[string]any{"creationTimestamp": created.Format(time.RFC3339)},
			"status": map[string]any{"phase": "Provisioned", "conditions": conds}}
	}
	now = func() time.Time { return created.Add(3 * time.Minute) }
	if h := Of(cluster()); h != Progressing {
		t.Fatalf("new cluster: %s", h)
	}
	failed := cluster()
	failed["status"].(map[string]any)["failureReason"] = "CreateError"
	if h := Of(failed); h != Degraded {
		t.Fatalf("failed new cluster: %s", h)
	}
	now = func() time.Time { return created.Add(ProvisionGrace + time.Minute) }
	if h := Of(cluster()); h != Degraded {
		t.Fatalf("cluster still not available after the grace period: %s", h)
	}
}

func TestProvisioningMachine(t *testing.T) {
	defer func(f func() time.Time) { now = f }(now)
	created := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	machine := map[string]any{"kind": "Machine", "metadata": map[string]any{"creationTimestamp": created.Format(time.RFC3339)},
		"status": map[string]any{"phase": "Provisioning", "conditions": []any{c("Available", "False"), c("Ready", "False")}}}
	now = func() time.Time { return created.Add(2 * time.Minute) }
	if !Provisioning(machine) {
		t.Fatal("new machine not provisioning")
	}
	now = func() time.Time { return created.Add(ProvisionGrace + time.Minute) }
	if Provisioning(machine) {
		t.Fatal("machine stuck past the grace period still provisioning")
	}
}
