// Package server exposes the REST API, the real-time stream (SSE) and the web UI.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/yaml"

	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/backup"
	"capi-dashboard/internal/catalog"
	"capi-dashboard/internal/core"
	"capi-dashboard/internal/hub"
	"capi-dashboard/internal/kube"
	"capi-dashboard/internal/notify"
	"capi-dashboard/internal/schedule"
	"capi-dashboard/internal/u"
)

type Options struct {
	Demo     bool
	ReadOnly bool
	Auth     Auth
	// NodeDebugImage / NodeDebugNamespace: the image (it needs chroot) and the namespace of the short-lived pods
	// of Node debug in the workload clusters. Defaults: busybox, kube-system.
	NodeDebugImage, NodeDebugNamespace string
	// CNICatalog: network plugins installed with Helm (CAAPH), any published version. Versions: their lookup.
	CNICatalog []core.HelmAddon
	// AddonCatalog: other charts admins install cluster by cluster (metrics-server, cert-manager…), the built-in
	// ones. Addons: the catalog as hub administrators edit it (nil: AddonCatalog, edited in memory only).
	AddonCatalog []core.HelmAddon
	Addons       *catalog.Catalog
	Versions     *core.ChartVersions
	// KubeVersions: Kubernetes versions offered when creating / upgrading (node images for CAPD).
	KubeVersions *core.KubeVersions
	// AllowedHosts: if not empty, only these Host header values are accepted (DNS rebinding protection).
	AllowedHosts []string
	// Audit: journal of the changes and sign-ins (nil: the log only). AuditPersisted: it survives restarts.
	Audit          *audit.Journal
	AuditPersisted bool
	// Backups: etcd snapshots of the workload clusters (nil: no storage configured).
	Backups *backup.Manager
	// Scheduler: upgrades and scalings run in a maintenance window once approved (nil: none).
	Scheduler *schedule.Scheduler
	// Notifier: Slack / Teams / webhook notifications (nil: none configured).
	Notifier *notify.Notifier
}

type Server struct {
	reg    *hub.Registry
	opts   Options
	static fs.FS
	hub    *Hub
	mux    *http.ServeMux
	// releases of the providers on GitHub (cached).
	releases *core.Releases
	addons   *catalog.Catalog
}

func New(reg *hub.Registry, h *Hub, static fs.FS, opts Options) *Server {
	if opts.Versions == nil {
		opts.Versions = &core.ChartVersions{}
	}
	if opts.KubeVersions == nil {
		opts.KubeVersions = &core.KubeVersions{}
	}
	s := &Server{reg: reg, opts: opts, hub: h, mux: http.NewServeMux(), static: static, releases: &core.Releases{}, addons: opts.Addons}
	if s.addons == nil {
		s.addons, _ = catalog.New(context.Background(), opts.AddonCatalog, nil)
	}
	m := s.mux
	// The UI files are embedded (no modification time, so no validator): "no-cache" makes the browser fetch
	// them again, so a new version of the console is used at once after an upgrade.
	files := http.FileServerFS(static)
	m.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
	m.HandleFunc("GET /api/stream", s.stream)

	m.HandleFunc("GET /api/info", s.json(func(r *http.Request) (any, error) {
		id := identityOf(r)
		// readOnly: nothing to change anywhere (the UI also hides actions per management cluster, see "access").
		return map[string]any{"demo": opts.Demo, "readOnly": opts.ReadOnly || !id.CanAnywhere(RoleOperator), "readOnlyMode": opts.ReadOnly, "store": reg.StoreDescription(),
			"authMode": firstNonEmpty(opts.Auth.Mode, "none"), "user": id, "logoutUrl": opts.Auth.LogoutURL,
			"kubeContexts": s.kubeContexts(), "currentKubeContext": s.currentKubeContext()}, nil
	}))

	// Kubernetes versions for a cluster of this infrastructure kind (?infra=DockerCluster…).
	m.HandleFunc("GET /api/kubernetes-versions", s.json(func(r *http.Request) (any, error) {
		return opts.KubeVersions.For(r.Context(), r.URL.Query().Get("infra")), nil
	}))

	// Network plugins of the catalog, with the versions published in their Helm repositories.
	m.HandleFunc("GET /api/addons/cni", s.json(func(r *http.Request) (any, error) {
		return s.withVersions(r.Context(), opts.CNICatalog), nil
	}))
	// Add-ons of the catalog, with their published versions; hub administrators edit it.
	s.catalogRoutes(m)
	// kubectl shell on the management and workload clusters.
	s.shellRoutes(m)

	// ---- hub: registered management clusters ----
	// Only the management clusters the user has a role on, with that role ("access").
	m.HandleFunc("GET /api/managements", s.json(func(r *http.Request) (any, error) {
		id := identityOf(r)
		out := []hub.SpokeInfo{}
		for _, sp := range reg.Spokes() {
			if id.Can(sp.Env, RoleViewer) {
				sp.Access = id.On(sp.Env)
				out = append(out, sp)
			}
		}
		return out, nil
	}))
	m.HandleFunc("GET /api/managements/{m}", s.json(func(r *http.Request) (any, error) {
		sp, err := s.spoke(r, RoleViewer)
		if err != nil {
			return nil, err
		}
		// The status plus how the hub authenticates (token expiry, rotation).
		return struct {
			*core.Management
			Credentials hub.Credentials `json:"credentials"`
			Env         string          `json:"env"`
			Access      string          `json:"access"`
		}{sp.WithTokenProblem(sp.Fresh(r.Context())), sp.Credentials(), sp.Spec.Env, identityOf(r).On(sp.Spec.Env)}, nil
	}))
	// Token rotation: admins of the management cluster's environment.
	m.HandleFunc("POST /api/managements/{m}/rotate", s.writeOn(RoleAdmin, func(sp *hub.Spoke, r *http.Request) (any, error) {
		return reg.Rotate(r.Context(), sp.Spec.Name)
	}))
	// Environment of a management cluster: hub administrators.
	m.HandleFunc("PATCH /api/managements/{m}", s.write(func(r *http.Request) (any, error) {
		var b struct{ Env string }
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		noteAudit(r, "environment %q", strings.ToLower(strings.TrimSpace(b.Env)))
		if err := reg.SetEnv(r.PathValue("m"), b.Env); err != nil {
			return nil, err
		}
		return core.Result{Message: fmt.Sprintf("Environment of %s set to %q", r.PathValue("m"), strings.ToLower(strings.TrimSpace(b.Env)))}, nil
	}))
	m.HandleFunc("POST /api/managements", s.write(func(r *http.Request) (any, error) {
		var b struct {
			Name           string `json:"name"`
			Env            string `json:"env"`
			Mode           string `json:"mode"` // "context" (creates a ServiceAccount) | "kubeconfig" | "token"
			Context        string `json:"context"`
			ServerOverride string `json:"serverOverride"`
			Server         string `json:"server"`
			CAData         string `json:"caData"`
			Token          string `json:"token"`
			Insecure       bool   `json:"insecure"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		b.Name = strings.TrimSpace(b.Name)
		noteAudit(r, "%s (environment %q, %s)", b.Name, b.Env, b.Mode) // never the token
		var err error
		switch {
		case opts.Demo && b.Mode != "token":
			// Demo: a simulated management cluster, never the kubeconfig of the machine.
			err = reg.Register(r.Context(), hub.Spec{Name: b.Name, Env: b.Env, Source: "demo", Context: demoVariant(b.Context)})
		case b.Mode == "context":
			err = reg.RegisterFromContext(r.Context(), b.Name, b.Env, b.Context, strings.TrimSpace(b.ServerOverride))
		case b.Mode == "kubeconfig":
			err = reg.Register(r.Context(), hub.Spec{Name: b.Name, Env: b.Env, Source: "kubeconfig", Context: b.Context})
		case b.Mode == "token":
			err = reg.Register(r.Context(), hub.Spec{Name: b.Name, Env: b.Env, Source: "token", Server: strings.TrimSpace(b.Server),
				CAData: cleanPasted(b.CAData), Token: strings.Join(strings.Fields(cleanPasted(b.Token)), ""), Insecure: b.Insecure})
		default:
			err = core.BadRequest("Unknown mode %q", b.Mode)
		}
		if err != nil {
			return nil, err
		}
		return core.Result{Message: fmt.Sprintf("Management cluster %s registered", b.Name)}, nil
	}))
	m.HandleFunc("DELETE /api/managements/{m}", s.write(func(r *http.Request) (any, error) {
		if err := reg.Unregister(r.PathValue("m")); err != nil {
			return nil, err
		}
		return core.Result{Message: fmt.Sprintf("Management cluster %s unregistered", r.PathValue("m"))}, nil
	}))

	// Logs of a management cluster pod (CAPI providers, cert-manager, control plane).
	m.HandleFunc("GET /api/managements/{m}/logs", s.json(func(r *http.Request) (any, error) {
		sp, err := s.spoke(r, RoleViewer)
		if err != nil {
			return nil, err
		}
		q := r.URL.Query()
		if q.Get("namespace") == "" || q.Get("pod") == "" {
			return nil, core.BadRequest("namespace and pod are required")
		}
		tail, _ := strconv.ParseInt(q.Get("tail"), 10, 64)
		return sp.Client.Logs(r.Context(), core.LogRequest{Namespace: q.Get("namespace"), Pod: q.Get("pod"), Container: q.Get("container"),
			Tail: tail, Previous: q.Get("previous") == "1"})
	}))

	// ---- workload clusters, aggregated over every management cluster ----
	m.HandleFunc("GET /api/clusters", s.json(func(r *http.Request) (any, error) {
		id, envs := identityOf(r), reg.Envs()
		all, allErrs := reg.Clusters()
		list, errs := []core.ClusterSummary{}, map[string]string{}
		for _, c := range all {
			if id.Can(envs[c.Management], RoleViewer) {
				list = append(list, c)
			}
		}
		for name, e := range allErrs {
			if id.Can(envs[name], RoleViewer) {
				errs[name] = e
			}
		}
		return map[string]any{"clusters": list, "errors": errs}, nil
	}))

	// ---- per management cluster: /api/m/{m}/... (role checked on the management cluster's environment) ----
	read := func(fn func(*hub.Spoke, *http.Request) (any, error)) http.HandlerFunc {
		return s.json(func(r *http.Request) (any, error) {
			sp, err := s.spoke(r, RoleViewer)
			if err != nil {
				return nil, err
			}
			return fn(sp, r)
		})
	}
	operate, administer := func(fn func(*hub.Spoke, *http.Request) (any, error)) http.HandlerFunc {
		return s.writeOn(RoleOperator, fn)
	}, func(fn func(*hub.Spoke, *http.Request) (any, error)) http.HandlerFunc {
		return s.writeOn(RoleAdmin, fn)
	}
	m.HandleFunc("GET /api/m/{m}/clusters/{ns}/{name}/tree", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		t, err := sp.Svc.Tree(r.PathValue("ns"), r.PathValue("name"))
		if err == nil {
			t.Cluster.Management = sp.Spec.Name
		}
		return t, err
	}))
	s.troubleshootRoutes(m, read)
	s.nodeDebugRoutes(m)
	m.HandleFunc("GET /api/m/{m}/clusters/{ns}/{name}/workload", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		return sp.Client.Workload(r.Context(), r.PathValue("ns"), r.PathValue("name"))
	}))
	// etcd of the workload cluster: read-only etcdctl commands in its etcd pods, through its kubeconfig.
	m.HandleFunc("GET /api/m/{m}/clusters/{ns}/{name}/etcd", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		return sp.Svc.C.WorkloadEtcd(r.Context(), r.PathValue("ns"), r.PathValue("name"))
	}))
	// Logs of a pod of the workload cluster, through its kubeconfig. Viewers read kube-system (control plane, etcd);
	// the other namespaces hold the applications, whose logs may carry their data: operators and admins.
	m.HandleFunc("GET /api/m/{m}/clusters/{ns}/{name}/logs", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		q := r.URL.Query()
		if q.Get("namespace") == "" || q.Get("pod") == "" {
			return nil, core.BadRequest("namespace and pod are required")
		}
		if id := identityOf(r); q.Get("namespace") != "kube-system" && !id.Can(sp.Spec.Env, RoleOperator) {
			return nil, &core.HTTPError{Code: 403, Msg: fmt.Sprintf("Your role on %s (%s) shows the logs of kube-system only: operator required for %s", envLabel(sp.Spec.Env), id.On(sp.Spec.Env), q.Get("namespace"))}
		}
		tail, _ := strconv.ParseInt(q.Get("tail"), 10, 64)
		return sp.Svc.C.WorkloadLogs(r.Context(), r.PathValue("ns"), r.PathValue("name"), core.LogRequest{Namespace: q.Get("namespace"), Pod: q.Get("pod"),
			Container: q.Get("container"), Tail: tail, Previous: q.Get("previous") == "1"})
	}))
	// Capacity, requests and usage (Metrics Server) of the workload cluster, through its kubeconfig.
	m.HandleFunc("GET /api/m/{m}/clusters/{ns}/{name}/metrics", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		return sp.Svc.C.WorkloadMetrics(r.Context(), r.PathValue("ns"), r.PathValue("name"))
	}))
	m.HandleFunc("GET /api/m/{m}/clusters/{ns}/{name}/kubeconfig", func(w http.ResponseWriter, r *http.Request) {
		// A kubeconfig gives admin access to the workload cluster: admins of the environment only, and audited.
		id := identityOf(r)
		env := s.envOf(r)
		entry := audit.Entry{Action: "Download kubeconfig", Role: id.On(env) + " on " + envLabel(env), Env: env,
			Management: r.PathValue("m"), Namespace: r.PathValue("ns"), Cluster: r.PathValue("name")}
		sp, err := s.spoke(r, RoleAdmin)
		if err != nil {
			entry.Result, entry.Message = audit.Denied, err.Error()
			s.record(r, id, entry)
			writeErr(w, r, err)
			return
		}
		s.record(r, id, entry)
		kc, err := sp.Client.Kubeconfig(r.Context(), r.PathValue("ns"), r.PathValue("name"))
		if err != nil {
			writeErr(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "application/x-yaml")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.kubeconfig"`, r.PathValue("name")))
		_, _ = w.Write(kc)
	})
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/scale", operate(func(sp *hub.Spoke, r *http.Request) (any, error) {
		var b struct {
			Target   core.Target `json:"target"`
			Replicas *int64      `json:"replicas"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		if b.Replicas == nil {
			return nil, core.BadRequest("replicas is missing")
		}
		noteAudit(r, "%s → %d replicas", strings.TrimSpace(b.Target.Kind+" "+b.Target.Name), *b.Replicas)
		return sp.Svc.Scale(r.Context(), r.PathValue("ns"), r.PathValue("name"), b.Target, *b.Replicas)
	}))
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/upgrade", operate(func(sp *hub.Spoke, r *http.Request) (any, error) {
		var b struct{ Version string }
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		from := ""
		if c, err := sp.Client.Get(core.CAPIGroup, "Cluster", r.PathValue("ns"), r.PathValue("name")); err == nil {
			from = core.Summarize(c, nil).Version + " → "
		}
		noteAudit(r, "%s%s", from, strings.TrimSpace(b.Version))
		return sp.Svc.Upgrade(r.Context(), r.PathValue("ns"), r.PathValue("name"), strings.TrimSpace(b.Version))
	}))
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/pause", operate(func(sp *hub.Spoke, r *http.Request) (any, error) {
		var b struct{ Paused bool }
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		if !b.Paused {
			note(r).action = "Resume"
		}
		return sp.Svc.SetPaused(r.Context(), r.PathValue("ns"), r.PathValue("name"), b.Paused)
	}))
	// Installing a CNI installs software with cluster-wide rights in the workload cluster: admins of the environment.
	// With a version: a chart of the catalog (Helm, CAAPH); without: a ClusterResourceSet offered by the platform.
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/cni", administer(func(sp *hub.Spoke, r *http.Request) (any, error) {
		var b struct{ Name, Version string }
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		noteAudit(r, "%s", strings.TrimSpace(b.Name+" "+b.Version))
		if c, err := sp.Client.Get(core.CAPIGroup, "Cluster", r.PathValue("ns"), r.PathValue("name")); err == nil {
			if cur := core.CNIOf(c.GetLabels(), c.GetAnnotations()); cur != nil && b.Version != "" {
				note(r).action = "Upgrade CNI"
				if cur.Name == b.Name {
					noteAudit(r, "%s %s → %s", cur.Name, cur.Version, b.Version)
				} else {
					noteAudit(r, "%s %s → %s %s", cur.Name, cur.Version, b.Name, b.Version)
				}
			}
		}
		if b.Version != "" {
			a, err := s.cniAddon(b.Name)
			if err != nil {
				return nil, err
			}
			return sp.Svc.InstallHelmCNI(r.Context(), r.PathValue("ns"), r.PathValue("name"), a, b.Version, s.opts.Versions.WithCRDs(r.Context(), a, b.Version))
		}
		return sp.Svc.InstallCNI(r.Context(), r.PathValue("ns"), r.PathValue("name"), b.Name)
	}))
	s.backupRoutes(m, read, administer)
	// Scheduled operations: an operator requests an upgrade or a scale for a window; an administrator of the
	// environment approves it (an administrator's own requests are approved at once). See package schedule.
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/schedule", operate(func(sp *hub.Spoke, r *http.Request) (any, error) {
		if s.opts.Scheduler == nil {
			return nil, core.BadRequest("Scheduling is not available")
		}
		var b struct {
			Kind     string       `json:"kind"`
			Version  string       `json:"version"`
			Target   *core.Target `json:"target"`
			Replicas int64        `json:"replicas"`
			Start    time.Time    `json:"start"`
			End      time.Time    `json:"end"`
			Note     string       `json:"note"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		ns, name := r.PathValue("ns"), r.PathValue("name")
		c, err := sp.Client.Get(core.CAPIGroup, "Cluster", ns, name)
		if err != nil {
			return nil, err
		}
		sum := core.Summarize(c, nil)
		id := identityOf(r)
		o := schedule.Op{Kind: b.Kind, Management: sp.Spec.Name, Env: sp.Spec.Env, Namespace: ns, Cluster: name,
			Version: strings.TrimSpace(b.Version), Target: b.Target, Replicas: b.Replicas, From: sum.Version,
			Start: b.Start, End: b.End, Note: strings.TrimSpace(b.Note), RequestedBy: id.User}
		if b.Kind == schedule.Scale && b.Target != nil {
			o.From = ""
		}
		o, err = s.opts.Scheduler.Create(o, id.Can(sp.Spec.Env, RoleAdmin))
		if err != nil {
			return nil, err
		}
		noteAudit(r, "%s, %s → %s (%s)", o.Describe(), o.Start.Format(time.RFC3339), o.End.Format(time.RFC3339), o.Status)
		msg := fmt.Sprintf("Scheduled: %s of %s/%s between %s and %s", o.Describe(), ns, name, o.Start.Format("2006-01-02 15:04 MST"), o.End.Format("2006-01-02 15:04 MST"))
		if o.Status == schedule.Pending {
			msg += ". An administrator of " + envLabel(sp.Spec.Env) + " must approve it."
		}
		return map[string]any{"message": msg, "operation": o}, nil
	}))
	// Helm releases of a cluster (CNI, add-ons of the catalog, other HelmChartProxies selecting it).
	m.HandleFunc("GET /api/m/{m}/clusters/{ns}/{name}/addons", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		return sp.Svc.ClusterAddons(r.PathValue("ns"), r.PathValue("name"), s.addons.List())
	}))
	// Installing, upgrading or removing an add-on changes software with cluster-wide rights: admins, audited.
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/addons", administer(func(sp *hub.Spoke, r *http.Request) (any, error) {
		var b struct{ Name, Version, Values string }
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		a, err := s.catalogAddon(b.Name)
		if err != nil {
			return nil, err
		}
		ns, name := r.PathValue("ns"), r.PathValue("name")
		noteAudit(r, "%s %s", b.Name, b.Version)
		if cur, err := sp.Client.Get(core.HelmAddonGroup, "HelmChartProxy", ns, "addon-"+name+"-"+b.Name); err == nil {
			note(r).action = "Upgrade add-on"
			if old := u.Str(cur.Object, "spec", "version"); old != b.Version {
				noteAudit(r, "%s %s → %s", b.Name, old, b.Version)
			} else {
				noteAudit(r, "%s %s: new values", b.Name, b.Version)
			}
		}
		return sp.Svc.InstallAddon(r.Context(), ns, name, a, strings.TrimSpace(b.Version), b.Values)
	}))
	m.HandleFunc("DELETE /api/m/{m}/clusters/{ns}/{name}/addons/{addon}", administer(func(sp *hub.Spoke, r *http.Request) (any, error) {
		a, err := s.catalogAddon(r.PathValue("addon"))
		if err != nil {
			// Removed from the catalog since it was installed: it can still be uninstalled.
			if !core.ValidAddonName(r.PathValue("addon")) {
				return nil, err
			}
			a = core.HelmAddon{Name: r.PathValue("addon"), DisplayName: r.PathValue("addon")}
		}
		noteAudit(r, "%s", a.Name)
		return sp.Svc.UninstallAddon(r.Context(), r.PathValue("ns"), r.PathValue("name"), a)
	}))
	// The HelmChartProxy of a CNI version, shown and applied with the Cluster by the creation form.
	m.HandleFunc("GET /api/m/{m}/cni-proxy", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		q := r.URL.Query()
		a, err := s.cniAddon(q.Get("name"))
		if err != nil {
			return nil, err
		}
		y, meta, err := core.CNIProxyYAML(a, firstNonEmpty(q.Get("namespace"), "default"), q.Get("cluster"), q.Get("version"), s.opts.Versions.WithCRDs(r.Context(), a, q.Get("version")))
		if err != nil {
			return nil, err
		}
		return map[string]any{"yaml": y, "labels": meta.Labels, "annotations": meta.Annotations}, nil
	}))
	// Maintenance: replace a machine, automatic repair, certificates of the control plane. Operators, audited.
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/machines/{machine}/replace", operate(func(sp *hub.Spoke, r *http.Request) (any, error) {
		noteAudit(r, "machine %s", r.PathValue("machine"))
		return sp.Svc.ReplaceMachine(r.Context(), r.PathValue("ns"), r.PathValue("name"), r.PathValue("machine"))
	}))
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/autorepair", operate(func(sp *hub.Spoke, r *http.Request) (any, error) {
		var b struct {
			Target  string `json:"target"`
			Enabled bool   `json:"enabled"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		noteAudit(r, "%s: %s", b.Target, map[bool]string{true: "on", false: "off"}[b.Enabled])
		return sp.Svc.SetAutoRepair(r.Context(), r.PathValue("ns"), r.PathValue("name"), b.Target, b.Enabled)
	}))
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/certificates/renew", operate(func(sp *hub.Spoke, r *http.Request) (any, error) {
		return sp.Svc.RenewCertificates(r.Context(), r.PathValue("ns"), r.PathValue("name"))
	}))
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/certificates/auto-renew", operate(func(sp *hub.Spoke, r *http.Request) (any, error) {
		var b struct {
			Days int64 `json:"days"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		noteAudit(r, "%d days before expiry", b.Days)
		if b.Days == 0 {
			noteAudit(r, "off")
		}
		return sp.Svc.SetCertificateAutoRenewal(r.Context(), r.PathValue("ns"), r.PathValue("name"), b.Days)
	}))
	m.HandleFunc("DELETE /api/m/{m}/clusters/{ns}/{name}", administer(func(sp *hub.Spoke, r *http.Request) (any, error) {
		ns, name := r.PathValue("ns"), r.PathValue("name")
		c, _ := sp.Client.Get(core.CAPIGroup, "Cluster", ns, name)
		res, err := sp.Svc.DeleteCluster(r.Context(), ns, name)
		// The HelmChartProxies of its CNI belong to this cluster alone: removed once the cluster is gone.
		if err == nil && c != nil {
			sp.Svc.OwnAddonProxies(r.Context(), c)
			if cni := core.CNIOf(c.GetLabels(), c.GetAnnotations()); cni != nil && cni.Upgradable {
				if a, aerr := s.cniAddon(cni.Name); aerr == nil {
					sp.Svc.OwnCNIProxies(r.Context(), c, a)
				}
			}
		}
		return res, err
	}))
	m.HandleFunc("GET /api/m/{m}/object", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		q := r.URL.Query()
		obj, err := sp.Svc.Object(q.Get("apiVersion"), q.Get("kind"), q.Get("namespace"), q.Get("name"))
		if err != nil {
			return nil, err
		}
		y, err := yaml.Marshal(obj)
		if err != nil {
			return nil, err
		}
		return map[string]any{"object": obj, "yaml": string(y)}, nil
	}))
	m.HandleFunc("GET /api/m/{m}/events", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		q := r.URL.Query()
		return sp.Client.Events(r.Context(), q.Get("namespace"), q.Get("kind"), q.Get("name"))
	}))
	m.HandleFunc("GET /api/m/{m}/clusterclasses", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		cc, err := sp.Svc.ClusterClasses()
		if err == nil {
			t := sp.Svc.Topology(r.Context())
			cc.Topology = &t
		}
		return cc, err
	}))
	// Catalog of ready-to-use ClusterClasses (a fresh management cluster has none): what can be installed here, and
	// the installation itself (admins of the environment, audited).
	m.HandleFunc("GET /api/m/{m}/clusterclass-catalog", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		return sp.Svc.ClassCatalog(r.Context(), s.releases)
	}))
	m.HandleFunc("GET /api/m/{m}/clusterclass-catalog/{id}/preview", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		return sp.Svc.PreviewClassTemplate(r.Context(), s.releases, r.PathValue("id"), r.URL.Query().Get("namespace"))
	}))
	m.HandleFunc("POST /api/m/{m}/clusterclass-catalog/{id}/install", administer(func(sp *hub.Spoke, r *http.Request) (any, error) {
		var b struct {
			Namespace string            `json:"namespace"`
			Variables map[string]string `json:"variables"`
			DryRun    bool              `json:"dryRun"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		if b.DryRun {
			note(r).skip = true
		}
		noteAudit(r, "%s in namespace %s", r.PathValue("id"), firstNonEmpty(b.Namespace, "default"))
		return sp.Svc.InstallClassTemplate(r.Context(), s.releases, r.PathValue("id"), b.Namespace, b.Variables, b.DryRun)
	}))
	m.HandleFunc("GET /api/m/{m}/providers", read(func(sp *hub.Spoke, r *http.Request) (any, error) { return sp.Svc.Providers() }))
	// Provider versions against their GitHub releases, with the clusterctl upgrade command (the console does not
	// run it: see core.ProviderUpdates).
	m.HandleFunc("GET /api/m/{m}/providers/updates", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		return sp.Svc.ProviderUpdates(r.Context(), s.releases, sp.Spec.Name)
	}))
	// Apply creates or changes any object on the management cluster: admins of the environment.
	m.HandleFunc("POST /api/m/{m}/apply", administer(func(sp *hub.Spoke, r *http.Request) (any, error) {
		var b struct {
			YAML   string `json:"yaml"`
			DryRun bool   `json:"dryRun"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		describeApply(r, b.YAML, b.DryRun)
		return sp.Svc.Apply(r.Context(), b.YAML, b.DryRun)
	}))
	if opts.Auth.Mode == "local" {
		s.localRoutes()
	}
	s.auditRoutes(m)
	s.scheduleRoutes(m)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if len(s.opts.AllowedHosts) > 0 {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		ok := false
		for _, a := range s.opts.AllowedHosts {
			ok = ok || strings.EqualFold(host, a)
		}
		if !ok {
			http.Error(w, "host not allowed", http.StatusForbidden)
			return
		}
	}
	// State-changing requests must be JSON: a third-party site cannot send this
	// Content-Type without a CORS preflight (which we never approve).
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		http.Error(w, "Content-Type application/json required", http.StatusUnsupportedMediaType)
		return
	}
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	if s.opts.Auth.Mode == "local" && s.servePublic(w, r) {
		return
	}
	id, err := s.opts.Auth.identify(r)
	if err != nil {
		// Local mode: a page without a session goes to the sign-in page; the API answers 401.
		if s.opts.Auth.Mode == "local" && r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, "/api/") {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		writeErr(w, r, err)
		return
	}
	s.mux.ServeHTTP(w, withIdentity(r, id))
}

func decode(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, 2<<20)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return core.BadRequest("Invalid JSON body: %v", err)
	}
	return nil
}

func (s *Server) json(fn func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, err := fn(r)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(out)
	}
}

// write wraps a hub-level change (register / unregister / environment of management clusters): hub
// administrators only, and every action is written to the audit log.
func (s *Server) write(fn func(*http.Request) (any, error)) http.HandlerFunc {
	return s.json(func(r *http.Request) (any, error) {
		id := identityOf(r)
		r, n := withNote(r)
		if err := s.requireHubAdmin(r); err != nil {
			s.recordChange(r, id, n, id.Role, "", err, nil)
			return nil, err
		}
		out, err := fn(r)
		s.recordChange(r, id, n, id.Role, "", err, out)
		return out, err
	})
}

// writeOn wraps a change on one management cluster ({m}): at least role on its environment, audited.
func (s *Server) writeOn(role string, fn func(*hub.Spoke, *http.Request) (any, error)) http.HandlerFunc {
	return s.json(func(r *http.Request) (any, error) {
		id := identityOf(r)
		r, n := withNote(r)
		env := s.envOf(r)
		sp, err := s.spoke(r, role)
		if err != nil {
			s.recordChange(r, id, n, id.On(env)+" on "+envLabel(env), env, err, nil)
			return nil, err
		}
		out, err := fn(sp, r)
		s.recordChange(r, id, n, id.On(sp.Spec.Env)+" on "+envLabel(sp.Spec.Env), sp.Spec.Env, err, out)
		return out, err
	})
}

// spoke returns the management cluster {m} of the request if the user has at least role on its environment.
func (s *Server) spoke(r *http.Request, role string) (*hub.Spoke, error) {
	sp, err := s.reg.Get(r.PathValue("m"))
	if err != nil {
		return nil, err
	}
	if err := s.requireOn(r, sp.Spec.Name, sp.Spec.Env, role); err != nil {
		return nil, err
	}
	return sp, nil
}

func (s *Server) envOf(r *http.Request) string {
	if sp, err := s.reg.Get(r.PathValue("m")); err == nil {
		return sp.Spec.Env
	}
	return ""
}

func writeErr(w http.ResponseWriter, r *http.Request, err error) {
	code, msg := http.StatusInternalServerError, err.Error()
	var he *core.HTTPError
	var st apierrors.APIStatus
	switch {
	case errors.As(err, &he):
		code = he.Code
	case errors.Is(err, core.ErrNotFound):
		code = http.StatusNotFound
	case errors.As(err, &st):
		if c := int(st.Status().Code); c >= 400 && c < 600 {
			code = c
		}
		if m := st.Status().Message; m != "" {
			msg = m
		}
	}
	if errors.Is(err, kube.ErrConnecting) {
		code = http.StatusServiceUnavailable
	}
	if code >= 500 {
		log.Printf("[%s %s] %v", r.Method, r.URL.Path, err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// ---------------- real time (SSE) ----------------

// Hub broadcasts a "change" signal to connected browsers, debounced over 300 ms.
type Hub struct {
	mu      sync.Mutex
	clients map[chan struct{}]struct{}
	pending bool
}

func NewHub() *Hub { return &Hub{clients: map[chan struct{}]struct{}{}} }

func (h *Hub) Notify() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pending {
		return
	}
	h.pending = true
	time.AfterFunc(300*time.Millisecond, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.pending = false
		for c := range h.clients {
			select {
			case c <- struct{}{}:
			default:
			}
		}
	})
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}
	ch := make(chan struct{}, 1)
	s.hub.mu.Lock()
	s.hub.clients[ch] = struct{}{}
	s.hub.mu.Unlock()
	defer func() {
		s.hub.mu.Lock()
		delete(s.hub.clients, ch)
		s.hub.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	fmt.Fprint(w, "retry: 3000\n\n")
	fl.Flush()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ch:
			fmt.Fprint(w, "data: change\n\n")
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
		}
		fl.Flush()
	}
}

// cleanPasted removes what copying from a terminal adds: surrounding spaces and the "%" zsh prints
// when a command's output does not end with a newline (a token or a PEM never ends with "%").
func cleanPasted(v string) string {
	return strings.TrimSpace(strings.TrimRight(strings.TrimSpace(v), "%"))
}

// Demo mode offers simulated kubeconfig contexts: the contexts of the machine are not shown (nor used).
var demoContexts = []string{"mgmt-asia", "mgmt-edge"}

func (s *Server) kubeContexts() []string {
	if s.opts.Demo {
		return demoContexts
	}
	return s.reg.KubeContexts()
}

func (s *Server) currentKubeContext() string {
	if s.opts.Demo {
		return demoContexts[0]
	}
	return s.reg.CurrentKubeContext()
}

// demoVariant: the simulated clusters of a demo context (see mock.New).
func demoVariant(context string) string {
	if v, ok := strings.CutPrefix(context, "mgmt-"); ok {
		return v
	}
	return context
}

func (s *Server) catalogAddon(name string) (core.HelmAddon, error) {
	if a, ok := s.addons.Get(name); ok {
		return a, nil
	}
	return core.HelmAddon{}, core.BadRequest("No add-on %q in the catalog", name)
}

// withVersions: the charts of a catalog with the versions published in their Helm repositories.
func (s *Server) withVersions(ctx context.Context, catalog []core.HelmAddon) any {
	type entry struct {
		core.HelmAddon
		Versions []string `json:"versions"`
		Error    string   `json:"error,omitempty"`
	}
	out := make([]entry, len(catalog))
	var wg sync.WaitGroup
	for i, a := range catalog {
		out[i].HelmAddon = a
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := s.opts.Versions.Versions(ctx, a)
			out[i].Versions = v
			if err != nil {
				out[i].Error = err.Error()
			}
		}()
	}
	wg.Wait()
	return out
}

func (s *Server) cniAddon(name string) (core.HelmAddon, error) {
	for _, a := range s.opts.CNICatalog {
		if a.Name == name {
			return a, nil
		}
	}
	return core.HelmAddon{}, core.BadRequest("No CNI %q in the catalog", name)
}
