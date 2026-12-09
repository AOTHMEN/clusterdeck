package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"capi-dashboard/internal/health"
	"capi-dashboard/internal/u"
)

// Service holds the CAPI business logic, independent of the data source.
type Service struct {
	C Client
}

// ---------------- reads ----------------

func (s *Service) ListClusters() ([]ClusterSummary, error) {
	clusters, err := s.C.List(CAPIGroup, "Cluster")
	if err != nil {
		return nil, err
	}
	machines, err := s.C.List(CAPIGroup, "Machine")
	if err != nil {
		return nil, err
	}
	byCluster := map[string][]*unstructured.Unstructured{}
	for _, m := range machines {
		k := m.GetNamespace() + "/" + m.GetLabels()[ClusterLabel]
		byCluster[k] = append(byCluster[k], m)
	}
	out := make([]ClusterSummary, 0, len(clusters))
	for _, c := range clusters {
		out = append(out, Summarize(c, byCluster[c.GetNamespace()+"/"+c.GetName()]))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (s *Service) getCluster(ns, name string) (*unstructured.Unstructured, error) {
	c, err := s.C.Get(CAPIGroup, "Cluster", ns, name)
	if errors.Is(err, ErrNotFound) {
		return nil, &HTTPError{Code: 404, Msg: fmt.Sprintf("Cluster %s/%s not found", ns, name)}
	}
	return c, err
}

// listForCluster returns the objects of a kind that carry the cluster label.
func (s *Service) listForCluster(kind, ns, name string) []*unstructured.Unstructured {
	all, _ := s.C.List(CAPIGroup, kind)
	var out []*unstructured.Unstructured
	for _, o := range all {
		if o.GetNamespace() == ns && o.GetLabels()[ClusterLabel] == name {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })
	return out
}

// groupOfRef handles v1beta1 (apiVersion) and v1beta2 (apiGroup) references.
func groupOfRef(ref map[string]any) string {
	if g := u.Str(ref, "apiGroup"); g != "" {
		return g
	}
	av := u.Str(ref, "apiVersion")
	if i := strings.Index(av, "/"); i > 0 {
		return av[:i]
	}
	return ""
}

// readRef reads the referenced object; if it is missing, returns a "ghost" object marked missing.
func (s *Service) readRef(ref map[string]any, ns string) (obj *unstructured.Unstructured, missing string) {
	if ref == nil || u.Str(ref, "kind") == "" || u.Str(ref, "name") == "" {
		return nil, ""
	}
	group, kind, name := groupOfRef(ref), u.Str(ref, "kind"), u.Str(ref, "name")
	if n := u.Str(ref, "namespace"); n != "" {
		ns = n
	}
	o, err := s.C.Get(group, kind, ns, name)
	if err == nil {
		return o, ""
	}
	ghost := &unstructured.Unstructured{Object: map[string]any{}}
	av := u.Str(ref, "apiVersion")
	if av == "" {
		if v, e := s.C.PreferredVersion(group); e == nil {
			av = group + "/" + v
		} else {
			av = group
		}
	}
	ghost.SetAPIVersion(av)
	ghost.SetKind(kind)
	ghost.SetName(name)
	ghost.SetNamespace(ns)
	if errors.Is(err, ErrNotFound) {
		return ghost, "not found"
	}
	return ghost, err.Error()
}

// Tree builds the cluster's resource tree (like Argo CD's "application" view).
func (s *Service) Tree(ns, name string) (*Tree, error) {
	cluster, err := s.getCluster(ns, name)
	if err != nil {
		return nil, err
	}
	type entry struct {
		obj       *unstructured.Unstructured
		refParent *unstructured.Unstructured
		missing   string
	}
	var entries []entry
	add := func(o *unstructured.Unstructured, parent *unstructured.Unstructured, missing string) {
		if o != nil {
			entries = append(entries, entry{o, parent, missing})
		}
	}
	addRef := func(ref map[string]any, parent *unstructured.Unstructured) *unstructured.Unstructured {
		o, missing := s.readRef(ref, ns)
		add(o, parent, missing)
		if missing != "" {
			return nil
		}
		return o
	}

	add(cluster, nil, "")
	addRef(u.Map(cluster.Object, "spec", "infrastructureRef"), cluster)
	if cp := addRef(u.Map(cluster.Object, "spec", "controlPlaneRef"), cluster); cp != nil {
		ref := u.Map(cp.Object, "spec", "machineTemplate", "spec", "infrastructureRef")
		if ref == nil {
			ref = u.Map(cp.Object, "spec", "machineTemplate", "infrastructureRef")
		}
		addRef(ref, cp)
	}
	for _, kind := range []string{"MachineDeployment", "MachinePool"} {
		for _, md := range s.listForCluster(kind, ns, name) {
			add(md, nil, "")
			addRef(u.Map(md.Object, "spec", "template", "spec", "infrastructureRef"), md)
			addRef(u.Map(md.Object, "spec", "template", "spec", "bootstrap", "configRef"), md)
		}
	}
	for _, ms := range s.listForCluster("MachineSet", ns, name) {
		add(ms, nil, "")
	}
	for _, mhc := range s.listForCluster("MachineHealthCheck", ns, name) {
		add(mhc, cluster, "")
	}
	machines := s.listForCluster("Machine", ns, name)
	for _, m := range machines {
		add(m, nil, "")
		addRef(u.Map(m.Object, "spec", "infrastructureRef"), m)
		addRef(u.Map(m.Object, "spec", "bootstrap", "configRef"), m)
	}

	idOf := func(o *unstructured.Unstructured) string {
		if uid := string(o.GetUID()); uid != "" {
			return uid
		}
		return o.GetKind() + "/" + o.GetNamespace() + "/" + o.GetName()
	}
	known := map[string]bool{}
	for _, e := range entries {
		known[idOf(e.obj)] = true
	}
	seen := map[string]bool{}
	nodes := make([]TreeNode, 0, len(entries))
	provisioning := map[string]bool{}
	for _, e := range entries {
		id := idOf(e.obj)
		if seen[id] {
			continue
		}
		seen[id] = true
		parents := []string{}
		if e.refParent != nil {
			parents = append(parents, idOf(e.refParent))
		} else {
			for _, r := range e.obj.GetOwnerReferences() {
				if known[string(r.UID)] {
					parents = append(parents, string(r.UID))
				}
			}
		}
		if len(parents) == 0 && e.obj != cluster {
			parents = []string{idOf(cluster)}
		}
		nodes = append(nodes, NodeOf(e.obj, id, parents, e.missing))
		if e.obj.GetKind() == "Machine" && e.missing == "" && health.Provisioning(e.obj.Object) {
			provisioning[id] = true
		}
	}
	settleProvisioning(nodes, provisioning)
	return &Tree{Cluster: Summarize(cluster, machines), Nodes: nodes,
		AutoRepair:   autoRepairOf(cluster, s.listForCluster("MachineHealthCheck", ns, name)),
		Certificates: s.certificates(cluster, machines)}, nil
}

func (s *Service) Object(apiVersion, kind, ns, name string) (map[string]any, error) {
	group := ""
	if i := strings.Index(apiVersion, "/"); i > 0 {
		group = apiVersion[:i]
	}
	o, err := s.C.Get(group, kind, ns, name)
	if errors.Is(err, ErrNotFound) {
		return nil, &HTTPError{Code: 404, Msg: fmt.Sprintf("%s %s/%s not found", kind, ns, name)}
	}
	if err != nil {
		return nil, err
	}
	out := o.DeepCopy().Object
	if md := u.Map(out, "metadata"); md != nil {
		delete(md, "managedFields")
	}
	return out, nil
}

func (s *Service) ClusterClasses() (*ClusterClasses, error) {
	v, err := s.C.PreferredVersion(CAPIGroup)
	if err != nil {
		return nil, err
	}
	ccs, err := s.C.List(CAPIGroup, "ClusterClass")
	if err != nil {
		return nil, err
	}
	out := &ClusterClasses{ClusterAPIVersion: CAPIGroup + "/" + v, Classes: []ClusterClass{}, CNIs: s.cniOptions(), HelmAddons: s.HelmAddonsAvailable()}
	for _, cc := range ccs {
		c := ClusterClass{Name: cc.GetName(), Namespace: cc.GetNamespace(), WorkerClasses: []string{}, PoolClasses: []string{}, Variables: []Variable{},
			InfraKind: firstNonEmpty(u.Str(cc.Object, "spec", "infrastructure", "templateRef", "kind"), u.Str(cc.Object, "spec", "infrastructure", "ref", "kind"))}
		ann := cc.GetAnnotations()
		c.Description = ann["capi-dashboard.io/description"]
		c.ClusterLabels = ParseLabels(ann["capi-dashboard.io/cluster-labels"])
		for _, w := range u.Slice(cc.Object, "spec", "workers", "machineDeployments") {
			if m, ok := w.(map[string]any); ok {
				c.WorkerClasses = append(c.WorkerClasses, firstNonEmpty(u.Str(m, "class"), u.Str(m, "name")))
			}
		}
		for _, w := range u.Slice(cc.Object, "spec", "workers", "machinePools") {
			if m, ok := w.(map[string]any); ok {
				c.PoolClasses = append(c.PoolClasses, firstNonEmpty(u.Str(m, "class"), u.Str(m, "name")))
			}
		}
		for _, v := range u.Slice(cc.Object, "spec", "variables") {
			m, ok := v.(map[string]any)
			if !ok {
				continue
			}
			schema := u.Map(m, "schema", "openAPIV3Schema")
			if schema == nil {
				schema = u.Map(m, "schemas", "openAPIV3Schema")
			}
			c.Variables = append(c.Variables, Variable{Name: u.Str(m, "name"), Required: u.Bool(m, "required"), Schema: schema})
		}
		out.Classes = append(out.Classes, c)
	}
	return out, nil
}

// ParseLabels reads "key=value,key2=value2" (spaces allowed around the commas); malformed pairs are skipped.
func ParseLabels(s string) map[string]string {
	out := map[string]string{}
	for _, kv := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(kv), "=")
		if ok && strings.TrimSpace(k) != "" {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

var noCNI = regexp.MustCompile(`(?i)cni plugin not initialized|NetworkPluginNotReady|network plugin is not ready`)

// InstallCNI labels a cluster with the selector of an offered CNI (see CNIOption): Cluster API's
// ClusterResourceSet controller then installs it, once.
func (s *Service) InstallCNI(ctx context.Context, ns, name, option string) (*Result, error) {
	var opt *CNIOption
	for _, o := range s.cniOptions() {
		if o.Name == option && o.Namespace == ns {
			opt = &o
			break
		}
	}
	if opt == nil {
		return nil, BadRequest("No CNI %q offered in namespace %s (ClusterResourceSet labelled %s=cni)", option, ns, AddonLabel)
	}
	labels := map[string]any{}
	for k, v := range opt.Labels {
		labels[k] = v
	}
	patch := map[string]any{"metadata": map[string]any{"labels": labels}}
	if err := s.C.Patch(ctx, CAPIGroup, "Cluster", ns, name, types.MergePatchType, mustJSON(patch)); err != nil {
		return nil, err
	}
	return &Result{fmt.Sprintf("%s requested: Cluster API installs it in %s/%s within a minute", opt.DisplayName, ns, name)}, nil
}

// AddonLabel marks the ClusterResourceSets offered as a choice when creating a cluster (value: the kind, "cni").
const AddonLabel = "capi-dashboard.io/addon"

func (s *Service) cniOptions() []CNIOption {
	out := []CNIOption{}
	crss, _ := s.C.List("addons.cluster.x-k8s.io", "ClusterResourceSet")
	for _, crs := range crss {
		if crs.GetLabels()[AddonLabel] != "cni" {
			continue
		}
		labels := map[string]string{}
		for k, v := range u.Map(crs.Object, "spec", "clusterSelector", "matchLabels") {
			if s, ok := v.(string); ok {
				labels[k] = s
			}
		}
		if len(labels) == 0 {
			continue // an empty selector matches no cluster
		}
		a := crs.GetAnnotations()
		out = append(out, CNIOption{Name: crs.GetName(), Namespace: crs.GetNamespace(), Labels: labels,
			DisplayName: firstNonEmpty(a["capi-dashboard.io/display-name"], crs.GetName()),
			Description: a["capi-dashboard.io/description"], PodCIDR: a["capi-dashboard.io/pod-cidr"],
			Default: a["capi-dashboard.io/default"] == "true"})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].DisplayName < out[j].DisplayName
	})
	return out
}

func (s *Service) Providers() ([]Provider, error) {
	items, err := s.C.List("clusterctl.cluster.x-k8s.io", "Provider")
	if err != nil {
		return nil, err
	}
	out := []Provider{}
	for _, p := range items {
		out = append(out, Provider{Name: p.GetName(), Namespace: p.GetNamespace(), Type: u.Str(p.Object, "type"),
			Provider: u.Str(p.Object, "providerName"), Version: u.Str(p.Object, "version")})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Type < out[j].Type })
	return out, nil
}

// ---------------- actions ----------------

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func (s *Service) Scale(ctx context.Context, ns, clusterName string, t Target, replicas int64) (*Result, error) {
	if replicas < 0 {
		return nil, BadRequest("Invalid number of replicas")
	}
	isCP := strings.HasSuffix(t.Kind, "ControlPlane")
	if isCP && replicas%2 == 0 {
		return nil, BadRequest("The control plane must have an odd number of replicas (etcd).")
	}
	cluster, err := s.getCluster(ns, clusterName)
	if err != nil {
		return nil, err
	}
	group := t.APIVersion
	if i := strings.Index(group, "/"); i > 0 {
		group = group[:i]
	}
	topo := u.Map(cluster.Object, "spec", "topology")
	if topo != nil {
		// Cluster managed by a ClusterClass: change the topology, otherwise the controller reverts the change.
		if isCP {
			patch := map[string]any{"spec": map[string]any{"topology": map[string]any{"controlPlane": map[string]any{"replicas": replicas}}}}
			if err := s.C.Patch(ctx, CAPIGroup, "Cluster", ns, clusterName, types.MergePatchType, mustJSON(patch)); err != nil {
				return nil, err
			}
			return &Result{fmt.Sprintf("Topology: control plane → %d", replicas)}, nil
		}
		obj, err := s.C.Get(group, t.Kind, ns, t.Name)
		if err != nil {
			return nil, err
		}
		labels := obj.GetLabels()
		topoName := firstNonEmpty(labels["topology.cluster.x-k8s.io/deployment-name"], labels["topology.cluster.x-k8s.io/pool-name"])
		listKey := "machineDeployments"
		if t.Kind == "MachinePool" {
			listKey = "machinePools"
		}
		list := u.Slice(topo, "workers", listKey)
		for i, w := range list {
			wm, ok := w.(map[string]any)
			if !ok || u.Str(wm, "name") != topoName {
				continue
			}
			// Merge patch: the array is replaced as a whole; resourceVersion prevents overwriting a concurrent change.
			updated := make([]any, len(list))
			copy(updated, list)
			nw := map[string]any{}
			for k, v := range wm {
				nw[k] = v
			}
			nw["replicas"] = replicas
			updated[i] = nw
			patch := map[string]any{
				"metadata": map[string]any{"resourceVersion": cluster.GetResourceVersion()},
				"spec":     map[string]any{"topology": map[string]any{"workers": map[string]any{listKey: updated}}},
			}
			if err := s.C.Patch(ctx, CAPIGroup, "Cluster", ns, clusterName, types.MergePatchType, mustJSON(patch)); err != nil {
				return nil, err
			}
			return &Result{fmt.Sprintf("Topology: %s → %d", topoName, replicas)}, nil
		}
	}
	patch := map[string]any{"spec": map[string]any{"replicas": replicas}}
	if err := s.C.Patch(ctx, group, t.Kind, ns, t.Name, types.MergePatchType, mustJSON(patch)); err != nil {
		return nil, err
	}
	return &Result{fmt.Sprintf("%s/%s → %d", t.Kind, t.Name, replicas)}, nil
}

var versionRe = regexp.MustCompile(`^v\d+\.\d+\.\d+`)

func (s *Service) Upgrade(ctx context.Context, ns, name, version string) (*Result, error) {
	if !versionRe.MatchString(version) {
		return nil, BadRequest("Invalid version (e.g. v1.34.1)")
	}
	cluster, err := s.getCluster(ns, name)
	if err != nil {
		return nil, err
	}
	if u.Has(cluster.Object, "spec", "topology") {
		patch := map[string]any{"spec": map[string]any{"topology": map[string]any{"version": version}}}
		if err := s.C.Patch(ctx, CAPIGroup, "Cluster", ns, name, types.MergePatchType, mustJSON(patch)); err != nil {
			return nil, err
		}
		return &Result{fmt.Sprintf("Topology updated to %s (control plane first, then workers)", version)}, nil
	}
	// "Classic" cluster: control plane first, then MachineDeployments.
	if ref := u.Map(cluster.Object, "spec", "controlPlaneRef"); ref != nil {
		patch := map[string]any{"spec": map[string]any{"version": version}}
		if err := s.C.Patch(ctx, groupOfRef(ref), u.Str(ref, "kind"), ns, u.Str(ref, "name"), types.MergePatchType, mustJSON(patch)); err != nil {
			return nil, err
		}
	}
	mds := s.listForCluster("MachineDeployment", ns, name)
	for _, md := range mds {
		patch := map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"version": version}}}}
		if err := s.C.Patch(ctx, CAPIGroup, "MachineDeployment", ns, md.GetName(), types.MergePatchType, mustJSON(patch)); err != nil {
			return nil, err
		}
	}
	return &Result{fmt.Sprintf("Version %s applied to the control plane and %d MachineDeployment(s). Check that your infrastructure templates (images) are compatible.", version, len(mds))}, nil
}

func (s *Service) SetPaused(ctx context.Context, ns, name string, paused bool) (*Result, error) {
	patch := map[string]any{"spec": map[string]any{"paused": paused}}
	if err := s.C.Patch(ctx, CAPIGroup, "Cluster", ns, name, types.MergePatchType, mustJSON(patch)); err != nil {
		return nil, err
	}
	if paused {
		return &Result{"Reconciliation paused"}, nil
	}
	return &Result{"Reconciliation resumed"}, nil
}

func (s *Service) DeleteCluster(ctx context.Context, ns, name string) (*Result, error) {
	if err := s.C.Delete(ctx, CAPIGroup, "Cluster", ns, name); err != nil {
		return nil, err
	}
	return &Result{fmt.Sprintf("Deletion of %s/%s started", ns, name)}, nil
}

var docSep = regexp.MustCompile(`(?m)^---\s*$`)

// ParseYAML reads a multi-document YAML: one object per document (namespace "default" when missing).
func ParseYAML(text string) ([]*unstructured.Unstructured, error) {
	var objs []*unstructured.Unstructured
	for _, doc := range docSep.Split(text, -1) {
		if len(bytes.TrimSpace([]byte(doc))) == 0 {
			continue
		}
		js, err := yaml.YAMLToJSON([]byte(doc))
		if err != nil {
			return nil, BadRequest("Invalid YAML: %v", err)
		}
		if string(bytes.TrimSpace(js)) == "null" {
			continue // a document with comments only
		}
		obj := &unstructured.Unstructured{}
		if err := obj.UnmarshalJSON(js); err != nil {
			return nil, BadRequest("Invalid document: %v", err)
		}
		if obj.GetName() == "" {
			return nil, BadRequest("Each document must have apiVersion, kind and metadata.name")
		}
		if obj.GetNamespace() == "" && obj.GetKind() != "Namespace" {
			obj.SetNamespace("default")
		}
		objs = append(objs, obj)
	}
	if len(objs) == 0 {
		return nil, BadRequest("Empty YAML")
	}
	return objs, nil
}

// Apply server-side applies a multi-document YAML.
func (s *Service) Apply(ctx context.Context, text string, dryRun bool) (*Result, error) {
	objs, err := ParseYAML(text)
	if err != nil {
		return nil, err
	}

	// Namespaces that do not exist yet are created (like Argo CD's CreateNamespace), unless the YAML has them.
	var msgs []string
	missing := map[string]bool{}
	inYAML := map[string]bool{}
	for _, o := range objs {
		if o.GetKind() == "Namespace" && o.GetAPIVersion() == "v1" {
			inYAML[o.GetName()] = true
		}
	}
	for _, o := range objs {
		ns := o.GetNamespace()
		if ns == "" || inYAML[ns] || missing[ns] {
			continue
		}
		if _, err := s.C.Get("", "Namespace", "", ns); errors.Is(err, ErrNotFound) {
			missing[ns] = true
		}
	}
	for ns := range missing {
		if dryRun {
			msgs = append(msgs, fmt.Sprintf("Namespace/%s does not exist: it will be created (the objects in it are checked at creation)", ns))
			continue
		}
		nsObj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace",
			"metadata": map[string]any{"name": ns, "labels": map[string]any{"app.kubernetes.io/created-by": "capi-console"}}}}
		// Create, not Apply: a server-side apply needs "patch", which would also allow changing existing namespaces.
		if err := s.C.Create(ctx, nsObj); err != nil && !apierrors.IsAlreadyExists(err) {
			if apierrors.IsForbidden(err) {
				return nil, &HTTPError{Code: 403, Msg: fmt.Sprintf("Namespace %s does not exist and the hub may not create it: create it, or apply deploy/spoke-rbac.yaml again on this management cluster (it grants \"create\" on namespaces)", ns)}
			}
			return nil, err
		}
		msgs = append(msgs, fmt.Sprintf("Namespace/%s created", ns))
	}

	for _, obj := range objs {
		if dryRun && missing[obj.GetNamespace()] {
			msgs = append(msgs, fmt.Sprintf("%s/%s not checked (namespace %s does not exist yet)", obj.GetKind(), obj.GetName(), obj.GetNamespace()))
			continue
		}
		if err := s.C.Apply(ctx, obj, dryRun); err != nil {
			return nil, err
		}
		state := "applied"
		if dryRun {
			state = "validated (dry run)"
		}
		msgs = append(msgs, fmt.Sprintf("%s/%s %s", obj.GetKind(), obj.GetName(), state))
	}
	return &Result{strings.Join(msgs, "\n")}, nil
}

// ---------------- presentation ----------------

// settleProvisioning turns Degraded into Progressing for the ancestors of the machines still being provisioned
// (see health.Provisioning): a MachineDeployment one replica short while its new machine boots is not failing.
func settleProvisioning(nodes []TreeNode, provisioning map[string]bool) {
	if len(provisioning) == 0 {
		return
	}
	index := map[string]int{}
	for i, n := range nodes {
		index[n.ID] = i
	}
	seen := map[string]bool{}
	var up func(id string)
	up = func(id string) {
		if seen[id] {
			return
		}
		seen[id] = true
		i, ok := index[id]
		if !ok {
			return
		}
		for _, p := range nodes[i].Parents {
			if j, ok := index[p]; ok && nodes[j].Health == health.Degraded {
				nodes[j].Health = health.Progressing
			}
			up(p)
		}
	}
	for id := range provisioning {
		up(id)
	}
}

func NodeOf(o *unstructured.Unstructured, id string, parents []string, missing string) TreeNode {
	obj := o.Object
	phase := u.Str(obj, "status", "phase")
	info := phase
	specReplicas, hasReplicas := u.Int(obj, "spec", "replicas")
	if hasReplicas {
		info = fmt.Sprintf("%d/%d ready", health.ReadyReplicas(obj), specReplicas)
	}
	if o.GetKind() == "Machine" {
		parts := []string{}
		for _, p := range []string{phase, u.Str(obj, "status", "nodeRef", "name")} {
			if p != "" {
				parts = append(parts, p)
			}
		}
		info = strings.Join(parts, " · ")
	}
	n := TreeNode{
		ID: id, Parents: parents, Kind: o.GetKind(), APIVersion: o.GetAPIVersion(),
		Name: o.GetName(), Namespace: o.GetNamespace(),
		Health: health.Of(obj), Message: health.FirstProblem(obj), Info: info,
		Version: firstNonEmpty(u.Str(obj, "spec", "version"), u.Str(obj, "spec", "template", "spec", "version")),
		Created: u.Str(obj, "metadata", "creationTimestamp"),
	}
	kind := o.GetKind()
	n.Scalable = hasReplicas && (kind == "MachineDeployment" || kind == "MachinePool" || strings.HasSuffix(kind, "ControlPlane"))
	if missing != "" {
		n.Health, n.Message, n.Info, n.Scalable = health.Missing, missing, missing, false
	}
	return n
}

func Summarize(c *unstructured.Unstructured, machines []*unstructured.Unstructured) ClusterSummary {
	obj := c.Object
	topo := u.Map(obj, "spec", "topology")
	isReady := func(m *unstructured.Unstructured) bool {
		return u.Str(m.Object, "status", "phase") == "Running" && u.Str(m.Object, "status", "nodeRef", "name") != ""
	}
	var cpTotal, cpReady, wTotal, wReady int64
	vset := map[string]bool{}
	for _, m := range machines {
		_, isCP := m.GetLabels()[CPLabel]
		if isCP {
			cpTotal++
			if isReady(m) {
				cpReady++
			}
		} else {
			wTotal++
			if isReady(m) {
				wReady++
			}
		}
		if v := u.Str(m.Object, "spec", "version"); v != "" {
			vset[v] = true
		}
	}
	versions := make([]string, 0, len(vset))
	for v := range vset {
		versions = append(versions, v)
	}
	sort.Strings(versions)

	s := ClusterSummary{
		Name: c.GetName(), Namespace: c.GetNamespace(), UID: string(c.GetUID()),
		Phase:  firstNonEmpty(u.Str(obj, "status", "phase"), "Pending"),
		Health: health.Of(obj), Message: health.FirstProblem(obj),
		Paused:           u.Bool(obj, "spec", "paused"),
		ClusterClass:     firstNonEmpty(u.Str(topo, "classRef", "name"), u.Str(topo, "class")),
		Version:          u.Str(topo, "version"),
		Versions:         versions,
		InfraKind:        u.Str(obj, "spec", "infrastructureRef", "kind"),
		ControlPlaneKind: u.Str(obj, "spec", "controlPlaneRef", "kind"),
		Labels:           c.GetLabels(),
		Annotations:      c.GetAnnotations(),
		Created:          u.Str(obj, "metadata", "creationTimestamp"),
		Deleting:         c.GetDeletionTimestamp() != nil,
		Conditions:       health.Conditions(obj),
	}
	if s.Version == "" && len(versions) > 0 {
		s.Version = versions[len(versions)-1]
	}
	// The kubelet reports a missing CNI in the node's Ready condition, which the Machine copies.
	for _, m := range machines {
		for _, c := range health.Conditions(m.Object) {
			if c.Status != "True" && noCNI.MatchString(c.Message) {
				s.NoCNI = true
			}
		}
	}
	if s.Health == health.Degraded {
		for _, m := range machines {
			if health.Provisioning(m.Object) {
				s.Health = health.Progressing
				break
			}
		}
	}
	if s.Labels == nil {
		s.Labels = map[string]string{}
	}
	s.CNI = CNIOf(s.Labels, c.GetAnnotations())
	s.CertificatesExpiry, s.CertificatesDaysLeft = certificatesExpiry(machines)
	// A CNI chosen at creation (or with "Install a CNI") takes a few minutes: the kubelet reports no CNI meanwhile.
	if s.NoCNI && s.CNI != nil {
		s.NoCNI, s.CNIInstalling = false, strings.TrimSpace(s.CNI.Name+" "+s.CNI.Version)
	}
	if host := u.Str(obj, "spec", "controlPlaneEndpoint", "host"); host != "" {
		port, _ := u.Int(obj, "spec", "controlPlaneEndpoint", "port")
		s.Endpoint = fmt.Sprintf("%s:%d", host, port)
	}
	// Replicas: v1beta2 status when available, otherwise the topology, otherwise a count of machines.
	pick := func(statusPath []string, fallback int64) int64 {
		if v, ok := u.Int(obj, statusPath...); ok {
			return v
		}
		return fallback
	}
	cpDesired := cpTotal
	if v, ok := u.Int(topo, "controlPlane", "replicas"); ok {
		cpDesired = v
	}
	wDesired := wTotal
	if topo != nil {
		var sum int64
		for _, key := range []string{"machineDeployments", "machinePools"} {
			for _, w := range u.Slice(topo, "workers", key) {
				if wm, ok := w.(map[string]any); ok {
					r, _ := u.Int(wm, "replicas")
					sum += r
				}
			}
		}
		wDesired = sum
	}
	s.ControlPlane = Replicas{Desired: pick([]string{"status", "controlPlane", "desiredReplicas"}, cpDesired), Ready: pick([]string{"status", "controlPlane", "readyReplicas"}, cpReady)}
	s.Workers = Replicas{Desired: pick([]string{"status", "workers", "desiredReplicas"}, wDesired), Ready: pick([]string{"status", "workers", "readyReplicas"}, wReady)}
	if s.Conditions == nil {
		s.Conditions = []health.Condition{}
	}
	return s
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
