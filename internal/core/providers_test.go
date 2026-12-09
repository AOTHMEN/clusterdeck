package core

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestProviderUpdates(t *testing.T) {
	releases := map[string]string{
		"kubernetes-sigs/cluster-api":                     `[{"tag_name":"v1.15.0-rc.1","prerelease":true},{"tag_name":"v1.15.1"},{"tag_name":"v1.14.6"},{"tag_name":"v1.14.4"},{"tag_name":"v1.13.9"}]`,
		"kubernetes-sigs/cluster-api-addon-provider-helm": `[{"tag_name":"v0.6.6"},{"tag_name":"v0.6.5"}]`,
	}
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		repo := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"), "/releases")
		if b, ok := releases[repo]; ok {
			fmt.Fprint(w, b)
			return
		}
		http.NotFound(w, r)
	}))
	defer gh.Close()

	prov := func(ns, name, typ, pn, v string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": name, "namespace": ns},
			"type": typ, "providerName": pn, "version": v}}
	}
	mc := &memClient{objs: map[string]*unstructured.Unstructured{
		"Provider/cluster-api":           prov("capi-system", "cluster-api", "CoreProvider", "cluster-api", "v1.14.4"),
		"Provider/bootstrap-kubeadm":     prov("capi-kubeadm-bootstrap-system", "bootstrap-kubeadm", "BootstrapProvider", "kubeadm", "v1.14.4"),
		"Provider/infrastructure-docker": prov("capd-system", "infrastructure-docker", "InfrastructureProvider", "docker", "v1.14.4"),
		"Provider/addon-helm":            prov("caaph-system", "addon-helm", "AddonProvider", "helm", "v0.6.6"),
		"Provider/infrastructure-acme":   prov("acme-system", "infrastructure-acme", "InfrastructureProvider", "acme", "v0.1.0"),
	}}
	s := &Service{C: mc}
	up, err := s.ProviderUpdates(context.Background(), &Releases{Base: gh.URL}, "dev")
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]ProviderUpdate{}
	for _, p := range up.Providers {
		by[p.Name] = p
	}
	if p := by["cluster-api"]; p.Status != "patch" || p.LatestPatch != "v1.14.6" || p.Latest != "v1.15.1" || p.Target != "v1.15.1" {
		t.Fatalf("core: %+v", p)
	}
	if p := by["addon-helm"]; p.Status != "up-to-date" || p.Target != "" {
		t.Fatalf("helm: %+v", p)
	}
	if p := by["infrastructure-acme"]; p.Status != "unknown" || !strings.Contains(p.Error, "PROVIDER_REPOS") {
		t.Fatalf("acme: %+v", p)
	}
	for _, want := range []string{"--kubeconfig dev.kubeconfig", "--core capi-system/cluster-api:v1.15.1",
		"--bootstrap capi-kubeadm-bootstrap-system/kubeadm:v1.15.1", "--infrastructure capd-system/docker:v1.15.1"} {
		if !strings.Contains(up.Command, want) {
			t.Fatalf("command lacks %q:\n%s", want, up.Command)
		}
	}
	if strings.Contains(up.Command, "helm") || strings.Contains(up.Command, "acme") {
		t.Fatalf("command: %s", up.Command)
	}
	if !strings.Contains(up.PatchOnly, "--core capi-system/cluster-api:v1.14.6") {
		t.Fatalf("patch command: %s", up.PatchOnly)
	}

	if err := LoadProviderRepos("InfrastructureProvider/acme=acme/cluster-api-provider-acme"); err != nil || ProviderRepos["InfrastructureProvider/acme"] != "acme/cluster-api-provider-acme" {
		t.Fatal(err)
	}
	delete(ProviderRepos, "InfrastructureProvider/acme")
	if err := LoadProviderRepos("acme"); err == nil {
		t.Fatal("bad PROVIDER_REPOS accepted")
	}
}
