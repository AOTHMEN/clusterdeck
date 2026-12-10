package core

import (
	"context"
	"embed"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"capi-dashboard/internal/u"
)

// The catalog of ClusterClasses ClusterDeck can install on a management cluster: a fresh `clusterctl init` gives the
// providers, but no ClusterClass, so the "Create a cluster" form has nothing to offer. The catalog has:
//   - built-in entries (embedded, tested): Docker quick-start, AWS;
//   - the ClusterClasses each installed infrastructure provider publishes with its release (clusterctl provider
//     contract: clusterclass-<name>.yaml, or cluster-template-<flavor>-clusterclass.yaml), read from GitHub for the
//     installed version, their ${VARIABLES} filled in at installation like `clusterctl generate yaml` does.

//go:embed classtemplates/*.yaml
var classTemplateFiles embed.FS

const infraGroup = "infrastructure.cluster.x-k8s.io"

// ClassTemplate is an entry of the catalog, as shown to the user for one management cluster.
type ClassTemplate struct {
	ID          string `json:"id"`
	Name        string `json:"name"`        // name of the ClusterClass it creates (release files: guessed from the file name)
	Title       string `json:"title"`       // e.g. "Docker (development)"
	Description string `json:"description"` // what the clusters are, and what they are for
	Provider    string `json:"provider"`    // clusterctl name of the infrastructure provider: docker, aws
	// Source: "builtin" (embedded in ClusterDeck) or "release" (published by the provider, read from GitHub).
	Source  string `json:"source"`
	Version string `json:"version,omitempty"` // release: version of the provider
	File    string `json:"file,omitempty"`    // release: name of the file
	URL     string `json:"url,omitempty"`     // release: download URL
	// Available: it can be installed now. Otherwise Reason says what is missing and Fix how to get it.
	Available bool     `json:"available"`
	Reason    string   `json:"reason,omitempty"`
	Fix       []string `json:"fix,omitempty"`
	// Installed: the namespaces where a ClusterClass of this name already exists.
	Installed []string `json:"installed"`
	// Before: what to prepare outside Kubernetes before the first cluster (accounts, keys…).
	Before []string `json:"before,omitempty"`
	Docs   string   `json:"docs,omitempty"`
	Tested bool     `json:"tested"` // tested end to end with ClusterDeck on a real infrastructure
	files  []string
}

// TopologyCheck: whether Cluster API creates clusters from a ClusterClass (feature gate ClusterTopology, on by
// default since Cluster API v1.15, to be enabled before).
type TopologyCheck struct {
	Enabled     bool     `json:"enabled"`
	CAPIVersion string   `json:"capiVersion,omitempty"`
	Message     string   `json:"message,omitempty"`
	Fix         []string `json:"fix,omitempty"`
}

// ClassCatalog is what the console shows when a management cluster needs a ClusterClass.
type ClassCatalog struct {
	// InfraProviders: the infrastructure providers installed (clusterctl names), to explain what is possible.
	InfraProviders []string        `json:"infraProviders"`
	HelmAddons     bool            `json:"helmAddons"` // the Add-on Provider for Helm (CNI, AWS cloud controller manager)
	Topology       TopologyCheck   `json:"topology"`
	Templates      []ClassTemplate `json:"templates"`
	// Errors: providers whose published ClusterClasses could not be read (GitHub unreachable, rate limit…).
	Errors []string `json:"errors"`
	// OtherProviders: known infrastructure providers not installed, and how to install them.
	OtherProviders []OtherProvider `json:"otherProviders"`
}

// OtherProvider is an infrastructure provider the management cluster does not have yet.
type OtherProvider struct {
	Name  string `json:"name"` // clusterctl name
	Title string `json:"title"`
	Init  string `json:"init"` // clusterctl init command
	Repo  string `json:"repo"` // GitHub repository (documentation, releases)
}

// otherProviders lists the known infrastructure providers that are not installed, but the ones with their own card
// (AWS) and the ones for tests only (Docker, in-memory).
func otherProviders(installed map[string]bool) []OtherProvider {
	out := []OtherProvider{}
	for k, repo := range ProviderRepos {
		name, ok := strings.CutPrefix(k, "InfrastructureProvider/")
		if !ok || installed[name] || name == "docker" || name == "in-memory" || name == "aws" || name == "k0smotron" {
			continue
		}
		out = append(out, OtherProvider{Name: name, Title: providerTitle(name), Init: "clusterctl init --infrastructure " + name, Repo: repo})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Title) < strings.ToLower(out[j].Title) })
	return out
}

func builtinTemplates() []ClassTemplate {
	return []ClassTemplate{
		{
			ID: "docker-quick-start", Name: "quick-start", Title: "Docker (development)", Provider: "docker", Source: "builtin",
			Description: "Clusters whose nodes are Docker containers on the host of the management cluster (Cluster API Provider Docker). " +
				"Ideal to discover ClusterDeck and Cluster API on a laptop or a kind cluster; not for production.",
			Docs:   "https://cluster-api.sigs.k8s.io/user/quick-start",
			Tested: true,
			files:  []string{"docker-quick-start.yaml"},
		},
		{
			ID: "aws-quick-start", Name: "aws-quick-start", Title: "AWS EC2", Provider: "aws", Source: "builtin",
			Description: "Clusters on AWS EC2 (Cluster API Provider AWS), kubeadm control plane, a new or an existing VPC, " +
				"with the AWS cloud controller manager installed in each cluster.",
			Before: []string{
				"IAM roles and instance profiles, once per AWS account: clusterawsadm bootstrap iam create-cloudformation-stack",
				"An EC2 key pair in each region used (variable sshKeyName, default \"default\")",
				"CAPA installed with the credentials of the account: clusterctl init --infrastructure aws",
			},
			Docs:  "https://github.com/AOTHMEN/clusterdeck#clusters-on-aws-clusterclass-aws-quick-start",
			files: []string{"aws-quick-start.yaml", "aws-ccm.yaml"},
		},
	}
}

var providerTitles = map[string]string{"docker": "Docker", "aws": "AWS", "azure": "Azure", "gcp": "Google Cloud", "vsphere": "vSphere",
	"openstack": "OpenStack", "in-memory": "In-memory", "metal3": "Metal3", "nutanix": "Nutanix", "proxmox": "Proxmox", "hetzner": "Hetzner",
	"kubevirt": "KubeVirt", "oci": "Oracle Cloud", "ibmcloud": "IBM Cloud", "digitalocean": "DigitalOcean", "byoh": "Bring your own host"}

func providerTitle(p string) string {
	if t := providerTitles[p]; t != "" {
		return t
	}
	return p
}

// Files of a release that hold ClusterClasses (clusterctl provider contract, and the naming of the main providers).
var (
	classFile        = regexp.MustCompile(`^clusterclass-([a-z0-9-]+)\.yaml$`)
	clusterClassTmpl = regexp.MustCompile(`^cluster-template-([a-z0-9-]*?)-?clusterclass(-[a-z0-9-]+)?\.yaml$`)
)

// releaseClassName guesses the name of the ClusterClass of a release file (shown before it is downloaded).
func releaseClassName(file string) (string, bool) {
	if m := classFile.FindStringSubmatch(file); m != nil {
		return m[1], true
	}
	if m := clusterClassTmpl.FindStringSubmatch(file); m != nil {
		name := strings.Trim(m[1]+m[2], "-")
		if name == "" {
			name = "default"
		}
		return name, true
	}
	return "", false
}

// releaseTemplates lists the ClusterClasses a provider publishes with its installed version. The core repository
// holds the Docker and in-memory providers: their files are told apart by name.
func releaseTemplates(ctx context.Context, rel *Releases, p Provider) ([]ClassTemplate, error) {
	repo := ProviderRepos["InfrastructureProvider/"+p.Provider]
	if repo == "" || p.Version == "" {
		return nil, nil
	}
	assets, err := rel.Assets(ctx, repo, p.Version)
	if err != nil {
		return nil, err
	}
	var out []ClassTemplate
	for _, a := range assets {
		name, ok := releaseClassName(a.Name)
		if !ok {
			continue
		}
		if repo == "kubernetes-sigs/cluster-api" && (p.Provider == "in-memory") != strings.Contains(a.Name, "in-memory") {
			continue
		}
		out = append(out, ClassTemplate{
			ID: "release:" + p.Provider + ":" + a.Name, Name: name, Source: "release", Provider: p.Provider,
			Title:       fmt.Sprintf("%s · %s", providerTitle(p.Provider), name),
			Description: fmt.Sprintf("Published by the %s provider with its release %s (%s). Its variables are filled in when you install it.", providerTitle(p.Provider), p.Version, a.Name),
			Version:     p.Version, File: a.Name, URL: a.URL, Docs: "https://github.com/" + repo + "/releases/tag/" + p.Version,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].File < out[j].File })
	return out, nil
}

// Prefixes of the infrastructure kinds of the main providers (unknown providers: any kind matches).
var infraKindPrefixes = map[string][]string{"docker": {"Dev", "Docker"}, "aws": {"AWS"}, "azure": {"Azure"}, "gcp": {"GCP"},
	"vsphere": {"VSphere"}, "openstack": {"OpenStack"}, "in-memory": {"InMemory", "Dev"}, "metal3": {"Metal3"}, "nutanix": {"Nutanix"},
	"proxmox": {"Proxmox"}, "hetzner": {"Hetzner"}, "kubevirt": {"KubeVirt"}, "oci": {"OCI"}, "ibmcloud": {"IBM"}, "digitalocean": {"DO"}}

func infraOfProvider(kind, provider string) bool {
	prefixes, ok := infraKindPrefixes[provider]
	if !ok {
		return true
	}
	for _, p := range prefixes {
		if strings.HasPrefix(kind, p) {
			return true
		}
	}
	return false
}

// featureGate reads a gate from the arguments of a controller ("--feature-gates=A=true,B=false"): set, value.
func featureGate(args []string, gate string) (bool, bool) {
	for _, a := range args {
		v, ok := strings.CutPrefix(a, "--feature-gates=")
		if !ok {
			continue
		}
		for _, kv := range strings.Split(v, ",") {
			if k, val, ok := strings.Cut(strings.TrimSpace(kv), "="); ok && k == gate {
				return true, strings.EqualFold(val, "true")
			}
		}
	}
	return false, false
}

// Topology checks the feature gate ClusterTopology of the core provider. Unknown (no core provider, controller not
// readable): reported as enabled, the creation then says what is wrong.
func (s *Service) Topology(ctx context.Context) TopologyCheck {
	provs, err := s.Providers()
	if err != nil {
		return TopologyCheck{Enabled: true}
	}
	for _, p := range provs {
		if p.Type != "CoreProvider" || p.Provider != "cluster-api" {
			continue
		}
		out := TopologyCheck{Enabled: true, CAPIVersion: p.Version}
		args, err := s.C.ControllerArgs(ctx, p.Namespace, "capi-controller-manager")
		if err != nil {
			return out
		}
		set, on := featureGate(args, "ClusterTopology")
		defaultOn := !versionBelow(p.Version, 1, 15)
		if (set && on) || (!set && defaultOn) {
			return out
		}
		out.Enabled = false
		out.Message = fmt.Sprintf("Cluster API %s on this management cluster runs without the feature gate ClusterTopology: it cannot create clusters from a ClusterClass. "+
			"Enable it on capi-controller-manager (it is on by default since Cluster API v1.15).", p.Version)
		out.Fix = []string{
			fmt.Sprintf("kubectl -n %s edit deployment capi-controller-manager   # in --feature-gates, set ClusterTopology=true", p.Namespace),
			fmt.Sprintf("kubectl -n %s rollout status deployment capi-controller-manager", p.Namespace),
		}
		return out
	}
	return TopologyCheck{Enabled: true}
}

// versionBelow: v (vX.Y.Z) is older than major.minor. Unreadable versions are not below.
func versionBelow(v string, major, minor int) bool {
	m := stableVersion.FindStringSubmatch(v)
	if m == nil {
		return false
	}
	var x, y int
	fmt.Sscan(m[1], &x)
	fmt.Sscan(m[2], &y)
	return x < major || (x == major && y < minor)
}

// ClassCatalog returns the catalog for this management cluster: which entries can be installed, and why not.
// rel: GitHub releases, for the ClusterClasses published by the providers (nil: built-in entries only).
func (s *Service) ClassCatalog(ctx context.Context, rel *Releases) (*ClassCatalog, error) {
	provs, err := s.Providers()
	if err != nil {
		return nil, err
	}
	out := &ClassCatalog{InfraProviders: []string{}, HelmAddons: s.HelmAddonsAvailable(), Templates: []ClassTemplate{}, Errors: []string{},
		Topology: s.Topology(ctx)}
	infra := map[string]bool{}
	var infraProvs []Provider
	for _, p := range provs {
		if p.Type == "InfrastructureProvider" {
			infra[p.Provider] = true
			infraProvs = append(infraProvs, p)
			out.InfraProviders = append(out.InfraProviders, p.Provider)
		}
	}
	classes, _ := s.C.List(CAPIGroup, "ClusterClass")
	// installedIn: namespaces holding a ClusterClass of this name for this provider (the Docker and the AWS
	// quick-start share their name).
	installedIn := func(name, provider string) []string {
		ns := []string{}
		for _, c := range classes {
			infra := firstNonEmpty(u.Str(c.Object, "spec", "infrastructure", "templateRef", "kind"), u.Str(c.Object, "spec", "infrastructure", "ref", "kind"))
			if c.GetName() == name && (infra == "" || infraOfProvider(infra, provider)) {
				ns = append(ns, c.GetNamespace())
			}
		}
		return ns
	}
	builtin := map[string]bool{} // provider/name of the built-in entries: the same file published by the provider is not listed twice
	for _, t := range builtinTemplates() {
		builtin[t.Provider+"/"+t.Name] = true
		t.Installed = installedIn(t.Name, t.Provider)
		t.Available = true
		switch {
		case !infra[t.Provider]:
			t.Available = false
			t.Reason = fmt.Sprintf("The %s infrastructure provider is not installed on this management cluster.", t.Title)
			t.Fix = []string{fmt.Sprintf("clusterctl init --infrastructure %s", t.Provider)}
			if t.Provider == "aws" {
				t.Fix = []string{
					"export AWS_REGION=eu-west-3 AWS_ACCESS_KEY_ID=… AWS_SECRET_ACCESS_KEY=…",
					"clusterawsadm bootstrap iam create-cloudformation-stack",
					"export AWS_B64ENCODED_CREDENTIALS=$(clusterawsadm bootstrap credentials encode-as-profile)",
					"clusterctl init --infrastructure aws --addon helm",
				}
			}
		case t.Provider == "docker" && s.C.Serves(infraGroup, "DockerClusterTemplate") && !s.C.Serves(infraGroup, "DevClusterTemplate"):
			t.Available = false
			t.Reason = "This version of the Docker provider is too old for this ClusterClass (it needs Cluster API v1.11 or newer)."
			t.Fix = []string{"clusterctl upgrade plan", "clusterctl upgrade apply --contract v1beta2"}
		case t.Provider == "aws" && !out.HelmAddons:
			t.Available = false
			t.Reason = "The AWS ClusterClass installs the AWS cloud controller manager with the Cluster API Add-on Provider for Helm, which is not installed."
			t.Fix = []string{"clusterctl init --addon helm"}
		}
		out.Templates = append(out.Templates, t)
	}
	if rel != nil {
		for _, p := range infraProvs {
			list, err := releaseTemplates(ctx, rel, p)
			if err != nil {
				out.Errors = append(out.Errors, fmt.Sprintf("ClusterClasses published by %s %s: %v", providerTitle(p.Provider), p.Version, err))
				continue
			}
			for _, t := range list {
				if builtin[t.Provider+"/"+t.Name] {
					continue
				}
				t.Installed = installedIn(t.Name, t.Provider)
				t.Available = true
				out.Templates = append(out.Templates, t)
			}
		}
	}
	out.OtherProviders = otherProviders(infra)
	if !out.Topology.Enabled {
		for i := range out.Templates {
			if out.Templates[i].Available {
				out.Templates[i].Available = false
				out.Templates[i].Reason = out.Topology.Message
				out.Templates[i].Fix = out.Topology.Fix
			}
		}
	}
	return out, nil
}

// ---------------- variables of the published files (clusterctl's envsubst) ----------------

// ${NAME}, ${NAME:=default}, ${NAME=default}, ${NAME:-default}, ${NAME-default}.
var envVar = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?:(:?[-=])([^}]*))?\}`)

// TemplateVariable is a ${VARIABLE} of a published file.
type TemplateVariable struct {
	Name     string `json:"name"`
	Default  string `json:"default,omitempty"`
	Required bool   `json:"required"` // no default anywhere in the file
}

// templateVariables lists the variables of a file, in order of appearance. NAMESPACE is filled in by the console.
func templateVariables(text string) []TemplateVariable {
	byName := map[string]*TemplateVariable{}
	var order []string
	for _, m := range envVar.FindAllStringSubmatch(text, -1) {
		v, ok := byName[m[1]]
		if !ok {
			v = &TemplateVariable{Name: m[1], Required: true}
			byName[m[1]] = v
			order = append(order, m[1])
		}
		if m[2] != "" {
			v.Required = false
			if v.Default == "" {
				v.Default = m[3]
			}
		}
	}
	out := []TemplateVariable{}
	for _, n := range order {
		if n != "NAMESPACE" {
			out = append(out, *byName[n])
		}
	}
	return out
}

// substitute replaces the variables (values first, then the default given anywhere in the file, like clusterctl);
// the missing ones (no value, no default) are returned.
func substitute(text string, values map[string]string) (string, []string) {
	defaults := map[string]string{}
	for _, m := range envVar.FindAllStringSubmatch(text, -1) {
		if _, seen := defaults[m[1]]; !seen && m[2] != "" {
			defaults[m[1]] = m[3]
		}
	}
	missing := map[string]bool{}
	out := envVar.ReplaceAllStringFunc(text, func(s string) string {
		m := envVar.FindStringSubmatch(s)
		if v, ok := values[m[1]]; ok && v != "" {
			return v
		}
		if m[2] != "" {
			return m[3]
		}
		if d, ok := defaults[m[1]]; ok {
			return d
		}
		if _, ok := values[m[1]]; ok { // given, empty
			return ""
		}
		missing[m[1]] = true
		return s
	})
	var list []string
	for k := range missing {
		list = append(list, k)
	}
	sort.Strings(list)
	return out, list
}

// TemplateObject is an object a catalog entry creates.
type TemplateObject struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Managed: a Cluster API type the console may create (its RBAC covers *.cluster.x-k8s.io); Served: the API server
	// knows the type (its provider is installed).
	Managed bool `json:"managed"`
	Served  bool `json:"served"`
}

// TemplatePreview: what installing an entry needs (variables) and does (objects).
type TemplatePreview struct {
	Template  ClassTemplate      `json:"template"`
	Variables []TemplateVariable `json:"variables"`
	Objects   []TemplateObject   `json:"objects"`
	// Problem: why it cannot be installed from the console, and Command: how to apply it with kubectl instead.
	Problem string `json:"problem,omitempty"`
	Command string `json:"command,omitempty"`
}

func (s *Service) findTemplate(ctx context.Context, rel *Releases, id string) (*ClassCatalog, *ClassTemplate, error) {
	cat, err := s.ClassCatalog(ctx, rel)
	if err != nil {
		return nil, nil, err
	}
	for i := range cat.Templates {
		if cat.Templates[i].ID == id {
			return cat, &cat.Templates[i], nil
		}
	}
	return nil, nil, &HTTPError{Code: 404, Msg: fmt.Sprintf("No ClusterClass %q in the catalog of this management cluster", id)}
}

// classDocs keeps, from a file published by a provider, the ClusterClass and the templates it references: the
// other objects of a cluster template (the Cluster, its CNI ConfigMap and ClusterResourceSet, identities…) belong
// to one cluster, not to the class, and their variables are not asked for.
func classDocs(text string) (string, error) {
	raw := docSep.Split(text, -1)
	type doc struct {
		raw  string
		obj  *unstructured.Unstructured
		keep bool
	}
	var docs []*doc
	ph := map[string]string{}
	for _, v := range templateVariables(text) {
		ph[v.Name] = "x"
	}
	ph["NAMESPACE"] = "x"
	refs := map[string]bool{} // kind/name referenced by the ClusterClasses
	for _, r := range raw {
		if strings.TrimSpace(r) == "" {
			continue
		}
		sub, _ := substitute(r, ph)
		objs, err := ParseYAML(sub)
		if err != nil {
			if strings.Contains(err.Error(), "Empty YAML") {
				continue
			}
			return "", err
		}
		d := &doc{raw: r, obj: objs[0]}
		if d.obj.GetKind() == "ClusterClass" && d.obj.GroupVersionKind().Group == CAPIGroup {
			d.keep = true
			collectRefs(d.obj.Object, refs)
		}
		docs = append(docs, d)
	}
	var kept []string
	for _, d := range docs {
		if d.keep || refs[d.obj.GetKind()+"/"+d.obj.GetName()] {
			kept = append(kept, d.raw)
		}
	}
	return strings.Join(kept, "\n---\n"), nil
}

// collectRefs gathers the kind/name of every object reference ({kind, name, …}) under v.
func collectRefs(v any, refs map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		if k, ok := x["kind"].(string); ok {
			if n, ok := x["name"].(string); ok {
				refs[k+"/"+n] = true
			}
		}
		for _, c := range x {
			collectRefs(c, refs)
		}
	case []any:
		for _, c := range x {
			collectRefs(c, refs)
		}
	}
}

// templateText returns the raw manifests of an entry (embedded files, or the ClusterClass part of the release file).
func templateText(ctx context.Context, rel *Releases, t ClassTemplate) (string, error) {
	if t.Source == "release" {
		if rel == nil {
			return "", fmt.Errorf("releases not available")
		}
		b, err := rel.Download(ctx, t.URL)
		if err != nil {
			return "", fmt.Errorf("download of %s: %w", t.File, err)
		}
		return classDocs(string(b))
	}
	var docs []string
	for _, f := range t.files {
		b, err := classTemplateFiles.ReadFile("classtemplates/" + f)
		if err != nil {
			return "", err
		}
		docs = append(docs, string(b))
	}
	return strings.Join(docs, "\n---\n"), nil
}

// renderTemplate substitutes the variables and parses the objects: the Cluster of a cluster template is left out,
// every namespaced object goes to ns. The variables without value nor default are returned, nothing else.
func renderTemplate(text, ns string, values map[string]string) ([]*unstructured.Unstructured, []string, error) {
	vals := map[string]string{"NAMESPACE": ns}
	for k, v := range values {
		vals[k] = v
	}
	if _, missing := substitute(text, vals); len(missing) > 0 {
		return nil, missing, nil
	}
	objs, err := parseTemplate(text, ns, vals)
	return objs, nil, err
}

// parseTemplate substitutes what it can (a variable without value nor default stays ${NAME}) and parses.
func parseTemplate(text, ns string, values map[string]string) ([]*unstructured.Unstructured, error) {
	vals := map[string]string{"NAMESPACE": ns}
	for k, v := range values {
		vals[k] = v
	}
	text, _ = substitute(text, vals)
	objs, err := ParseYAML(text)
	if err != nil {
		return nil, err
	}
	var out []*unstructured.Unstructured
	for _, o := range objs {
		if o.GetKind() == "Cluster" && o.GroupVersionKind().Group == CAPIGroup {
			continue
		}
		if o.GetKind() != "Namespace" {
			o.SetNamespace(ns)
		}
		out = append(out, o)
	}
	return out, nil
}

// PreviewClassTemplate returns the variables and the objects of an entry, before its installation.
func (s *Service) PreviewClassTemplate(ctx context.Context, rel *Releases, id, ns string) (*TemplatePreview, error) {
	ns = strings.TrimSpace(firstNonEmpty(ns, "default"))
	_, t, err := s.findTemplate(ctx, rel, id)
	if err != nil {
		return nil, err
	}
	text, err := templateText(ctx, rel, *t)
	if err != nil {
		return nil, err
	}
	p := &TemplatePreview{Template: *t, Variables: templateVariables(text), Objects: []TemplateObject{}}
	// Objects, with the defaults of the file (a variable without default shows as ${NAME}).
	objs, err := parseTemplate(text, ns, map[string]string{})
	if err != nil {
		return nil, err
	}
	hasClass := false
	var unmanaged, unserved []string
	for _, o := range objs {
		g := o.GroupVersionKind().Group
		obj := TemplateObject{Kind: o.GetKind(), Name: o.GetName(), Managed: strings.HasSuffix(g, "cluster.x-k8s.io"), Served: s.C.Serves(g, o.GetKind())}
		hasClass = hasClass || (o.GetKind() == "ClusterClass" && g == CAPIGroup)
		if !obj.Managed {
			unmanaged = append(unmanaged, obj.Kind+"/"+obj.Name)
		} else if !obj.Served {
			unserved = append(unserved, obj.Kind)
		}
		p.Objects = append(p.Objects, obj)
	}
	conflicts := s.conflicts(objs)
	switch {
	case len(conflicts) > 0:
		p.Problem = fmt.Sprintf("Namespace %s already holds %s, used by another ClusterClass: installing would overwrite them. Choose another namespace.", ns, strings.Join(conflicts, ", "))
	case !hasClass:
		p.Problem = "This file holds no ClusterClass."
	case len(unserved) > 0:
		p.Problem = fmt.Sprintf("This management cluster does not know %s: a provider this ClusterClass needs is not installed.", strings.Join(dedup(unserved), ", "))
	case len(unmanaged) > 0:
		p.Problem = fmt.Sprintf("It also creates %s, outside Cluster API: the console may not create them. Apply it with clusterctl and kubectl (an administrator's kubeconfig).", strings.Join(unmanaged, ", "))
	}
	if t.Source == "release" {
		p.Command = fmt.Sprintf("NAMESPACE=%s clusterctl generate yaml --from %s > clusterclass.yaml   # set its variables first (export NAME=value)\nkubectl apply -f clusterclass.yaml   # without the Cluster it may hold", ns, t.URL)
	}
	return p, nil
}

func dedup(list []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range list {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// conflicts returns the objects of an entry that already exist in its namespace and belong to another
// ClusterClass: a ClusterClass of the same name, or its templates, for another infrastructure. Installing would
// overwrite them (server-side apply), and break the clusters of the other ClusterClass. Re-installing the same
// entry (same ClusterClass, same infrastructure) is allowed: it updates it.
func (s *Service) conflicts(objs []*unstructured.Unstructured) []string {
	infraOf := func(cc *unstructured.Unstructured) string {
		return firstNonEmpty(u.Str(cc.Object, "spec", "infrastructure", "templateRef", "kind"), u.Str(cc.Object, "spec", "infrastructure", "ref", "kind"))
	}
	var class *unstructured.Unstructured
	for _, o := range objs {
		if o.GetKind() == "ClusterClass" {
			class = o
		}
	}
	if class != nil {
		if cur, err := s.C.Get(CAPIGroup, "ClusterClass", class.GetNamespace(), class.GetName()); err == nil {
			if infraOf(cur) == infraOf(class) {
				return nil // the same ClusterClass: an update
			}
			return []string{fmt.Sprintf("ClusterClass/%s (for %s)", class.GetName(), strings.TrimSuffix(infraOf(cur), "Template"))}
		}
	}
	var out []string
	for _, o := range objs {
		if o.GetKind() == "ClusterClass" || !strings.HasSuffix(o.GroupVersionKind().Group, "cluster.x-k8s.io") {
			continue
		}
		if _, err := s.C.Get(o.GroupVersionKind().Group, o.GetKind(), o.GetNamespace(), o.GetName()); err == nil {
			out = append(out, o.GetKind()+"/"+o.GetName())
		}
	}
	return out
}

// InstallResult: the message, and the ClusterClass created (for the creation form).
type InstallResult struct {
	Message      string `json:"message"`
	ClusterClass string `json:"clusterClass"`
	Namespace    string `json:"namespace"`
}

// InstallClassTemplate installs a catalog entry in namespace ns (created if needed), with a server-side apply.
// values: the variables of a published file.
func (s *Service) InstallClassTemplate(ctx context.Context, rel *Releases, id, ns string, values map[string]string, dryRun bool) (*InstallResult, error) {
	ns = strings.TrimSpace(ns)
	if ns == "" {
		ns = "default"
	}
	if !clusterName.MatchString(ns) {
		return nil, BadRequest("Invalid namespace %q (lowercase letters, digits, dashes)", ns)
	}
	_, t, err := s.findTemplate(ctx, rel, id)
	if err != nil {
		return nil, err
	}
	if !t.Available {
		return nil, &HTTPError{Code: 409, Msg: t.Reason + " " + strings.Join(t.Fix, "; ")}
	}
	if t.Source == "release" {
		p, err := s.PreviewClassTemplate(ctx, rel, id, ns)
		if err != nil {
			return nil, err
		}
		if p.Problem != "" {
			return nil, &HTTPError{Code: 409, Msg: p.Problem}
		}
	}
	text, err := templateText(ctx, rel, *t)
	if err != nil {
		return nil, err
	}
	objs, missing, err := renderTemplate(text, ns, values)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return nil, BadRequest("Values required: %s", strings.Join(missing, ", "))
	}
	if c := s.conflicts(objs); len(c) > 0 {
		return nil, &HTTPError{Code: 409, Msg: fmt.Sprintf("Namespace %s already holds %s, used by another ClusterClass: installing would overwrite them. Choose another namespace.", ns, strings.Join(c, ", "))}
	}
	var docs []string
	for _, o := range objs {
		y, err := yaml.Marshal(o.Object)
		if err != nil {
			return nil, err
		}
		docs = append(docs, string(y))
	}
	res, err := s.Apply(ctx, strings.Join(docs, "---\n"), dryRun)
	if err != nil {
		return nil, err
	}
	name := t.Name
	for _, o := range objs {
		if o.GetKind() == "ClusterClass" {
			name = o.GetName()
			break
		}
	}
	out := &InstallResult{Message: res.Message, ClusterClass: name, Namespace: ns}
	if !dryRun {
		out.Message = fmt.Sprintf("ClusterClass %s installed in namespace %s: you can now create a cluster with it.\n%s", name, ns, res.Message)
	}
	return out, nil
}
