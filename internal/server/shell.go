package server

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/core"
	"capi-dashboard/internal/hub"
	"capi-dashboard/internal/shell"
	"capi-dashboard/internal/troubleshoot"
)

// shellRoutes: kubectl commands typed in the UI, run by the hub against a management cluster (with the hub's own
// credentials, so within its RBAC there) or a workload cluster (with its kubeconfig). What a user may run follows
// their role on the environment; every command is audited, refused ones included.
func (s *Server) shellRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /api/m/{m}/shell", s.json(s.runShell))
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/shell", s.json(s.runShell))
	m.HandleFunc("POST /api/m/{m}/shell/complete", s.json(s.completeShell))
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/shell/complete", s.json(s.completeShell))
}

var (
	completeResource = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,252}$`)
	completeNS       = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// completeShell feeds the Tab completion of the shell: the resource types of the cluster ("resources"), or the
// names of one type ("names", in a namespace or all of them). It runs a read command through the same checks as
// the shell (Secrets stay admin-only) and is not audited: it only lists what "kubectl get" shows the user anyway.
func (s *Server) completeShell(r *http.Request) (any, error) {
	id := identityOf(r)
	sp, err := s.spoke(r, RoleViewer)
	if err != nil {
		return nil, err
	}
	var b struct {
		Kind      string `json:"kind"`
		Resource  string `json:"resource"`
		Namespace string `json:"namespace"`
	}
	if err := decode(r, &b); err != nil {
		return nil, err
	}
	ns, name := r.PathValue("ns"), r.PathValue("name")
	var args []string
	switch b.Kind {
	case "resources":
		args = []string{"api-resources", "-o", "name", "--verbs=list"}
	case "names":
		if !completeResource.MatchString(b.Resource) || (b.Namespace != "" && !completeNS.MatchString(b.Namespace)) {
			return nil, &core.HTTPError{Code: http.StatusBadRequest, Msg: "invalid resource or namespace"}
		}
		args = []string{"get", b.Resource, "-o", "name"}
		if b.Namespace != "" {
			args = append(args, "-n", b.Namespace)
		}
	default:
		return nil, &core.HTTPError{Code: http.StatusBadRequest, Msg: "kind is resources or names"}
	}
	p, err := shell.Check(args, shell.Policy{Level: s.shellLevel(id, sp.Spec.Env)})
	if err != nil {
		return map[string]any{"items": []string{}}, nil // not allowed: no completion
	}
	var out string
	if s.opts.Demo {
		out = s.demoComplete(r.Context(), sp, ns, name, b.Kind, b.Resource, b.Namespace)
	} else {
		var kc []byte
		if name != "" {
			kc, err = sp.Client.Kubeconfig(r.Context(), ns, name)
		} else {
			kc, err = sp.Client.ManagementKubeconfig(r.Context())
		}
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		res, err := shell.Run(ctx, kc, p.Args)
		if err != nil {
			return nil, err
		}
		out = res.Stdout
	}
	items := []string{}
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l == "" {
			continue
		}
		if i := strings.IndexByte(l, '/'); i >= 0 && b.Kind == "names" {
			l = l[i+1:] // "pod/x" -> "x"
		}
		items = append(items, l)
		if len(items) == 2000 {
			break
		}
	}
	return map[string]any{"items": items}, nil
}

// demoComplete: the completion lists in demo mode, from the simulated clusters.
func (s *Server) demoComplete(ctx context.Context, sp *hub.Spoke, ns, name, kind, resource, namespace string) string {
	if kind == "resources" {
		list := "pods\nnodes\nnamespaces\nservices\nconfigmaps\nevents\ndeployments.apps\nstatefulsets.apps\ndaemonsets.apps\nreplicasets.apps\njobs.batch\ncronjobs.batch\ningresses.networking.k8s.io\npersistentvolumeclaims\npersistentvolumes\nserviceaccounts\nstorageclasses.storage.k8s.io\n"
		if name == "" {
			list += "clusters.cluster.x-k8s.io\nmachines.cluster.x-k8s.io\nmachinedeployments.cluster.x-k8s.io\nmachinesets.cluster.x-k8s.io\nmachinehealthchecks.cluster.x-k8s.io\nkubeadmcontrolplanes.controlplane.cluster.x-k8s.io\nclusterclasses.cluster.x-k8s.io\n"
		}
		return list
	}
	args := []string{"get", resource}
	if namespace != "" {
		args = append(args, "-n", namespace)
	} else {
		args = append(args, "-A")
	}
	p, err := shell.Check(args, shell.Policy{Level: shell.Read})
	if err != nil {
		return ""
	}
	res := s.demoShell(ctx, sp, ns, name, p)
	var out strings.Builder
	lines := strings.Split(res.Stdout, "\n")
	col := 0
	if strings.HasPrefix(lines[0], "NAMESPACE") {
		col = 1
	}
	for _, l := range lines[1:] {
		if f := strings.Fields(l); len(f) > col {
			out.WriteString(f[col] + "\n")
		}
	}
	return out.String()
}

func (s *Server) shellLevel(id *Identity, env string) shell.Level {
	switch {
	case s.opts.ReadOnly:
		return shell.Read
	case id.Can(env, RoleAdmin):
		return shell.Admin
	case id.Can(env, RoleOperator):
		return shell.Operate
	}
	return shell.Read
}

func (s *Server) runShell(r *http.Request) (any, error) {
	id := identityOf(r)
	sp, err := s.spoke(r, RoleViewer)
	if err != nil {
		return nil, err
	}
	var b struct {
		Command string `json:"command"`
	}
	if err := decode(r, &b); err != nil {
		return nil, err
	}
	env := sp.Spec.Env
	ns, name := r.PathValue("ns"), r.PathValue("name")
	pol := shell.Policy{Level: s.shellLevel(id, env)}
	if name != "" {
		pol.LogsNamespaces = []string{"kube-system"} // as in the Logs panel: the applications' logs need operator
	}
	entry := audit.Entry{Action: "kubectl", Role: id.On(env) + " on " + envLabel(env), Env: env, Management: sp.Spec.Name,
		Namespace: ns, Cluster: name, Details: strings.TrimSpace(b.Command)}
	if len(entry.Details) > 500 {
		entry.Details = entry.Details[:500] + "…"
	}
	if name == "" {
		entry.Details += " (management cluster)"
	}
	fail := func(err error) (any, error) {
		entry.Result, entry.Message = audit.Error, err.Error()
		if _, ok := err.(*shell.Denied); ok {
			entry.Result = audit.Denied
			err = &core.HTTPError{Code: http.StatusForbidden, Msg: err.Error()}
		}
		s.record(r, id, entry)
		return nil, err
	}
	args, err := shell.Split(b.Command)
	if err != nil {
		return fail(err)
	}
	p, err := shell.Check(args, pol)
	if err != nil {
		return fail(err)
	}
	var res *shell.Result
	if s.opts.Demo {
		res = s.demoShell(r.Context(), sp, ns, name, p)
	} else {
		var kc []byte
		if name != "" {
			kc, err = sp.Client.Kubeconfig(r.Context(), ns, name)
		} else {
			kc, err = sp.Client.ManagementKubeconfig(r.Context())
		}
		if err != nil {
			return fail(fmt.Errorf("credentials for the cluster: %w", err))
		}
		if res, err = shell.Run(r.Context(), kc, p.Args); err != nil {
			return fail(err)
		}
	}
	if res.ExitCode != 0 {
		entry.Result, entry.Message = audit.Error, firstLine(res.Stderr)
	}
	s.record(r, id, entry)
	return map[string]any{"result": res, "level": pol.Level.String(), "hints": troubleshoot.Explain(res.Stdout, res.Stderr, shellHint(p))}, nil
}

// shellHint: the resource and the object a command is about ("describe pod x -n shop" → pod, x, shop), so that the
// problems found in its output name it.
func shellHint(p *shell.Parsed) troubleshoot.Hint {
	h := troubleshoot.Hint{Namespace: p.Namespace}
	var words []string
	for i := 0; i < len(p.Args); i++ {
		a := p.Args[i]
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "-") {
			if !strings.Contains(a, "=") && (a == "-n" || a == "--namespace" || a == "-o" || a == "--output" || a == "-l" || a == "--selector" || a == "-c" || a == "--container" || a == "--field-selector" || a == "--sort-by" || a == "--tail" || a == "--since") {
				i++
			}
			continue
		}
		words = append(words, a)
	}
	switch {
	case p.Command == "logs" || p.Command == "exec":
		h.Kind = "pod"
		if len(words) > 1 {
			h.Name = words[1]
		}
	case p.Command == "top" && len(words) > 1:
		h.Kind = words[1]
	case len(words) > 1:
		h.Kind = words[1]
		if len(words) > 2 {
			h.Name = words[2]
		}
	}
	return h
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// demoShell answers a few read commands from the simulated clusters: there is no real API server in demo mode.
func (s *Server) demoShell(ctx context.Context, sp *hub.Spoke, ns, name string, p *shell.Parsed) *shell.Result {
	res := &shell.Result{Command: "kubectl " + strings.Join(p.Args, " ")}
	var out strings.Builder
	tw := tabwriter.NewWriter(&out, 0, 0, 3, ' ', 0)
	words := []string{}
	for i := 0; i < len(p.Args); i++ {
		a := p.Args[i]
		if strings.HasPrefix(a, "-") {
			if (a == "-n" || a == "--namespace" || a == "-o" || a == "--output" || a == "-l" || a == "--selector") && i+1 < len(p.Args) {
				i++
			}
			continue
		}
		words = append(words, a)
	}
	what := ""
	if len(words) > 1 {
		what = strings.ToLower(words[1])
	}
	inNs := func(n string) bool { return p.AllNS || n == firstNonEmpty(p.Namespace, "default") }
	var nodes []core.WorkloadNode
	var pods []core.WorkloadPod
	if name != "" {
		if w, err := sp.Client.Workload(ctx, ns, name); err == nil {
			nodes, pods = w.Nodes, w.Pods
		}
		if snap, err := sp.Client.WorkloadSnapshot(ctx, ns, name); err == nil { // the simulated application, with its failures
			for _, p := range snap.Pods {
				if p.Namespace == "kube-system" {
					continue
				}
				status, restarts := string(p.Status.Phase), int32(0)
				for _, cs := range p.Status.ContainerStatuses {
					restarts += cs.RestartCount
					if cs.State.Waiting != nil {
						status = cs.State.Waiting.Reason
					}
				}
				pods = append(pods, core.WorkloadPod{Namespace: p.Namespace, Name: p.Name, Phase: status, Node: p.Spec.NodeName, Restarts: restarts, Ready: "0/1"})
			}
		}
	} else if m, err := sp.Client.Management(ctx); err == nil {
		nodes = m.Nodes
		for _, c := range m.Components {
			for _, ctl := range c.Controllers {
				pods = append(pods, core.WorkloadPod{Namespace: c.Namespace, Name: ctl.Name + "-7d9c5b8f6-x2k4p", Phase: "Running", Ready: "1/1"})
			}
		}
	}
	switch {
	case p.Command == "version":
		out.WriteString("Client Version: v1.35.12\nKustomize Version: v5.7.1\nServer Version: v1.35.4\n")
	case p.Command == "get" && (what == "nodes" || what == "node" || what == "no"):
		fmt.Fprintln(tw, "NAME\tSTATUS\tROLES\tAGE\tVERSION")
		for _, n := range nodes {
			fmt.Fprintf(tw, "%s\t%s\t%s\t2h\t%s\n", n.Name, map[bool]string{true: "Ready", false: "NotReady"}[n.Ready], n.Roles, n.Version)
		}
	case p.Command == "get" && (what == "pods" || what == "pod" || what == "po"):
		if p.AllNS {
			fmt.Fprint(tw, "NAMESPACE\t")
		}
		fmt.Fprintln(tw, "NAME\tREADY\tSTATUS\tRESTARTS\tAGE")
		sort.Slice(pods, func(i, j int) bool { return pods[i].Namespace+pods[i].Name < pods[j].Namespace+pods[j].Name })
		n := 0
		for _, po := range pods {
			if !inNs(po.Namespace) {
				continue
			}
			if p.AllNS {
				fmt.Fprint(tw, po.Namespace+"\t")
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t2h\n", po.Name, po.Ready, po.Phase, po.Restarts)
			n++
		}
		if n == 0 {
			tw.Flush()
			out.Reset()
			fmt.Fprintf(&out, "No resources found in %s namespace.\n", firstNonEmpty(p.Namespace, "default"))
		}
	case p.Command == "get" && (what == "namespaces" || what == "namespace" || what == "ns"):
		seen := map[string]bool{"default": true, "kube-system": true, "kube-public": true}
		for _, po := range pods {
			seen[po.Namespace] = true
		}
		list := []string{}
		for n := range seen {
			list = append(list, n)
		}
		sort.Strings(list)
		fmt.Fprintln(tw, "NAME\tSTATUS\tAGE")
		for _, n := range list {
			fmt.Fprintf(tw, "%s\tActive\t2h\n", n)
		}
	case p.Command == "get" && name == "" && (what == "clusters" || what == "cluster" || what == "clusters.cluster.x-k8s.io"):
		list, _ := sp.Svc.ListClusters()
		fmt.Fprintln(tw, "NAMESPACE\tNAME\tCLUSTERCLASS\tAVAILABLE\tCP DESIRED\tCP AVAILABLE\tW DESIRED\tW AVAILABLE\tPHASE\tAGE\tVERSION")
		for _, c := range list {
			if !inNs(c.Namespace) {
				continue
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%v\t%d\t%d\t%d\t%d\t%s\t2h\t%s\n", c.Namespace, c.Name, c.ClusterClass, c.Health == "Healthy",
				c.ControlPlane.Desired, c.ControlPlane.Ready, c.Workers.Desired, c.Workers.Ready, c.Phase, c.Version)
		}
	default:
		res.ExitCode = 1
		res.Stderr = "Demo mode: only get nodes, get pods, get namespaces, get clusters (management) and version are simulated.\n" +
			"Connect a real cluster to run any kubectl command.\n"
	}
	tw.Flush()
	res.Stdout = out.String()
	return res
}
