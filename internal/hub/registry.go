// Package hub manages the management clusters (spokes) watched by the dashboard, like Argo CD's hub-and-spoke model:
// each management cluster is registered with its API server URL, CA and a ServiceAccount token, and the hub keeps
// one live connection (informers) per management cluster.
package hub

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"capi-dashboard/internal/core"
	"capi-dashboard/internal/health"
	"capi-dashboard/internal/kube"
	"capi-dashboard/internal/mock"
)

// Spoke is one registered management cluster.
type Spoke struct {
	Spec   Spec
	Client core.Client
	Svc    *core.Service

	mu            sync.Mutex
	rotationError string // last rotation error (guarded by mu)
	status        *core.Management
	statusAt      time.Time
	refreshing    bool
}

// SpokeInfo is what the UI sees (never the token).
type SpokeInfo struct {
	Name    string           `json:"name"`
	Env     string           `json:"env"`
	Source  string           `json:"source"`
	Server  string           `json:"server,omitempty"`
	Context string           `json:"context,omitempty"`
	Added   string           `json:"added,omitempty"`
	Status  *core.Management `json:"status"`
	// Access is the role of the requesting user on this management cluster (set by the API server).
	Access string `json:"access,omitempty"`
	Credentials
}

// Credentials describes how the hub authenticates to a management cluster (never the token itself).
type Credentials struct {
	CanRotate     bool   `json:"canRotate"`
	TokenExpiry   string `json:"tokenExpiry,omitempty"` // empty: long-lived token
	TokenRotated  string `json:"tokenRotated,omitempty"`
	RotationError string `json:"rotationError,omitempty"`
}

func (sp *Spoke) Credentials() Credentials {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return Credentials{CanRotate: sp.Spec.Source == "token", TokenExpiry: sp.Spec.TokenExpiry,
		TokenRotated: sp.Spec.TokenRotated, RotationError: sp.rotationError}
}

type Registry struct {
	mu     sync.RWMutex
	spokes map[string]*Spoke
	store  Store
	notify func()
	rules  *clientcmd.ClientConfigLoadingRules
}

func NewRegistry(store Store, notify func()) *Registry {
	return &Registry{spokes: map[string]*Spoke{}, store: store, notify: notify, rules: clientcmd.NewDefaultClientConfigLoadingRules()}
}

func (r *Registry) StoreDescription() string { return r.store.Describe() }

// Load registers every management cluster found in the store.
func (r *Registry) Load() error {
	specs, err := r.store.List()
	if err != nil {
		return err
	}
	for _, s := range specs {
		if err := r.add(s); err != nil {
			log.Printf("management cluster %q: %v", s.Name, err)
		}
	}
	return nil
}

var nameRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// NormalizeEnv validates an environment name ("" = no environment).
func NormalizeEnv(env string) (string, error) {
	env = strings.ToLower(strings.TrimSpace(env))
	if env != "" && (!nameRe.MatchString(env) || len(env) > 63) {
		return "", core.BadRequest("Invalid environment %q (lowercase letters, digits and dashes, e.g. dev, recette, prd)", env)
	}
	return env, nil
}

// SetEnv changes the environment of a management cluster (its connection is kept).
func (r *Registry) SetEnv(name, env string) error {
	env, err := NormalizeEnv(env)
	if err != nil {
		return err
	}
	rotateMu.Lock() // a rotation persists the spec too
	defer rotateMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	old, ok := r.spokes[name]
	if !ok {
		return &core.HTTPError{Code: 404, Msg: fmt.Sprintf("Management cluster %q not found", name)}
	}
	spec := old.Spec
	spec.Env = env
	if spec.Source != "in-cluster" && spec.Source != "demo" {
		if err := r.store.Put(spec); err != nil {
			return err
		}
	}
	sp := &Spoke{Spec: spec, Client: old.Client, Svc: old.Svc}
	old.mu.Lock()
	sp.rotationError, sp.status, sp.statusAt = old.rotationError, old.status, old.statusAt
	old.mu.Unlock()
	r.spokes[name] = sp
	go r.notify()
	return nil
}

// Envs maps each management cluster to its environment.
func (r *Registry) Envs() map[string]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]string, len(r.spokes))
	for n, sp := range r.spokes {
		out[n] = sp.Spec.Env
	}
	return out
}

// Register validates the connection, persists the management cluster and starts watching it.
func (r *Registry) Register(ctx context.Context, s Spec) error {
	if !nameRe.MatchString(s.Name) || len(s.Name) > 63 {
		return core.BadRequest("Invalid name %q (lowercase letters, digits and dashes)", s.Name)
	}
	env, err := NormalizeEnv(s.Env)
	if err != nil {
		return err
	}
	s.Env = env
	r.mu.RLock()
	_, exists := r.spokes[s.Name]
	r.mu.RUnlock()
	if exists {
		return &core.HTTPError{Code: 409, Msg: fmt.Sprintf("A management cluster named %q is already registered", s.Name)}
	}
	if s.Source != "demo" {
		if err := r.check(ctx, s); err != nil {
			return core.BadRequest("Cannot use %q: %v", s.Name, err)
		}
	}
	s.Added = time.Now().UTC().Format(time.RFC3339)
	if s.Source != "in-cluster" {
		if err := r.store.Put(s); err != nil {
			return err
		}
	}
	return r.add(s)
}

// Ephemeral registers a management cluster without persisting it (in-cluster, demo).
func (r *Registry) Ephemeral(s Spec) error {
	s.Added = time.Now().UTC().Format(time.RFC3339)
	return r.add(s)
}

func (r *Registry) add(s Spec) error {
	client := r.newClient(s)
	r.mu.Lock()
	r.spokes[s.Name] = &Spoke{Spec: s, Client: client, Svc: &core.Service{C: client}, rotationError: s.RotationError}
	r.mu.Unlock()
	r.notify()
	return nil
}

func (r *Registry) newClient(s Spec) core.Client {
	if s.Source == "demo" {
		return mock.New(s.Name, s.Context, r.notify)
	}
	kc := kube.New(s.Name, func() (*rest.Config, error) { return r.restConfig(s) }, r.notify)
	kc.Start()
	return kc
}

// replace swaps the connection of a management cluster for one built from a new spec (e.g. a rotated token).
// The last known status is kept so the UI does not flicker.
func (r *Registry) replace(s Spec) {
	client := r.newClient(s)
	r.mu.Lock()
	old := r.spokes[s.Name]
	sp := &Spoke{Spec: s, Client: client, Svc: &core.Service{C: client}, rotationError: s.RotationError}
	if old != nil {
		old.mu.Lock()
		sp.status, sp.statusAt = old.status, old.statusAt
		old.mu.Unlock()
	}
	r.spokes[s.Name] = sp
	r.mu.Unlock()
	if old != nil {
		if st, ok := old.Client.(interface{ Stop() }); ok {
			st.Stop()
		}
	}
	r.notify()
}

func (r *Registry) Unregister(name string) error {
	r.mu.Lock()
	sp, ok := r.spokes[name]
	delete(r.spokes, name)
	r.mu.Unlock()
	if !ok {
		return &core.HTTPError{Code: 404, Msg: fmt.Sprintf("Management cluster %q not found", name)}
	}
	if st, ok := sp.Client.(interface{ Stop() }); ok {
		st.Stop()
	}
	if err := r.store.Delete(name); err != nil {
		return err
	}
	r.notify()
	return nil
}

// restConfig builds the connection to a management cluster from its registration.
func (r *Registry) restConfig(s Spec) (*rest.Config, error) {
	switch s.Source {
	case "in-cluster":
		return rest.InClusterConfig()
	case "kubeconfig":
		return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(r.rules, &clientcmd.ConfigOverrides{CurrentContext: s.Context}).ClientConfig()
	case "token":
		if s.Server == "" || s.Token == "" {
			return nil, errors.New("server URL and token are required")
		}
		tls := rest.TLSClientConfig{CAData: []byte(s.CAData)}
		if s.Insecure {
			// client-go refuses a CA together with insecure: "skip verification" wins, the CA is ignored.
			tls = rest.TLSClientConfig{Insecure: true}
		}
		return &rest.Config{Host: s.Server, BearerToken: s.Token, TLSClientConfig: tls}, nil
	}
	return nil, fmt.Errorf("unknown source %q", s.Source)
}

// check connects once and verifies that Cluster API is installed.
func (r *Registry) check(ctx context.Context, s Spec) error {
	cfg, err := r.restConfig(s)
	if err != nil {
		return err
	}
	cfg = rest.CopyConfig(cfg)
	cfg.Timeout = 10 * time.Second
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return err
	}
	groups, err := dc.ServerGroups()
	if err != nil {
		return fmt.Errorf("API server unreachable: %w", err)
	}
	for _, g := range groups.Groups {
		if g.Name == core.CAPIGroup {
			return nil
		}
	}
	return errors.New("Cluster API is not installed there (group cluster.x-k8s.io not found)")
}

// KubeContexts lists the contexts of the hub's local kubeconfig (to register from one of them).
func (r *Registry) KubeContexts() []string {
	raw, err := r.rules.Load()
	if err != nil {
		return []string{}
	}
	out := []string{}
	for name := range raw.Contexts {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (r *Registry) CurrentKubeContext() string {
	raw, err := r.rules.Load()
	if err != nil {
		return ""
	}
	return raw.CurrentContext
}

// ---------------- access ----------------

func (r *Registry) Get(name string) (*Spoke, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	sp, ok := r.spokes[name]
	if !ok {
		return nil, &core.HTTPError{Code: 404, Msg: fmt.Sprintf("Management cluster %q not found", name)}
	}
	return sp, nil
}

func (r *Registry) all() []*Spoke {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Spoke, 0, len(r.spokes))
	for _, sp := range r.spokes {
		out = append(out, sp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Spec.Name < out[j].Spec.Name })
	return out
}

func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.spokes)
}

// Clusters aggregates the workload clusters of every management cluster. Unreachable management clusters
// are reported in errors (by name) without blocking the others: reads come from each spoke's cache.
func (r *Registry) Clusters() ([]core.ClusterSummary, map[string]string) {
	out := []core.ClusterSummary{}
	errs := map[string]string{}
	for _, sp := range r.all() {
		list, err := sp.Svc.ListClusters()
		if err != nil {
			errs[sp.Spec.Name] = err.Error()
			continue
		}
		for _, c := range list {
			c.Management = sp.Spec.Name
			out = append(out, c)
		}
	}
	return out, errs
}

// Spokes returns every management cluster with its last known status. Statuses are refreshed in the
// background (at most every 10 s) so this call stays fast even if a management cluster is down.
func (r *Registry) Spokes() []SpokeInfo {
	out := []SpokeInfo{}
	for _, sp := range r.all() {
		out = append(out, SpokeInfo{Name: sp.Spec.Name, Env: sp.Spec.Env, Source: sp.Spec.Source, Server: sp.Spec.Server, Context: sp.Spec.Context,
			Added: sp.Spec.Added, Status: sp.WithTokenProblem(sp.Status(4 * time.Second)), Credentials: sp.Credentials()})
	}
	return out
}

// Status returns the cached status, refreshing it in the background when older than 10 s.
// If there is no status yet, it waits up to wait for the first one.
func (sp *Spoke) Status(wait time.Duration) *core.Management {
	sp.mu.Lock()
	stale := time.Since(sp.statusAt) > 10*time.Second
	if stale && !sp.refreshing {
		sp.refreshing = true
		done := make(chan struct{})
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			m, err := sp.Client.Management(ctx)
			if err != nil {
				m = &core.Management{Context: sp.Spec.Name, Health: health.Degraded, Problems: []string{err.Error()}}
				core.FinalizeManagement(m)
			}
			sp.mu.Lock()
			sp.status, sp.statusAt, sp.refreshing = m, time.Now(), false
			sp.mu.Unlock()
			close(done)
		}()
		if sp.status == nil {
			sp.mu.Unlock()
			select {
			case <-done:
			case <-time.After(wait):
			}
			sp.mu.Lock()
		}
	}
	st := sp.status
	sp.mu.Unlock()
	if st == nil {
		st = &core.Management{Context: sp.Spec.Name, Health: health.Progressing, Problems: []string{"Checking…"}}
		core.FinalizeManagement(st)
	}
	return st
}

// Fresh forces a status refresh (used by the management detail page).
func (sp *Spoke) Fresh(ctx context.Context) *core.Management {
	m, err := sp.Client.Management(ctx)
	if err != nil {
		m = &core.Management{Context: sp.Spec.Name, Health: health.Degraded, Problems: []string{err.Error()}}
		core.FinalizeManagement(m)
	}
	sp.mu.Lock()
	sp.status, sp.statusAt = m, time.Now()
	sp.mu.Unlock()
	return m
}

// Adopt persists and registers a management cluster without checking the connection first
// (used to seed the hub with the current kubeconfig context on first start).
func (r *Registry) Adopt(s Spec) error {
	s.Added = time.Now().UTC().Format(time.RFC3339)
	if err := r.store.Put(s); err != nil {
		return err
	}
	return r.add(s)
}

// WithTokenProblem adds the token expiry warning (if any) to a status, without modifying the cached one.
func (sp *Spoke) WithTokenProblem(m *core.Management) *core.Management {
	p := sp.TokenProblem()
	if p == "" || m == nil {
		return m
	}
	cp := *m
	cp.Problems = append([]string{p}, m.Problems...)
	cp.Health = core.Worst(cp.Health, "Degraded")
	return &cp
}
