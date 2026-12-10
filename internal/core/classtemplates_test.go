package core

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// catClient: a memClient that serves some kinds and records the applied objects.
type catClient struct {
	*memClient
	serves  map[string]bool // group/kind
	applied []string        // Kind/namespace/name
	args    []string        // of capi-controller-manager
}

func (c *catClient) Serves(group, kind string) bool { return c.serves[group+"/"+kind] }
func (c *catClient) Apply(_ context.Context, o *unstructured.Unstructured, _ bool) error {
	c.applied = append(c.applied, o.GetKind()+"/"+o.GetNamespace()+"/"+o.GetName())
	return nil
}
func (c *catClient) Create(context.Context, *unstructured.Unstructured) error { return nil }
func (c *catClient) ControllerArgs(context.Context, string, string) ([]string, error) {
	return c.args, nil
}
func (c *catClient) Get(g, kind, ns, name string) (*unstructured.Unstructured, error) {
	if kind == "Namespace" {
		return &unstructured.Unstructured{}, nil
	}
	return c.memClient.Get(g, kind, ns, name)
}

func catalogClient(infra ...string) *catClient {
	c := &catClient{memClient: &memClient{objs: map[string]*unstructured.Unstructured{}}, serves: map[string]bool{
		infraGroup + "/DevClusterTemplate": true}}
	for _, p := range infra {
		c.objs["Provider/infrastructure-"+p] = &unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"name": "infrastructure-" + p, "namespace": "cap" + p[:1] + "-system"},
			"type":     "InfrastructureProvider", "providerName": p, "version": "v1.15.0"}}
	}
	return c
}

func templateOf(t *testing.T, cat *ClassCatalog, id string) ClassTemplate {
	t.Helper()
	for _, x := range cat.Templates {
		if x.ID == id {
			return x
		}
	}
	t.Fatalf("no template %s", id)
	return ClassTemplate{}
}

func TestClassCatalogAvailability(t *testing.T) {
	// A fresh management cluster with the Docker provider only.
	c := catalogClient("docker")
	s := &Service{C: c}
	cat, err := s.ClassCatalog(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.InfraProviders) != 1 || cat.InfraProviders[0] != "docker" || cat.HelmAddons {
		t.Fatalf("catalog: %+v", cat)
	}
	if d := templateOf(t, cat, "docker-quick-start"); !d.Available || len(d.Installed) != 0 {
		t.Fatalf("docker: %+v", d)
	}
	if a := templateOf(t, cat, "aws-quick-start"); a.Available || !strings.Contains(strings.Join(a.Fix, " "), "clusterctl init --infrastructure aws") {
		t.Fatalf("aws without CAPA: %+v", a)
	}
	// The other infrastructures, with how to install them (not Docker, installed; not AWS, which has its card).
	var others []string
	for _, o := range cat.OtherProviders {
		others = append(others, o.Name)
		if o.Init != "clusterctl init --infrastructure "+o.Name || o.Repo == "" {
			t.Fatalf("other: %+v", o)
		}
	}
	if j := strings.Join(others, " "); !strings.Contains(j, "azure") || !strings.Contains(j, "vsphere") || strings.Contains(j, "docker") || strings.Contains(j, "aws") {
		t.Fatalf("others: %s", j)
	}

	// CAPA installed, but not the Add-on Provider for Helm (the AWS cloud controller manager needs it).
	c = catalogClient("aws")
	cat, _ = (&Service{C: c}).ClassCatalog(context.Background(), nil)
	if a := templateOf(t, cat, "aws-quick-start"); a.Available || a.Fix[0] != "clusterctl init --addon helm" {
		t.Fatalf("aws without CAAPH: %+v", a)
	}
	c.serves[HelmAddonGroup+"/HelmChartProxy"] = true
	cat, _ = (&Service{C: c}).ClassCatalog(context.Background(), nil)
	if a := templateOf(t, cat, "aws-quick-start"); !a.Available || len(a.Before) == 0 {
		t.Fatalf("aws: %+v", a)
	}

	// An old Docker provider (DockerClusterTemplate only).
	c = catalogClient("docker")
	c.serves = map[string]bool{infraGroup + "/DockerClusterTemplate": true}
	cat, _ = (&Service{C: c}).ClassCatalog(context.Background(), nil)
	if d := templateOf(t, cat, "docker-quick-start"); d.Available || !strings.Contains(d.Reason, "too old") {
		t.Fatalf("old docker: %+v", d)
	}

	// Already installed in a namespace.
	c = catalogClient("docker")
	c.objs["ClusterClass/quick-start"] = &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "quick-start", "namespace": "team"}}}
	cat, _ = (&Service{C: c}).ClassCatalog(context.Background(), nil)
	if d := templateOf(t, cat, "docker-quick-start"); len(d.Installed) != 1 || d.Installed[0] != "team" {
		t.Fatalf("installed: %+v", d)
	}
}

func TestInstallClassTemplate(t *testing.T) {
	c := catalogClient("docker")
	s := &Service{C: c}
	res, err := s.InstallClassTemplate(context.Background(), nil, "docker-quick-start", "team-a", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Message, "ClusterClass quick-start installed in namespace team-a") {
		t.Fatalf("message: %s", res.Message)
	}
	want := []string{"ClusterClass/team-a/quick-start", "DevClusterTemplate/team-a/quick-start-cluster", "KubeadmControlPlaneTemplate/team-a/quick-start-control-plane",
		"DevMachineTemplate/team-a/quick-start-control-plane", "KubeadmConfigTemplate/team-a/quick-start-default-worker-bootstraptemplate"}
	got := strings.Join(c.applied, " ")
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Fatalf("%s not applied: %s", w, got)
		}
	}
	if _, err := s.InstallClassTemplate(context.Background(), nil, "aws-quick-start", "default", nil, false); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("aws without CAPA: %v", err)
	}
	if _, err := s.InstallClassTemplate(context.Background(), nil, "docker-quick-start", "Bad_NS", nil, false); err == nil {
		t.Fatal("invalid namespace accepted")
	}
	if _, err := s.InstallClassTemplate(context.Background(), nil, "nope", "default", nil, false); err == nil {
		t.Fatal("unknown template accepted")
	}
}

// The AWS entries are copies of deploy/clusterclasses/aws (documented there for a manual kubectl apply).
func TestClassTemplateCopies(t *testing.T) {
	for src, dst := range map[string]string{
		"../../deploy/clusterclasses/aws/clusterclass.yaml": "classtemplates/aws-quick-start.yaml",
		"../../deploy/clusterclasses/aws/aws-ccm.yaml":      "classtemplates/aws-ccm.yaml",
	} {
		a, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := classTemplateFiles.ReadFile(dst)
		if string(a) != string(b) {
			t.Fatalf("internal/core/%s differs from %s: copy it again", dst, src)
		}
	}
	for _, tpl := range builtinTemplates() {
		text, err := templateText(context.Background(), nil, tpl)
		if err != nil {
			t.Fatalf("%s: %v", tpl.ID, err)
		}
		objs, missing, err := renderTemplate(text, "x", nil)
		if err != nil || len(missing) > 0 || len(objs) < 3 {
			t.Fatalf("%s: %d objects, %v", tpl.ID, len(objs), err)
		}
		found := false
		for _, o := range objs {
			found = found || (o.GetKind() == "ClusterClass" && o.GetName() == tpl.Name)
			if o.GetNamespace() != "x" {
				t.Fatalf("%s: %s/%s in namespace %q", tpl.ID, o.GetKind(), o.GetName(), o.GetNamespace())
			}
		}
		if !found {
			t.Fatalf("%s: no ClusterClass %s", tpl.ID, tpl.Name)
		}
	}
}

func TestTopologyCheck(t *testing.T) {
	core := func(c *catClient, v string) {
		c.objs["Provider/cluster-api"] = &unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"name": "cluster-api", "namespace": "capi-system"},
			"type":     "CoreProvider", "providerName": "cluster-api", "version": v}}
	}
	for _, tc := range []struct {
		version string
		args    []string
		on      bool
	}{
		{"v1.15.0", []string{"--feature-gates=MachinePool=true"}, true},                      // on by default
		{"v1.15.0", []string{"--feature-gates=ClusterTopology=false"}, false},                // turned off
		{"v1.14.4", []string{"--leader-elect", "--feature-gates=MachinePool=true"}, false},   // off by default before 1.15
		{"v1.14.4", []string{"--feature-gates=MachinePool=true,ClusterTopology=true"}, true}, // turned on
		{"v1.10.2", []string{"--feature-gates=ClusterTopology=TRUE,RuntimeSDK=false"}, true}, // case
	} {
		c := catalogClient("docker")
		core(c, tc.version)
		c.args = tc.args
		cat, err := (&Service{C: c}).ClassCatalog(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		d := templateOf(t, cat, "docker-quick-start")
		if cat.Topology.Enabled != tc.on || d.Available != tc.on {
			t.Fatalf("%s %v: topology %+v, docker available %v", tc.version, tc.args, cat.Topology, d.Available)
		}
		if !tc.on && (!strings.Contains(d.Reason, "ClusterTopology") || !strings.Contains(d.Fix[0], "-n capi-system edit deployment capi-controller-manager")) {
			t.Fatalf("fix: %+v", d)
		}
	}
}

func TestReleaseClassName(t *testing.T) {
	for file, want := range map[string]string{
		"clusterclass-quick-start.yaml":              "quick-start",
		"clusterclass-template.yaml":                 "template",
		"cluster-template-simple-clusterclass.yaml":  "simple",
		"cluster-template-aks-aso-clusterclass.yaml": "aks-aso",
		"cluster-template-clusterclass.yaml":         "default",
		"cluster-template-clusterclass-rke2.yaml":    "rke2",
		"cluster-template-topology.yaml":             "",
		"cluster-template-development.yaml":          "",
		"infrastructure-components.yaml":             "",
	} {
		got, ok := releaseClassName(file)
		if got != want || ok != (want != "") {
			t.Errorf("%s: %q %v", file, got, ok)
		}
	}
}

func TestSubstitute(t *testing.T) {
	text := "a: ${NAMESPACE}\nb: ${REGION:=eu-west-3}\nc: ${KEY}\nd: ${KEY}\ne: ${OPT:-}\nf: ${REGION}\n"
	vars := templateVariables(text)
	if len(vars) != 3 || vars[0].Name != "REGION" || vars[0].Required || vars[0].Default != "eu-west-3" || vars[1].Name != "KEY" || !vars[1].Required || vars[2].Required {
		t.Fatalf("variables: %+v", vars)
	}
	if _, missing := substitute(text, map[string]string{"NAMESPACE": "ns"}); len(missing) != 1 || missing[0] != "KEY" {
		t.Fatalf("missing: %v", missing)
	}
	out, missing := substitute(text, map[string]string{"NAMESPACE": "ns", "KEY": "k1"})
	if len(missing) != 0 || out != "a: ns\nb: eu-west-3\nc: k1\nd: k1\ne: \nf: eu-west-3\n" {
		t.Fatalf("%q %v", out, missing)
	}
}

// A provider that publishes ClusterClasses with its release (GitHub answered by a test server).
func TestReleaseTemplates(t *testing.T) {
	files := map[string]string{
		"/dl/clusterclass-quick-start.yaml": "kind: ClusterClass\napiVersion: cluster.x-k8s.io/v1beta2\nmetadata: {name: quick-start}\n",
		"/dl/clusterclass-in-memory.yaml":   "kind: ClusterClass\napiVersion: cluster.x-k8s.io/v1beta2\nmetadata: {name: in-memory}\n",
		"/dl/cluster-template-simple-clusterclass.yaml": `apiVersion: cluster.x-k8s.io/v1beta2
kind: ClusterClass
metadata: {name: "${CLUSTER_CLASS_NAME:=simple}", namespace: "${NAMESPACE}"}
spec: {infrastructure: {templateRef: {apiVersion: infrastructure.cluster.x-k8s.io/v1beta2, kind: AWSClusterTemplate, name: "${CLUSTER_CLASS_NAME:=simple}"}}}
---
apiVersion: infrastructure.cluster.x-k8s.io/v1beta2
kind: AWSClusterTemplate
metadata: {name: "${CLUSTER_CLASS_NAME:=simple}"}
spec: {template: {spec: {region: "${AWS_REGION}"}}}
---
apiVersion: cluster.x-k8s.io/v1beta2
kind: Cluster
metadata: {name: "${CLUSTER_NAME}"}
`,
		"/dl/cluster-template-secret-clusterclass.yaml": "apiVersion: cluster.x-k8s.io/v1beta2\nkind: ClusterClass\nmetadata: {name: s}\n---\napiVersion: v1\nkind: Secret\nmetadata: {name: creds}\nstringData: {password: \"${PASSWORD}\"}\n",
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asset := func(n string) string {
			return fmt.Sprintf(`{"name":%q,"browser_download_url":%q}`, n, srv.URL+"/dl/"+n)
		}
		switch r.URL.Path {
		case "/repos/kubernetes-sigs/cluster-api/releases/tags/v1.15.0":
			fmt.Fprintf(w, `{"assets":[%s,%s,%s]}`, asset("clusterclass-quick-start.yaml"), asset("clusterclass-in-memory.yaml"), asset("core-components.yaml"))
		case "/repos/kubernetes-sigs/cluster-api-provider-aws/releases/tags/v2.13.1":
			fmt.Fprintf(w, `{"assets":[%s,%s,%s]}`, asset("cluster-template-simple-clusterclass.yaml"), asset("cluster-template-secret-clusterclass.yaml"), asset("cluster-template.yaml"))
		default:
			if b, ok := files[r.URL.Path]; ok {
				fmt.Fprint(w, b)
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	rel := &Releases{Base: srv.URL}

	c := catalogClient("docker", "aws")
	c.objs["Provider/infrastructure-docker"].Object["version"] = "v1.15.0"
	c.objs["Provider/infrastructure-aws"].Object["version"] = "v2.13.1"
	c.serves[HelmAddonGroup+"/HelmChartProxy"] = true
	c.serves[CAPIGroup+"/ClusterClass"] = true
	s := &Service{C: c}
	cat, err := s.ClassCatalog(context.Background(), rel)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, x := range cat.Templates {
		ids = append(ids, x.ID)
	}
	got := strings.Join(ids, " ")
	// Docker: quick-start is built in (not listed twice), in-memory belongs to another provider.
	if strings.Contains(got, "release:docker") || !strings.Contains(got, "release:aws:cluster-template-simple-clusterclass.yaml") || len(cat.Errors) != 0 {
		t.Fatalf("templates: %s, errors %v", got, cat.Errors)
	}

	// Preview: variables, objects (the Cluster left out), a type of a provider not installed.
	p, err := s.PreviewClassTemplate(context.Background(), rel, "release:aws:cluster-template-simple-clusterclass.yaml", "team")
	if err != nil {
		t.Fatal(err)
	}
	var vars []string
	for _, v := range p.Variables {
		vars = append(vars, v.Name)
	}
	// The Cluster and its variable (CLUSTER_NAME) are left out: they belong to a cluster, not to the class.
	if strings.Join(vars, ",") != "CLUSTER_CLASS_NAME,AWS_REGION" || len(p.Objects) != 2 || p.Objects[0].Name != "simple" || !strings.Contains(p.Problem, "does not know AWSClusterTemplate") {
		t.Fatalf("preview: %v %+v %q", vars, p.Objects, p.Problem)
	}
	if _, err := s.InstallClassTemplate(context.Background(), rel, "release:aws:cluster-template-simple-clusterclass.yaml", "team", nil, false); err == nil {
		t.Fatal("installed with a type the cluster does not serve")
	}
	c.serves[infraGroup+"/AWSClusterTemplate"] = true
	if _, err := s.InstallClassTemplate(context.Background(), rel, "release:aws:cluster-template-simple-clusterclass.yaml", "team", nil, false); err == nil || !strings.Contains(err.Error(), "AWS_REGION") {
		t.Fatalf("missing variable: %v", err)
	}
	res, err := s.InstallClassTemplate(context.Background(), rel, "release:aws:cluster-template-simple-clusterclass.yaml", "team",
		map[string]string{"AWS_REGION": "eu-west-1"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.ClusterClass != "simple" || res.Namespace != "team" || strings.Join(c.applied, " ") != "ClusterClass/team/simple AWSClusterTemplate/team/simple" {
		t.Fatalf("install: %+v %v", res, c.applied)
	}

	// A Secret the ClusterClass does not reference: left out, its variable is not asked for.
	p, _ = s.PreviewClassTemplate(context.Background(), rel, "release:aws:cluster-template-secret-clusterclass.yaml", "team")
	if p.Problem != "" || len(p.Objects) != 1 || len(p.Variables) != 0 || !strings.Contains(p.Command, "clusterctl generate yaml --from") {
		t.Fatalf("secret: %+v", p)
	}

	// A ClusterClass of the same name for another infrastructure (the Docker quick-start…): never overwritten.
	c.applied = nil
	c.objs["ClusterClass/simple"] = &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "simple", "namespace": "team"},
		"spec": map[string]any{"infrastructure": map[string]any{"templateRef": map[string]any{"kind": "DevClusterTemplate", "name": "simple"}}}}}
	p, _ = s.PreviewClassTemplate(context.Background(), rel, "release:aws:cluster-template-simple-clusterclass.yaml", "team")
	if !strings.Contains(p.Problem, "ClusterClass/simple (for DevCluster)") {
		t.Fatalf("conflict preview: %q", p.Problem)
	}
	if _, err := s.InstallClassTemplate(context.Background(), rel, "release:aws:cluster-template-simple-clusterclass.yaml", "team",
		map[string]string{"AWS_REGION": "eu-west-1"}, false); err == nil || len(c.applied) != 0 {
		t.Fatalf("overwrote another ClusterClass: %v %v", err, c.applied)
	}
	// The same ClusterClass again (same infrastructure): an update.
	c.objs["ClusterClass/simple"].Object["spec"] = map[string]any{"infrastructure": map[string]any{"templateRef": map[string]any{"kind": "AWSClusterTemplate", "name": "simple"}}}
	if _, err := s.InstallClassTemplate(context.Background(), rel, "release:aws:cluster-template-simple-clusterclass.yaml", "team",
		map[string]string{"AWS_REGION": "eu-west-1"}, false); err != nil {
		t.Fatalf("update: %v", err)
	}
	delete(c.objs, "ClusterClass/simple")

	// GitHub unreachable: the built-in entries remain, the error is reported.
	srv.Close()
	cat, err = s.ClassCatalog(context.Background(), &Releases{Base: srv.URL})
	if err != nil || len(cat.Errors) != 2 || len(cat.Templates) != 2 {
		t.Fatalf("offline: %v %v %d", err, cat.Errors, len(cat.Templates))
	}
}
