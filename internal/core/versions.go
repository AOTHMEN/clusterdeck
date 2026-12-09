package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Kubernetes versions offered when creating or upgrading a cluster.
//
//   - Docker infrastructure (CAPD): a node is a container of the image kindest/node:<version>, and kind only
//     publishes some versions (v1.36.4 but not v1.36.0): the list is the tags of that image, and a version
//     without an image is refused by the UI (the machine would wait for its container forever).
//   - Other infrastructures: the latest patch release of each recent minor version (dl.k8s.io), as a suggestion
//     (whether the provider's images exist is not known).

// KubeVersions reads the lists, cached.
type KubeVersions struct {
	Client *http.Client
	TTL    time.Duration

	mu    sync.Mutex
	cache map[string]cachedVersions
}

// VersionList is the answer of the API.
type VersionList struct {
	Versions []string `json:"versions"` // newest first
	Source   string   `json:"source"`
	// Strict: only these versions work (an image must exist for the node).
	Strict bool   `json:"strict"`
	Error  string `json:"error,omitempty"`
}

var dockerInfra = regexp.MustCompile(`^(Docker|Dev)Cluster(Template)?$`)

// IsDockerInfra tells whether an infrastructure kind is CAPD's (DockerCluster, DevCluster and their templates).
func IsDockerInfra(kind string) bool { return dockerInfra.MatchString(kind) }

// For returns the versions to offer for a cluster whose infrastructure is infraKind.
func (k *KubeVersions) For(ctx context.Context, infraKind string) VersionList {
	if IsDockerInfra(infraKind) {
		v, err := k.cached(ctx, "kindest", k.kindNodeTags)
		out := VersionList{Versions: v, Source: "node images kindest/node on Docker Hub (CAPD)", Strict: err == nil}
		if err != nil {
			out.Error = err.Error()
		}
		return out
	}
	v, err := k.cached(ctx, "releases", k.releases)
	out := VersionList{Versions: v, Source: "latest Kubernetes patch releases (dl.k8s.io)"}
	if err != nil {
		out.Error = err.Error()
	}
	return out
}

func (k *KubeVersions) cached(ctx context.Context, key string, fetch func(context.Context) ([]string, error)) ([]string, error) {
	k.mu.Lock()
	if k.cache == nil {
		k.cache = map[string]cachedVersions{}
	}
	ttl := k.TTL
	if ttl == 0 {
		ttl = time.Hour
	}
	if e, ok := k.cache[key]; ok && (time.Since(e.at) < ttl && e.err == nil || time.Since(e.at) < time.Minute) {
		k.mu.Unlock()
		return e.versions, e.err
	}
	k.mu.Unlock()
	v, err := fetch(ctx)
	k.mu.Lock()
	k.cache[key] = cachedVersions{at: time.Now(), versions: v, err: err}
	k.mu.Unlock()
	return v, err
}

func (k *KubeVersions) get(ctx context.Context, url string, max int64) ([]byte, error) {
	client := k.Client
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, max))
}

// kindNodeTags lists the stable tags of kindest/node (Docker Hub API, a few pages of 100).
func (k *KubeVersions) kindNodeTags(ctx context.Context) ([]string, error) {
	var tags []string
	url := "https://hub.docker.com/v2/repositories/kindest/node/tags?page_size=100"
	for page := 0; url != "" && page < 5; page++ {
		body, err := k.get(ctx, url, 8<<20)
		if err != nil {
			return nil, fmt.Errorf("Docker Hub unreachable: %w", err)
		}
		var r struct {
			Next    string `json:"next"`
			Results []struct {
				Name string `json:"name"`
			} `json:"results"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, err
		}
		for _, t := range r.Results {
			tags = append(tags, t.Name)
		}
		url = r.Next
	}
	return SortVersions(tags, 0), nil
}

// releases returns the latest patch of the current minor version of Kubernetes and of the 5 before.
func (k *KubeVersions) releases(ctx context.Context) ([]string, error) {
	body, err := k.get(ctx, "https://dl.k8s.io/release/stable.txt", 1024)
	if err != nil {
		return nil, fmt.Errorf("dl.k8s.io unreachable: %w", err)
	}
	m := stableVersion.FindStringSubmatch(strings.TrimSpace(string(body)))
	if m == nil {
		return nil, fmt.Errorf("unexpected dl.k8s.io answer %q", body)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	out := make([]string, 6)
	var wg sync.WaitGroup
	for i := range 6 {
		if minor-i < 0 {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b, err := k.get(ctx, fmt.Sprintf("https://dl.k8s.io/release/stable-%d.%d.txt", major, minor-i), 1024); err == nil {
				out[i] = strings.TrimSpace(string(b))
			}
		}()
	}
	wg.Wait()
	return SortVersions(out, 0), nil
}

// SortVersions keeps the stable versions (vX.Y.Z or X.Y.Z), without duplicates, newest first (max: 0 = all).
func SortVersions(list []string, max int) []string {
	type sv struct {
		raw string
		n   [3]int
	}
	var vs []sv
	seen := map[string]bool{}
	for _, v := range list {
		m := stableVersion.FindStringSubmatch(v)
		if m == nil || seen[v] {
			continue
		}
		seen[v] = true
		x := sv{raw: v}
		for i := range 3 {
			x.n[i], _ = strconv.Atoi(m[i+1])
		}
		vs = append(vs, x)
	}
	for i := 1; i < len(vs); i++ { // insertion sort: short lists
		for j := i; j > 0 && less(vs[j-1].n, vs[j].n); j-- {
			vs[j-1], vs[j] = vs[j], vs[j-1]
		}
	}
	out := []string{}
	for _, v := range vs {
		if max > 0 && len(out) == max {
			break
		}
		out = append(out, v.raw)
	}
	return out
}

func less(a, b [3]int) bool {
	for k := range 3 {
		if a[k] != b[k] {
			return a[k] < b[k]
		}
	}
	return false
}
