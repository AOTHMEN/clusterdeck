package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"
)

// Network plugins (CNI) installed with Helm by the Cluster API Add-on Provider for Helm (CAAPH).
//
// The catalog only says WHICH charts may be installed (repository, chart, values); the versions are read from
// the Helm repository when a user creates a cluster, so nobody has to update the console when a CNI is released.
// The user picks a CNI and one of its published versions; the console then applies the HelmChartProxies of that
// cluster ("cni-<cluster>", plus "cni-<cluster>-<companion>"), which select it by the label
// capi-dashboard.io/cni-cluster, and puts that label on the Cluster. CAAPH installs the chart in the cluster, with
// the values rendered for that cluster (e.g. the pod CIDR of Calico comes from the Cluster's spec.clusterNetwork).
// One proxy per cluster makes upgrades possible: changing its spec.version makes CAAPH run "helm upgrade" in
// place. (A proxy shared per version would not: a cluster leaving a proxy gets its release uninstalled.)

// HelmAddon is a chart of the catalog.
type HelmAddon struct {
	Name        string `json:"name"` // short name, used in labels: calico, cilium
	DisplayName string `json:"displayName"`
	Description string `json:"description,omitempty"`
	Category    string `json:"category,omitempty"` // add-ons catalog: Observability, Security, Networking…
	RepoURL     string `json:"repoURL"`
	ChartName   string `json:"chartName"`
	Namespace   string `json:"namespace"` // namespace of the release in the workload cluster
	ReleaseName string `json:"releaseName,omitempty"`
	// ValuesTemplate: Helm values, a Go template rendered by CAAPH for each cluster ({{ .Cluster.spec… }}).
	ValuesTemplate string `json:"valuesTemplate,omitempty"`
	// CRDChart: a chart of the same repository that holds the CRDs of ChartName, released with the same versions.
	// When the repository publishes it for the chosen version it is installed alongside; versions that bundle
	// their CRDs get nothing more. Not for CRDs over 1 MiB in all: Helm keeps a release in one Secret.
	CRDChart string `json:"crdChart,omitempty"`
	// Companions: further charts installed with every version of the CNI, in the same namespace, e.g. the custom
	// resources that configure it once its operator has created their CRDs (CAAPH retries them until then).
	Companions []CompanionChart `json:"companions,omitempty"`
	Default    bool             `json:"default,omitempty"`
}

// CompanionChart is a chart installed with a CNI. Its version is fixed by the catalog: it is not the CNI's.
type CompanionChart struct {
	Name           string `json:"name"` // suffix of the HelmChartProxy and of the release: resources
	RepoURL        string `json:"repoURL"`
	ChartName      string `json:"chartName"`
	Version        string `json:"version"`
	ValuesTemplate string `json:"valuesTemplate,omitempty"`
}

// DefaultCNICatalog is used when CNI_CATALOG is not set.
var DefaultCNICatalog = []HelmAddon{
	{
		Name: "calico", DisplayName: "Calico", Default: true,
		Description: "Calico (Tigera operator): routing and network policies. Uses the cluster's pod CIDR.",
		RepoURL:     "https://docs.tigera.io/calico/charts", ChartName: "tigera-operator", Namespace: "tigera-operator", ReleaseName: "calico",
		// The operator only: from v3.32 the chart no longer bundles its CRDs, so Helm cannot render the custom
		// resources it would create (and the CRD chart is over Helm's 1 MiB release limit). The operator creates
		// the CRDs itself (manageCRDs), then the "resources" companion creates the Installation.
		ValuesTemplate: `installation:
  enabled: false
apiServer:
  enabled: false
goldmane:
  enabled: false
whisker:
  enabled: false
`,
		Companions: []CompanionChart{{
			// A generic chart that renders the manifests of its values (bedag/raw, Apache 2.0), pinned.
			Name: "resources", RepoURL: "https://bedag.github.io/helm-charts", ChartName: "raw", Version: "2.0.2",
			ValuesTemplate: `resources:
- apiVersion: operator.tigera.io/v1
  kind: Installation
  metadata:
    name: default
  spec:
    cni:
      type: Calico
    calicoNetwork:
      bgp: Disabled
      ipPools:{{ range $cidr := .Cluster.spec.clusterNetwork.pods.cidrBlocks }}
      - cidr: {{ $cidr }}
        encapsulation: VXLAN
        natOutgoing: Enabled
        nodeSelector: all(){{ end }}
- apiVersion: operator.tigera.io/v1
  kind: APIServer
  metadata:
    name: default
  spec: {}
`,
		}},
	},
	{
		Name: "cilium", DisplayName: "Cilium",
		Description: "Cilium (eBPF): network policies up to layer 7. Pod addresses from the nodes' pod CIDR.",
		RepoURL:     "https://helm.cilium.io", ChartName: "cilium", Namespace: "kube-system", ReleaseName: "cilium",
		ValuesTemplate: `ipam:
  mode: kubernetes
operator:
  replicas: 1
hubble:
  enabled: false
`,
	},
}

var addonName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$`)

// ValidAddonName: the short name of an add-on (lowercase, 32 characters at most), used in labels.
func ValidAddonName(n string) bool { return addonName.MatchString(n) }

// LoadCNICatalog reads a catalog file (YAML list of HelmAddon), or returns the default catalog when path is "".
func LoadCNICatalog(path string) ([]HelmAddon, error) {
	if path == "" {
		return DefaultCNICatalog, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []HelmAddon
	if err := yaml.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, a := range out {
		if !addonName.MatchString(a.Name) || a.RepoURL == "" || a.ChartName == "" || a.Namespace == "" {
			return nil, fmt.Errorf("%s: entry %q needs a name (lowercase, max 32), repoURL, chartName and namespace", path, a.Name)
		}
		for _, c := range a.Companions {
			if !addonName.MatchString(c.Name) || c.RepoURL == "" || c.ChartName == "" || !stableVersion.MatchString(c.Version) {
				return nil, fmt.Errorf("%s: companion %q of %q needs a name, repoURL, chartName and a version x.y.z", path, c.Name, a.Name)
			}
		}
	}
	return out, nil
}

// ---------------- versions published in the Helm repositories ----------------

// ChartVersions reads the versions of the charts of a catalog from their repositories (index.yaml), with a cache.
type ChartVersions struct {
	Client *http.Client
	TTL    time.Duration
	Max    int // versions kept per chart, newest first

	mu    sync.Mutex
	cache map[string]cachedVersions
}

type cachedVersions struct {
	at       time.Time
	versions []string
	err      error
}

var stableVersion = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

// Versions returns the stable versions of a chart, newest first.
func (c *ChartVersions) Versions(ctx context.Context, a HelmAddon) ([]string, error) {
	key := strings.TrimSuffix(a.RepoURL, "/") + "|" + a.ChartName
	c.mu.Lock()
	if c.cache == nil {
		c.cache = map[string]cachedVersions{}
	}
	e, ok := c.cache[key]
	c.mu.Unlock()
	if !ok || time.Since(e.at) >= c.ttl(e.err) {
		versions, err := c.fetch(ctx, a)
		e = cachedVersions{at: time.Now(), versions: versions, err: err}
		c.mu.Lock()
		c.cache[key] = e
		c.mu.Unlock()
	}
	max := c.Max
	if max <= 0 {
		max = 15
	}
	if len(e.versions) > max {
		return e.versions[:max], e.err
	}
	return e.versions, e.err
}

// WithCRDs tells whether the CRD chart of a must be installed with version: the repository publishes it for that
// version. A repository that cannot be read counts as "no": the chart's own CRDs are then the only ones.
func (c *ChartVersions) WithCRDs(ctx context.Context, a HelmAddon, version string) bool {
	if c == nil || a.CRDChart == "" {
		return false
	}
	crds := a
	crds.ChartName = a.CRDChart
	if _, err := c.Versions(ctx, crds); err != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, v := range c.cache[strings.TrimSuffix(a.RepoURL, "/")+"|"+a.CRDChart].versions {
		if v == version {
			return true
		}
	}
	return false
}

func (c *ChartVersions) ttl(err error) time.Duration {
	if err != nil {
		return time.Minute // retry soon after a failure
	}
	if c.TTL > 0 {
		return c.TTL
	}
	return time.Hour
}

func (c *ChartVersions) fetch(ctx context.Context, a HelmAddon) ([]string, error) {
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(a.RepoURL, "/")+"/index.yaml", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Helm repository %s unreachable: %w", a.RepoURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Helm repository %s: %s", a.RepoURL, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	return parseIndex(body, a.ChartName, -1) // the whole list is cached; Versions returns the newest Max
}

// parseIndex extracts the stable versions of a chart from a Helm repository index, newest first.
func parseIndex(body []byte, chart string, max int) ([]string, error) {
	var index struct {
		Entries map[string][]struct {
			Version    string `json:"version"`
			Deprecated bool   `json:"deprecated"`
		} `json:"entries"`
	}
	if err := yaml.Unmarshal(body, &index); err != nil {
		return nil, fmt.Errorf("invalid Helm repository index: %w", err)
	}
	var list []string
	for _, e := range index.Entries[chart] {
		if !e.Deprecated { // pre-releases (rc, beta…) are dropped by SortVersions
			list = append(list, e.Version)
		}
	}
	if max == 0 {
		max = 15
	}
	if max < 0 {
		max = len(list)
	}
	out := SortVersions(list, max)
	if len(out) == 0 {
		return nil, fmt.Errorf("no stable version of chart %q in the repository", chart)
	}
	return out, nil
}

// ---------------- HelmChartProxy ----------------

const (
	HelmAddonGroup = "addons.cluster.x-k8s.io"
	// CNILabel (name of the CNI) and CNIClusterLabel (the cluster's name, selector of its HelmChartProxies) are put
	// on a Cluster whose CNI the console installed; CNIVersionAnnotation holds the version.
	CNILabel             = "capi-dashboard.io/cni"
	CNIClusterLabel      = "capi-dashboard.io/cni-cluster"
	CNIVersionAnnotation = "capi-dashboard.io/cni-version"
	// CNIVersionLabel: the version as a label, on clusters of the first console versions, whose CNI proxy is shared
	// per namespace and version. Such a CNI cannot be upgraded in place.
	CNIVersionLabel = "capi-dashboard.io/cni-version"
)

// CNIMeta is what CNIProxies puts on the Cluster.
type CNIMeta struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
}

var notLabelChar = regexp.MustCompile(`[^a-z0-9]+`)

// CNIProxies returns the HelmChartProxies that install version of a in cluster ns/cluster, and the labels and
// annotations to put on the Cluster: the CRD chart first when withCRDs (see ChartVersions.WithCRDs), then the chart,
// then its companions. A chart whose CRDs are not there yet fails to install; CAAPH retries it, so the order needs
// no coordination. Applying them again with another version upgrades the releases in place.
func CNIProxies(a HelmAddon, ns, cluster, version string, withCRDs bool) ([]*unstructured.Unstructured, CNIMeta, error) {
	if !stableVersion.MatchString(version) {
		return nil, CNIMeta{}, BadRequest("Invalid version %q", version)
	}
	if !clusterName.MatchString(cluster) {
		return nil, CNIMeta{}, BadRequest("Invalid cluster name %q", cluster)
	}
	meta := CNIMeta{
		Labels:      map[string]string{CNILabel: a.Name, CNIClusterLabel: cluster},
		Annotations: map[string]string{CNIVersionAnnotation: version},
	}
	selector := map[string]string{CNIClusterLabel: cluster}
	release := firstNonEmpty(a.ReleaseName, a.Name)
	chart := func(part, repo, name, version, values, display string) *unstructured.Unstructured {
		proxy, rel := "cni-"+cluster, release
		if part != "" {
			proxy, rel = "cni-"+cluster+"-"+part, release+"-"+part
		}
		p := helmChartProxy(a, ns, proxy, repo, name, rel, version, selector, values, display)
		p.SetLabels(map[string]string{AddonLabel: "cni", CNILabel: a.Name, CNIClusterLabel: cluster})
		return p
	}
	shown := a.DisplayName + " " + version
	var out []*unstructured.Unstructured
	if withCRDs && a.CRDChart != "" {
		out = append(out, chart("crds", a.RepoURL, a.CRDChart, version, "", shown+" (CRDs)"))
	}
	out = append(out, chart("", a.RepoURL, a.ChartName, version, a.ValuesTemplate, shown))
	for _, c := range a.Companions {
		out = append(out, chart(c.Name, c.RepoURL, c.ChartName, c.Version, c.ValuesTemplate, shown+" ("+c.Name+")"))
	}
	return out, meta, nil
}

// CNIProxyNames: names of every HelmChartProxy CNIProxies may create for a cluster, whatever the version.
func CNIProxyNames(a HelmAddon, cluster string) []string {
	out := []string{"cni-" + cluster}
	if a.CRDChart != "" {
		out = append(out, "cni-"+cluster+"-crds")
	}
	for _, c := range a.Companions {
		out = append(out, "cni-"+cluster+"-"+c.Name)
	}
	return out
}

var clusterName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

func helmChartProxy(a HelmAddon, ns, name, repo, chart, release, version string, labels map[string]string, values, display string) *unstructured.Unstructured {
	selector := map[string]any{}
	for k, v := range labels {
		selector[k] = v
	}
	spec := map[string]any{
		"clusterSelector": map[string]any{"matchLabels": selector},
		"repoURL":         repo,
		"chartName":       chart,
		"version":         version,
		"namespace":       a.Namespace,
		"releaseName":     release,
		"options": map[string]any{
			"install":     map[string]any{"createNamespace": true},
			"wait":        true,
			"waitForJobs": true,
			"timeout":     "10m",
		},
	}
	if values != "" {
		spec["valuesTemplate"] = values
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": HelmAddonGroup + "/v1alpha1",
		"kind":       "HelmChartProxy",
		"metadata": map[string]any{
			"name": name, "namespace": ns,
			"labels":      map[string]any{AddonLabel: "cni"},
			"annotations": map[string]any{"capi-dashboard.io/display-name": display},
		},
		"spec": spec,
	}}
}

// CNIProxyYAML is CNIProxies as YAML documents, to show them before creating a cluster.
func CNIProxyYAML(a HelmAddon, ns, cluster, version string, withCRDs bool) (string, CNIMeta, error) {
	objs, meta, err := CNIProxies(a, ns, cluster, version, withCRDs)
	if err != nil {
		return "", meta, err
	}
	docs := make([]string, len(objs))
	for i, o := range objs {
		b, err := yaml.Marshal(o.Object)
		if err != nil {
			return "", meta, err
		}
		docs[i] = string(b)
	}
	return strings.Join(docs, "---\n"), meta, nil
}

// HelmAddonsAvailable tells whether CAAPH is installed on the management cluster (HelmChartProxy is served).
func (s *Service) HelmAddonsAvailable() bool {
	return s.C.Serves(HelmAddonGroup, "HelmChartProxy")
}

// ClusterCNI is the CNI the console installed in a cluster, read from the Cluster's labels and annotations.
type ClusterCNI struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	// Upgradable: installed with the cluster's own HelmChartProxies, so its version can be changed in place.
	Upgradable bool `json:"upgradable"`
}

// CNIOf returns the CNI of a Cluster, or nil when the console did not install one with Helm.
func CNIOf(labels, annotations map[string]string) *ClusterCNI {
	name := labels[CNILabel]
	if name == "" {
		return nil
	}
	if v := labels[CNIVersionLabel]; v != "" { // first console versions: a proxy shared per namespace and version
		return &ClusterCNI{Name: name, Version: v}
	}
	return &ClusterCNI{Name: name, Version: annotations[CNIVersionAnnotation], Upgradable: labels[CNIClusterLabel] != ""}
}

// CompareVersions returns -1, 0 or 1 for stable versions (vX.Y.Z or X.Y.Z); anything else sorts first.
func CompareVersions(a, b string) int {
	parse := func(v string) ([3]int, bool) {
		var n [3]int
		m := stableVersion.FindStringSubmatch(v)
		if m == nil {
			return n, false
		}
		for i := range 3 {
			n[i], _ = strconv.Atoi(m[i+1])
		}
		return n, true
	}
	x, okA := parse(a)
	y, okB := parse(b)
	switch {
	case okA != okB:
		if okA {
			return 1
		}
		return -1
	case less(x, y):
		return -1
	case less(y, x):
		return 1
	}
	return 0
}

// InstallHelmCNI installs a CNI of the catalog in an existing cluster, or upgrades the one the console installed:
// the cluster's HelmChartProxies are applied with the new version and CAAPH upgrades the releases in place.
// Changing the kind of CNI of a running cluster, or going back to an older version, is refused.
func (s *Service) InstallHelmCNI(ctx context.Context, ns, name string, a HelmAddon, version string, withCRDs bool) (*Result, error) {
	if !s.HelmAddonsAvailable() {
		return nil, BadRequest("The Cluster API Add-on Provider for Helm is not installed on this management cluster (clusterctl init --addon helm)")
	}
	cluster, err := s.C.Get(CAPIGroup, "Cluster", ns, name)
	if err != nil {
		return nil, err
	}
	verb := "installs"
	if cur := CNIOf(cluster.GetLabels(), cluster.GetAnnotations()); cur != nil {
		switch {
		case cur.Name != a.Name:
			return nil, BadRequest("%s/%s already runs the CNI %s: replacing the network plugin of a running cluster is not supported", ns, name, cur.Name)
		case !cur.Upgradable:
			return nil, BadRequest("The CNI of %s/%s was installed by an earlier version of the console, with a HelmChartProxy shared by the clusters of the namespace: it cannot be upgraded in place", ns, name)
		case cur.Version == version:
			return nil, BadRequest("%s/%s already runs %s %s", ns, name, a.DisplayName, version)
		case cur.Version != "" && CompareVersions(version, cur.Version) < 0:
			return nil, BadRequest("Downgrading %s from %s to %s is not supported", a.DisplayName, cur.Version, version)
		}
		verb = "upgrades it from " + cur.Version + " to " + version + " in"
	}
	proxies, meta, err := CNIProxies(a, ns, name, version, withCRDs)
	if err != nil {
		return nil, err
	}
	for _, p := range proxies {
		if err := s.C.Apply(ctx, p, false); err != nil {
			return nil, err
		}
	}
	if !withCRDs && a.CRDChart != "" { // the CRD chart of the previous version, if any: no longer wanted
		if err := s.C.Delete(ctx, HelmAddonGroup, "HelmChartProxy", ns, "cni-"+name+"-crds"); err != nil && !apierrors.IsNotFound(err) && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	l, an := map[string]any{}, map[string]any{}
	for k, v := range meta.Labels {
		l[k] = v
	}
	for k, v := range meta.Annotations {
		an[k] = v
	}
	if err := s.C.Patch(ctx, CAPIGroup, "Cluster", ns, name, types.MergePatchType, mustJSON(map[string]any{"metadata": map[string]any{"labels": l, "annotations": an}})); err != nil {
		return nil, err
	}
	if verb == "installs" {
		return &Result{fmt.Sprintf("%s %s requested: the Add-on Provider for Helm installs it in %s/%s within a few minutes", a.DisplayName, version, ns, name)}, nil
	}
	return &Result{fmt.Sprintf("%s upgrade requested: the Add-on Provider for Helm %s %s/%s (helm upgrade, in place)", a.DisplayName, verb, ns, name)}, nil
}

// OwnCNIProxies makes the Cluster the owner of the HelmChartProxies of its CNI, when it is deleted: Kubernetes
// deletes them once the Cluster is gone. Deleting them at once would make CAAPH uninstall the releases while the
// cluster is being torn down; a "helm uninstall" whose cluster disappears midway can hang its worker for good.
func (s *Service) OwnCNIProxies(ctx context.Context, cluster *unstructured.Unstructured, a HelmAddon) {
	owner := []any{map[string]any{"apiVersion": cluster.GetAPIVersion(), "kind": "Cluster", "name": cluster.GetName(), "uid": string(cluster.GetUID())}}
	patch := mustJSON(map[string]any{"metadata": map[string]any{"ownerReferences": owner}})
	for _, n := range CNIProxyNames(a, cluster.GetName()) {
		err := s.C.Patch(ctx, HelmAddonGroup, "HelmChartProxy", cluster.GetNamespace(), n, types.MergePatchType, patch)
		if err != nil && !apierrors.IsNotFound(err) && !errors.Is(err, ErrNotFound) {
			log.Printf("HelmChartProxy %s/%s: owner %s: %v", cluster.GetNamespace(), n, cluster.GetName(), err)
		}
	}
}
