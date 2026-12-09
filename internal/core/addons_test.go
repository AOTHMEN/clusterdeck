package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

func TestParseIndex(t *testing.T) {
	idx := []byte(`apiVersion: v1
entries:
  tigera-operator:
  - version: v3.9.2
  - version: v3.34.0
  - version: v3.35.0-0.dev
  - version: v3.33.1
  - version: v3.10.0
    deprecated: true
  other:
  - version: 9.9.9
`)
	got, err := parseIndex(idx, "tigera-operator", 2)
	if err != nil || strings.Join(got, ",") != "v3.34.0,v3.33.1" {
		t.Fatalf("got %v %v", got, err)
	}
	if _, err := parseIndex(idx, "missing", 0); err == nil {
		t.Fatal("missing chart accepted")
	}
}

func TestCNIProxies(t *testing.T) {
	a := DefaultCNICatalog[0]
	objs, meta, err := CNIProxies(a, "team-a", "web", "v3.34.0", false)
	if err != nil || len(objs) != 2 {
		t.Fatal(len(objs), err)
	}
	obj := objs[0]
	if obj.GetName() != "cni-web" || obj.GetNamespace() != "team-a" ||
		meta.Labels[CNILabel] != "calico" || meta.Labels[CNIClusterLabel] != "web" || meta.Annotations[CNIVersionAnnotation] != "v3.34.0" {
		t.Fatalf("proxy %s/%s meta %v", obj.GetNamespace(), obj.GetName(), meta)
	}
	if _, ok := meta.Labels[CNIVersionLabel]; ok {
		t.Fatal("the version must not be a label: proxies shared per version (first console versions) would select the cluster")
	}
	spec := obj.Object["spec"].(map[string]any)
	if spec["version"] != "v3.34.0" || spec["chartName"] != "tigera-operator" || !strings.Contains(spec["valuesTemplate"].(string), "enabled: false") {
		t.Fatalf("spec %v", spec)
	}
	// Each proxy selects this cluster only.
	for _, o := range objs {
		sel := o.Object["spec"].(map[string]any)["clusterSelector"].(map[string]any)["matchLabels"].(map[string]any)
		if len(sel) != 1 || sel[CNIClusterLabel] != "web" {
			t.Fatalf("%s selector %v", o.GetName(), sel)
		}
	}
	// The companion: its own fixed version, the cluster's pod CIDR.
	res := objs[1]
	rs := res.Object["spec"].(map[string]any)
	if res.GetName() != "cni-web-resources" || rs["chartName"] != "raw" || rs["version"] != "2.0.2" || rs["releaseName"] != "calico-resources" ||
		rs["namespace"] != "tigera-operator" || !strings.Contains(rs["valuesTemplate"].(string), ".Cluster.spec.clusterNetwork.pods.cidrBlocks") {
		t.Fatalf("companion %s %v", res.GetName(), rs)
	}
	if got := strings.Join(CNIProxyNames(a, "web"), ","); got != "cni-web,cni-web-resources" {
		t.Fatalf("names %s", got)
	}

	// With a CRD chart: installed first, same version, no values, its own release.
	withCRD := a
	withCRD.CRDChart = "calico-crds"
	objs, _, _ = CNIProxies(withCRD, "team-a", "web", "v3.34.0", true)
	if len(objs) != 3 || objs[0].GetName() != "cni-web-crds" || objs[1].GetName() != "cni-web" {
		t.Fatalf("got %d proxies", len(objs))
	}
	crd := objs[0].Object["spec"].(map[string]any)
	if crd["chartName"] != "calico-crds" || crd["version"] != "v3.34.0" || crd["releaseName"] != "calico-crds" || crd["valuesTemplate"] != nil {
		t.Fatalf("crd spec %v", crd)
	}
	if y, _, _ := CNIProxyYAML(withCRD, "team-a", "web", "v3.34.0", true); strings.Count(y, "kind: HelmChartProxy") != 3 || !strings.Contains(y, "\n---\n") {
		t.Fatalf("yaml %s", y)
	}
	// Cilium has no CRD chart: withCRDs changes nothing.
	if objs, _, _ := CNIProxies(DefaultCNICatalog[1], "default", "web", "1.20.5", true); len(objs) != 1 {
		t.Fatalf("cilium: %d proxies", len(objs))
	}

	for _, bad := range []string{"latest", "v3.34.0; rm", "3.34", ""} {
		if _, _, err := CNIProxies(a, "default", "web", bad, false); err == nil {
			t.Errorf("version %q accepted", bad)
		}
	}
	if _, _, err := CNIProxies(a, "default", "Web_1", "v3.34.0", false); err == nil {
		t.Error("invalid cluster name accepted")
	}
}

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"v3.33.1", "v3.31.7", 1}, {"v3.31.7", "v3.33.1", -1}, {"v3.9.0", "v3.10.0", -1}, {"1.20.5", "1.20.5", 0}, {"x", "v1.0.0", -1}} {
		if got := CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("%s vs %s: %d", c.a, c.b, got)
		}
	}
}

// fakeClient: the calls InstallHelmCNI makes. Other methods of Client are not used (nil interface: panic).
type fakeClient struct {
	Client
	cluster *unstructured.Unstructured
	applied []string
	deleted []string
	patch   string
}

func (f *fakeClient) Serves(string, string) bool { return true }
func (f *fakeClient) Get(_, _, _, _ string) (*unstructured.Unstructured, error) {
	return f.cluster, nil
}
func (f *fakeClient) Apply(_ context.Context, o *unstructured.Unstructured, _ bool) error {
	f.applied = append(f.applied, o.GetName()+"@"+o.Object["spec"].(map[string]any)["version"].(string))
	return nil
}
func (f *fakeClient) Delete(_ context.Context, _, _, _, name string) error {
	f.deleted = append(f.deleted, name)
	return ErrNotFound
}
func (f *fakeClient) Patch(_ context.Context, _, _, _, _ string, _ types.PatchType, data []byte) error {
	f.patch = string(data)
	return nil
}

func TestInstallHelmCNIUpgrade(t *testing.T) {
	a := DefaultCNICatalog[0]
	cluster := func(labels, annotations map[string]string) *fakeClient {
		c := &unstructured.Unstructured{Object: map[string]any{}}
		c.SetLabels(labels)
		c.SetAnnotations(annotations)
		return &fakeClient{cluster: c}
	}
	own := map[string]string{CNILabel: "calico", CNIClusterLabel: "web"}
	at := func(v string) map[string]string { return map[string]string{CNIVersionAnnotation: v} }

	// Upgrade: the same proxies, applied with the new version (helm upgrade in place), annotation updated.
	f := cluster(own, at("v3.31.7"))
	r, err := (&Service{C: f}).InstallHelmCNI(context.Background(), "team-a", "web", a, "v3.33.1", false)
	if err != nil || !strings.Contains(r.Message, "from v3.31.7 to v3.33.1") {
		t.Fatal(r, err)
	}
	if strings.Join(f.applied, ",") != "cni-web@v3.33.1,cni-web-resources@2.0.2" || !strings.Contains(f.patch, `"capi-dashboard.io/cni-version":"v3.33.1"`) {
		t.Fatalf("applied %v patch %s", f.applied, f.patch)
	}

	// Refused: downgrade, same version, another CNI, CNI of the first console versions (shared proxy).
	for name, f := range map[string]*fakeClient{
		"downgrade":    cluster(own, at("v3.33.1")),
		"same version": cluster(own, at("v3.31.7")),
		"other CNI":    cluster(map[string]string{CNILabel: "cilium", CNIClusterLabel: "web"}, at("1.20.5")),
		"shared proxy": cluster(map[string]string{CNILabel: "calico", CNIVersionLabel: "v3.31.7"}, nil),
	} {
		if _, err := (&Service{C: f}).InstallHelmCNI(context.Background(), "team-a", "web", a, "v3.31.7", false); err == nil || len(f.applied) > 0 {
			t.Errorf("%s: accepted (%v)", name, f.applied)
		}
	}

	// Deleting the cluster: its proxies get it as owner (garbage-collected once it is gone), not deleted at once.
	f = cluster(own, at("v3.33.1"))
	f.cluster.SetName("web")
	f.cluster.SetNamespace("team-a")
	f.cluster.SetUID("uid-1")
	(&Service{C: f}).OwnCNIProxies(context.Background(), f.cluster, a)
	if len(f.deleted) != 0 || !strings.Contains(f.patch, `"ownerReferences":[{`) || !strings.Contains(f.patch, `"uid":"uid-1"`) {
		t.Fatalf("deleted %v patch %s", f.deleted, f.patch)
	}

	// First install on a cluster without a CNI.
	f = cluster(nil, nil)
	if r, err := (&Service{C: f}).InstallHelmCNI(context.Background(), "team-a", "web", a, "v3.33.1", false); err != nil || !strings.Contains(r.Message, "installs it") {
		t.Fatal(r, err)
	}
}

func TestWithCRDs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`entries:
  tigera-operator: [{version: v3.33.1}, {version: v3.31.7}]
  crd.projectcalico.org.v1: [{version: v3.33.1}, {version: v3.32.0}]
`))
	}))
	defer srv.Close()
	a := DefaultCNICatalog[0]
	a.RepoURL = srv.URL
	a.CRDChart = "crd.projectcalico.org.v1"
	c := &ChartVersions{Max: 1}
	if !c.WithCRDs(context.Background(), a, "v3.33.1") || c.WithCRDs(context.Background(), a, "v3.31.7") {
		t.Fatal("CRD chart detection")
	}
	if !c.WithCRDs(context.Background(), a, "v3.32.0") { // beyond Max: still known
		t.Fatal("older CRD chart version not found")
	}
	if v, _ := c.Versions(context.Background(), a); len(v) != 1 {
		t.Fatalf("Max not applied: %v", v)
	}
	var none *ChartVersions
	if none.WithCRDs(context.Background(), a, "v3.33.1") {
		t.Fatal("nil ChartVersions")
	}
}
