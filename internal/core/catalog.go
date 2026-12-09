package core

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"capi-dashboard/internal/u"
)

// Add-ons catalog: charts other than the CNI (metrics-server, cert-manager, an ingress controller, Argo CD…) that
// admins install, upgrade and remove cluster by cluster, through the Add-on Provider for Helm (CAAPH), like the CNI.
//
// Each installed add-on has its own HelmChartProxy "addon-<cluster>-<add-on>" in the cluster's namespace, which
// selects the cluster by the label addons.capi-dashboard.io/<add-on>=<cluster>. Changing its version makes CAAPH run
// "helm upgrade"; deleting it (and the label) makes CAAPH run "helm uninstall". The state of the release is read
// from the HelmReleaseProxy CAAPH keeps for each (proxy, cluster).

const (
	// AddonClusterLabel: on the HelmChartProxies of an add-on, the name of the cluster they belong to.
	AddonClusterLabel = "capi-dashboard.io/addon-cluster"
	// AddonSelectorPrefix + <add-on>: label on the Cluster, selector of the add-on's HelmChartProxy.
	AddonSelectorPrefix = "addons.capi-dashboard.io/"
	// MaxAddonValues: size limit of the values a user gives.
	MaxAddonValues = 64 << 10
)

// DefaultAddonCatalog is used when ADDON_CATALOG is not set.
var DefaultAddonCatalog = []HelmAddon{
	{
		Name: "metrics-server", DisplayName: "Metrics Server", Category: "Observability",
		Description: "CPU and memory of nodes and pods (kubectl top, HorizontalPodAutoscaler, the Metrics tab of the console). " +
			"--kubelet-insecure-tls: kubeadm's kubelets serve a self-signed certificate.",
		RepoURL: "https://kubernetes-sigs.github.io/metrics-server/", ChartName: "metrics-server", Namespace: "kube-system",
		ValuesTemplate: "args:\n- --kubelet-insecure-tls\n",
	},
	{
		Name: "cert-manager", DisplayName: "cert-manager", Category: "Security",
		Description: "X.509 certificates for the workloads (ACME / Let's Encrypt, private CA, Vault), renewed automatically.",
		RepoURL:     "https://charts.jetstack.io", ChartName: "cert-manager", Namespace: "cert-manager",
		ValuesTemplate: "crds:\n  enabled: true\n",
	},
	{
		Name: "traefik", DisplayName: "Traefik", Category: "Networking",
		Description: "Ingress and Gateway API controller. NodePort by default: use a LoadBalancer Service where the infrastructure provides one.",
		RepoURL:     "https://traefik.github.io/charts", ChartName: "traefik", Namespace: "traefik",
		ValuesTemplate: "service:\n  type: NodePort\n",
	},
	{
		Name: "argo-cd", DisplayName: "Argo CD", Category: "Delivery",
		Description: "GitOps continuous delivery: deploys and keeps in sync the applications described in Git repositories.",
		RepoURL:     "https://argoproj.github.io/argo-helm", ChartName: "argo-cd", Namespace: "argocd", ReleaseName: "argocd",
	},
}

// LoadAddonCatalog reads ADDON_CATALOG (same format as CNI_CATALOG), or returns the default catalog.
func LoadAddonCatalog(path string) ([]HelmAddon, error) {
	if path == "" {
		return DefaultAddonCatalog, nil
	}
	return LoadCNICatalog(path)
}

// ClusterAddon is a Helm release of a cluster: an add-on of the catalog, its CNI, or any other HelmChartProxy that
// selects it.
type ClusterAddon struct {
	Name        string `json:"name"` // add-on of the catalog (empty for the others)
	DisplayName string `json:"displayName"`
	Kind        string `json:"kind"` // addon, cni, other
	Proxy       string `json:"proxy"`
	Chart       string `json:"chart"`
	Version     string `json:"version"`
	Namespace   string `json:"namespace"`
	Release     string `json:"release"`
	// Status of the release (deployed, failed, pending-install, uninstalling…), from its HelmReleaseProxy.
	Status   string `json:"status"`
	Health   string `json:"health"`
	Message  string `json:"message,omitempty"`
	Revision int64  `json:"revision,omitempty"`
	Values   string `json:"values,omitempty"` // values template of the proxy (add-ons of the catalog)
	Deleting bool   `json:"deleting,omitempty"`
}

func addonProxyName(cluster, addon string) string { return "addon-" + cluster + "-" + addon }

// AddonProxy returns the HelmChartProxy that installs version of a in cluster ns/cluster, with values (the catalog's
// when empty).
func AddonProxy(a HelmAddon, ns, cluster, version, values string) (*unstructured.Unstructured, error) {
	if !stableVersion.MatchString(version) {
		return nil, BadRequest("Invalid version %q", version)
	}
	if !clusterName.MatchString(cluster) {
		return nil, BadRequest("Invalid cluster name %q", cluster)
	}
	if len(values) > MaxAddonValues {
		return nil, BadRequest("Values over %d KiB", MaxAddonValues>>10)
	}
	if strings.TrimSpace(values) == "" {
		values = a.ValuesTemplate
	}
	p := helmChartProxy(a, ns, addonProxyName(cluster, a.Name), a.RepoURL, a.ChartName, firstNonEmpty(a.ReleaseName, a.Name), version,
		map[string]string{AddonSelectorPrefix + a.Name: cluster}, values, a.DisplayName+" "+version)
	p.SetLabels(map[string]string{AddonLabel: a.Name, AddonClusterLabel: cluster})
	return p, nil
}

// InstallAddon installs an add-on of the catalog in a cluster, or upgrades it (a newer version, or new values).
func (s *Service) InstallAddon(ctx context.Context, ns, name string, a HelmAddon, version, values string) (*Result, error) {
	if !s.HelmAddonsAvailable() {
		return nil, BadRequest("The Cluster API Add-on Provider for Helm is not installed on this management cluster (clusterctl init --addon helm)")
	}
	cluster, err := s.getCluster(ns, name)
	if err != nil {
		return nil, err
	}
	if cluster.GetDeletionTimestamp() != nil {
		return nil, BadRequest("%s/%s is being deleted", ns, name)
	}
	verb := "installs"
	cur, err := s.C.Get(HelmAddonGroup, "HelmChartProxy", ns, addonProxyName(name, a.Name))
	switch {
	case err == nil:
		old := u.Str(cur.Object, "spec", "version")
		if strings.TrimSpace(values) == "" {
			values = u.Str(cur.Object, "spec", "valuesTemplate") // an upgrade keeps the values
		}
		if c := CompareVersions(version, old); c < 0 {
			return nil, BadRequest("Downgrading %s from %s to %s is not supported", a.DisplayName, old, version)
		} else if c == 0 && values == u.Str(cur.Object, "spec", "valuesTemplate") {
			return nil, BadRequest("%s/%s already runs %s %s with these values", ns, name, a.DisplayName, version)
		} else if c == 0 {
			verb = "applies the new values of " + a.DisplayName + " in"
		} else {
			verb = "upgrades " + a.DisplayName + " from " + old + " to " + version + " in"
		}
	case !errors.Is(err, ErrNotFound) && !apierrors.IsNotFound(err):
		return nil, err
	}
	p, err := AddonProxy(a, ns, name, version, values)
	if err != nil {
		return nil, err
	}
	if err := s.C.Apply(ctx, p, false); err != nil {
		return nil, err
	}
	patch := map[string]any{"metadata": map[string]any{"labels": map[string]any{AddonSelectorPrefix + a.Name: name}}}
	if err := s.C.Patch(ctx, CAPIGroup, "Cluster", ns, name, types.MergePatchType, mustJSON(patch)); err != nil {
		return nil, err
	}
	if verb == "installs" {
		return &Result{fmt.Sprintf("%s %s requested: the Add-on Provider for Helm installs it in %s/%s within a few minutes", a.DisplayName, version, ns, name)}, nil
	}
	return &Result{fmt.Sprintf("The Add-on Provider for Helm %s %s/%s (helm upgrade, in place)", verb, ns, name)}, nil
}

// UninstallAddon removes an add-on of the catalog from a cluster: CAAPH runs "helm uninstall".
func (s *Service) UninstallAddon(ctx context.Context, ns, name string, a HelmAddon) (*Result, error) {
	if _, err := s.getCluster(ns, name); err != nil {
		return nil, err
	}
	err := s.C.Delete(ctx, HelmAddonGroup, "HelmChartProxy", ns, addonProxyName(name, a.Name))
	if errors.Is(err, ErrNotFound) || apierrors.IsNotFound(err) {
		return nil, BadRequest("%s is not installed in %s/%s", a.DisplayName, ns, name)
	} else if err != nil {
		return nil, err
	}
	patch := map[string]any{"metadata": map[string]any{"labels": map[string]any{AddonSelectorPrefix + a.Name: nil}}}
	if err := s.C.Patch(ctx, CAPIGroup, "Cluster", ns, name, types.MergePatchType, mustJSON(patch)); err != nil {
		return nil, err
	}
	return &Result{fmt.Sprintf("%s removal requested: the Add-on Provider for Helm uninstalls it from %s/%s", a.DisplayName, ns, name)}, nil
}

// ClusterAddons lists the Helm releases of a cluster: one per HelmChartProxy that selects it, with the state of
// its HelmReleaseProxy. catalog: the add-ons of the catalog (to name them).
func (s *Service) ClusterAddons(ns, name string, catalog []HelmAddon) ([]ClusterAddon, error) {
	out := []ClusterAddon{}
	if !s.HelmAddonsAvailable() {
		return out, nil
	}
	cluster, err := s.getCluster(ns, name)
	if err != nil {
		return nil, err
	}
	labels := cluster.GetLabels()
	proxies, err := s.C.List(HelmAddonGroup, "HelmChartProxy")
	if err != nil {
		return nil, err
	}
	releases, _ := s.C.List(HelmAddonGroup, "HelmReleaseProxy")
	byProxy := map[string]*unstructured.Unstructured{}
	for _, r := range releases {
		if r.GetNamespace() == ns && r.GetLabels()["cluster.x-k8s.io/cluster-name"] == name {
			byProxy[r.GetLabels()["helmreleaseproxy.addons.cluster.x-k8s.io/helmchartproxy-name"]] = r
		}
	}
	known := map[string]HelmAddon{}
	for _, a := range catalog {
		known[a.Name] = a
	}
	for _, p := range proxies {
		if p.GetNamespace() != ns || !selects(u.Map(p.Object, "spec", "clusterSelector"), labels) {
			continue
		}
		ca := ClusterAddon{Kind: "other", Proxy: p.GetName(), Chart: u.Str(p.Object, "spec", "chartName"),
			Version: u.Str(p.Object, "spec", "version"), Namespace: u.Str(p.Object, "spec", "namespace"),
			Release: u.Str(p.Object, "spec", "releaseName"), Deleting: p.GetDeletionTimestamp() != nil,
			DisplayName: firstNonEmpty(p.GetAnnotations()["capi-dashboard.io/display-name"], p.GetName())}
		switch l := p.GetLabels(); {
		case l[CNIClusterLabel] == name || l[AddonLabel] == "cni":
			ca.Kind = "cni"
		case l[AddonClusterLabel] == name:
			ca.Kind, ca.Name = "addon", l[AddonLabel]
			if a, ok := known[ca.Name]; ok {
				ca.DisplayName = a.DisplayName
			}
			ca.Values = u.Str(p.Object, "spec", "valuesTemplate")
		}
		ca.Health, ca.Status, ca.Message = "Progressing", "pending", "Waiting for the Add-on Provider for Helm"
		if r := byProxy[p.GetName()]; r != nil {
			ca.Release = firstNonEmpty(u.Str(r.Object, "spec", "releaseName"), ca.Release)
			ca.Status = firstNonEmpty(u.Str(r.Object, "status", "status"), "pending")
			ca.Revision, _ = u.Int(r.Object, "status", "revision")
			ca.Message = ""
			for _, c := range u.Slice(r.Object, "status", "conditions") {
				cm, _ := c.(map[string]any)
				if u.Str(cm, "type") == "Ready" && u.Str(cm, "status") != "True" {
					ca.Message = firstNonEmpty(u.Str(cm, "message"), u.Str(cm, "reason"))
				}
			}
			switch {
			case ca.Status == "deployed" && ca.Message == "":
				ca.Health = "Healthy"
			case ca.Status == "failed":
				ca.Health = "Degraded"
			}
		}
		if ca.Deleting {
			ca.Health, ca.Status = "Progressing", "uninstalling"
		}
		out = append(out, ca)
	}
	order := map[string]int{"cni": 0, "addon": 1, "other": 2}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return order[out[i].Kind] < order[out[j].Kind]
		}
		return out[i].DisplayName < out[j].DisplayName
	})
	return out, nil
}

// selects tells whether a label selector (matchLabels, matchExpressions In / NotIn / Exists / DoesNotExist) selects
// labels. An empty selector selects nothing (CAAPH's rule).
func selects(sel map[string]any, labels map[string]string) bool {
	ml := u.Map(sel, "matchLabels")
	me := u.Slice(sel, "matchExpressions")
	if len(ml) == 0 && len(me) == 0 {
		return false
	}
	for k, v := range ml {
		if labels[k] != fmt.Sprint(v) {
			return false
		}
	}
	for _, e := range me {
		em, _ := e.(map[string]any)
		key, op := u.Str(em, "key"), u.Str(em, "operator")
		val, has := labels[key]
		in := false
		for _, v := range u.Slice(em, "values") {
			if fmt.Sprint(v) == val {
				in = true
			}
		}
		switch op {
		case "In":
			if !has || !in {
				return false
			}
		case "NotIn":
			if has && in {
				return false
			}
		case "Exists":
			if !has {
				return false
			}
		case "DoesNotExist":
			if has {
				return false
			}
		}
	}
	return true
}

// OwnAddonProxies makes the Cluster the owner of the HelmChartProxies of its add-ons when it is deleted (see
// OwnCNIProxies).
func (s *Service) OwnAddonProxies(ctx context.Context, cluster *unstructured.Unstructured) {
	proxies, _ := s.C.List(HelmAddonGroup, "HelmChartProxy")
	owner := []any{map[string]any{"apiVersion": cluster.GetAPIVersion(), "kind": "Cluster", "name": cluster.GetName(), "uid": string(cluster.GetUID())}}
	patch := mustJSON(map[string]any{"metadata": map[string]any{"ownerReferences": owner}})
	for _, p := range proxies {
		if p.GetNamespace() != cluster.GetNamespace() || p.GetLabels()[AddonClusterLabel] != cluster.GetName() {
			continue
		}
		if err := s.C.Patch(ctx, HelmAddonGroup, "HelmChartProxy", p.GetNamespace(), p.GetName(), types.MergePatchType, patch); err != nil {
			log.Printf("HelmChartProxy %s/%s: owner %s: %v", p.GetNamespace(), p.GetName(), cluster.GetName(), err)
		}
	}
}
