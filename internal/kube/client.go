// Package kube implements core.Client on a real management cluster:
// CAPI API discovery, an informer-backed cache (watch), and writes through the dynamic client.
package kube

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/cache"

	"capi-dashboard/internal/core"
)

type watched struct {
	gvr        schema.GroupVersionResource
	namespaced bool
	informer   cache.SharedIndexInformer
}

// session holds a live connection: discovery results and informers.
type session struct {
	rest      *rest.Config
	short     *rest.Config // same, with a 15 s timeout (one-off requests)
	dyn       dynamic.Interface
	kube      kubernetes.Interface
	mapper    meta.RESTMapper
	preferred map[string]string // group -> preferred version
	watched   map[schema.GroupKind]*watched
	stop      chan struct{}
	synced    atomic.Bool
}

// ErrConnecting is returned while the first connection to a management cluster is in progress.
var ErrConnecting = errors.New("connecting to the management cluster…")

// Client is the connection to ONE management cluster (a "spoke" of the hub).
type Client struct {
	mu       sync.RWMutex
	name     string
	config   func() (*rest.Config, error)
	sess     *session
	lastErr  error
	lastTry  time.Time
	starting bool
	stopped  bool
	onChange func()

	etcdMu sync.Mutex
	etcd   *core.Etcd // cached etcd status (it needs several exec calls)
	etcdAt time.Time
	// etcd of the workload clusters, by namespace/name
	workloadEtcd map[string]cachedEtcd
}

// New creates the client for a management cluster. config builds its REST config (kubeconfig, token or in-cluster).
// onChange is called on every change to a CAPI object (for real-time updates).
func New(name string, config func() (*rest.Config, error), onChange func()) *Client {
	return &Client{name: name, config: config, onChange: onChange}
}

func (c *Client) Name() string { return c.name }

// Start begins connecting in the background.
func (c *Client) Start() { _, _ = c.ensure() }

// Stop closes the informers (when the management cluster is unregistered).
func (c *Client) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = true
	if c.sess != nil {
		close(c.sess.stop)
		c.sess = nil
	}
}

// ---------------- session: discovery + informers ----------------

// ensure returns the live session. It never blocks: if there is none, a connection attempt runs in the
// background (at most every 10 s) and the last error, or ErrConnecting, is returned.
// This way an unreachable management cluster never slows down requests to the others.
func (c *Client) ensure() (*session, error) {
	c.mu.RLock()
	s := c.sess
	c.mu.RUnlock()
	if s != nil {
		return s, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sess != nil {
		return c.sess, nil
	}
	if !c.stopped && !c.starting && (c.lastTry.IsZero() || time.Since(c.lastTry) > 10*time.Second) {
		c.starting = true
		go c.connect()
	}
	if c.lastErr != nil {
		return nil, c.lastErr
	}
	return nil, ErrConnecting
}

func (c *Client) connect() {
	s, err := c.start()
	c.mu.Lock()
	c.starting, c.lastTry, c.lastErr = false, time.Now(), err
	if err == nil {
		if c.stopped {
			close(s.stop)
		} else {
			c.sess = s
		}
	}
	c.mu.Unlock()
	if err != nil {
		log.Printf("[%s] %v", c.name, err)
	}
	if c.onChange != nil {
		c.onChange() // the UI refreshes: the cluster is now connected (or its error changed)
	}
}

func (c *Client) restConfig() (*rest.Config, error) { return c.config() }

func (c *Client) start() (*session, error) {
	cfg, err := c.restConfig()
	if err != nil {
		return nil, err
	}
	cfg.QPS, cfg.Burst = 50, 100
	// Each API warning (e.g. a deprecated version) is only printed once.
	cfg.WarningHandler = rest.NewWarningWriter(os.Stderr, rest.WarningWriterOptions{Deduplicate: true})
	// No global timeout on cfg: it would cut the informers' watches.
	// One-off requests (discovery, events, secrets) use shortCfg.
	shortCfg := rest.CopyConfig(cfg)
	shortCfg.Timeout = 15 * time.Second
	disco, err := discovery.NewDiscoveryClientForConfig(shortCfg)
	if err != nil {
		return nil, err
	}
	groups, err := disco.ServerGroups()
	if err != nil {
		return nil, fmt.Errorf("management cluster unreachable (%s): %w", c.name, err)
	}
	s := &session{rest: cfg, short: shortCfg, preferred: map[string]string{}, watched: map[schema.GroupKind]*watched{}, stop: make(chan struct{})}
	for _, g := range groups.Groups {
		s.preferred[g.Name] = g.PreferredVersion.Version
	}
	if _, ok := s.preferred[core.CAPIGroup]; !ok {
		return nil, errors.New("Cluster API is not installed on this management cluster (group cluster.x-k8s.io not found). Run `clusterctl init`.")
	}
	if s.dyn, err = dynamic.NewForConfig(cfg); err != nil {
		return nil, err
	}
	if s.kube, err = kubernetes.NewForConfig(shortCfg); err != nil {
		return nil, err
	}
	s.mapper = restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(disco))

	// One informer per resource of the *.cluster.x-k8s.io groups (core, control plane, infra, bootstrap, clusterctl…).
	// Informers are only started for resources that can be listed and watched.
	type candidate struct {
		gvr  schema.GroupVersionResource
		kind string
		ns   bool
	}
	var cands []candidate
	// Every version of the group, the preferred one first: a kind only served in another version than the group's
	// preferred one is watched in that version (HelmChartProxy is v1alpha1 while ClusterResourceSet, in the same
	// group addons.cluster.x-k8s.io, is v1beta2).
	for _, g := range groups.Groups {
		group := g.Name
		if group != core.CAPIGroup && !strings.HasSuffix(group, ".cluster.x-k8s.io") {
			continue
		}
		versions := []string{g.PreferredVersion.Version}
		for _, v := range g.Versions {
			if v.Version != g.PreferredVersion.Version {
				versions = append(versions, v.Version)
			}
		}
		seen := map[string]bool{}
		for _, version := range versions {
			res, err := disco.ServerResourcesForGroupVersion(group + "/" + version)
			if err != nil {
				log.Printf("discovery %s/%s: %v", group, version, err)
				continue
			}
			for _, r := range res.APIResources {
				if strings.Contains(r.Name, "/") || !hasVerbs(r.Verbs, "list", "watch") || seen[r.Kind] {
					continue
				}
				seen[r.Kind] = true
				cands = append(cands, candidate{schema.GroupVersionResource{Group: group, Version: version, Resource: r.Name}, r.Kind, r.Namespaced})
			}
		}
	}
	// Check list permissions in parallel: a type forbidden by RBAC is skipped instead of blocking startup.
	allowed := make([]bool, len(cands))
	var wg sync.WaitGroup
	for i, cd := range cands {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := s.dyn.Resource(cd.gvr).List(ctx, metav1.ListOptions{Limit: 1})
			if err != nil {
				log.Printf("skipping type %s: %v", cd.gvr.String(), err)
				return
			}
			allowed[i] = true
		}()
	}
	wg.Wait()

	// One informer per allowed resource; no periodic resync (the watch is enough).
	factory := dynamicinformer.NewDynamicSharedInformerFactory(s.dyn, 0)
	for i, cd := range cands {
		if !allowed[i] {
			continue
		}
		inf := factory.ForResource(cd.gvr).Informer()
		_, _ = inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    func(any) { c.notify(s) },
			UpdateFunc: func(_, _ any) { c.notify(s) },
			DeleteFunc: func(any) { c.notify(s) },
		})
		s.watched[schema.GroupKind{Group: cd.gvr.Group, Kind: cd.kind}] = &watched{gvr: cd.gvr, namespaced: cd.ns, informer: inf}
	}
	if _, ok := s.watched[schema.GroupKind{Group: core.CAPIGroup, Kind: "Cluster"}]; !ok {
		return nil, errors.New("cannot list Cluster objects (cluster.x-k8s.io): check RBAC permissions")
	}
	factory.Start(s.stop)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for gk, w := range s.watched {
		if !cache.WaitForCacheSync(ctx.Done(), w.informer.HasSynced) {
			close(s.stop)
			return nil, fmt.Errorf("cache sync failed (%s)", gk.String())
		}
	}
	s.synced.Store(true)
	log.Printf("[%s] connected: watching %d CAPI types", c.name, len(s.watched))
	return s, nil
}

func (c *Client) notify(s *session) {
	if s.synced.Load() && c.onChange != nil {
		c.onChange()
	}
}

func hasVerbs(verbs metav1.Verbs, want ...string) bool {
	for _, w := range want {
		found := false
		for _, v := range verbs {
			if v == w {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// ---------------- reads ----------------

func (c *Client) PreferredVersion(group string) (string, error) {
	s, err := c.ensure()
	if err != nil {
		return "", err
	}
	v, ok := s.preferred[group]
	if !ok {
		return "", fmt.Errorf("unknown API group: %s", group)
	}
	return v, nil
}

func (c *Client) List(group, kind string) ([]*unstructured.Unstructured, error) {
	s, err := c.ensure()
	if err != nil {
		return nil, err
	}
	w, ok := s.watched[schema.GroupKind{Group: group, Kind: kind}]
	if !ok {
		return nil, nil // CRD absent (e.g. MachinePool disabled)
	}
	items := w.informer.GetStore().List()
	out := make([]*unstructured.Unstructured, 0, len(items))
	for _, it := range items {
		if o, ok := it.(*unstructured.Unstructured); ok {
			out = append(out, o)
		}
	}
	return out, nil
}

func (c *Client) Get(group, kind, ns, name string) (*unstructured.Unstructured, error) {
	s, err := c.ensure()
	if err != nil {
		return nil, err
	}
	if w, ok := s.watched[schema.GroupKind{Group: group, Kind: kind}]; ok {
		key := name
		if w.namespaced {
			key = ns + "/" + name
		}
		it, exists, err := w.informer.GetStore().GetByKey(key)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, core.ErrNotFound
		}
		return it.(*unstructured.Unstructured), nil
	}
	// Type not watched: read directly.
	ri, err := s.resource(group, kind, "", ns)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	o, err := ri.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, core.ErrNotFound
	}
	return o, err
}

// Serves tells whether the API server serves a kind. The discovery cache is refreshed when the kind is not known
// yet: a provider may have been installed after the hub connected.
func (c *Client) Serves(group, kind string) bool {
	s, err := c.ensure()
	if err != nil {
		return false
	}
	gk := schema.GroupKind{Group: group, Kind: kind}
	if _, ok := s.watched[gk]; ok {
		return true
	}
	if _, err := s.mapper.RESTMapping(gk); err == nil {
		return true
	}
	if r, ok := s.mapper.(interface{ Reset() }); ok {
		r.Reset()
	}
	_, err = s.mapper.RESTMapping(gk)
	return err == nil
}

func (s *session) resource(group, kind, version, ns string) (dynamic.ResourceInterface, error) {
	if w, ok := s.watched[schema.GroupKind{Group: group, Kind: kind}]; ok && (version == "" || version == w.gvr.Version) {
		if w.namespaced {
			return s.dyn.Resource(w.gvr).Namespace(ns), nil
		}
		return s.dyn.Resource(w.gvr), nil
	}
	var versions []string
	if version != "" {
		versions = []string{version}
	}
	m, err := s.mapper.RESTMapping(schema.GroupKind{Group: group, Kind: kind}, versions...)
	if err != nil {
		return nil, core.BadRequest("Unknown type %s.%s: %v", kind, group, err)
	}
	if m.Scope.Name() == meta.RESTScopeNameNamespace {
		return s.dyn.Resource(m.Resource).Namespace(ns), nil
	}
	return s.dyn.Resource(m.Resource), nil
}

// ---------------- writes ----------------

func (c *Client) Patch(ctx context.Context, group, kind, ns, name string, pt types.PatchType, data []byte) error {
	s, err := c.ensure()
	if err != nil {
		return err
	}
	ri, err := s.resource(group, kind, "", ns)
	if err != nil {
		return err
	}
	_, err = ri.Patch(ctx, name, pt, data, metav1.PatchOptions{FieldManager: core.FieldManager})
	return err
}

func (c *Client) Delete(ctx context.Context, group, kind, ns, name string) error {
	s, err := c.ensure()
	if err != nil {
		return err
	}
	ri, err := s.resource(group, kind, "", ns)
	if err != nil {
		return err
	}
	return ri.Delete(ctx, name, metav1.DeleteOptions{})
}

func (c *Client) Apply(ctx context.Context, obj *unstructured.Unstructured, dryRun bool) error {
	s, err := c.ensure()
	if err != nil {
		return err
	}
	gvk := obj.GroupVersionKind()
	if gvk.Kind == "" || gvk.Version == "" {
		return core.BadRequest("apiVersion and kind are required")
	}
	ri, err := s.resource(gvk.Group, gvk.Kind, gvk.Version, obj.GetNamespace())
	if err != nil {
		return err
	}
	opts := metav1.ApplyOptions{FieldManager: core.FieldManager, Force: true}
	if dryRun {
		opts.DryRun = []string{metav1.DryRunAll}
	}
	_, err = ri.Apply(ctx, obj.GetName(), obj, opts)
	return err
}

// Create creates an object (RBAC verb "create": unlike Apply, it cannot change an existing object).
func (c *Client) Create(ctx context.Context, obj *unstructured.Unstructured) error {
	s, err := c.ensure()
	if err != nil {
		return err
	}
	gvk := obj.GroupVersionKind()
	ri, err := s.resource(gvk.Group, gvk.Kind, gvk.Version, obj.GetNamespace())
	if err != nil {
		return err
	}
	_, err = ri.Create(ctx, obj, metav1.CreateOptions{FieldManager: core.FieldManager})
	return err
}

// ---------------- misc ----------------

func (c *Client) Events(ctx context.Context, ns, kind, name string) ([]core.Event, error) {
	s, err := c.ensure()
	if err != nil {
		return nil, err
	}
	list, err := s.kube.CoreV1().Events(ns).List(ctx, metav1.ListOptions{
		FieldSelector: fmt.Sprintf("involvedObject.name=%s,involvedObject.kind=%s", name, kind),
	})
	if err != nil {
		return nil, err
	}
	out := make([]core.Event, 0, len(list.Items))
	for _, e := range list.Items {
		last := e.LastTimestamp.Time
		if last.IsZero() {
			last = e.EventTime.Time
		}
		if last.IsZero() {
			last = e.CreationTimestamp.Time
		}
		out = append(out, core.Event{Type: e.Type, Reason: e.Reason, Message: e.Message, Count: e.Count,
			Last: last.UTC().Format(time.RFC3339), Source: firstNonEmpty(e.Source.Component, e.ReportingController)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Last > out[j].Last })
	return out, nil
}

var serverRe = regexp.MustCompile(`server: https://\S+`)

func (c *Client) Kubeconfig(ctx context.Context, ns, name string) ([]byte, error) {
	s, err := c.ensure()
	if err != nil {
		return nil, err
	}
	sec, err := s.kube.CoreV1().Secrets(ns).Get(ctx, name+"-kubeconfig", metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	kc := sec.Data["value"]
	if len(kc) == 0 {
		return nil, errors.New("kubeconfig secret is empty")
	}
	// CAPD (Docker): the Docker network IP is not reachable from macOS/Windows.
	// Use the port published by the load balancer container, as the CAPD docs recommend.
	if cl, err := c.Get(core.CAPIGroup, "Cluster", ns, name); err == nil {
		kind, _, _ := unstructured.NestedString(cl.Object, "spec", "infrastructureRef", "kind")
		if kind == "DockerCluster" || kind == "DevCluster" {
			if hp := dockerLBPort(ctx, name); hp != "" {
				kc = serverRe.ReplaceAll(kc, []byte("server: https://"+hp))
			}
		}
	}
	return kc, nil
}

var hostPortRe = regexp.MustCompile(`^(0\.0\.0\.0|127\.0\.0\.1):(\d+)$`)

func dockerLBPort(ctx context.Context, cluster string) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "port", cluster+"-lb", "6443/tcp").Output()
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(out), "\n") {
		if m := hostPortRe.FindStringSubmatch(strings.TrimSpace(l)); m != nil {
			return "127.0.0.1:" + m[2]
		}
	}
	return ""
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// ControllerArgs returns the arguments of the first container of a Deployment (e.g. the feature gates of
// capi-controller-manager). Read with the "get" on deployments the hub already has (management cluster page).
func (c *Client) ControllerArgs(ctx context.Context, namespace, name string) ([]string, error) {
	s, err := c.ensure()
	if err != nil {
		return nil, err
	}
	d, err := s.kube.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if len(d.Spec.Template.Spec.Containers) == 0 {
		return nil, nil
	}
	return d.Spec.Template.Spec.Containers[0].Args, nil
}
