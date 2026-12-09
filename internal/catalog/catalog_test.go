package catalog

import (
	"context"
	"path/filepath"
	"testing"

	"capi-dashboard/internal/core"
)

func TestCatalog(t *testing.T) {
	ctx := context.Background()
	store := &FileStore{Path: filepath.Join(t.TempDir(), "catalog.json")}
	defaults := []core.HelmAddon{{Name: "metrics-server", DisplayName: "Metrics Server", RepoURL: "https://example.org/charts", ChartName: "metrics-server", Namespace: "kube-system"}}
	c, err := New(ctx, defaults, store)
	if err != nil {
		t.Fatal(err)
	}
	if c.Info().Custom || len(c.List()) != 1 {
		t.Fatalf("starts from the defaults: %+v %v", c.Info(), c.List())
	}
	loki := core.HelmAddon{Name: "loki", DisplayName: " Loki ", RepoURL: "https://grafana.github.io/helm-charts", ChartName: "loki", Namespace: "monitoring",
		CRDChart: "dropped", Default: true}
	if added, err := c.Put(ctx, loki, "alice"); err != nil || !added {
		t.Fatalf("add: %v %v", added, err)
	}
	got, ok := c.Get("loki")
	if !ok || got.DisplayName != "Loki" || got.CRDChart != "" || got.Default {
		t.Fatalf("cleaned entry: %+v", got)
	}
	loki.Description = "Logs"
	if added, err := c.Put(ctx, loki, "alice"); err != nil || added {
		t.Fatalf("edit: %v %v", added, err)
	}
	if _, err := c.Delete(ctx, "metrics-server", "bob"); err != nil {
		t.Fatal(err)
	}
	// Reloaded from the store.
	c2, err := New(ctx, defaults, store)
	if err != nil {
		t.Fatal(err)
	}
	if l := c2.List(); len(l) != 1 || l[0].Name != "loki" || l[0].Description != "Logs" || c2.Info().UpdatedBy != "bob" {
		t.Fatalf("reloaded: %+v %+v", l, c2.Info())
	}
	if _, err := c2.Delete(ctx, "nope", "bob"); err == nil {
		t.Fatal("deleting an unknown entry must fail")
	}
	if err := c2.Reset(ctx, "bob"); err != nil || len(c2.List()) != 1 || c2.List()[0].Name != "metrics-server" {
		t.Fatalf("reset: %v %v", err, c2.List())
	}
}

func TestValidate(t *testing.T) {
	ok := core.HelmAddon{Name: "kyverno", DisplayName: "Kyverno", RepoURL: "https://kyverno.github.io/kyverno/", ChartName: "kyverno", Namespace: "kyverno"}
	if err := Validate(&ok); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*core.HelmAddon){
		"upper name":  func(a *core.HelmAddon) { a.Name = "Kyverno" },
		"reserved":    func(a *core.HelmAddon) { a.Name = "cni" },
		"no display":  func(a *core.HelmAddon) { a.DisplayName = " " },
		"oci":         func(a *core.HelmAddon) { a.RepoURL = "oci://ghcr.io/x" },
		"file":        func(a *core.HelmAddon) { a.RepoURL = "file:///etc" },
		"credentials": func(a *core.HelmAddon) { a.RepoURL = "https://u:p@example.org" },
		"namespace":   func(a *core.HelmAddon) { a.Namespace = "Kube_System" },
		"chart":       func(a *core.HelmAddon) { a.ChartName = "../x" },
		"release":     func(a *core.HelmAddon) { a.ReleaseName = "My Release" },
		"huge values": func(a *core.HelmAddon) { a.ValuesTemplate = string(make([]byte, core.MaxAddonValues+1)) },
	} {
		a := ok
		change(&a)
		if err := Validate(&a); err == nil {
			t.Errorf("%s: accepted %+v", name, a)
		}
	}
}
