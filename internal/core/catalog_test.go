package core

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func (m *memClient) Serves(_, _ string) bool { return true }
func (m *memClient) Apply(_ context.Context, o *unstructured.Unstructured, _ bool) error {
	m.objs[o.GetKind()+"/"+o.GetName()] = o
	return nil
}

func TestAddons(t *testing.T) {
	a := DefaultAddonCatalog[0] // metrics-server
	cluster := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "cluster.x-k8s.io/v1beta2", "kind": "Cluster",
		"metadata": map[string]any{"name": "web", "namespace": "team", "labels": map[string]any{"capi-dashboard.io/cni-cluster": "web"}}}}
	mc := &memClient{objs: map[string]*unstructured.Unstructured{"Cluster/web": cluster}}
	s := &Service{C: mc}
	ctx := context.Background()

	if _, err := s.InstallAddon(ctx, "team", "web", a, "3.13.0", ""); err != nil {
		t.Fatal(err)
	}
	p := mc.objs["HelmChartProxy/addon-web-metrics-server"]
	if p == nil {
		t.Fatalf("no proxy: %v", mc.objs)
	}
	if sel := p.Object["spec"].(map[string]any)["clusterSelector"].(map[string]any)["matchLabels"].(map[string]any); sel["addons.capi-dashboard.io/metrics-server"] != "web" {
		t.Fatalf("selector: %v", sel)
	}
	if v := p.Object["spec"].(map[string]any)["valuesTemplate"]; v != a.ValuesTemplate {
		t.Fatalf("values: %v", v)
	}
	if len(mc.patches) != 1 || !strings.Contains(mc.patches[0], `"addons.capi-dashboard.io/metrics-server":"web"`) {
		t.Fatalf("cluster label: %v", mc.patches)
	}

	// Same version, same values: refused. Older: refused. Newer: upgrade keeping the values.
	if _, err := s.InstallAddon(ctx, "team", "web", a, "3.13.0", ""); err == nil {
		t.Fatal("same version accepted")
	}
	if _, err := s.InstallAddon(ctx, "team", "web", a, "3.12.0", ""); err == nil || !strings.Contains(err.Error(), "Downgrading") {
		t.Fatalf("downgrade: %v", err)
	}
	res, err := s.InstallAddon(ctx, "team", "web", a, "3.13.1", "")
	if err != nil || !strings.Contains(res.Message, "from 3.13.0 to 3.13.1") {
		t.Fatalf("upgrade: %v %v", res, err)
	}
	if res, err := s.InstallAddon(ctx, "team", "web", a, "3.13.1", "replicas: 2\n"); err != nil || !strings.Contains(res.Message, "new values") {
		t.Fatalf("values: %v %v", res, err)
	}

	// Listed with the state of its release; the CNI proxy too, and a proxy of someone else selecting the cluster.
	cluster.SetLabels(map[string]string{"capi-dashboard.io/cni-cluster": "web", "addons.capi-dashboard.io/metrics-server": "web", "team": "a"})
	mc.objs["HelmChartProxy/cni-web"] = &unstructured.Unstructured{Object: map[string]any{"kind": "HelmChartProxy",
		"metadata": map[string]any{"name": "cni-web", "namespace": "team", "labels": map[string]any{AddonLabel: "cni", CNIClusterLabel: "web"}},
		"spec":     map[string]any{"clusterSelector": map[string]any{"matchLabels": map[string]any{CNIClusterLabel: "web"}}, "chartName": "tigera-operator", "version": "v3.31.7"}}}
	mc.objs["HelmChartProxy/logging"] = &unstructured.Unstructured{Object: map[string]any{"kind": "HelmChartProxy",
		"metadata": map[string]any{"name": "logging", "namespace": "team"},
		"spec": map[string]any{"clusterSelector": map[string]any{"matchExpressions": []any{map[string]any{"key": "team", "operator": "In", "values": []any{"a", "b"}}}},
			"chartName": "fluent-bit", "version": "0.1.0"}}}
	mc.objs["HelmChartProxy/other-ns"] = &unstructured.Unstructured{Object: map[string]any{"kind": "HelmChartProxy",
		"metadata": map[string]any{"name": "other-ns", "namespace": "elsewhere"},
		"spec":     map[string]any{"clusterSelector": map[string]any{"matchLabels": map[string]any{"team": "a"}}}}}
	mc.objs["HelmReleaseProxy/ms-web-x"] = &unstructured.Unstructured{Object: map[string]any{"kind": "HelmReleaseProxy",
		"metadata": map[string]any{"name": "ms-web-x", "namespace": "team", "labels": map[string]any{
			"cluster.x-k8s.io/cluster-name": "web", "helmreleaseproxy.addons.cluster.x-k8s.io/helmchartproxy-name": "addon-web-metrics-server"}},
		"status": map[string]any{"status": "deployed", "revision": int64(2), "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}}
	list, err := s.ClusterAddons("team", "web", DefaultAddonCatalog)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 || list[0].Kind != "cni" || list[1].Name != "metrics-server" || list[2].Proxy != "logging" {
		t.Fatalf("list: %+v", list)
	}
	if ms := list[1]; ms.Health != "Healthy" || ms.Revision != 2 || ms.DisplayName != "Metrics Server" || ms.Values != "replicas: 2\n" {
		t.Fatalf("metrics-server: %+v", ms)
	}
	if list[0].Health != "Progressing" || list[0].Status != "pending" {
		t.Fatalf("cni without release: %+v", list[0])
	}

	// Uninstall: proxy deleted, label removed.
	mc.patches = nil
	if _, err := s.UninstallAddon(ctx, "team", "web", a); err != nil {
		t.Fatal(err)
	}
	if mc.deleted[len(mc.deleted)-1] != "HelmChartProxy/addon-web-metrics-server" || !strings.Contains(mc.patches[0], `"addons.capi-dashboard.io/metrics-server":null`) {
		t.Fatalf("uninstall: %v %v", mc.deleted, mc.patches)
	}
}

func TestSelects(t *testing.T) {
	l := map[string]string{"env": "prod", "tier": "web"}
	for _, c := range []struct {
		sel  map[string]any
		want bool
	}{
		{map[string]any{}, false},
		{map[string]any{"matchLabels": map[string]any{"env": "prod"}}, true},
		{map[string]any{"matchLabels": map[string]any{"env": "dev"}}, false},
		{map[string]any{"matchExpressions": []any{map[string]any{"key": "env", "operator": "NotIn", "values": []any{"dev"}}}}, true},
		{map[string]any{"matchExpressions": []any{map[string]any{"key": "gpu", "operator": "Exists"}}}, false},
		{map[string]any{"matchExpressions": []any{map[string]any{"key": "gpu", "operator": "DoesNotExist"}}}, true},
	} {
		if got := selects(c.sel, l); got != c.want {
			t.Errorf("%v: %v", c.sel, got)
		}
	}
}
