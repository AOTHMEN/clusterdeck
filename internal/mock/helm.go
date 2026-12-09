package mock

import (
	"context"
	"errors"
	"fmt"
	"time"

	"capi-dashboard/internal/core"
	"capi-dashboard/internal/u"
)

// Simulated Cluster API Add-on Provider for Helm (CAAPH): every HelmChartProxy gets one HelmReleaseProxy per
// Cluster its selector (matchLabels) selects, deployed at once; a new version or new values make a new revision.

const (
	releaseClusterLabel = "cluster.x-k8s.io/cluster-name"
	releaseProxyLabel   = "helmreleaseproxy.addons.cluster.x-k8s.io/helmchartproxy-name"
)

// applyHelmChartProxy stores (or replaces) a HelmChartProxy. Called with m.mu held.
func (m *Mock) applyHelmChartProxy(obj *U) {
	if cur := m.find("HelmChartProxy", obj.GetNamespace(), obj.GetName()); cur != nil {
		cur.Object["spec"] = obj.DeepCopy().Object["spec"]
		cur.SetLabels(obj.GetLabels())
		cur.SetAnnotations(obj.GetAnnotations())
	} else {
		o := m.newObj(obj.GetAPIVersion(), "HelmChartProxy", obj.GetNamespace(), obj.GetName(), "")
		o.Object["spec"] = obj.DeepCopy().Object["spec"]
		o.SetLabels(obj.GetLabels())
		o.SetAnnotations(obj.GetAnnotations())
		u.MergePatch(o.Object, map[string]any{"metadata": map[string]any{"creationTimestamp": now()}})
	}
	m.reconcileHelm()
}

// deleteHelmChartProxy removes a HelmChartProxy and its releases (helm uninstall). Called with m.mu held.
func (m *Mock) deleteHelmChartProxy(ns, name string) {
	m.remove(func(o *U) bool {
		return o.GetKind() == "HelmChartProxy" && o.GetNamespace() == ns && o.GetName() == name
	})
	m.reconcileHelm()
}

// reconcileHelm brings the HelmReleaseProxies in line with the proxies and the labels of the clusters.
func (m *Mock) reconcileHelm() {
	want := map[string]bool{} // ns/proxy/cluster
	for _, p := range append([]*U(nil), m.objs...) {
		if p.GetKind() != "HelmChartProxy" {
			continue
		}
		sel := u.Map(p.Object, "spec", "clusterSelector", "matchLabels")
		for _, c := range append([]*U(nil), m.objs...) {
			if c.GetKind() != "Cluster" || c.GetNamespace() != p.GetNamespace() || len(sel) == 0 || !matches(sel, c.GetLabels()) {
				continue
			}
			want[p.GetNamespace()+"/"+p.GetName()+"/"+c.GetName()] = true
			m.ensureRelease(p, c.GetName())
		}
	}
	m.remove(func(o *U) bool {
		if o.GetKind() != "HelmReleaseProxy" {
			return false
		}
		l := o.GetLabels()
		return !want[o.GetNamespace()+"/"+l[releaseProxyLabel]+"/"+l[releaseClusterLabel]]
	})
}

func matches(sel map[string]any, labels map[string]string) bool {
	for k, v := range sel {
		if labels[k] != fmt.Sprint(v) {
			return false
		}
	}
	return true
}

func (m *Mock) ensureRelease(p *U, cluster string) {
	spec := u.Map(p.Object, "spec")
	sig := u.Str(spec, "version") + "\x00" + u.Str(spec, "valuesTemplate")
	var r *U
	for _, o := range m.objs {
		if o.GetKind() == "HelmReleaseProxy" && o.GetNamespace() == p.GetNamespace() && o.GetLabels()[releaseProxyLabel] == p.GetName() && o.GetLabels()[releaseClusterLabel] == cluster {
			r = o
		}
	}
	if r == nil {
		name := fmt.Sprintf("%s-%s", p.GetName(), rnd())
		if len(p.GetName()) > 40 {
			name = fmt.Sprintf("%s-%s", p.GetName()[:40], rnd())
		}
		r = m.newObj(p.GetAPIVersion(), "HelmReleaseProxy", p.GetNamespace(), name, "")
		r.SetLabels(map[string]string{core.ClusterLabel: cluster, releaseProxyLabel: p.GetName()})
		r.Object["status"] = map[string]any{"revision": int64(0)}
	}
	if u.Str(r.Object, "metadata", "annotations", "mock/signature") == sig {
		return
	}
	rev, _ := u.Int(r.Object, "status", "revision")
	r.SetAnnotations(map[string]string{"mock/signature": sig})
	r.Object["spec"] = map[string]any{"chartName": u.Str(spec, "chartName"), "repoURL": u.Str(spec, "repoURL"), "version": u.Str(spec, "version"),
		"namespace": u.Str(spec, "namespace"), "releaseName": u.Str(spec, "releaseName"), "values": u.Str(spec, "valuesTemplate"),
		"clusterRef": map[string]any{"kind": "Cluster", "name": cluster, "namespace": p.GetNamespace()}}
	r.Object["status"] = map[string]any{"status": "deployed", "revision": rev + 1,
		"conditions": []any{map[string]any{"type": "Ready", "status": "True", "lastTransitionTime": time.Now().UTC().Format(time.RFC3339)}}}
	r.SetOwnerReferences(nil)
	setOwner(r, p)
}

// seedAddons: Metrics Server installed in a cluster, as the console installs it.
func (m *Mock) seedAddons(ns, cluster string) {
	a := core.DefaultAddonCatalog[0]
	p, err := core.AddonProxy(a, ns, cluster, "3.14.0", "")
	if err != nil {
		return
	}
	if c := m.find("Cluster", ns, cluster); c != nil {
		l := c.GetLabels()
		if l == nil {
			l = map[string]string{}
		}
		l[core.AddonSelectorPrefix+a.Name] = cluster
		c.SetLabels(l)
	}
	m.applyHelmChartProxy(p)
}

// WorkloadLogs: simulated logs, as for the management clusters' pods.
func (m *Mock) WorkloadLogs(ctx context.Context, ns, name string, r core.LogRequest) (*core.Logs, error) {
	if m.find("Cluster", ns, name) == nil {
		return nil, core.ErrNotFound
	}
	return m.Logs(ctx, r)
}

// ManagementKubeconfig: there is no real cluster behind the demo (the server simulates the kubectl shell).
func (m *Mock) ManagementKubeconfig(ctx context.Context) ([]byte, error) {
	return nil, errors.New("demo mode: there is no real management cluster")
}
