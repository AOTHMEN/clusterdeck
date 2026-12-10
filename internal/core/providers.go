package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// Provider updates: the versions of the providers installed by clusterctl (Provider objects) against the
// releases published on GitHub, and the clusterctl command that upgrades them. The console does not upgrade
// the providers itself: clusterctl replaces their CRDs, webhooks and RBAC, rights its ServiceAccount on the
// management cluster does not have (and should not have).

// ProviderRepos: GitHub repository of the known providers, by "<type>/<providerName>" (clusterctl's names).
// PROVIDER_REPOS adds or overrides some ("InfrastructureProvider/acme=acme/cluster-api-provider-acme,…").
var ProviderRepos = map[string]string{
	"CoreProvider/cluster-api":            "kubernetes-sigs/cluster-api",
	"BootstrapProvider/kubeadm":           "kubernetes-sigs/cluster-api",
	"ControlPlaneProvider/kubeadm":        "kubernetes-sigs/cluster-api",
	"InfrastructureProvider/docker":       "kubernetes-sigs/cluster-api",
	"InfrastructureProvider/in-memory":    "kubernetes-sigs/cluster-api",
	"AddonProvider/helm":                  "kubernetes-sigs/cluster-api-addon-provider-helm",
	"InfrastructureProvider/aws":          "kubernetes-sigs/cluster-api-provider-aws",
	"InfrastructureProvider/azure":        "kubernetes-sigs/cluster-api-provider-azure",
	"InfrastructureProvider/gcp":          "kubernetes-sigs/cluster-api-provider-gcp",
	"InfrastructureProvider/vsphere":      "kubernetes-sigs/cluster-api-provider-vsphere",
	"InfrastructureProvider/openstack":    "kubernetes-sigs/cluster-api-provider-openstack",
	"InfrastructureProvider/metal3":       "metal3-io/cluster-api-provider-metal3",
	"InfrastructureProvider/kubevirt":     "kubernetes-sigs/cluster-api-provider-kubevirt",
	"InfrastructureProvider/ibmcloud":     "kubernetes-sigs/cluster-api-provider-ibmcloud",
	"InfrastructureProvider/nutanix":      "nutanix-cloud-native/cluster-api-provider-nutanix",
	"InfrastructureProvider/proxmox":      "ionos-cloud/cluster-api-provider-proxmox",
	"InfrastructureProvider/hetzner":      "syself/cluster-api-provider-hetzner",
	"InfrastructureProvider/digitalocean": "kubernetes-sigs/cluster-api-provider-digitalocean",
	"InfrastructureProvider/oci":          "oracle/cluster-api-provider-oci",
	"InfrastructureProvider/byoh":         "vmware-tanzu/cluster-api-provider-bringyourownhost",
	"IPAMProvider/in-cluster":             "kubernetes-sigs/cluster-api-ipam-provider-in-cluster",
	"IPAMProvider/metal3":                 "metal3-io/ip-address-manager",
	"BootstrapProvider/rke2":              "rancher/cluster-api-provider-rke2",
	"ControlPlaneProvider/rke2":           "rancher/cluster-api-provider-rke2",
	"BootstrapProvider/talos":             "siderolabs/cluster-api-bootstrap-provider-talos",
	"ControlPlaneProvider/talos":          "siderolabs/cluster-api-control-plane-provider-talos",
	"BootstrapProvider/k0smotron":         "k0sproject/k0smotron",
	"ControlPlaneProvider/k0smotron":      "k0sproject/k0smotron",
	"InfrastructureProvider/k0smotron":    "k0sproject/k0smotron",
}

// LoadProviderRepos applies PROVIDER_REPOS.
func LoadProviderRepos(spec string) error {
	for _, item := range strings.Split(spec, ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		k, v, ok := strings.Cut(item, "=")
		if !ok || !strings.Contains(k, "/") || strings.Count(v, "/") != 1 {
			return fmt.Errorf("%q: expected <type>/<provider>=<owner>/<repo>", item)
		}
		ProviderRepos[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return nil
}

// clusterctl flag of each provider type.
var providerFlags = map[string]string{
	"CoreProvider": "--core", "BootstrapProvider": "--bootstrap", "ControlPlaneProvider": "--control-plane",
	"InfrastructureProvider": "--infrastructure", "AddonProvider": "--addon", "IPAMProvider": "--ipam",
	"RuntimeExtensionProvider": "--runtime-extension",
}

// ProviderUpdate: one installed provider and the releases it can move to.
type ProviderUpdate struct {
	Provider
	Repo        string `json:"repo,omitempty"`
	LatestPatch string `json:"latestPatch,omitempty"` // newest release of the same minor version
	Latest      string `json:"latest,omitempty"`      // newest stable release
	Target      string `json:"target,omitempty"`      // version proposed in the command (Latest; same for a whole repository)
	Status      string `json:"status"`                // up-to-date, patch, minor, unknown
	Error       string `json:"error,omitempty"`
}

// ProviderUpdates of a management cluster, with the clusterctl commands.
type ProviderUpdates struct {
	Providers   []ProviderUpdate `json:"providers"`
	PlanCommand string           `json:"planCommand"`
	Command     string           `json:"command,omitempty"` // empty: everything is up to date
	PatchOnly   string           `json:"patchCommand,omitempty"`
	CheckedAt   string           `json:"checkedAt"`
}

// Releases lists the stable releases of GitHub repositories (newest first), cached.
type Releases struct {
	Client *http.Client
	TTL    time.Duration // default 1 h: GitHub allows 60 anonymous requests per hour (GITHUB_TOKEN raises it)
	Base   string        // default https://api.github.com

	mu    sync.Mutex
	cache map[string]cachedReleases
	files map[string]cachedFile // release assets and downloaded files
}

type cachedReleases struct {
	versions []string
	err      error
	until    time.Time
}

func (r *Releases) List(ctx context.Context, repo string) ([]string, error) {
	r.mu.Lock()
	if r.cache == nil {
		r.cache = map[string]cachedReleases{}
	}
	if e, ok := r.cache[repo]; ok && time.Now().Before(e.until) {
		r.mu.Unlock()
		return e.versions, e.err
	}
	r.mu.Unlock()
	versions, err := r.fetch(ctx, repo)
	ttl := r.TTL
	if ttl == 0 {
		ttl = time.Hour
	}
	if err != nil {
		ttl = 5 * time.Minute
	}
	r.mu.Lock()
	r.cache[repo] = cachedReleases{versions: versions, err: err, until: time.Now().Add(ttl)}
	r.mu.Unlock()
	return versions, err
}

func (r *Releases) fetch(ctx context.Context, repo string) ([]string, error) {
	base := r.Base
	if base == "" {
		base = "https://api.github.com"
	}
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/repos/"+repo+"/releases?per_page=100", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "clusterdeck")
	if t := os.Getenv("GITHUB_TOKEN"); t != "" {
		req.Header.Set("Authorization", "Bearer "+t)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GitHub not reachable: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			return nil, fmt.Errorf("GitHub rate limit reached: retry later, or set GITHUB_TOKEN")
		}
		return nil, fmt.Errorf("GitHub answered %s for %s", resp.Status, repo)
	}
	var rels []struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rels); err != nil {
		return nil, err
	}
	out := []string{}
	for _, rel := range rels {
		if !rel.Draft && !rel.Prerelease && stableVersion.MatchString(rel.Tag) && !strings.Contains(rel.Tag, "-") {
			out = append(out, rel.Tag)
		}
	}
	sort.Slice(out, func(i, j int) bool { return CompareVersions(out[i], out[j]) > 0 })
	return out, nil
}

func minorOf(v string) string {
	m := stableVersion.FindStringSubmatch(v)
	if m == nil {
		return ""
	}
	return m[1] + "." + m[2]
}

// ProviderUpdates compares the installed providers with their releases. kubeconfig: how the command reaches the
// management cluster ("--kubeconfig <file>" hint).
func (s *Service) ProviderUpdates(ctx context.Context, rel *Releases, management string) (*ProviderUpdates, error) {
	list, err := s.Providers()
	if err != nil {
		return nil, err
	}
	out := &ProviderUpdates{Providers: []ProviderUpdate{}, CheckedAt: time.Now().UTC().Format(time.RFC3339),
		PlanCommand: "clusterctl upgrade plan --kubeconfig " + kubeconfigFile(management)}
	// One target per repository: the providers released together (core, kubeadm, docker) move together.
	repoTarget := map[string]string{}
	for _, p := range list {
		pu := ProviderUpdate{Provider: p, Repo: ProviderRepos[p.Type+"/"+p.Provider], Status: "unknown"}
		if pu.Repo == "" {
			pu.Error = "Unknown provider: add its repository with PROVIDER_REPOS"
			out.Providers = append(out.Providers, pu)
			continue
		}
		versions, err := rel.List(ctx, pu.Repo)
		if err != nil {
			pu.Error = err.Error()
			out.Providers = append(out.Providers, pu)
			continue
		}
		for _, v := range versions {
			if pu.Latest == "" {
				pu.Latest = v
			}
			if pu.LatestPatch == "" && minorOf(v) == minorOf(p.Version) {
				pu.LatestPatch = v
			}
		}
		switch {
		case pu.Latest == "":
			pu.Error = "No stable release found"
		case CompareVersions(pu.Latest, p.Version) <= 0:
			pu.Status = "up-to-date"
		case pu.LatestPatch != "" && CompareVersions(pu.LatestPatch, p.Version) > 0:
			pu.Status = "patch"
		default:
			pu.Status = "minor"
		}
		if pu.Latest != "" && CompareVersions(pu.Latest, repoTarget[pu.Repo]) > 0 {
			repoTarget[pu.Repo] = pu.Latest
		}
		out.Providers = append(out.Providers, pu)
	}
	var all, patches []string
	for i := range out.Providers {
		p := &out.Providers[i]
		flag := providerFlags[p.Type]
		if flag == "" || p.Status == "unknown" {
			continue
		}
		if t := repoTarget[p.Repo]; t != "" && CompareVersions(t, p.Version) > 0 {
			p.Target = t
			all = append(all, fmt.Sprintf("%s %s/%s:%s", flag, p.Namespace, p.Provider.Provider, t))
		}
		if p.Status == "patch" {
			patches = append(patches, fmt.Sprintf("%s %s/%s:%s", flag, p.Namespace, p.Provider.Provider, p.LatestPatch))
		}
	}
	cmd := func(args []string) string {
		if len(args) == 0 {
			return ""
		}
		return "clusterctl upgrade apply --kubeconfig " + kubeconfigFile(management) + " \\\n  " + strings.Join(args, " \\\n  ")
	}
	out.Command, out.PatchOnly = cmd(all), cmd(patches)
	if out.PatchOnly == out.Command {
		out.PatchOnly = ""
	}
	return out, nil
}

func kubeconfigFile(management string) string {
	if management == "" {
		management = "management"
	}
	return management + ".kubeconfig"
}

// ReleaseAsset is a file attached to a GitHub release.
type ReleaseAsset struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type cachedFile struct {
	assets []ReleaseAsset
	body   []byte
	err    error
	until  time.Time
}

// githubGet reads a GitHub URL (API or download), at most max bytes.
func (r *Releases) githubGet(ctx context.Context, url string, max int64) ([]byte, error) {
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "clusterdeck")
	if strings.Contains(url, "/repos/") {
		req.Header.Set("Accept", "application/vnd.github+json")
		if t := os.Getenv("GITHUB_TOKEN"); t != "" {
			req.Header.Set("Authorization", "Bearer "+t)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GitHub not reachable: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("GitHub rate limit reached: retry later, or set GITHUB_TOKEN")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub answered %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("file larger than %d bytes", max)
	}
	return b, nil
}

// cachedGet caches what get returns (errors for 5 minutes, the rest for the TTL).
func (r *Releases) cachedGet(key string, get func() (cachedFile, error)) (cachedFile, error) {
	r.mu.Lock()
	if r.files == nil {
		r.files = map[string]cachedFile{}
	}
	if e, ok := r.files[key]; ok && time.Now().Before(e.until) {
		r.mu.Unlock()
		return e, e.err
	}
	r.mu.Unlock()
	f, err := get()
	f.err = err
	ttl := r.TTL
	if ttl == 0 {
		ttl = time.Hour
	}
	if err != nil {
		ttl = 5 * time.Minute
	}
	f.until = time.Now().Add(ttl)
	r.mu.Lock()
	r.files[key] = f
	r.mu.Unlock()
	return f, err
}

// Assets lists the files attached to the release tag of repo.
func (r *Releases) Assets(ctx context.Context, repo, tag string) ([]ReleaseAsset, error) {
	f, err := r.cachedGet("assets "+repo+"@"+tag, func() (cachedFile, error) {
		base := r.Base
		if base == "" {
			base = "https://api.github.com"
		}
		b, err := r.githubGet(ctx, base+"/repos/"+repo+"/releases/tags/"+tag, 4<<20)
		if err != nil {
			return cachedFile{}, fmt.Errorf("release %s of %s: %w", tag, repo, err)
		}
		var rel struct {
			Assets []struct {
				Name string `json:"name"`
				URL  string `json:"browser_download_url"`
			} `json:"assets"`
		}
		if err := json.Unmarshal(b, &rel); err != nil {
			return cachedFile{}, err
		}
		out := []ReleaseAsset{}
		for _, a := range rel.Assets {
			out = append(out, ReleaseAsset{Name: a.Name, URL: a.URL})
		}
		return cachedFile{assets: out}, nil
	})
	return f.assets, err
}

// Download reads a release file (at most 2 MiB), cached.
func (r *Releases) Download(ctx context.Context, url string) ([]byte, error) {
	f, err := r.cachedGet("file "+url, func() (cachedFile, error) {
		b, err := r.githubGet(ctx, url, 2<<20)
		return cachedFile{body: b}, err
	})
	return f.body, err
}
