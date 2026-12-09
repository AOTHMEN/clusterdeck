package core

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"capi-dashboard/internal/health"
	"capi-dashboard/internal/u"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// Maintenance of a workload cluster: replacing a machine, automatic repair (MachineHealthCheck), certificates of
// the control plane.

// ---------------- replacing a machine ----------------

// ReplaceMachine deletes a Machine so that its owner creates a new one: a MachineSet (workers) or the control
// plane (KubeadmControlPlane removes the etcd member first). Refused when nothing would replace it, or when it
// would cost the control plane its etcd quorum.
func (s *Service) ReplaceMachine(ctx context.Context, ns, cluster, name string) (*Result, error) {
	m, err := s.C.Get(CAPIGroup, "Machine", ns, name)
	if err != nil {
		return nil, err
	}
	if m.GetLabels()[ClusterLabel] != cluster {
		return nil, BadRequest("Machine %s/%s does not belong to cluster %s", ns, name, cluster)
	}
	if m.GetDeletionTimestamp() != nil {
		return nil, BadRequest("Machine %s is already being deleted", name)
	}
	owner := ""
	for _, r := range m.GetOwnerReferences() {
		if r.Controller != nil && *r.Controller {
			owner = r.Kind
		}
	}
	_, isCP := m.GetLabels()[CPLabel]
	switch {
	case owner == "":
		return nil, BadRequest("Machine %s has no owner (MachineSet or control plane): nothing would create a new one", name)
	case owner == "MachinePool":
		return nil, BadRequest("Machine %s belongs to a MachinePool: its infrastructure provider replaces its instances", name)
	}
	if isCP {
		cps := s.machinesOf(ns, cluster, true)
		if len(cps) <= 1 {
			return nil, BadRequest("%s is the only control-plane machine: deleting it loses etcd, and the cluster with it. Scale the control plane to 3 first, then replace it", name)
		}
		// After the deletion, the healthy members left must still be a majority of the current members.
		healthy := 0
		for _, c := range cps {
			if c.GetName() != name && machineHealthy(c) {
				healthy++
			}
		}
		if healthy < len(cps)/2+1 {
			return nil, BadRequest("Replacing %s would leave %d healthy control-plane machine(s) of %d: etcd would lose its quorum. Repair the other control-plane machines first", name, healthy, len(cps))
		}
	}
	if err := s.C.Delete(ctx, CAPIGroup, "Machine", ns, name); err != nil {
		return nil, err
	}
	by := "its MachineSet"
	if isCP {
		by = "the control plane (the etcd member is removed first)"
	}
	return &Result{fmt.Sprintf("Machine %s is being deleted: %s creates a new one", name, by)}, nil
}

func (s *Service) machinesOf(ns, cluster string, controlPlane bool) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, m := range s.listForCluster("Machine", ns, cluster) {
		if _, cp := m.GetLabels()[CPLabel]; cp == controlPlane && m.GetDeletionTimestamp() == nil {
			out = append(out, m)
		}
	}
	return out
}

func machineHealthy(m *unstructured.Unstructured) bool {
	return health.Of(m.Object) == health.Healthy
}

// ---------------- automatic repair (MachineHealthCheck) ----------------

// AutoRepair is the MachineHealthCheck of a part of a cluster: the control plane, or a MachineDeployment.
type AutoRepair struct {
	Target  string `json:"target"` // "controlPlane" or the topology name of a MachineDeployment
	Enabled bool   `json:"enabled"`
	// From the MachineHealthCheck, when enabled.
	Name                string `json:"name,omitempty"`
	Healthy             int64  `json:"healthy"`
	Expected            int64  `json:"expected"`
	RemediationsAllowed int64  `json:"remediationsAllowed"`
	// Changeable: the cluster has a topology (ClusterClass), so the console can switch it on or off.
	Changeable bool `json:"changeable"`
}

const controlPlaneTarget = "controlPlane"

// autoRepairOf lists the automatic repair of the control plane and of each MachineDeployment of a cluster.
func autoRepairOf(cluster *unstructured.Unstructured, mhcs []*unstructured.Unstructured) []AutoRepair {
	topo := u.Map(cluster.Object, "spec", "topology")
	byTarget := map[string]*AutoRepair{}
	var order []string
	add := func(target string) *AutoRepair {
		if a, ok := byTarget[target]; ok {
			return a
		}
		byTarget[target] = &AutoRepair{Target: target, Changeable: topo != nil}
		order = append(order, target)
		return byTarget[target]
	}
	if topo != nil {
		add(controlPlaneTarget)
		for _, w := range u.Slice(topo, "workers", "machineDeployments") {
			if wm, ok := w.(map[string]any); ok && u.Str(wm, "name") != "" {
				add(u.Str(wm, "name"))
			}
		}
	}
	for _, mhc := range mhcs {
		sel := u.Map(mhc.Object, "spec", "selector", "matchLabels")
		target := ""
		if _, ok := sel[CPLabel]; ok {
			target = controlPlaneTarget
		} else if d, ok := sel["topology.cluster.x-k8s.io/deployment-name"].(string); ok {
			target = d
		} else {
			target = mhc.GetName() // a MachineHealthCheck created by hand
		}
		a := add(target)
		a.Enabled, a.Name = true, mhc.GetName()
		a.Healthy, _ = u.Int(mhc.Object, "status", "currentHealthy")
		a.Expected, _ = u.Int(mhc.Object, "status", "expectedMachines")
		a.RemediationsAllowed, _ = u.Int(mhc.Object, "status", "remediationsAllowed")
	}
	out := make([]AutoRepair, 0, len(order))
	for _, t := range order {
		out = append(out, *byTarget[t])
	}
	return out
}

// SetAutoRepair switches the automatic repair of a part of a cluster with a topology on or off
// (spec.topology.controlPlane.healthCheck.enabled, or that of a MachineDeployment). The checks themselves come
// from the ClusterClass.
func (s *Service) SetAutoRepair(ctx context.Context, ns, name, target string, enabled bool) (*Result, error) {
	cluster, err := s.getCluster(ns, name)
	if err != nil {
		return nil, err
	}
	topo := u.Map(cluster.Object, "spec", "topology")
	if topo == nil {
		return nil, BadRequest("Cluster %s/%s has no topology (ClusterClass): create or delete its MachineHealthCheck objects instead", ns, name)
	}
	what := "the control plane"
	var patch map[string]any
	if target == controlPlaneTarget {
		patch = map[string]any{"spec": map[string]any{"topology": map[string]any{"controlPlane": map[string]any{"healthCheck": map[string]any{"enabled": enabled}}}}}
	} else {
		list := u.Slice(topo, "workers", "machineDeployments")
		found := false
		for _, w := range list {
			if wm, ok := w.(map[string]any); ok && u.Str(wm, "name") == target {
				hc, _ := wm["healthCheck"].(map[string]any)
				if hc == nil {
					hc = map[string]any{}
				}
				hc["enabled"] = enabled
				wm["healthCheck"] = hc
				found = true
			}
		}
		if !found {
			return nil, BadRequest("No MachineDeployment %q in the topology of %s/%s", target, ns, name)
		}
		// A JSON merge patch replaces lists whole: the list read from the cache, with the one change.
		patch = map[string]any{"spec": map[string]any{"topology": map[string]any{"workers": map[string]any{"machineDeployments": list}}}}
		what = "MachineDeployment " + target
	}
	if err := s.C.Patch(ctx, CAPIGroup, "Cluster", ns, name, types.MergePatchType, mustJSON(patch)); err != nil {
		return nil, err
	}
	if enabled {
		return &Result{fmt.Sprintf("Automatic repair of %s enabled: an unhealthy machine is replaced (checks of the ClusterClass)", what)}, nil
	}
	return &Result{fmt.Sprintf("Automatic repair of %s disabled", what)}, nil
}

// ---------------- certificates of the control plane ----------------

// Certificates is the state of the control plane's certificates (kubeadm: valid one year, renewed by a rollout).
type Certificates struct {
	// Expiry: the earliest expiry date of the control-plane machines' certificates (RFC 3339), "" if unknown.
	Expiry   string `json:"expiry,omitempty"`
	DaysLeft *int   `json:"daysLeft,omitempty"`
	// AutoRenewDays: the control plane is rolled out when the certificates expire within this many days (0: off).
	AutoRenewDays int64 `json:"autoRenewDays"`
	// Renewable: the control plane is a KubeadmControlPlane.
	Renewable bool `json:"renewable"`
	// RolloutAfter: a rollout requested at that time (spec.rollout.after).
	RolloutAfter string `json:"rolloutAfter,omitempty"`
}

// CertificateWarningDays: below this many days, the console warns (cluster page, notifications).
const CertificateWarningDays = 30

// certificatesExpiry returns the earliest certificate expiry of the control-plane machines.
func certificatesExpiry(machines []*unstructured.Unstructured) (string, *int) {
	var dates []string
	for _, m := range machines {
		if _, cp := m.GetLabels()[CPLabel]; cp && m.GetDeletionTimestamp() == nil {
			if d := u.Str(m.Object, "status", "certificatesExpiryDate"); d != "" {
				dates = append(dates, d)
			}
		}
	}
	if len(dates) == 0 {
		return "", nil
	}
	sort.Strings(dates) // RFC 3339 in UTC sorts as time
	t, err := time.Parse(time.RFC3339, dates[0])
	if err != nil {
		return dates[0], nil
	}
	days := int(time.Until(t).Hours() / 24)
	return dates[0], &days
}

// controlPlaneOf returns the control-plane object of a cluster (spec.controlPlaneRef).
func (s *Service) controlPlaneOf(cluster *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	ref := u.Map(cluster.Object, "spec", "controlPlaneRef")
	group := u.Str(ref, "apiGroup")
	if group == "" { // v1beta1: apiVersion
		group = strings.Split(u.Str(ref, "apiVersion"), "/")[0]
	}
	if u.Str(ref, "kind") == "" {
		return nil, BadRequest("Cluster %s has no control plane reference", cluster.GetName())
	}
	return s.C.Get(group, u.Str(ref, "kind"), cluster.GetNamespace(), u.Str(ref, "name"))
}

func (s *Service) certificates(cluster *unstructured.Unstructured, machines []*unstructured.Unstructured) Certificates {
	var c Certificates
	c.Expiry, c.DaysLeft = certificatesExpiry(machines)
	if cp, err := s.controlPlaneOf(cluster); err == nil && cp.GetKind() == "KubeadmControlPlane" {
		c.Renewable = true
		c.AutoRenewDays, _ = u.Int(cp.Object, "spec", "rollout", "before", "certificatesExpiryDays")
		c.RolloutAfter = u.Str(cp.Object, "spec", "rollout", "after")
		if c.AutoRenewDays == 0 { // v1beta1
			c.AutoRenewDays, _ = u.Int(cp.Object, "spec", "rolloutBefore", "certificatesExpiryDays")
		}
	}
	return c
}

// RenewCertificates rolls out the control plane now (spec.rollout.after): every control-plane machine is replaced
// by one with new certificates, one at a time.
func (s *Service) RenewCertificates(ctx context.Context, ns, name string) (*Result, error) {
	cp, err := s.kubeadmControlPlane(ns, name)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	patch := map[string]any{"spec": map[string]any{"rollout": map[string]any{"after": now}}}
	if strings.HasSuffix(cp.GetAPIVersion(), "/v1beta1") {
		patch = map[string]any{"spec": map[string]any{"rolloutAfter": now}}
	}
	if err := s.C.Patch(ctx, cp.GroupVersionKind().Group, cp.GetKind(), ns, cp.GetName(), types.MergePatchType, mustJSON(patch)); err != nil {
		return nil, err
	}
	return &Result{fmt.Sprintf("Control plane of %s/%s rolled out: its machines are replaced one at a time, with new certificates", ns, name)}, nil
}

// SetCertificateAutoRenewal makes the control plane renew its certificates when they expire within days
// (spec.rollout.before.certificatesExpiryDays; 0 switches it off). Kubeadm accepts 7 days at least.
func (s *Service) SetCertificateAutoRenewal(ctx context.Context, ns, name string, days int64) (*Result, error) {
	if days != 0 && (days < 7 || days > 300) {
		return nil, BadRequest("Renew the certificates between 7 and 300 days before they expire (0: never)")
	}
	cp, err := s.kubeadmControlPlane(ns, name)
	if err != nil {
		return nil, err
	}
	var v any = days
	if days == 0 {
		v = nil // merge patch: removes the field
	}
	patch := map[string]any{"spec": map[string]any{"rollout": map[string]any{"before": map[string]any{"certificatesExpiryDays": v}}}}
	if strings.HasSuffix(cp.GetAPIVersion(), "/v1beta1") {
		patch = map[string]any{"spec": map[string]any{"rolloutBefore": map[string]any{"certificatesExpiryDays": v}}}
	}
	if err := s.C.Patch(ctx, cp.GroupVersionKind().Group, cp.GetKind(), ns, cp.GetName(), types.MergePatchType, mustJSON(patch)); err != nil {
		return nil, err
	}
	if days == 0 {
		return &Result{fmt.Sprintf("Automatic renewal of the certificates of %s/%s disabled", ns, name)}, nil
	}
	return &Result{fmt.Sprintf("The control plane of %s/%s renews its certificates %d days before they expire", ns, name, days)}, nil
}

func (s *Service) kubeadmControlPlane(ns, name string) (*unstructured.Unstructured, error) {
	cluster, err := s.getCluster(ns, name)
	if err != nil {
		return nil, err
	}
	cp, err := s.controlPlaneOf(cluster)
	if err != nil {
		return nil, err
	}
	if cp.GetKind() != "KubeadmControlPlane" {
		return nil, BadRequest("The control plane of %s/%s is a %s: only a KubeadmControlPlane renews its certificates this way", ns, name, cp.GetKind())
	}
	return cp, nil
}
